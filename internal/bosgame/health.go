package bosgame

import (
	"context"
	"slices"
	"sync"
	"time"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/process"
)

// Runtime is what the package needs from the running llama-swap server. The
// server package implements it; a hot reload replaces the instance, so
// callers always go through a provider function.
type Runtime interface {
	ExtConfig() config.Config
	ExtRunning() map[string]process.Status
	ExtUnload(modelID string)
	// ExtLoad starts a model through the router, as a preload does, and
	// blocks until it is ready or the start fails.
	ExtLoad(ctx context.Context, modelID string) error
	ExtPaused() bool
	// ExtEvictions lists the models that starting modelID would stop.
	ExtEvictions(ctx context.Context, modelID string) ([]string, error)
}

// Health states shown in the UI.
const (
	HealthUnknown  = "sin_comprobar"
	HealthOK       = "ok"
	HealthFailing  = "fallando"
	HealthFailed   = "fallido"
	HealthDisabled = "desactivada"
)

// ModelHealth is the health record of one model.
type ModelHealth struct {
	State               string      `json:"state"`
	LastCheck           time.Time   `json:"lastCheck,omitzero"`
	LastOK              time.Time   `json:"lastOK,omitzero"`
	LastError           string      `json:"lastError,omitempty"`
	ConsecutiveFailures int         `json:"consecutiveFailures"`
	Restarts            []time.Time `json:"restarts,omitempty"`
	Restarting          bool        `json:"restarting"`
}

// Monitor probes ready models periodically, restarts the ones that stop
// answering, and keeps fixed models loaded, all within a restart budget.
type Monitor struct {
	guard   *Guard
	runtime func() Runtime
	probe   ProbeFunc
	logger  Logger
	now     func() time.Time

	mu      sync.Mutex
	health  map[string]*ModelHealth
	actions chan action
}

type action struct {
	model  string
	reason string
	unload bool
	load   bool
}

func NewMonitor(guard *Guard, runtime func() Runtime, probe ProbeFunc, logger Logger) *Monitor {
	if logger == nil {
		logger = nopLogger{}
	}
	if probe == nil {
		probe = Prober{}.Check
	}
	m := &Monitor{
		guard:   guard,
		runtime: runtime,
		probe:   probe,
		logger:  logger,
		now:     time.Now,
		health:  map[string]*ModelHealth{},
		actions: make(chan action, 64),
	}
	guard.SetWarmupCallback(m.recordWarmup)
	return m
}

func (m *Monitor) entry(id string) *ModelHealth {
	h, ok := m.health[id]
	if !ok {
		h = &ModelHealth{State: HealthUnknown}
		m.health[id] = h
	}
	return h
}

func (m *Monitor) recordWarmup(id string, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.record(id, err)
}

// record updates a model after a probe; callers hold mu. It reports whether
// the failure threshold was reached.
func (m *Monitor) record(id string, err error) bool {
	h := m.entry(id)
	now := m.now()
	h.LastCheck = now
	if err == nil {
		if h.State != HealthFailed {
			h.State = HealthOK
		}
		h.LastOK = now
		h.LastError = ""
		h.ConsecutiveFailures = 0
		return false
	}
	h.LastError = err.Error()
	h.ConsecutiveFailures++
	if h.State != HealthFailed {
		h.State = HealthFailing
	}
	return h.ConsecutiveFailures >= m.guard.Settings().Health.FailuresBeforeRestart
}

// Snapshot copies every health record.
func (m *Monitor) Snapshot() map[string]ModelHealth {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make(map[string]ModelHealth, len(m.health))
	for id, h := range m.health {
		c := *h
		c.Restarts = append([]time.Time(nil), h.Restarts...)
		out[id] = c
	}
	return out
}

// Reset clears a failed model so the monitor acts on it again.
func (m *Monitor) Reset(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	h := m.entry(id)
	h.State = HealthUnknown
	h.ConsecutiveFailures = 0
	h.Restarts = nil
	h.LastError = ""
}

// Run probes until ctx ends. Restarts run on a separate, serial worker so a
// slow reload never delays the probes of other models.
func (m *Monitor) Run(ctx context.Context) {
	go m.worker(ctx)
	for {
		interval := m.guard.Settings().Health.interval()
		select {
		case <-ctx.Done():
			return
		case <-time.After(interval):
		}
		m.Tick(ctx)
	}
}

// Tick runs one round of probes and fixed model checks.
func (m *Monitor) Tick(ctx context.Context) {
	rt := m.runtime()
	if rt == nil {
		return
	}
	s := m.guard.Settings()
	cfg := rt.ExtConfig()
	if !isTrue(s.Health.Enabled) {
		m.mu.Lock()
		for id := range cfg.Models {
			m.entry(id).State = HealthDisabled
		}
		m.mu.Unlock()
		return
	}
	running := rt.ExtRunning()
	fixed := fixedSet(cfg)
	snap := m.guard.Snapshot()
	busy := map[string]bool{}
	for _, a := range snap.Active {
		busy[a.Model] = true
	}
	for _, w := range snap.Waiting {
		busy[w] = true
	}

	ids := make([]string, 0, len(cfg.Models))
	for id := range cfg.Models {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		if ctx.Err() != nil {
			return
		}
		mc := cfg.Models[id]
		st, isRunning := running[id]
		m.mu.Lock()
		h := m.entry(id)
		failed, restarting := h.State == HealthFailed, h.Restarting
		m.mu.Unlock()
		if restarting || busy[id] {
			continue
		}

		if isRunning && st.State == process.StateReady {
			if gp, ok := m.guard.Process(id); ok && gp.Phase() != "" {
				continue
			}
			hc := s.HealthCheckFor(id)
			if hc.Type == ProbeNone {
				continue
			}
			pctx, cancel := context.WithTimeout(ctx, s.Health.timeout())
			err := m.probe(pctx, id, mc, hc)
			cancel()
			m.mu.Lock()
			restart := m.record(id, err)
			m.mu.Unlock()
			if err != nil {
				m.logger.Warnf("bosgame: comprobación de %s falla: %v", id, err)
			}
			if restart && !failed {
				m.schedule(id, "la inferencia de prueba falla", true, fixed[id], true)
			}
			continue
		}

		if !isRunning && fixed[id] && isTrue(s.Health.KeepFixedLoaded) && !failed && !rt.ExtPaused() {
			// A fixed model evicted to make room for an on-demand one comes
			// back only once that one is gone; otherwise the two would swap
			// back and forth, minutes each.
			evict, err := rt.ExtEvictions(ctx, id)
			if err != nil || len(evict) > 0 {
				continue
			}
			// Bringing back a model llama-swap stopped itself (to make room
			// for another one) is routine; only reloads after a crash count
			// against the restart budget.
			gp, ok := m.guard.Process(id)
			crashed := !ok || !gp.StoppedOnPurpose()
			reason := "modelo fijo desplazado por otro"
			if crashed {
				reason = "modelo fijo parado"
			}
			m.schedule(id, reason, false, true, crashed)
		}
	}
}

// schedule queues a restart if the budget allows it, or marks the model
// failed when it does not.
func (m *Monitor) schedule(id, reason string, unload, load, countBudget bool) {
	s := m.guard.Settings().Health
	now := m.now()
	m.mu.Lock()
	h := m.entry(id)
	kept := h.Restarts[:0]
	for _, t := range h.Restarts {
		if now.Sub(t) < s.window() {
			kept = append(kept, t)
		}
	}
	h.Restarts = kept
	if countBudget && len(h.Restarts) >= s.MaxRestarts {
		h.State = HealthFailed
		m.mu.Unlock()
		m.logger.Warnf("bosgame: %s marcado como fallido: %d reinicios en %d min (%s)", id, s.MaxRestarts, s.RestartWindowMinutes, reason)
		if unload {
			if rt := m.runtime(); rt != nil {
				rt.ExtUnload(id)
			}
		}
		return
	}
	if countBudget {
		h.Restarts = append(h.Restarts, now)
	}
	h.Restarting = true
	m.mu.Unlock()
	select {
	case m.actions <- action{model: id, reason: reason, unload: unload, load: load}:
	default:
		m.mu.Lock()
		h.Restarting = false
		m.mu.Unlock()
	}
}

func (m *Monitor) worker(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case a := <-m.actions:
			m.perform(ctx, a)
		}
	}
}

func (m *Monitor) perform(ctx context.Context, a action) {
	defer func() {
		m.mu.Lock()
		m.entry(a.model).Restarting = false
		m.mu.Unlock()
	}()
	rt := m.runtime()
	if rt == nil {
		return
	}
	m.logger.Infof("bosgame: reiniciando %s: %s", a.model, a.reason)
	if a.unload {
		rt.ExtUnload(a.model)
	}
	if !a.load || rt.ExtPaused() {
		return
	}
	if err := rt.ExtLoad(ctx, a.model); err != nil {
		m.logger.Warnf("bosgame: no se pudo cargar %s: %v", a.model, err)
		m.mu.Lock()
		h := m.entry(a.model)
		h.LastError = err.Error()
		h.ConsecutiveFailures++
		if h.State != HealthFailed {
			h.State = HealthFailing
		}
		m.mu.Unlock()
	}
}

// fixedSet is the set of models loaded at startup (fijos).
func fixedSet(cfg config.Config) map[string]bool {
	out := map[string]bool{}
	for _, id := range cfg.Hooks.OnStartup.Preload {
		out[id] = true
	}
	return out
}

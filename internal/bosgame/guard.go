package bosgame

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/process"
)

// Logger is the subset of logmon.Monitor the package uses.
type Logger interface {
	Infof(format string, args ...any)
	Warnf(format string, args ...any)
}

type nopLogger struct{}

func (nopLogger) Infof(string, ...any) {}
func (nopLogger) Warnf(string, ...any) {}

// ErrInsufficientMemory refuses a load the host cannot hold.
var ErrInsufficientMemory = errors.New("memoria insuficiente para cargar el modelo")

// Load phases reported for a model while its load is admitted.
const (
	PhaseQueued  = "en_cola"
	PhaseMemory  = "esperando_memoria"
	PhaseLoading = "cargando"
	PhaseWarmup  = "comprobando"
)

// ProbeFunc checks a ready model with a real inference.
type ProbeFunc func(ctx context.Context, modelID string, mc config.ModelConfig, hc HealthCheck) error

// Guard admits model loads one slot at a time (configurable), checks host
// memory once the evicted models are stopped, and holds the slot until the
// new model answers a real inference. It decorates every process a router
// creates, so it sees each load whatever triggered it: a request, preload,
// a selector or the health monitor.
type Guard struct {
	mu       sync.Mutex
	settings Settings
	readMem  MemoryReader
	probe    ProbeFunc
	logger   Logger
	poll     time.Duration

	active  map[string]time.Time
	waiting []string
	held    bool
	changed chan struct{}

	procs map[string]*GuardedProcess

	onWarmup func(modelID string, err error)
}

// NewGuard creates a guard. readMem may be nil to read the host from the
// roots in settings.
func NewGuard(s Settings, readMem MemoryReader, probe ProbeFunc, logger Logger) *Guard {
	if logger == nil {
		logger = nopLogger{}
	}
	if probe == nil {
		probe = Prober{}.Check
	}
	g := &Guard{
		settings: s.withDefaults(),
		readMem:  readMem,
		probe:    probe,
		logger:   logger,
		poll:     2 * time.Second,
		active:   map[string]time.Time{},
		changed:  make(chan struct{}),
		procs:    map[string]*GuardedProcess{},
	}
	return g
}

// UpdateSettings applies settings read after a config reload.
func (g *Guard) UpdateSettings(s Settings) {
	g.mu.Lock()
	g.settings = s.withDefaults()
	g.broadcastLocked()
	g.mu.Unlock()
}

// Settings returns the settings in use.
func (g *Guard) Settings() Settings {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.settings
}

func (g *Guard) memReader() MemoryReader {
	if g.readMem != nil {
		return g.readMem
	}
	m := g.settings.Loads.Memory
	return SysMemoryReader(m.ProcRoot, m.SysRoot)
}

// ReadMemory returns the host memory, or an error where it is unreadable.
func (g *Guard) ReadMemory() (HostMemory, error) {
	g.mu.Lock()
	read := g.memReader()
	g.mu.Unlock()
	return read()
}

// Hold stops admitting new loads, for example while a config reload stops
// the previous server's models. Loads already running are not affected.
func (g *Guard) Hold() {
	g.mu.Lock()
	g.held = true
	g.mu.Unlock()
}

// Release lets loads through again after Hold.
func (g *Guard) Release() {
	g.mu.Lock()
	g.held = false
	g.broadcastLocked()
	g.mu.Unlock()
}

func (g *Guard) broadcastLocked() {
	close(g.changed)
	g.changed = make(chan struct{})
}

// acquire waits for a free load slot. The returned function frees it.
func (g *Guard) acquire(ctx context.Context, id string) (func(), error) {
	g.mu.Lock()
	g.waiting = append(g.waiting, id)
	defer func() {
		g.mu.Lock()
		for i, w := range g.waiting {
			if w == id {
				g.waiting = append(g.waiting[:i], g.waiting[i+1:]...)
				break
			}
		}
		// The head of the queue changed; let the next waiter look again.
		g.broadcastLocked()
		g.mu.Unlock()
	}()
	for {
		// The waiting list is FIFO: only its head may take a free slot, so a
		// burst of requests cannot starve an earlier load.
		if !g.held && len(g.active) < g.settings.Loads.MaxConcurrent && g.waiting[0] == id {
			g.active[id] = time.Now()
			g.mu.Unlock()
			var once sync.Once
			return func() {
				once.Do(func() {
					g.mu.Lock()
					delete(g.active, id)
					g.broadcastLocked()
					g.mu.Unlock()
				})
			}, nil
		}
		ch := g.changed
		g.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-ch:
		}
		g.mu.Lock()
	}
}

// waitForMemory blocks until the declared memory fits or the wait expires.
func (g *Guard) waitForMemory(ctx context.Context, id string, mc config.ModelConfig) error {
	g.mu.Lock()
	ms := g.settings.Loads.Memory
	read := g.memReader()
	poll := g.poll
	g.mu.Unlock()
	if !isTrue(ms.Enabled) {
		return nil
	}
	need := float64(mc.Capacities[ms.Pool])
	deadline := time.Now().Add(time.Duration(ms.WaitSeconds) * time.Second)
	for {
		mem, err := read()
		if err != nil {
			// Not Linux, or /proc not mounted: only the declared capacities
			// apply. Logged so a misconfigured container is noticed.
			g.logger.Warnf("bosgame: no se pudo leer la memoria del host (%v); se carga %s sin comprobarla", err, id)
			return nil
		}
		ok, why := memoryVerdict(mem, need, ms)
		if ok {
			return nil
		}
		if time.Now().After(deadline) {
			g.logger.Warnf("bosgame: %s rechazado: %s", id, why)
			return fmt.Errorf("%w %s: %s", ErrInsufficientMemory, id, why)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(poll):
		}
	}
}

// Decorate is a router.ProcessDecorator.
func (g *Guard) Decorate(id string, mc config.ModelConfig, p process.Process) process.Process {
	gp := &GuardedProcess{Process: p, id: id, mc: mc, guard: g}
	g.mu.Lock()
	g.procs[id] = gp
	g.mu.Unlock()
	return gp
}

// Process returns the latest decorated process of a model.
func (g *Guard) Process(id string) (*GuardedProcess, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	p, ok := g.procs[id]
	return p, ok
}

// Forget drops processes not in keep, after a reload removed models.
func (g *Guard) Forget(keep map[string]config.ModelConfig) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for id := range g.procs {
		if _, ok := keep[id]; !ok {
			delete(g.procs, id)
		}
	}
}

// SetWarmupCallback is told the outcome of each post-load probe.
func (g *Guard) SetWarmupCallback(fn func(modelID string, err error)) {
	g.mu.Lock()
	g.onWarmup = fn
	g.mu.Unlock()
}

// LoadSnapshot is the admission state shown by the UI.
type LoadSnapshot struct {
	MaxConcurrent int          `json:"maxConcurrent"`
	Held          bool         `json:"held"`
	Active        []ActiveLoad `json:"active"`
	Waiting       []string     `json:"waiting"`
}

type ActiveLoad struct {
	Model string    `json:"model"`
	Since time.Time `json:"since"`
}

func (g *Guard) Snapshot() LoadSnapshot {
	g.mu.Lock()
	defer g.mu.Unlock()
	s := LoadSnapshot{MaxConcurrent: g.settings.Loads.MaxConcurrent, Held: g.held, Waiting: append([]string{}, g.waiting...)}
	for id, since := range g.active {
		s.Active = append(s.Active, ActiveLoad{Model: id, Since: since})
	}
	sort.Slice(s.Active, func(i, j int) bool { return s.Active[i].Since.Before(s.Active[j].Since) })
	return s
}

// GuardedProcess decorates a model process. Every method other than
// EnsureReady and ServeHTTP passes straight through.
type GuardedProcess struct {
	process.Process
	id    string
	mc    config.ModelConfig
	guard *Guard

	phase    atomic.Value // string
	lastUse  atomic.Int64
	inflight atomic.Int32
	// stoppedOnPurpose is set when llama-swap itself stopped the process
	// (eviction, TTL, unload, restart) and cleared when it is ready again.
	// A process that exits on its own (crash) keeps it false.
	stoppedOnPurpose atomic.Bool
}

// StoppedOnPurpose reports whether the last stop came from llama-swap.
func (p *GuardedProcess) StoppedOnPurpose() bool { return p.stoppedOnPurpose.Load() }

// Stop records that the stop was requested before passing it on.
func (p *GuardedProcess) Stop(timeout time.Duration) error {
	p.stoppedOnPurpose.Store(true)
	return p.Process.Stop(timeout)
}

// Config is the model configuration the process was created with.
func (p *GuardedProcess) Config() config.ModelConfig { return p.mc }

// Phase is the admission phase, empty when no load is in progress.
func (p *GuardedProcess) Phase() string {
	v, _ := p.phase.Load().(string)
	return v
}

func (p *GuardedProcess) setPhase(s string) { p.phase.Store(s) }

// LastUse is when the last request finished, zero if none.
func (p *GuardedProcess) LastUse() time.Time {
	if n := p.lastUse.Load(); n > 0 {
		return time.Unix(0, n)
	}
	return time.Time{}
}

// Inflight is the number of requests being served.
func (p *GuardedProcess) Inflight() int { return int(p.inflight.Load()) }

// EnsureReady admits the load through the guard. A process that is already
// ready answers immediately without taking a slot.
func (p *GuardedProcess) EnsureReady(ctx context.Context, timeout time.Duration) error {
	if p.Process.State() == process.StateReady {
		return p.Process.EnsureReady(ctx, timeout)
	}
	g := p.guard
	p.setPhase(PhaseQueued)
	defer p.setPhase("")
	release, err := g.acquire(ctx, p.id)
	if err != nil {
		return err
	}
	defer release()

	p.setPhase(PhaseMemory)
	if err := g.waitForMemory(ctx, p.id, p.mc); err != nil {
		return err
	}

	p.setPhase(PhaseLoading)
	started := time.Now()
	g.logger.Infof("bosgame: cargando %s (slot de carga ocupado)", p.id)
	if err := p.Process.EnsureReady(ctx, timeout); err != nil {
		return err
	}
	p.stoppedOnPurpose.Store(false)

	g.mu.Lock()
	settings := g.settings
	probe := g.probe
	onWarmup := g.onWarmup
	g.mu.Unlock()
	if !isTrue(settings.Loads.WarmupProbe) {
		g.logger.Infof("bosgame: %s listo en %s", p.id, time.Since(started).Round(time.Second))
		return nil
	}
	hc := settings.HealthCheckFor(p.id)
	if hc.Type == ProbeNone {
		return nil
	}
	p.setPhase(PhaseWarmup)
	werr := p.warmup(ctx, settings, hc, probe)
	if onWarmup != nil {
		onWarmup(p.id, werr)
	}
	if werr != nil {
		// The upstream is up but does not answer inference yet. The load
		// slot is released anyway; the health monitor decides on a restart.
		g.logger.Warnf("bosgame: %s listo pero la inferencia de prueba falla: %v", p.id, werr)
	} else {
		g.logger.Infof("bosgame: %s listo y respondiendo en %s", p.id, time.Since(started).Round(time.Second))
	}
	return nil
}

func (p *GuardedProcess) warmup(ctx context.Context, s Settings, hc HealthCheck, probe ProbeFunc) error {
	wctx, cancel := context.WithTimeout(ctx, time.Duration(s.Loads.WarmupTimeoutSeconds)*time.Second)
	defer cancel()
	var last error
	for {
		pctx, pcancel := context.WithTimeout(wctx, s.Health.timeout())
		last = probe(pctx, p.id, p.mc, hc)
		pcancel()
		if last == nil {
			return nil
		}
		// The model is up but rejects the probe itself (misconfigured voice,
		// path or name): waiting would only hold the load slot.
		if isClientError(last) {
			return fmt.Errorf("la comprobación está mal configurada: %w", last)
		}
		select {
		case <-wctx.Done():
			return last
		case <-time.After(p.guard.poll):
		}
		if p.Process.State() != process.StateReady {
			return fmt.Errorf("el proceso dejó de estar listo: %w", last)
		}
	}
}

// ServeHTTP records request activity for the TTL countdown.
func (p *GuardedProcess) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p.inflight.Add(1)
	defer func() {
		p.lastUse.Store(time.Now().UnixNano())
		p.inflight.Add(-1)
	}()
	p.Process.ServeHTTP(w, r)
}

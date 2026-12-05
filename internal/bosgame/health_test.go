package bosgame

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/process"
)

// fakeRuntime stands in for the llama-swap server.
type fakeRuntime struct {
	mu      sync.Mutex
	cfg     config.Config
	running map[string]process.Status
	paused  bool
	calls   []string
	loadErr error
	evicts  map[string][]string
}

func newFakeRuntime(cfg config.Config) *fakeRuntime {
	return &fakeRuntime{cfg: cfg, running: map[string]process.Status{}}
}

func (r *fakeRuntime) ExtConfig() config.Config { return r.cfg }
func (r *fakeRuntime) ExtPaused() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.paused
}
func (r *fakeRuntime) ExtRunning() map[string]process.Status {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := map[string]process.Status{}
	for k, v := range r.running {
		out[k] = v
	}
	return out
}
func (r *fakeRuntime) ExtUnload(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, "unload:"+id)
	delete(r.running, id)
}
func (r *fakeRuntime) ExtLoad(_ context.Context, id string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, "load:"+id)
	if r.loadErr != nil {
		return r.loadErr
	}
	r.running[id] = process.Status{State: process.StateReady, ReadySince: time.Now()}
	return nil
}
func (r *fakeRuntime) ExtEvictions(_ context.Context, id string) ([]string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.evicts[id], nil
}
func (r *fakeRuntime) Calls() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return strings.Join(r.calls, ",")
}

func healthConfig(fixed ...string) config.Config {
	cfg := config.Config{Models: map[string]config.ModelConfig{
		"qwen":  {Proxy: "http://127.0.0.1:1"},
		"zonos": {Proxy: "http://127.0.0.1:2"},
	}}
	cfg.Hooks.OnStartup.Preload = fixed
	return cfg
}

// switchProbe fails for the models listed in failing.
type switchProbe struct {
	mu      sync.Mutex
	failing map[string]bool
	calls   map[string]int
}

func (p *switchProbe) check(_ context.Context, id string, _ config.ModelConfig, _ HealthCheck) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.calls == nil {
		p.calls = map[string]int{}
	}
	p.calls[id]++
	if p.failing[id] {
		return errors.New("HTTP 500")
	}
	return nil
}

func newTestMonitor(rt *fakeRuntime, probe ProbeFunc) (*Monitor, context.CancelFunc) {
	g := newTestGuard(testSettings(), fixedMemory(100, 100), probe)
	m := NewMonitor(g, func() Runtime { return rt }, probe, nil)
	ctx, cancel := context.WithCancel(context.Background())
	go m.worker(ctx)
	return m, cancel
}

func waitIdle(t *testing.T, m *Monitor, id string) {
	t.Helper()
	waitFor(t, "reinicio de "+id+" terminado", func() bool { return !m.Snapshot()[id].Restarting })
}

func TestBosgame_MonitorMarksHealthyModels(t *testing.T) {
	rt := newFakeRuntime(healthConfig())
	rt.running["qwen"] = process.Status{State: process.StateReady}
	p := &switchProbe{}
	m, cancel := newTestMonitor(rt, p.check)
	defer cancel()
	m.Tick(context.Background())
	h := m.Snapshot()["qwen"]
	if h.State != HealthOK || h.LastOK.IsZero() {
		t.Fatalf("qwen: %+v", h)
	}
	if _, probed := p.calls["zonos"]; probed {
		t.Fatal("se comprobó un modelo parado")
	}
}

func TestBosgame_MonitorRestartsAfterConsecutiveFailures(t *testing.T) {
	rt := newFakeRuntime(healthConfig("qwen"))
	rt.running["qwen"] = process.Status{State: process.StateReady}
	p := &switchProbe{failing: map[string]bool{"qwen": true}}
	m, cancel := newTestMonitor(rt, p.check)
	defer cancel()

	m.Tick(context.Background())
	if got := m.Snapshot()["qwen"]; got.State != HealthFailing || got.ConsecutiveFailures != 1 || rt.Calls() != "" {
		t.Fatalf("tras 1 fallo: %+v calls=%s", got, rt.Calls())
	}
	m.Tick(context.Background())
	waitFor(t, "reinicio", func() bool { return rt.Calls() == "unload:qwen,load:qwen" })
	waitIdle(t, m, "qwen")
	if n := len(m.Snapshot()["qwen"].Restarts); n != 1 {
		t.Fatalf("reinicios = %d", n)
	}

	p.mu.Lock()
	p.failing["qwen"] = false
	p.mu.Unlock()
	m.Tick(context.Background())
	if got := m.Snapshot()["qwen"]; got.State != HealthOK || got.ConsecutiveFailures != 0 {
		t.Fatalf("tras recuperarse: %+v", got)
	}
}

func TestBosgame_MonitorOnDemandModelIsOnlyUnloaded(t *testing.T) {
	rt := newFakeRuntime(healthConfig())
	rt.running["zonos"] = process.Status{State: process.StateReady}
	p := &switchProbe{failing: map[string]bool{"zonos": true}}
	m, cancel := newTestMonitor(rt, p.check)
	defer cancel()
	m.Tick(context.Background())
	m.Tick(context.Background())
	waitFor(t, "descarga", func() bool { return rt.Calls() == "unload:zonos" })
	waitIdle(t, m, "zonos")
}

func TestBosgame_MonitorGivesUpAfterRestartBudget(t *testing.T) {
	rt := newFakeRuntime(healthConfig("qwen"))
	rt.running["qwen"] = process.Status{State: process.StateReady}
	p := &switchProbe{failing: map[string]bool{"qwen": true}}
	m, cancel := newTestMonitor(rt, p.check)
	defer cancel()
	budget := m.guard.Settings().Health.MaxRestarts
	for i := 0; i < budget; i++ {
		m.Tick(context.Background())
		m.Tick(context.Background())
		waitIdle(t, m, "qwen")
	}
	m.Tick(context.Background())
	m.Tick(context.Background())
	if got := m.Snapshot()["qwen"]; got.State != HealthFailed {
		t.Fatalf("estado = %s, quiero fallido (calls %s)", got.State, rt.Calls())
	}
	calls := rt.Calls()
	loads := strings.Count(calls, "load:qwen") - strings.Count(calls, "unload:qwen")
	if loads > budget {
		t.Fatalf("cargas = %d, presupuesto %d: %s", loads, budget, rt.Calls())
	}
	if _, running := rt.ExtRunning()["qwen"]; running {
		t.Fatal("un modelo fallido debe quedar descargado")
	}

	// A failed model is left alone until reset.
	before := rt.Calls()
	m.Tick(context.Background())
	if rt.Calls() != before {
		t.Fatalf("se actuó sobre un modelo fallido: %s", rt.Calls())
	}
	m.Reset("qwen")
	if m.Snapshot()["qwen"].State != HealthUnknown {
		t.Fatal("Reset no limpió el estado")
	}
}

func TestBosgame_MonitorKeepsFixedModelsLoaded(t *testing.T) {
	rt := newFakeRuntime(healthConfig("qwen"))
	m, cancel := newTestMonitor(rt, okProbe)
	defer cancel()
	m.Tick(context.Background())
	waitFor(t, "carga del fijo", func() bool { return rt.Calls() == "load:qwen" })
	waitIdle(t, m, "qwen")

	rt.mu.Lock()
	rt.paused = true
	delete(rt.running, "qwen")
	rt.mu.Unlock()
	m.Tick(context.Background())
	time.Sleep(20 * time.Millisecond)
	if rt.Calls() != "load:qwen" {
		t.Fatalf("cargó estando en pausa: %s", rt.Calls())
	}
}

func TestBosgame_MonitorFixedWaitsForOnDemandModel(t *testing.T) {
	rt := newFakeRuntime(healthConfig("qwen"))
	// qwen was evicted to load zonos: loading it now would stop zonos.
	rt.running["zonos"] = process.Status{State: process.StateReady}
	rt.evicts = map[string][]string{"qwen": {"zonos"}}
	m, cancel := newTestMonitor(rt, okProbe)
	defer cancel()
	m.Tick(context.Background())
	time.Sleep(20 * time.Millisecond)
	if strings.Contains(rt.Calls(), "load:qwen") {
		t.Fatalf("recargó el fijo desalojando a otro: %s", rt.Calls())
	}
	// Once zonos is gone the fixed model comes back.
	rt.mu.Lock()
	delete(rt.running, "zonos")
	rt.evicts = nil
	rt.mu.Unlock()
	m.Tick(context.Background())
	waitFor(t, "recarga del fijo", func() bool { return rt.Calls() == "load:qwen" })
}

func TestBosgame_MonitorRecordsLoadFailure(t *testing.T) {
	rt := newFakeRuntime(healthConfig("qwen"))
	rt.loadErr = errors.New("memoria insuficiente")
	m, cancel := newTestMonitor(rt, okProbe)
	defer cancel()
	m.Tick(context.Background())
	waitFor(t, "intento de carga", func() bool { return rt.Calls() == "load:qwen" })
	waitIdle(t, m, "qwen")
	if h := m.Snapshot()["qwen"]; h.State != HealthFailing || !strings.Contains(h.LastError, "memoria") {
		t.Fatalf("%+v", h)
	}
}

func TestBosgame_MonitorDisabled(t *testing.T) {
	rt := newFakeRuntime(healthConfig("qwen"))
	m, cancel := newTestMonitor(rt, okProbe)
	defer cancel()
	s := m.guard.Settings()
	s.Health.Enabled = boolPtr(false)
	m.guard.UpdateSettings(s)
	m.Tick(context.Background())
	if rt.Calls() != "" || m.Snapshot()["qwen"].State != HealthDisabled {
		t.Fatalf("calls=%s estado=%s", rt.Calls(), m.Snapshot()["qwen"].State)
	}
}

func TestBosgame_MonitorWarmupCallbackRecords(t *testing.T) {
	rt := newFakeRuntime(healthConfig())
	m, cancel := newTestMonitor(rt, okProbe)
	defer cancel()
	m.recordWarmup("zonos", errors.New("no hay voz"))
	if h := m.Snapshot()["zonos"]; h.State != HealthFailing || h.LastError != "no hay voz" {
		t.Fatalf("%+v", h)
	}
}

func TestBosgame_MonitorDisplacedFixedModelDoesNotSpendBudget(t *testing.T) {
	rt := newFakeRuntime(healthConfig("qwen"))
	m, cancel := newTestMonitor(rt, okProbe)
	defer cancel()
	gp := m.guard.Decorate("qwen", config.ModelConfig{}, newFakeProc()).(*GuardedProcess)
	budget := m.guard.Settings().Health.MaxRestarts
	for i := 0; i < budget+2; i++ {
		// llama-swap stopped it to make room (eviction): Stop goes through the guard.
		_ = gp.Stop(time.Second)
		rt.mu.Lock()
		delete(rt.running, "qwen")
		rt.mu.Unlock()
		m.Tick(context.Background())
		waitFor(t, "recarga", func() bool { return strings.Count(rt.Calls(), "load:qwen") == i+1 })
		waitIdle(t, m, "qwen")
	}
	if h := m.Snapshot()["qwen"]; h.State == HealthFailed || len(h.Restarts) != 0 {
		t.Fatalf("las recargas tras desalojo gastaron presupuesto: %+v", h)
	}
}

func TestBosgame_GuardMarksPurposefulStops(t *testing.T) {
	g := newTestGuard(testSettings(), fixedMemory(100, 100), okProbe)
	f := newFakeProc()
	close(f.release)
	p := g.Decorate("a", config.ModelConfig{}, f).(*GuardedProcess)
	if p.StoppedOnPurpose() {
		t.Fatal("marcado sin parar")
	}
	_ = p.Stop(time.Second)
	if !p.StoppedOnPurpose() {
		t.Fatal("Stop no marcado")
	}
	if err := p.EnsureReady(context.Background(), time.Second); err != nil {
		t.Fatal(err)
	}
	if p.StoppedOnPurpose() {
		t.Fatal("la marca sigue tras cargar")
	}
}

package bosgame_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mostlygeek/llama-swap/docs"
	"github.com/mostlygeek/llama-swap/internal/bosgame"
	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/logmon"
	"github.com/mostlygeek/llama-swap/internal/process"
	"github.com/mostlygeek/llama-swap/internal/router"
	"github.com/mostlygeek/llama-swap/internal/server"
	"github.com/mostlygeek/llama-swap/internal/store/sqlite"
)

// fakeModel is an upstream that becomes healthy when its gate opens. The
// model "process" is a harmless long running command; llama-swap only needs
// it to keep running while the proxy answers.
type fakeModel struct {
	*httptest.Server
	gate         chan struct{}
	gateOnce     sync.Once
	healthHits   atomic.Int32
	inferences   atomic.Int32
	failInfer    atomic.Bool
	firstHealthy atomic.Int64
}

func newFakeModel(t *testing.T, open bool) *fakeModel {
	f := &fakeModel{gate: make(chan struct{})}
	if open {
		f.open()
	}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/health":
			f.healthHits.Add(1)
			select {
			case <-f.gate:
				f.firstHealthy.CompareAndSwap(0, time.Now().UnixNano())
				io.WriteString(w, "ok")
			default:
				w.WriteHeader(http.StatusServiceUnavailable)
			}
		case "/v1/chat/completions":
			f.inferences.Add(1)
			if f.failInfer.Load() {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			io.WriteString(w, `{"choices":[{"message":{"content":"ok"}}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(f.Close)
	return f
}

func (f *fakeModel) open() { f.gateOnce.Do(func() { close(f.gate) }) }

func longCommand() string {
	if runtime.GOOS == "windows" {
		return "ping -n 600 127.0.0.1"
	}
	return "sleep 600"
}

type harness struct {
	mgr *bosgame.Manager
	srv *server.Server
}

func startHarness(t *testing.T, yaml string, mem bosgame.MemoryReader) *harness {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	mgr, err := bosgame.NewManager(bosgame.Options{ConfigPath: path, Schema: docs.ConfigSchema, AdminToken: "t", MemoryReader: mem})
	if err != nil {
		t.Fatal(err)
	}
	mgr.Install()
	t.Cleanup(func() { router.SetProcessDecorator(nil); router.SetLoadingText(nil) })

	cfg, err := config.LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	st, err := sqlite.New("", "")
	if err != nil {
		t.Fatal(err)
	}
	srv, err := server.New(cfg, logmon.NewGroup(io.Discard, true, true, true), nil, st, server.BuildInfo{}, nil, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		srv.Shutdown(10 * time.Second)
		st.Close()
	})
	mgr.SetRuntime(srv)
	return &harness{mgr: mgr, srv: srv}
}

func plentyOfMemory() (bosgame.HostMemory, error) {
	return bosgame.HostMemory{MemTotal: 128 << 30, MemAvailable: 100 << 30, HasGTT: true, GTTTotal: 120 << 30, GTTUsed: 10 << 30}, nil
}

func modelsYAML(models map[string]*fakeModel, mem map[string]int) string {
	var b strings.Builder
	b.WriteString(`healthCheckTimeout: 30
routing:
  router:
    use: capacity
    settings:
      capacity:
        pools: {mem_gib: 200}
bosgame:
  loads:
    warmupTimeoutSeconds: 5
    memory: {waitSeconds: 1}
  health: {timeoutSeconds: 2}
models:
`)
	for _, id := range []string{"a", "b", "c"} {
		f, ok := models[id]
		if !ok {
			continue
		}
		fmt.Fprintf(&b, "  %s:\n    cmd: %s\n    proxy: %s\n    capacities: {mem_gib: %d}\n", id, longCommand(), f.URL, mem[id])
	}
	return b.String()
}

func TestBosgame_IntegrationLoadsAreSerialized(t *testing.T) {
	a, b := newFakeModel(t, false), newFakeModel(t, true)
	h := startHarness(t, modelsYAML(map[string]*fakeModel{"a": a, "b": b}, map[string]int{"a": 40, "b": 40}), plentyOfMemory)

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	errs := make(chan error, 2)
	go func() { errs <- h.srv.ExtLoad(ctx, "a") }()
	deadline := time.Now().Add(10 * time.Second)
	for a.healthHits.Load() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("a no empezó a cargar")
		}
		time.Sleep(10 * time.Millisecond)
	}
	go func() { errs <- h.srv.ExtLoad(ctx, "b") }()

	// While a is loading, b must wait for the load slot.
	time.Sleep(700 * time.Millisecond)
	if n := b.healthHits.Load(); n != 0 {
		t.Fatalf("b se arrancó mientras a cargaba (%d health checks)", n)
	}
	snap := h.mgr.Guard().Snapshot()
	if len(snap.Active) != 1 || snap.Active[0].Model != "a" || len(snap.Waiting) != 1 || snap.Waiting[0] != "b" {
		t.Fatalf("estado de cargas: %+v", snap)
	}

	a.open()
	for range 2 {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	if a.inferences.Load() == 0 {
		t.Fatal("a no recibió la inferencia de prueba antes de liberar el slot")
	}
	if b.firstHealthy.Load() < a.firstHealthy.Load() {
		t.Fatal("b estuvo listo antes que a")
	}
	running := h.srv.ExtRunning()
	if running["a"].State != process.StateReady || running["b"].State != process.StateReady {
		t.Fatalf("estado final: %+v", running)
	}
}

func TestBosgame_IntegrationRefusesLoadWithoutMemory(t *testing.T) {
	c := newFakeModel(t, true)
	lowMemory := func() (bosgame.HostMemory, error) {
		return bosgame.HostMemory{MemTotal: 128 << 30, MemAvailable: 40 << 30}, nil
	}
	h := startHarness(t, modelsYAML(map[string]*fakeModel{"c": c}, map[string]int{"c": 30}), lowMemory)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	err := h.srv.ExtLoad(ctx, "c")
	if err == nil {
		t.Fatal("cargó un modelo que no cabe")
	}
	if c.healthHits.Load() != 0 {
		t.Fatal("el proceso llegó a arrancar")
	}
	if _, running := h.srv.ExtRunning()["c"]; running {
		t.Fatal("c figura como cargado")
	}
}

func TestBosgame_IntegrationUnhealthyModelIsUnloaded(t *testing.T) {
	a := newFakeModel(t, true)
	h := startHarness(t, modelsYAML(map[string]*fakeModel{"a": a}, map[string]int{"a": 10}), plentyOfMemory)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if err := h.srv.ExtLoad(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	monCtx, monCancel := context.WithCancel(context.Background())
	defer monCancel()
	h.mgr.Start(monCtx)

	a.failInfer.Store(true)
	h.mgr.Monitor().Tick(ctx)
	h.mgr.Monitor().Tick(ctx)
	deadline := time.Now().Add(20 * time.Second)
	for {
		if _, running := h.srv.ExtRunning()["a"]; !running {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("a sigue cargado tras fallar la inferencia: %+v", h.mgr.Monitor().Snapshot()["a"])
		}
		time.Sleep(50 * time.Millisecond)
	}
	if got := h.mgr.Monitor().Snapshot()["a"]; got.ConsecutiveFailures < 2 || len(got.Restarts) != 1 {
		t.Fatalf("salud: %+v", got)
	}
}

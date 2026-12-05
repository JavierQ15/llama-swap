package bosgame

import (
	"context"
	"errors"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/process"
)

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timeout esperando: %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestBosgame_GuardSerializesLoads(t *testing.T) {
	g := newTestGuard(testSettings(), fixedMemory(100, 100), okProbe)
	fa, fb := newFakeProc(), newFakeProc()
	pa := g.Decorate("a", config.ModelConfig{}, fa)
	pb := g.Decorate("b", config.ModelConfig{}, fb)

	errs := make(chan error, 2)
	go func() { errs <- pa.EnsureReady(context.Background(), time.Second) }()
	<-fa.started
	go func() { errs <- pb.EnsureReady(context.Background(), time.Second) }()

	waitFor(t, "b en cola", func() bool { return len(g.Snapshot().Waiting) == 1 })
	select {
	case <-fb.started:
		t.Fatal("b empezó a cargar mientras a cargaba")
	case <-time.After(50 * time.Millisecond):
	}
	if got := pb.(*GuardedProcess).Phase(); got != PhaseQueued {
		t.Fatalf("fase de b = %q, quiero %q", got, PhaseQueued)
	}

	close(fa.release)
	<-fb.started
	close(fb.release)
	for range 2 {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	if s := g.Snapshot(); len(s.Active) != 0 || len(s.Waiting) != 0 {
		t.Fatalf("quedan cargas: %+v", s)
	}
}

func TestBosgame_GuardAllowsConfiguredConcurrency(t *testing.T) {
	s := testSettings()
	s.Loads.MaxConcurrent = 2
	g := newTestGuard(s, fixedMemory(100, 100), okProbe)
	fa, fb := newFakeProc(), newFakeProc()
	pa := g.Decorate("a", config.ModelConfig{}, fa)
	pb := g.Decorate("b", config.ModelConfig{}, fb)
	go pa.EnsureReady(context.Background(), time.Second)
	go pb.EnsureReady(context.Background(), time.Second)
	<-fa.started
	<-fb.started
	close(fa.release)
	close(fb.release)
}

func TestBosgame_GuardReadyProcessSkipsSlot(t *testing.T) {
	g := newTestGuard(testSettings(), fixedMemory(100, 100), okProbe)
	busy := newFakeProc()
	pb := g.Decorate("busy", config.ModelConfig{}, busy)
	go pb.EnsureReady(context.Background(), time.Second)
	<-busy.started

	ready := newFakeProc()
	ready.state = process.StateReady
	pr := g.Decorate("ready", config.ModelConfig{}, ready)
	done := make(chan error, 1)
	go func() { done <- pr.EnsureReady(context.Background(), time.Second) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("un modelo ya listo esperó al slot de carga")
	}
	close(busy.release)
}

func TestBosgame_GuardCancelledWaiterFreesQueue(t *testing.T) {
	g := newTestGuard(testSettings(), fixedMemory(100, 100), okProbe)
	fa, fb, fc := newFakeProc(), newFakeProc(), newFakeProc()
	pa := g.Decorate("a", config.ModelConfig{}, fa)
	pb := g.Decorate("b", config.ModelConfig{}, fb)
	pc := g.Decorate("c", config.ModelConfig{}, fc)
	go pa.EnsureReady(context.Background(), time.Second)
	<-fa.started

	ctx, cancel := context.WithCancel(context.Background())
	errB := make(chan error, 1)
	go func() { errB <- pb.EnsureReady(ctx, time.Second) }()
	waitFor(t, "b en cola", func() bool { return len(g.Snapshot().Waiting) == 1 })
	go pc.EnsureReady(context.Background(), time.Second)
	waitFor(t, "c en cola", func() bool { return len(g.Snapshot().Waiting) == 2 })

	cancel()
	if err := <-errB; !errors.Is(err, context.Canceled) {
		t.Fatalf("b: %v, quiero context.Canceled", err)
	}
	close(fa.release)
	select {
	case <-fc.started:
	case <-time.After(2 * time.Second):
		t.Fatal("c no arrancó tras cancelar b")
	}
	close(fc.release)
}

func TestBosgame_GuardRefusesWhenMemoryNeverFits(t *testing.T) {
	g := newTestGuard(testSettings(), fixedMemory(30, 100), okProbe)
	f := newFakeProc()
	p := g.Decorate("big", config.ModelConfig{Capacities: map[string]int64{"mem_gib": 20}}, f)
	err := p.EnsureReady(context.Background(), time.Second)
	if !errors.Is(err, ErrInsufficientMemory) {
		t.Fatalf("err = %v, quiero ErrInsufficientMemory", err)
	}
	select {
	case <-f.started:
		t.Fatal("se arrancó un modelo sin memoria")
	default:
	}
	if s := g.Snapshot(); len(s.Active) != 0 {
		t.Fatal("el slot no se liberó tras el rechazo")
	}
}

func TestBosgame_GuardWaitsForMemoryToBeReleased(t *testing.T) {
	var calls atomic.Int32
	mem := func() (HostMemory, error) {
		avail := 30.0
		if calls.Add(1) > 3 {
			avail = 80 // the evicted model finished releasing its memory
		}
		return fixedMemory(avail, 100)()
	}
	g := newTestGuard(testSettings(), mem, okProbe)
	f := newFakeProc()
	close(f.release)
	p := g.Decorate("big", config.ModelConfig{Capacities: map[string]int64{"mem_gib": 20}}, f)
	if err := p.EnsureReady(context.Background(), time.Second); err != nil {
		t.Fatal(err)
	}
	if calls.Load() < 4 {
		t.Fatalf("la memoria se leyó %d veces", calls.Load())
	}
}

func TestBosgame_GuardChecksGTT(t *testing.T) {
	g := newTestGuard(testSettings(), fixedMemory(100, 10), okProbe)
	p := g.Decorate("big", config.ModelConfig{Capacities: map[string]int64{"mem_gib": 20}}, newFakeProc())
	if err := p.EnsureReady(context.Background(), time.Second); !errors.Is(err, ErrInsufficientMemory) {
		t.Fatalf("err = %v, quiero rechazo por GTT", err)
	}
}

func TestBosgame_GuardSkipsUnreadableMemory(t *testing.T) {
	g := newTestGuard(testSettings(), func() (HostMemory, error) { return HostMemory{}, errors.New("sin /proc") }, okProbe)
	f := newFakeProc()
	close(f.release)
	p := g.Decorate("m", config.ModelConfig{Capacities: map[string]int64{"mem_gib": 20}}, f)
	if err := p.EnsureReady(context.Background(), time.Second); err != nil {
		t.Fatal(err)
	}
}

func TestBosgame_GuardHoldsSlotUntilWarmupPasses(t *testing.T) {
	var probes atomic.Int32
	probe := func(context.Context, string, config.ModelConfig, HealthCheck) error {
		if probes.Add(1) < 3 {
			return errors.New("todavía compilando")
		}
		return nil
	}
	var warm atomic.Value
	g := newTestGuard(testSettings(), fixedMemory(100, 100), probe)
	g.SetWarmupCallback(func(id string, err error) { warm.Store(id) })
	fa, fb := newFakeProc(), newFakeProc()
	close(fa.release)
	pa := g.Decorate("a", config.ModelConfig{}, fa)
	pb := g.Decorate("b", config.ModelConfig{}, fb)
	done := make(chan error, 1)
	go func() { done <- pa.EnsureReady(context.Background(), time.Second) }()
	<-fa.started
	go pb.EnsureReady(context.Background(), time.Second)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if probes.Load() != 3 {
		t.Fatalf("pruebas = %d, quiero 3", probes.Load())
	}
	<-fb.started // b only starts once a answered a real inference
	if warm.Load() != "a" {
		t.Fatalf("callback de calentamiento no llamado")
	}
	close(fb.release)
}

func TestBosgame_GuardWarmupFailureStillReleasesSlot(t *testing.T) {
	s := testSettings()
	s.Loads.WarmupTimeoutSeconds = 1
	var gotErr atomic.Value
	g := newTestGuard(s, fixedMemory(100, 100), func(context.Context, string, config.ModelConfig, HealthCheck) error {
		return errors.New("500")
	})
	g.SetWarmupCallback(func(_ string, err error) { gotErr.Store(err) })
	f := newFakeProc()
	close(f.release)
	p := g.Decorate("a", config.ModelConfig{}, f)
	if err := p.EnsureReady(context.Background(), time.Second); err != nil {
		t.Fatalf("la carga en sí funcionó; err = %v", err)
	}
	if gotErr.Load() == nil {
		t.Fatal("el fallo de calentamiento no se notificó")
	}
	if s := g.Snapshot(); len(s.Active) != 0 {
		t.Fatal("slot no liberado")
	}
}

func TestBosgame_GuardHoldBlocksUntilRelease(t *testing.T) {
	g := newTestGuard(testSettings(), fixedMemory(100, 100), okProbe)
	g.Hold()
	f := newFakeProc()
	p := g.Decorate("a", config.ModelConfig{}, f)
	go p.EnsureReady(context.Background(), time.Second)
	select {
	case <-f.started:
		t.Fatal("cargó durante una recarga")
	case <-time.After(50 * time.Millisecond):
	}
	if !g.Snapshot().Held {
		t.Fatal("Held = false")
	}
	g.Release()
	<-f.started
	close(f.release)
}

func TestBosgame_GuardTracksLastUse(t *testing.T) {
	g := newTestGuard(testSettings(), fixedMemory(100, 100), okProbe)
	p := g.Decorate("a", config.ModelConfig{}, newFakeProc()).(*GuardedProcess)
	if !p.LastUse().IsZero() {
		t.Fatal("LastUse no es cero")
	}
	p.ServeHTTP(httptest.NewRecorder(), nil)
	if p.LastUse().IsZero() || p.Inflight() != 0 {
		t.Fatalf("LastUse=%v inflight=%d", p.LastUse(), p.Inflight())
	}
}

func TestBosgame_GuardWarmupStopsOnClientError(t *testing.T) {
	s := testSettings()
	s.Loads.WarmupTimeoutSeconds = 30
	var probes atomic.Int32
	g := newTestGuard(s, fixedMemory(100, 100), func(context.Context, string, config.ModelConfig, HealthCheck) error {
		probes.Add(1)
		return &StatusError{Method: "POST", Path: "/v1/audio/speech", Status: 422, Expected: 200, Body: "voice not found"}
	})
	var gotErr atomic.Value
	g.SetWarmupCallback(func(_ string, err error) { gotErr.Store(err) })
	f := newFakeProc()
	close(f.release)
	p := g.Decorate("zonos", config.ModelConfig{}, f)
	start := time.Now()
	if err := p.EnsureReady(context.Background(), time.Second); err != nil {
		t.Fatal(err)
	}
	if time.Since(start) > 2*time.Second || probes.Load() != 1 {
		t.Fatalf("reintentó un 4xx: %d pruebas en %s", probes.Load(), time.Since(start))
	}
	if err, _ := gotErr.Load().(error); err == nil || !strings.Contains(err.Error(), "mal configurada") {
		t.Fatalf("err = %v", err)
	}
}

func TestBosgame_IsClientError(t *testing.T) {
	for status, want := range map[int]bool{400: true, 404: true, 422: true, 408: false, 429: false, 500: false, 503: false} {
		if got := isClientError(&StatusError{Status: status}); got != want {
			t.Errorf("%d: %v", status, got)
		}
	}
	if isClientError(errors.New("connection refused")) {
		t.Error("error de red tratado como 4xx")
	}
}

func TestBosgame_LoadingTextFollowsPhase(t *testing.T) {
	g := newTestGuard(testSettings(), fixedMemory(100, 100), okProbe)
	lt := g.LoadingText()
	if !strings.Contains(lt.Header("qwen"), "qwen no estaba cargado") {
		t.Fatal(lt.Header("qwen"))
	}
	if got := lt.Status("nada", 5*time.Second); got != "Preparando la carga (5 s)" {
		t.Fatal(got)
	}
	fa, fb := newFakeProc(), newFakeProc()
	pa := g.Decorate("a", config.ModelConfig{}, fa)
	pb := g.Decorate("b", config.ModelConfig{}, fb)
	go pa.EnsureReady(context.Background(), time.Second)
	<-fa.started
	if got := lt.Status("a", 75*time.Second); got != "Cargando el modelo en la GPU (1 min 15 s)" {
		t.Fatal(got)
	}
	go pb.EnsureReady(context.Background(), time.Second)
	waitFor(t, "b en cola", func() bool { return len(g.Snapshot().Waiting) == 1 })
	if got := lt.Status("b", time.Second); !strings.Contains(got, "antes termina de cargarse a") {
		t.Fatal(got)
	}
	close(fa.release)
	<-fb.started
	close(fb.release)
	if got := lt.Done(90 * time.Second); got != "Modelo listo en 1 min 30 s." {
		t.Fatal(got)
	}
}

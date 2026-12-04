package bosgame

import (
	"context"
	"net/http"
	"sync"
	"time"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/logmon"
	"github.com/mostlygeek/llama-swap/internal/process"
)

// fakeProc is a process whose start blocks until the test releases it.
type fakeProc struct {
	mu      sync.Mutex
	state   process.ProcessState
	release chan struct{}
	err     error
	started chan struct{}
	once    sync.Once
}

func newFakeProc() *fakeProc {
	return &fakeProc{state: process.StateStopped, release: make(chan struct{}), started: make(chan struct{})}
}

func (f *fakeProc) Run(time.Duration) error                          { return nil }
func (f *fakeProc) WaitReady(context.Context) error                  { return nil }
func (f *fakeProc) Logger() *logmon.Monitor                          { return nil }
func (f *fakeProc) ServeHTTP(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }

func (f *fakeProc) EnsureReady(ctx context.Context, _ time.Duration) error {
	f.mu.Lock()
	if f.state == process.StateReady {
		f.mu.Unlock()
		return nil
	}
	f.state = process.StateStarting
	f.mu.Unlock()
	f.once.Do(func() { close(f.started) })
	select {
	case <-f.release:
	case <-ctx.Done():
		return ctx.Err()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		f.state = process.StateStopped
		return f.err
	}
	f.state = process.StateReady
	return nil
}

func (f *fakeProc) Stop(time.Duration) error {
	f.mu.Lock()
	f.state = process.StateStopped
	f.mu.Unlock()
	return nil
}

func (f *fakeProc) State() process.ProcessState {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.state
}

func (f *fakeProc) Status() process.Status { return process.Status{State: f.State()} }

// fixedMemory returns a reader reporting the given GiB values.
func fixedMemory(availGiB, gttFreeGiB float64) MemoryReader {
	return func() (HostMemory, error) {
		return HostMemory{
			MemTotal: 128 * gib, MemAvailable: uint64(availGiB * gib),
			HasGTT: true, GTTTotal: 120 * gib, GTTUsed: uint64((120 - gttFreeGiB) * gib),
		}, nil
	}
}

func okProbe(context.Context, string, config.ModelConfig, HealthCheck) error { return nil }

// testSettings returns defaults with fast timings.
func testSettings() Settings {
	s := Settings{}.withDefaults()
	s.Loads.Memory.WaitSeconds = 1
	s.Loads.WarmupTimeoutSeconds = 2
	s.Health.TimeoutSeconds = 1
	return s
}

func newTestGuard(s Settings, mem MemoryReader, probe ProbeFunc) *Guard {
	g := NewGuard(s, mem, probe, nil)
	g.poll = 10 * time.Millisecond
	return g
}

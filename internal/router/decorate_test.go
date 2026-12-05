package router

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/logmon"
	"github.com/mostlygeek/llama-swap/internal/process"
)

type decoratedProcess struct {
	process.Process
}

func TestRouter_ProcessDecoratorWrapsEveryRouter(t *testing.T) {
	var mu sync.Mutex
	seen := map[string]int{}
	SetProcessDecorator(func(id string, _ config.ModelConfig, p process.Process) process.Process {
		mu.Lock()
		seen[id]++
		mu.Unlock()
		return &decoratedProcess{Process: p}
	})
	t.Cleanup(func() { SetProcessDecorator(nil) })

	for _, kind := range []string{"group", "matrix", "capacity"} {
		t.Run(kind, func(t *testing.T) {
			logs := logmon.NewGroup(io.Discard, true, true, true)
			conf, err := config.LoadConfigFromReader(strings.NewReader("models:\n  a:\n    cmd: echo ${PORT}\n  b:\n    cmd: echo ${PORT}\n"))
			if err != nil {
				t.Fatal(err)
			}
			var rt interface {
				Shutdown(time.Duration) error
			}
			var procs map[string]process.Process
			switch kind {
			case "group":
				g, err := NewGroup(conf, logs)
				if err != nil {
					t.Fatal(err)
				}
				rt, procs = g, g.processes
			case "matrix":
				conf.Routing.Router.Use = "matrix"
				conf.Routing.Router.Settings.Matrix = &config.MatrixConfig{Sets: config.OrderedSets{{Name: "s", DSL: "a & b"}}}
				m, err := NewMatrix(conf, logs)
				if err != nil {
					t.Fatal(err)
				}
				rt, procs = m, m.processes
			case "capacity":
				conf.Routing.Router.Use = "capacity"
				conf.Routing.Router.Settings.Capacity = &config.CapacityConfig{Pools: map[string]int64{"ram": 2}}
				c, err := NewCapacity(conf, logs)
				if err != nil {
					t.Fatal(err)
				}
				rt, procs = c, c.processes
			}
			defer rt.Shutdown(time.Second)
			for _, id := range []string{"a", "b"} {
				if _, ok := procs[id].(*decoratedProcess); !ok {
					t.Fatalf("process %s was not decorated: %T", id, procs[id])
				}
			}
		})
	}
	mu.Lock()
	defer mu.Unlock()
	if seen["a"] != 3 || seen["b"] != 3 {
		t.Fatalf("decorator calls = %v, want 3 per model", seen)
	}
}

func TestRouter_ProcessDecoratorNilLeavesProcessesAlone(t *testing.T) {
	SetProcessDecorator(nil)
	conf, err := config.LoadConfigFromReader(strings.NewReader("models:\n  a:\n    cmd: echo ${PORT}\n"))
	if err != nil {
		t.Fatal(err)
	}
	g, err := NewGroup(conf, logmon.NewGroup(io.Discard, true, true, true))
	if err != nil {
		t.Fatal(err)
	}
	defer g.Shutdown(time.Second)
	if _, ok := g.processes["a"].(*process.ProcessCommand); !ok {
		t.Fatalf("got %T, want *process.ProcessCommand", g.processes["a"])
	}
}

func TestRouter_LoadingTextOverridesMessages(t *testing.T) {
	SetLoadingText(&LoadingText{
		Header: func(id string) string { return "Cargando " + id },
		Status: func(id string, _ time.Duration) string { return "estado de " + id },
		Done:   func(time.Duration) string { return "Listo" },
	})
	t.Cleanup(func() { SetLoadingText(nil) })

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	lw := newLoadingWriter(logmon.NewWriter(io.Discard), "qwen", w, req)
	lw.tickDuration = 5 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	go lw.start(ctx)
	time.Sleep(6 * time.Second) // first status line comes after 2-5 s
	cancel()
	<-lw.done

	content := extractStreamedContent(w.Body.String())
	for _, want := range []string{"Cargando qwen\n", "estado de qwen", "Listo\n"} {
		if !strings.Contains(content, want) {
			t.Fatalf("falta %q en %q", want, content)
		}
	}
	if strings.Contains(content, "llama-swap loading model") {
		t.Fatalf("texto de upstream presente: %q", content)
	}
}

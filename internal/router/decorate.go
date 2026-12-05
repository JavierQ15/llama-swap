package router

import (
	"sync/atomic"
	"time"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/process"
)

// ProcessDecorator wraps a model's process when a router creates it. It lets
// an embedding program add behaviour around EnsureReady, ServeHTTP or Stop
// (load serialization, memory checks, health probes) without the routers
// knowing about it. It must return a process with the same observable state.
type ProcessDecorator func(modelID string, model config.ModelConfig, p process.Process) process.Process

var processDecorator atomic.Pointer[ProcessDecorator]

// SetProcessDecorator installs d for every router created afterwards; nil
// removes it. It is process wide on purpose: hot config reloads build new
// routers and must keep applying the same decorator.
func SetProcessDecorator(d ProcessDecorator) {
	if d == nil {
		processDecorator.Store(nil)
		return
	}
	processDecorator.Store(&d)
}

// LoadingText replaces the messages streamed to a client (sendLoadingState)
// while its model loads. Nil functions keep upstream's text.
type LoadingText struct {
	Header func(modelID string) string
	// Status replaces the random remarks with a progress line.
	Status func(modelID string, elapsed time.Duration) string
	Done   func(elapsed time.Duration) string
}

var loadingText atomic.Pointer[LoadingText]

// SetLoadingText installs t process wide; nil restores upstream's text.
func SetLoadingText(t *LoadingText) { loadingText.Store(t) }

// decorate applies the installed decorator, if any.
func decorate(modelID string, model config.ModelConfig, p process.Process) process.Process {
	if d := processDecorator.Load(); d != nil {
		return (*d)(modelID, model, p)
	}
	return p
}

package router

import (
	"sync/atomic"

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

// decorate applies the installed decorator, if any.
func decorate(modelID string, model config.ModelConfig, p process.Process) process.Process {
	if d := processDecorator.Load(); d != nil {
		return (*d)(modelID, model, p)
	}
	return p
}

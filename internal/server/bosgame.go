package server

import (
	"context"
	"fmt"
	"net/http"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/process"
	"github.com/mostlygeek/llama-swap/internal/swaputil"
)

// The Ext* methods expose what the bosgame fork's manager needs from the
// active server (internal/bosgame.Runtime). They live in their own file so
// upstream changes to server.go merge without conflicts.

// ExtConfig returns the configuration this server was built from.
func (s *Server) ExtConfig() config.Config { return s.cfg }

// ExtRunning returns the status of every local process not stopped.
func (s *Server) ExtRunning() map[string]process.Status { return s.local.RunningStatus() }

// ExtUnload stops one local model and waits for it.
func (s *Server) ExtUnload(modelID string) { s.local.Unload(0, modelID) }

// ExtPaused reports whether inference is paused.
func (s *Server) ExtPaused() bool { return s.pause.Paused() }

// ExtLoad starts a local model the way the startup preload does and waits
// until it is ready or the start fails.
func (s *Server) ExtLoad(ctx context.Context, modelID string) error {
	if !s.local.Handles(modelID) {
		return fmt.Errorf("%s no es un modelo local", modelID)
	}
	if s.pause.Paused() {
		return swaputil.ErrInferencePaused
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "/", nil)
	if err != nil {
		return err
	}
	req = req.WithContext(swaputil.SetContext(req.Context(), swaputil.ReqContextData{Model: modelID, ModelID: modelID, Metadata: map[string]string{}}))
	dw := &discardResponseWriter{status: http.StatusOK}
	s.local.ServeHTTP(dw, req)
	if s.local.RunningModels()[modelID] != process.StateReady {
		return fmt.Errorf("%s no quedó listo (estado HTTP %d)", modelID, dw.status)
	}
	return nil
}

// ExtEvictions returns the models that starting modelID would stop now.
func (s *Server) ExtEvictions(ctx context.Context, modelID string) ([]string, error) {
	ev, err := s.local.Evictions(ctx, modelID)
	if err != nil {
		return nil, err
	}
	return ev[modelID].Models, nil
}

// ExtAPIAuth applies the server's API key check (apiKeys) to h.
func (s *Server) ExtAPIAuth(h http.Handler) http.Handler {
	return CreateAuthMiddleware(s.cfg)(h)
}

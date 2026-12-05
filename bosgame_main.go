package main

import (
	"net/http"
	"os"
	"strings"

	"github.com/mostlygeek/llama-swap/docs"
	"github.com/mostlygeek/llama-swap/internal/bosgame"
	"github.com/mostlygeek/llama-swap/internal/server"
)

// setupBosgame builds the fork's manager and installs its process decorator
// before the first server is created, so every router uses it.
func setupBosgame(configPath string, watchConfig bool, logger bosgame.Logger) (*bosgame.Manager, error) {
	token := strings.TrimSpace(os.Getenv(bosgame.AdminTokenEnv))
	tokenFile := strings.TrimSpace(os.Getenv(bosgame.AdminTokenFileEnv))
	m, err := bosgame.NewManager(bosgame.Options{
		ConfigPath:     configPath,
		Schema:         docs.ConfigSchema,
		Logger:         logger,
		AdminToken:     token,
		AdminTokenFile: tokenFile,
		WatchConfig:    watchConfig,
	})
	if err != nil {
		return nil, err
	}
	m.Install()
	if token == "" && tokenFile == "" {
		logger.Warnf("bosgame: %s no definido; la pantalla de reglas será de solo lectura", bosgame.AdminTokenEnv)
	}
	return m, nil
}

// withBosgameAPI serves /api/bosgame/ from the manager, behind the active
// server's API key check, and everything else from next.
func withBosgameAPI(m *bosgame.Manager, active func() *server.Server, next http.Handler) http.Handler {
	api := m.Handler()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, bosgame.APIPrefix) {
			active().ExtAPIAuth(api).ServeHTTP(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}

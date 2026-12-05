package bosgame

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/router"
)

// AdminTokenEnv names the environment variable holding the admin token that
// every change made through /api/bosgame/ must carry in X-Admin-Token.
// AdminTokenFileEnv may point to a file holding it instead.
const (
	AdminTokenEnv     = "LLAMA_SWAP_ADMIN_TOKEN"
	AdminTokenFileEnv = "LLAMA_SWAP_ADMIN_TOKEN_FILE"
)

// Options configures a Manager.
type Options struct {
	// ConfigPath is the YAML file the rules editor writes. Empty disables
	// editing (only -config-dir in use).
	ConfigPath string
	// Schema is llama-swap's config-schema.json.
	Schema     []byte
	Logger     Logger
	AdminToken string
	// WatchConfig is true when llama-swap runs with -watch-config: the
	// file watcher reloads after a save, so the manager must not reload a
	// second time.
	WatchConfig bool
	// MemoryReader and Probe replace the host readers in tests.
	MemoryReader MemoryReader
	Probe        ProbeFunc
}

// Manager wires the guard, the health monitor and the HTTP API together and
// survives llama-swap's hot reloads.
type Manager struct {
	opts    Options
	guard   *Guard
	monitor *Monitor
	store   *ConfigStore

	runtime atomic.Pointer[runtimeBox]
	mu      sync.Mutex
	reload  func()
}

type runtimeBox struct{ rt Runtime }

// AdminTokenFromEnv reads the token from the environment, or from the file
// named by LLAMA_SWAP_ADMIN_TOKEN_FILE.
func AdminTokenFromEnv() (string, error) {
	if t := strings.TrimSpace(os.Getenv(AdminTokenEnv)); t != "" {
		return t, nil
	}
	if path := strings.TrimSpace(os.Getenv(AdminTokenFileEnv)); path != "" {
		b, err := os.ReadFile(path)
		if err != nil {
			return "", fmt.Errorf("%s: %w", AdminTokenFileEnv, err)
		}
		return strings.TrimSpace(string(b)), nil
	}
	return "", nil
}

// NewManager reads the `bosgame:` section and builds the components.
func NewManager(opts Options) (*Manager, error) {
	if opts.Logger == nil {
		opts.Logger = nopLogger{}
	}
	settings, err := LoadSettingsFile(opts.ConfigPath)
	if err != nil {
		return nil, err
	}
	m := &Manager{opts: opts}
	m.guard = NewGuard(settings, opts.MemoryReader, opts.Probe, opts.Logger)
	m.monitor = NewMonitor(m.guard, m.Runtime, opts.Probe, opts.Logger)
	if opts.ConfigPath != "" {
		m.store, err = NewConfigStore(opts.ConfigPath, opts.Schema, settings.Backups)
		if err != nil {
			return nil, err
		}
	}
	return m, nil
}

// Install makes every router created from now on use the guard.
func (m *Manager) Install() {
	router.SetProcessDecorator(m.guard.Decorate)
	router.SetLoadingText(m.guard.LoadingText())
}

// Start runs the health monitor until ctx ends.
func (m *Manager) Start(ctx context.Context) {
	go m.monitor.Run(ctx)
}

func (m *Manager) Guard() *Guard     { return m.guard }
func (m *Manager) Monitor() *Monitor { return m.monitor }

// SetRuntime publishes the server currently serving requests.
func (m *Manager) SetRuntime(rt Runtime) {
	if rt == nil {
		m.runtime.Store(nil)
		return
	}
	m.runtime.Store(&runtimeBox{rt: rt})
}

// Runtime returns the current server, or nil.
func (m *Manager) Runtime() Runtime {
	if b := m.runtime.Load(); b != nil {
		return b.rt
	}
	return nil
}

// SetReloader gives the manager llama-swap's reload function.
func (m *Manager) SetReloader(f func()) {
	m.mu.Lock()
	m.reload = f
	m.mu.Unlock()
}

// BeginReload stops new loads while the old server stops its models, so the
// new server's preload never overlaps them.
func (m *Manager) BeginReload() { m.guard.Hold() }

// EndReload re-reads the `bosgame:` section and resumes loads. It must be
// called whether or not the reload succeeded.
func (m *Manager) EndReload(cfg *config.Config) {
	defer m.guard.Release()
	if cfg != nil {
		m.guard.Forget(cfg.Models)
	}
	if m.opts.ConfigPath == "" {
		return
	}
	s, err := LoadSettingsFile(m.opts.ConfigPath)
	if err != nil {
		m.opts.Logger.Warnf("bosgame: sección bosgame no válida, se mantiene la anterior: %v", err)
		return
	}
	m.guard.UpdateSettings(s)
}

func (m *Manager) triggerReload() bool {
	if m.opts.WatchConfig {
		return true
	}
	m.mu.Lock()
	f := m.reload
	m.mu.Unlock()
	if f == nil {
		return false
	}
	go f()
	return true
}

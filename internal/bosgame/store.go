package bosgame

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/mostlygeek/llama-swap/internal/config"
	"gopkg.in/yaml.v3"
)

// ErrConflict means the file changed since the client read it.
var ErrConflict = errors.New("la configuración ha cambiado desde que se leyó; recarga la página")

// ConfigStore reads, validates and atomically replaces the config file.
type ConfigStore struct {
	path    string
	schema  *jsonschema.Resolved
	backups int
	now     func() time.Time
	mu      sync.Mutex
}

// NewConfigStore validates against schemaJSON (llama-swap's
// config-schema.json); nil skips the schema step.
func NewConfigStore(path string, schemaJSON []byte, backups int) (*ConfigStore, error) {
	cs := &ConfigStore{path: path, backups: backups, now: time.Now}
	if cs.backups <= 0 {
		cs.backups = 10
	}
	if len(schemaJSON) > 0 {
		var schema jsonschema.Schema
		if err := json.Unmarshal(schemaJSON, &schema); err != nil {
			return nil, fmt.Errorf("schema: %w", err)
		}
		resolved, err := schema.Resolve(&jsonschema.ResolveOptions{BaseURI: "https://github.com/mostlygeek/llama-swap/"})
		if err != nil {
			return nil, fmt.Errorf("schema: %w", err)
		}
		cs.schema = resolved
	}
	return cs, nil
}

func (cs *ConfigStore) Path() string { return cs.path }

func (cs *ConfigStore) Read() ([]byte, error) {
	return os.ReadFile(cs.path)
}

// Validate checks raw the way llama-swap will on reload: JSON schema, the
// real config loader, and the `bosgame:` section.
func (cs *ConfigStore) Validate(raw []byte) (config.Config, Settings, error) {
	if cs.schema != nil {
		var v any
		if err := yaml.Unmarshal(raw, &v); err != nil {
			return config.Config{}, Settings{}, fmt.Errorf("YAML no válido: %w", err)
		}
		j, err := json.Marshal(normalizeYAML(v))
		if err != nil {
			return config.Config{}, Settings{}, err
		}
		var instance any
		if err := json.Unmarshal(j, &instance); err != nil {
			return config.Config{}, Settings{}, err
		}
		if err := cs.schema.Validate(instance); err != nil {
			return config.Config{}, Settings{}, fmt.Errorf("no cumple config-schema.json: %w", err)
		}
	}
	cfg, err := config.LoadConfigFromReader(bytes.NewReader(raw))
	if err != nil {
		return config.Config{}, Settings{}, fmt.Errorf("llama-swap rechaza la configuración: %w", err)
	}
	s, err := ParseSettings(raw)
	if err != nil {
		return config.Config{}, Settings{}, err
	}
	return cfg, s, nil
}

// normalizeYAML turns map[any]any (non string keys) into JSON-encodable maps.
func normalizeYAML(v any) any {
	switch t := v.(type) {
	case map[string]any:
		for k, val := range t {
			t[k] = normalizeYAML(val)
		}
		return t
	case map[any]any:
		out := make(map[string]any, len(t))
		for k, val := range t {
			out[fmt.Sprint(k)] = normalizeYAML(val)
		}
		return out
	case []any:
		for i := range t {
			t[i] = normalizeYAML(t[i])
		}
		return t
	}
	return v
}

// Save replaces the file with raw if it still has expectedRevision. The
// previous content is kept as <file>.bak-<timestamp>; older backups beyond
// the configured count are removed. It returns the backup path.
func (cs *ConfigStore) Save(raw []byte, expectedRevision string) (string, error) {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	old, err := os.ReadFile(cs.path)
	if err != nil {
		return "", err
	}
	if Revision(old) != expectedRevision {
		return "", ErrConflict
	}
	info, err := os.Stat(cs.path)
	if err != nil {
		return "", err
	}
	mode := info.Mode().Perm()

	backup := fmt.Sprintf("%s.bak-%s", cs.path, cs.now().Format("20060102-150405.000"))
	if err := writeFileSync(backup, old, mode); err != nil {
		return "", fmt.Errorf("copia de seguridad: %w", err)
	}

	dir := filepath.Dir(cs.path)
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(cs.path)+".tmp-*")
	if err != nil {
		return "", err
	}
	tmpName := tmp.Name()
	cleanup := func() { os.Remove(tmpName) }
	if _, err := tmp.Write(raw); err != nil {
		tmp.Close()
		cleanup()
		return "", err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		cleanup()
		return "", err
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return "", err
	}
	_ = os.Chmod(tmpName, mode)
	if err := os.Rename(tmpName, cs.path); err != nil {
		// A file bind-mounted on its own into a container cannot be renamed
		// over (EBUSY). Fall back to rewriting it in place; the backup is
		// already on disk.
		cleanup()
		if werr := writeFileSync(cs.path, raw, mode); werr != nil {
			return backup, fmt.Errorf("no se pudo sustituir %s (%v) ni reescribirlo: %w", cs.path, err, werr)
		}
	}
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		d.Close()
	}
	cs.prune()
	return backup, nil
}

func writeFileSync(path string, data []byte, mode os.FileMode) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// Backups lists the backup files, newest first.
func (cs *ConfigStore) Backups() []string {
	matches, _ := filepath.Glob(cs.path + ".bak-*")
	slices.SortFunc(matches, func(a, b string) int { return strings.Compare(b, a) })
	return matches
}

func (cs *ConfigStore) prune() {
	list := cs.Backups()
	for i := cs.backups; i < len(list); i++ {
		os.Remove(list[i])
	}
}

package bosgame

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mostlygeek/llama-swap/docs"
)

func newTestStore(t *testing.T, content string, backups int) *ConfigStore {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(content), 0o640); err != nil {
		t.Fatal(err)
	}
	cs, err := NewConfigStore(path, docs.ConfigSchema, backups)
	if err != nil {
		t.Fatal(err)
	}
	return cs
}

func TestBosgame_StoreValidate(t *testing.T) {
	cs := newTestStore(t, sampleConfig, 3)
	if _, _, err := cs.Validate([]byte(sampleConfig)); err != nil {
		t.Fatalf("la configuración de ejemplo debe ser válida: %v", err)
	}
	for name, doc := range map[string]string{
		"schema":  "models:\n  a:\n    proxy: http://x\n",
		"loader":  "models:\n  a:\n    cmd: a\n    proxy: http://x:${PORT}\n",
		"bosgame": "models:\n  a:\n    cmd: a ${PORT}\nbosgame:\n  models:\n    a: {kind: raro}\n",
		"yaml":    "models: [\n",
	} {
		if _, _, err := cs.Validate([]byte(doc)); err == nil {
			t.Errorf("%s: se esperaba error", name)
		}
	}
}

func TestBosgame_StoreSaveKeepsBackup(t *testing.T) {
	cs := newTestStore(t, sampleConfig, 3)
	rev := Revision([]byte(sampleConfig))
	next := strings.Replace(sampleConfig, "ttl: 600", "ttl: 900", 1)
	backup, err := cs.Save([]byte(next), rev)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(cs.Path())
	if string(got) != next {
		t.Fatal("no se escribió la nueva versión")
	}
	old, _ := os.ReadFile(backup)
	if string(old) != sampleConfig {
		t.Fatal("la copia no tiene la versión anterior")
	}
	leftovers, _ := filepath.Glob(filepath.Join(filepath.Dir(cs.Path()), ".config.yaml.tmp-*"))
	if len(leftovers) != 0 {
		t.Fatalf("temporales sin borrar: %v", leftovers)
	}

	// The old revision is now stale.
	if _, err := cs.Save([]byte(sampleConfig), rev); !errors.Is(err, ErrConflict) {
		t.Fatalf("err = %v, quiero ErrConflict", err)
	}
}

func TestBosgame_StorePrunesOldBackups(t *testing.T) {
	cs := newTestStore(t, "v0", 2)
	tick := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	cs.now = func() time.Time { tick = tick.Add(time.Second); return tick }
	cur := "v0"
	for i := 1; i <= 4; i++ {
		next := fmt.Sprintf("v%d", i)
		if _, err := cs.Save([]byte(next), Revision([]byte(cur))); err != nil {
			t.Fatal(err)
		}
		cur = next
	}
	list := cs.Backups()
	if len(list) != 2 {
		t.Fatalf("copias = %v", list)
	}
	newest, _ := os.ReadFile(list[0])
	if string(newest) != "v3" {
		t.Fatalf("la copia más reciente tiene %q", newest)
	}
}

func TestBosgame_StoreBadSchema(t *testing.T) {
	if _, err := NewConfigStore("x", []byte("{"), 1); err == nil {
		t.Fatal("schema roto aceptado")
	}
	cs, err := NewConfigStore("x", nil, 0)
	if err != nil || cs.backups != 10 {
		t.Fatalf("%v %+v", err, cs)
	}
}

func TestBosgame_DeployExampleConfigIsValid(t *testing.T) {
	t.Setenv("LLAMA_SWAP_API_KEY", "clave-de-prueba")
	raw, err := os.ReadFile(filepath.Join("..", "..", "deploy", "bosgame", "config.example.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	// The loader checks that store.path is writable; point it at a temp dir.
	dbPath := filepath.ToSlash(filepath.Join(t.TempDir(), "activity.db"))
	raw = []byte(strings.Replace(string(raw), "/var/lib/llama-swap/activity.db", dbPath, 1))
	cs, err := NewConfigStore("x", docs.ConfigSchema, 1)
	if err != nil {
		t.Fatal(err)
	}
	cfg, s, err := cs.Validate(raw)
	if err != nil {
		t.Fatalf("deploy/bosgame/config.example.yaml no es válido: %v", err)
	}
	r := BuildRules(raw, cfg, s)
	if r.TTS == nil || r.TTS.Active != "zonos" || r.STT == nil || r.STT.Active != "whisper" {
		t.Fatalf("voz activa: %+v %+v", r.TTS, r.STT)
	}
	if got := strings.Join(r.FixedOrder, ","); got != "whisper,zonos,qwen3.6-35b-a3b" {
		t.Fatalf("orden de fijos: %s", got)
	}
	if _, ok := cfg.Selectors["local-exclusivo-rapido"]; !ok {
		t.Fatal("falta local-exclusivo-rapido")
	}
}

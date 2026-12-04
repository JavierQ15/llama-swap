package bosgame

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBosgame_SettingsDefaults(t *testing.T) {
	s, err := ParseSettings([]byte("models: {}\n"))
	if err != nil {
		t.Fatal(err)
	}
	if s.Loads.MaxConcurrent != 1 || s.Loads.Memory.Pool != "mem_gib" || !isTrue(s.Loads.Memory.Enabled) {
		t.Fatalf("defaults de carga: %+v", s.Loads)
	}
	if s.Health.FailuresBeforeRestart != 2 || s.Health.MaxRestarts != 3 || !isTrue(s.Health.KeepFixedLoaded) {
		t.Fatalf("defaults de salud: %+v", s.Health)
	}
	if s.Selectors.TTS != "tts-activo" || s.Selectors.STT != "stt-activo" {
		t.Fatalf("selectores: %+v", s.Selectors)
	}
}

func TestBosgame_SettingsParse(t *testing.T) {
	s, err := ParseSettings([]byte(`
models: {}
bosgame:
  loads:
    maxConcurrent: 2
    warmupProbe: false
    memory:
      enabled: false
      pool: gtt
  health:
    keepFixedLoaded: false
  models:
    zonos:
      kind: tts
      healthcheck: {voice: alberto}
    whisper: {kind: stt}
    raw: {kind: other, healthcheck: {type: http, path: /health, expectStatus: 204}}
`))
	if err != nil {
		t.Fatal(err)
	}
	if s.Loads.MaxConcurrent != 2 || isTrue(s.Loads.WarmupProbe) || isTrue(s.Loads.Memory.Enabled) || s.Loads.Memory.Pool != "gtt" {
		t.Fatalf("loads: %+v", s.Loads)
	}
	if isTrue(s.Health.KeepFixedLoaded) {
		t.Fatal("keepFixedLoaded debería ser false")
	}
	for id, want := range map[string]string{"zonos": ProbeTTS, "whisper": ProbeSTT, "raw": ProbeHTTP, "qwen": ProbeChat} {
		if got := s.HealthCheckFor(id).Type; got != want {
			t.Errorf("%s: probe %q, quiero %q", id, got, want)
		}
	}
	if s.HealthCheckFor("zonos").Voice != "alberto" || s.HealthCheckFor("raw").ExpectStatus != 204 || s.HealthCheckFor("qwen").ExpectStatus != 200 {
		t.Fatal("campos de healthcheck no conservados")
	}
	if s.KindOf("qwen") != KindLLM {
		t.Fatal("tipo por defecto no es llm")
	}
}

func TestBosgame_SettingsRejectsInvalid(t *testing.T) {
	cases := map[string]string{
		"kind":     "bosgame:\n  models:\n    a: {kind: video}\n",
		"probe":    "bosgame:\n  models:\n    a: {healthcheck: {type: ping}}\n",
		"httpPath": "bosgame:\n  models:\n    a: {healthcheck: {type: http}}\n",
		"sameSel":  "bosgame:\n  selectors: {tts: x, stt: x}\n",
		"yaml":     "bosgame: [\n",
	}
	for name, doc := range cases {
		if _, err := ParseSettings([]byte(doc)); err == nil {
			t.Errorf("%s: se esperaba error", name)
		}
	}
}

func TestBosgame_LoadSettingsFile(t *testing.T) {
	s, err := LoadSettingsFile("")
	if err != nil || s.Loads.MaxConcurrent != 1 {
		t.Fatalf("ruta vacía: %v %+v", err, s.Loads)
	}
	path := filepath.Join(t.TempDir(), "c.yaml")
	if err := os.WriteFile(path, []byte("bosgame:\n  backups: 3\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err = LoadSettingsFile(path)
	if err != nil || s.Backups != 3 {
		t.Fatalf("%v %+v", err, s)
	}
	if _, err := LoadSettingsFile(filepath.Join(t.TempDir(), "no")); err == nil {
		t.Fatal("fichero inexistente sin error")
	}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestBosgame_ReadHostMemory(t *testing.T) {
	root := t.TempDir()
	proc, sys := filepath.Join(root, "proc"), filepath.Join(root, "sys")
	writeFile(t, filepath.Join(proc, "meminfo"), "MemTotal:       131072000 kB\nMemFree:  1000 kB\nMemAvailable:   52428800 kB\n")
	// card0: discrete GPU with small GTT, card1: the APU.
	writeFile(t, filepath.Join(sys, "class/drm/card0/device/mem_info_gtt_total"), "4294967296\n")
	writeFile(t, filepath.Join(sys, "class/drm/card0/device/mem_info_gtt_used"), "0\n")
	writeFile(t, filepath.Join(sys, "class/drm/card1/device/mem_info_gtt_total"), "125627793408\n")
	writeFile(t, filepath.Join(sys, "class/drm/card1/device/mem_info_gtt_used"), "64424509440\n")

	m, err := SysMemoryReader(proc, sys)()
	if err != nil {
		t.Fatal(err)
	}
	if m.MemAvailable != 52428800*1024 || m.MemTotal != 131072000*1024 {
		t.Fatalf("meminfo: %+v", m)
	}
	if !m.HasGTT || m.GTTDevice != "card1" || m.GTTFree() != 125627793408-64424509440 {
		t.Fatalf("gtt: %+v", m)
	}
}

func TestBosgame_ReadHostMemoryWithoutGPU(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "meminfo"), "MemTotal: 1000 kB\nMemAvailable: 500 kB\n")
	m, err := SysMemoryReader(root, filepath.Join(root, "nosys"))()
	if err != nil || m.HasGTT {
		t.Fatalf("%v %+v", err, m)
	}
	if _, err := SysMemoryReader(filepath.Join(root, "x"), root)(); err == nil {
		t.Fatal("sin meminfo debería fallar")
	}
	writeFile(t, filepath.Join(root, "bad", "meminfo"), "MemTotal: 1000 kB\n")
	if _, err := SysMemoryReader(filepath.Join(root, "bad"), root)(); err == nil || !strings.Contains(err.Error(), "MemAvailable") {
		t.Fatalf("err = %v", err)
	}
}

func TestBosgame_MemoryVerdict(t *testing.T) {
	ms := MemorySettings{MinAvailableAfterLoadGiB: 14, GTTReserveGiB: 2}
	m := HostMemory{MemAvailable: 50 * gib, HasGTT: true, GTTTotal: 100 * gib, GTTUsed: 60 * gib}
	if ok, why := memoryVerdict(m, 30, ms); !ok {
		t.Fatalf("30 GiB debería caber: %s", why)
	}
	if ok, why := memoryVerdict(m, 37, ms); ok || !strings.Contains(why, "MemAvailable") {
		t.Fatalf("37 GiB: ok=%v %s", ok, why)
	}
	m.MemAvailable = 200 * gib
	if ok, why := memoryVerdict(m, 39, ms); ok || !strings.Contains(why, "GTT") {
		t.Fatalf("GTT: ok=%v %s", ok, why)
	}
}

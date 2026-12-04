package bosgame

import (
	"bytes"
	"slices"
	"strings"
	"testing"

	"github.com/mostlygeek/llama-swap/internal/config"
)

const sampleConfig = `# Configuración de prueba
healthCheckTimeout: 600
macros:
  vllm: "docker run --rm"
routing:
  router:
    use: capacity
    settings:
      capacity:
        pools:
          mem_gib: 100 # memoria GTT útil
models:
  qwen36:
    # modelo principal
    cmd: ${vllm} --name q36 -p ${PORT}:8000 img
    ttl: 600
    capacities: {mem_gib: 40}
    evict_cost: 5
  qwen38:
    cmd: ${vllm} --name q38 -p ${PORT}:8000 img
    ttl: 300
    capacities:
      mem_gib: 30
  zonos:
    cmd: zonos --port ${PORT}
    capacities: {mem_gib: 8}
  zonos2:
    cmd: zonos2 --port ${PORT}
  whisper:
    cmd: whisper --port ${PORT}
    capacities: {mem_gib: 2}
selectors:
  local-exclusivo:
    strategy: warm
    targets: [qwen36, qwen38]
  tts-activo:
    strategy: pin
    targets: [zonos, zonos2]
hooks:
  on_startup:
    preload: [qwen36]
bosgame:
  models:
    zonos: {kind: tts}
    zonos2: {kind: tts}
    whisper: {kind: stt}
`

func loadSample(t *testing.T, raw string) (config.Config, Settings) {
	t.Helper()
	cfg, err := config.LoadConfigFromReader(strings.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	s, err := ParseSettings([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	return cfg, s
}

func ruleOf(t *testing.T, r Rules, id string) ModelRule {
	t.Helper()
	for _, m := range r.Models {
		if m.ID == id {
			return m
		}
	}
	t.Fatalf("modelo %s no encontrado", id)
	return ModelRule{}
}

func TestBosgame_BuildRules(t *testing.T) {
	cfg, s := loadSample(t, sampleConfig)
	r := BuildRules([]byte(sampleConfig), cfg, s)
	if r.Router != "capacity" || r.PoolTotal != 100 || r.MemoryPool != "mem_gib" || r.Revision == "" {
		t.Fatalf("cabecera: %+v", r)
	}
	q := ruleOf(t, r, "qwen36")
	if !q.Fixed || q.TTL != 600 || q.MemoryGiB != 40 || q.EvictCost != 5 || q.Kind != KindLLM || q.Health != ProbeChat {
		t.Fatalf("qwen36: %+v", q)
	}
	if z := ruleOf(t, r, "zonos"); z.Kind != KindTTS || z.Health != ProbeTTS || z.Fixed {
		t.Fatalf("zonos: %+v", z)
	}
	if len(r.Aliases) != 1 || r.Aliases[0].ID != "local-exclusivo" {
		t.Fatalf("alias (sin el selector TTS): %+v", r.Aliases)
	}
	if r.TTS == nil || r.TTS.Active != "zonos" || !slices.Equal(r.TTS.Options, []string{"zonos", "zonos2"}) {
		t.Fatalf("tts: %+v", r.TTS)
	}
	if r.STT == nil || r.STT.Active != "" || !slices.Equal(r.STT.Options, []string{"whisper"}) {
		t.Fatalf("stt: %+v", r.STT)
	}
}

func TestBosgame_ApplyRules(t *testing.T) {
	cfg, s := loadSample(t, sampleConfig)
	want := BuildRules([]byte(sampleConfig), cfg, s)
	for i := range want.Models {
		m := &want.Models[i]
		switch m.ID {
		case "qwen38":
			m.Fixed = true // ttl forced to 0
		case "qwen36":
			m.MemoryGiB = 42
			m.Priority = 10
		case "zonos":
			m.EvictCost = 3
		case "whisper":
			m.MemoryGiB = 0
			m.Health = ProbeHTTP
		}
	}
	want.Aliases[0].Strategy = "fit"
	want.Aliases = append(want.Aliases, AliasRule{ID: "local-exclusivo-rapido", Strategy: "fit", Targets: []string{"qwen38", "qwen36"}, NoEvict: true, Name: "Local rápido"})
	want.TTS.Active = "zonos2"
	want.STT.Active = "whisper"

	out, changes, err := ApplyRules([]byte(sampleConfig), cfg, s, want)
	if err == nil {
		t.Fatal("healthcheck http sin path debería fallar al validar")
	}
	_ = out
	_ = changes

	// http needs a path, which the UI cannot set: use none instead.
	for i := range want.Models {
		if want.Models[i].ID == "whisper" {
			want.Models[i].Health = ProbeNone
		}
	}
	out, changes, err = ApplyRules([]byte(sampleConfig), cfg, s, want)
	if err != nil {
		t.Fatal(err)
	}
	text := string(out)
	for _, keep := range []string{"# Configuración de prueba", "# modelo principal", "# memoria GTT útil", "${vllm} --name q36"} {
		if !strings.Contains(text, keep) {
			t.Errorf("se perdió %q:\n%s", keep, text)
		}
	}
	paths := []string{}
	for _, c := range changes {
		paths = append(paths, c.Path)
	}
	for _, p := range []string{
		"models.qwen38.ttl", "models.qwen36.capacities.mem_gib", "models.zonos.evict_cost",
		"routing.scheduler.settings.fifo.priority.qwen36", "models.whisper.capacities.mem_gib",
		"bosgame.models.whisper.healthcheck.type", "hooks.on_startup.preload",
		"selectors.local-exclusivo", "selectors.local-exclusivo-rapido",
		"selectors.tts-activo.targets[0]", "selectors.stt-activo.targets[0]",
	} {
		if !slices.Contains(paths, p) {
			t.Errorf("falta el cambio %s en %v", p, paths)
		}
	}

	cfg2, s2 := loadSample(t, text)
	r2 := BuildRules(out, cfg2, s2)
	if q := ruleOf(t, r2, "qwen38"); !q.Fixed || q.TTL != 0 {
		t.Fatalf("qwen38: %+v", q)
	}
	if !slices.Equal(r2.FixedOrder, []string{"qwen36", "qwen38"}) {
		t.Fatalf("orden de arranque: %v", r2.FixedOrder)
	}
	if q := ruleOf(t, r2, "qwen36"); q.MemoryGiB != 42 || q.Priority != 10 {
		t.Fatalf("qwen36: %+v", q)
	}
	if w := ruleOf(t, r2, "whisper"); w.MemoryGiB != 0 || w.Health != ProbeNone {
		t.Fatalf("whisper: %+v", w)
	}
	if _, ok := cfg2.Models["whisper"].Capacities["mem_gib"]; ok {
		t.Fatal("capacities.mem_gib de whisper no se borró")
	}
	sel := cfg2.Selectors["local-exclusivo-rapido"]
	if sel.Strategy != "fit" || !sel.Settings.NoEvict || sel.Name != "Local rápido" || !slices.Equal(sel.Targets, []string{"qwen38", "qwen36"}) {
		t.Fatalf("alias nuevo: %+v", sel)
	}
	if got := cfg2.Selectors["tts-activo"].Targets; !slices.Equal(got, []string{"zonos2", "zonos"}) {
		t.Fatalf("tts-activo: %v", got)
	}
	if got := cfg2.Selectors["stt-activo"]; got.Strategy != "pin" || !slices.Equal(got.Targets, []string{"whisper"}) {
		t.Fatalf("stt-activo: %+v", got)
	}

	// Applying the same rules again changes nothing.
	again, changes, err := ApplyRules(out, cfg2, s2, r2)
	if err != nil || len(changes) != 0 || !bytes.Equal(again, out) {
		t.Fatalf("no idempotente: %v %v", err, changes)
	}
}

func TestBosgame_ApplyRulesRemovesAliasAndUnfixes(t *testing.T) {
	cfg, s := loadSample(t, sampleConfig)
	want := BuildRules([]byte(sampleConfig), cfg, s)
	want.Aliases = nil
	for i := range want.Models {
		if want.Models[i].ID == "qwen36" {
			want.Models[i].Fixed = false
		}
	}
	out, changes, err := ApplyRules([]byte(sampleConfig), cfg, s, want)
	if err != nil {
		t.Fatal(err)
	}
	if len(changes) != 2 {
		t.Fatalf("cambios: %+v", changes)
	}
	cfg2, _ := loadSample(t, string(out))
	if _, ok := cfg2.Selectors["local-exclusivo"]; ok {
		t.Fatal("alias no borrado")
	}
	if _, ok := cfg2.Selectors["tts-activo"]; !ok {
		t.Fatal("se borró el selector TTS")
	}
	if len(cfg2.Hooks.OnStartup.Preload) != 0 {
		t.Fatalf("preload: %v", cfg2.Hooks.OnStartup.Preload)
	}
}

func TestBosgame_ApplyRulesNoChanges(t *testing.T) {
	cfg, s := loadSample(t, sampleConfig)
	want := BuildRules([]byte(sampleConfig), cfg, s)
	out, changes, err := ApplyRules([]byte(sampleConfig), cfg, s, want)
	if err != nil || len(changes) != 0 || string(out) != sampleConfig {
		t.Fatalf("err=%v cambios=%v", err, changes)
	}
}

func TestBosgame_ApplyRulesKindChangeEnablesAudio(t *testing.T) {
	cfg, s := loadSample(t, sampleConfig)
	want := BuildRules([]byte(sampleConfig), cfg, s)
	for i := range want.Models {
		if want.Models[i].ID == "qwen38" {
			want.Models[i].Kind = KindTTS
		}
	}
	want.TTS.Active = "qwen38"
	if _, _, err := ApplyRules([]byte(sampleConfig), cfg, s, want); err != nil {
		t.Fatal(err)
	}
}

func TestBosgame_ApplyRulesRejects(t *testing.T) {
	groupConfig := strings.Replace(sampleConfig, "use: capacity", "use: group", 1)
	groupConfig = strings.Replace(groupConfig, `    settings:
      capacity:
        pools:
          mem_gib: 100 # memoria GTT útil
`, "", 1)
	cases := map[string]struct {
		raw  string
		edit func(*Rules)
		msg  string
	}{
		"modelo desconocido": {sampleConfig, func(r *Rules) { r.Models = append(r.Models, ModelRule{ID: "nope"}) }, "no existe"},
		"ttl negativo":       {sampleConfig, func(r *Rules) { r.Models[0].TTL = -1 }, "negativos"},
		"modelo repetido":    {sampleConfig, func(r *Rules) { r.Models = append(r.Models, r.Models[0]) }, "repetido"},
		"fit sin capacity":   {groupConfig, func(r *Rules) { r.Aliases[0].Strategy = "fit" }, "capacity"},
		"estrategia":         {sampleConfig, func(r *Rules) { r.Aliases[0].Strategy = "random" }, "estrategia"},
		"no_evict sin fit":   {sampleConfig, func(r *Rules) { r.Aliases[0].NoEvict = true }, "fit"},
		"sin destinos":       {sampleConfig, func(r *Rules) { r.Aliases[0].Targets = nil }, "destino"},
		"choca con modelo":   {sampleConfig, func(r *Rules) { r.Aliases[0].ID = "qwen36" }, "coincide"},
		"reservado":          {sampleConfig, func(r *Rules) { r.Aliases[0].ID = "tts-activo" }, "reservado"},
		"alias sin nombre":   {sampleConfig, func(r *Rules) { r.Aliases[0].ID = " " }, "nombre"},
		"alias repetido":     {sampleConfig, func(r *Rules) { r.Aliases = append(r.Aliases, r.Aliases[0]) }, "repetido"},
		"tts no es tts":      {sampleConfig, func(r *Rules) { r.TTS.Active = "qwen36" }, "no está marcado"},
		"tts inexistente":    {sampleConfig, func(r *Rules) { r.TTS.Active = "nada" }, "no existe"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			cfg, s := loadSample(t, tc.raw)
			want := BuildRules([]byte(tc.raw), cfg, s)
			tc.edit(&want)
			_, _, err := ApplyRules([]byte(tc.raw), cfg, s, want)
			if err == nil || !strings.Contains(err.Error(), tc.msg) {
				t.Fatalf("err = %v, quiero %q", err, tc.msg)
			}
		})
	}
}

func TestBosgame_ApplyRulesModelOutsideFile(t *testing.T) {
	cfg, s := loadSample(t, sampleConfig)
	raw := []byte(sampleConfig)
	want := BuildRules(raw, cfg, s)
	// The loaded config has a model the file does not define (-config-dir).
	cfg.Models["extra"] = config.ModelConfig{Cmd: "x", UnloadAfter: 5}
	want.Models = append(want.Models, ModelRule{ID: "extra", TTL: 9, Kind: KindLLM, Health: ProbeChat})
	if _, _, err := ApplyRules(raw, cfg, s, want); err == nil || !strings.Contains(err.Error(), "no está definido en este fichero") {
		t.Fatalf("err = %v", err)
	}
}

func TestBosgame_ApplyRulesCopiesAnchoredCapacities(t *testing.T) {
	raw := `routing:
  router:
    use: capacity
    settings:
      capacity:
        pools: {mem_gib: 100}
models:
  a:
    cmd: a ${PORT}
    capacities: &caps {mem_gib: 10}
  b:
    cmd: b ${PORT}
    capacities: *caps
`
	cfg, s := loadSample(t, raw)
	want := BuildRules([]byte(raw), cfg, s)
	for i := range want.Models {
		if want.Models[i].ID == "b" {
			want.Models[i].MemoryGiB = 20
		}
	}
	out, _, err := ApplyRules([]byte(raw), cfg, s, want)
	if err != nil {
		t.Fatal(err)
	}
	cfg2, _ := loadSample(t, string(out))
	if cfg2.Models["a"].Capacities["mem_gib"] != 10 || cfg2.Models["b"].Capacities["mem_gib"] != 20 {
		t.Fatalf("a=%v b=%v", cfg2.Models["a"].Capacities, cfg2.Models["b"].Capacities)
	}
}

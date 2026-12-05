// Package bosgame holds the fork-only additions used on the Bosgame AI server:
// serialized and memory-checked model loads, real health checks with
// automatic restart, and the rules editor API behind the "Reglas" UI page.
//
// Everything is configured under a top-level `bosgame:` key in the same YAML
// file llama-swap loads. Upstream ignores unknown top-level keys, so a config
// written for the fork still loads in upstream llama-swap.
package bosgame

import (
	"fmt"
	"os"
	"time"

	"gopkg.in/yaml.v3"
)

const (
	KindLLM   = "llm"
	KindTTS   = "tts"
	KindSTT   = "stt"
	KindEmbed = "embedding"
	KindOther = "other"

	ProbeChat       = "chat"
	ProbeCompletion = "completion"
	ProbeEmbedding  = "embedding"
	ProbeTTS        = "tts"
	ProbeSTT        = "stt"
	ProbeHTTP       = "http"
	ProbeNone       = "none"
)

// Settings is the `bosgame:` section.
type Settings struct {
	Loads     LoadSettings             `yaml:"loads" json:"loads"`
	Health    HealthSettings           `yaml:"health" json:"health"`
	Selectors SelectorNames            `yaml:"selectors" json:"selectors"`
	Backups   int                      `yaml:"backups" json:"backups"`
	Models    map[string]ModelSettings `yaml:"models" json:"models"`
}

// LoadSettings controls how model loads are admitted.
type LoadSettings struct {
	// MaxConcurrent is how many models may be loading at the same time
	// across the whole server. 1 (default) serializes every load.
	MaxConcurrent int            `yaml:"maxConcurrent" json:"maxConcurrent"`
	Memory        MemorySettings `yaml:"memory" json:"memory"`
	// WarmupProbe runs the model's health check right after it becomes
	// ready and keeps the load slot until it passes, so the next load only
	// starts once this one really answers.
	WarmupProbe          *bool `yaml:"warmupProbe" json:"warmupProbe"`
	WarmupTimeoutSeconds int   `yaml:"warmupTimeoutSeconds" json:"warmupTimeoutSeconds"`
}

// MemorySettings controls the host memory check done before each load.
type MemorySettings struct {
	Enabled *bool `yaml:"enabled" json:"enabled"`
	// Pool is the capacities pool whose value is the model's declared
	// memory in GiB.
	Pool string `yaml:"pool" json:"pool"`
	// MinAvailableAfterLoadGiB is the MemAvailable that must remain once the
	// declared memory is subtracted.
	MinAvailableAfterLoadGiB float64 `yaml:"minAvailableAfterLoadGiB" json:"minAvailableAfterLoadGiB"`
	// GTTReserveGiB is the free GTT that must remain after the load.
	GTTReserveGiB float64 `yaml:"gttReserveGiB" json:"gttReserveGiB"`
	// WaitSeconds is how long a load waits for memory to be released (for
	// example by a model being stopped) before it is refused.
	WaitSeconds int    `yaml:"waitSeconds" json:"waitSeconds"`
	ProcRoot    string `yaml:"procRoot" json:"procRoot"`
	SysRoot     string `yaml:"sysRoot" json:"sysRoot"`
}

// HealthSettings controls periodic inference health checks.
type HealthSettings struct {
	Enabled               *bool `yaml:"enabled" json:"enabled"`
	IntervalSeconds       int   `yaml:"intervalSeconds" json:"intervalSeconds"`
	TimeoutSeconds        int   `yaml:"timeoutSeconds" json:"timeoutSeconds"`
	FailuresBeforeRestart int   `yaml:"failuresBeforeRestart" json:"failuresBeforeRestart"`
	MaxRestarts           int   `yaml:"maxRestarts" json:"maxRestarts"`
	RestartWindowMinutes  int   `yaml:"restartWindowMinutes" json:"restartWindowMinutes"`
	// KeepFixedLoaded reloads fixed models (hooks.on_startup.preload) that
	// are found stopped, within the same restart budget.
	KeepFixedLoaded *bool `yaml:"keepFixedLoaded" json:"keepFixedLoaded"`
}

// SelectorNames names the pin selectors that choose the active TTS and STT.
type SelectorNames struct {
	TTS string `yaml:"tts" json:"tts"`
	STT string `yaml:"stt" json:"stt"`
}

// ModelSettings is the per model part of the `bosgame:` section.
type ModelSettings struct {
	Kind        string      `yaml:"kind" json:"kind"`
	HealthCheck HealthCheck `yaml:"healthcheck" json:"healthcheck"`
}

// HealthCheck describes the minimal inference used to check a model.
type HealthCheck struct {
	Type string `yaml:"type" json:"type"`
	// Path overrides the request path (type http, or a non OpenAI path).
	Path string `yaml:"path" json:"path"`
	// Model overrides the model name sent upstream; default is
	// useModelName, then the model ID.
	Model string `yaml:"model" json:"model"`
	Voice string `yaml:"voice" json:"voice"`
	// BearerEnv names an environment variable of the llama-swap process
	// whose value is sent as "Authorization: Bearer" (vLLM --api-key).
	BearerEnv    string `yaml:"bearerEnv" json:"bearerEnv,omitempty"`
	ExpectStatus int    `yaml:"expectStatus" json:"expectStatus"`
}

func boolPtr(b bool) *bool { return &b }

func isTrue(b *bool) bool { return b != nil && *b }

// withDefaults fills every unset value.
func (s Settings) withDefaults() Settings {
	if s.Loads.MaxConcurrent <= 0 {
		s.Loads.MaxConcurrent = 1
	}
	if s.Loads.WarmupProbe == nil {
		s.Loads.WarmupProbe = boolPtr(true)
	}
	if s.Loads.WarmupTimeoutSeconds <= 0 {
		s.Loads.WarmupTimeoutSeconds = 300
	}
	m := &s.Loads.Memory
	if m.Enabled == nil {
		m.Enabled = boolPtr(true)
	}
	if m.Pool == "" {
		m.Pool = "mem_gib"
	}
	if m.MinAvailableAfterLoadGiB == 0 {
		m.MinAvailableAfterLoadGiB = 14
	}
	if m.GTTReserveGiB == 0 {
		m.GTTReserveGiB = 2
	}
	if m.WaitSeconds <= 0 {
		m.WaitSeconds = 90
	}
	if m.ProcRoot == "" {
		m.ProcRoot = "/proc"
	}
	if m.SysRoot == "" {
		m.SysRoot = "/sys"
	}
	h := &s.Health
	if h.Enabled == nil {
		h.Enabled = boolPtr(true)
	}
	if h.IntervalSeconds <= 0 {
		h.IntervalSeconds = 60
	}
	if h.TimeoutSeconds <= 0 {
		h.TimeoutSeconds = 60
	}
	if h.FailuresBeforeRestart <= 0 {
		h.FailuresBeforeRestart = 2
	}
	if h.MaxRestarts <= 0 {
		h.MaxRestarts = 3
	}
	if h.RestartWindowMinutes <= 0 {
		h.RestartWindowMinutes = 60
	}
	if h.KeepFixedLoaded == nil {
		h.KeepFixedLoaded = boolPtr(true)
	}
	if s.Selectors.TTS == "" {
		s.Selectors.TTS = "tts-activo"
	}
	if s.Selectors.STT == "" {
		s.Selectors.STT = "stt-activo"
	}
	if s.Backups <= 0 {
		s.Backups = 10
	}
	if s.Models == nil {
		s.Models = map[string]ModelSettings{}
	}
	return s
}

// Validate rejects values withDefaults cannot repair.
func (s Settings) Validate() error {
	if s.Loads.MaxConcurrent < 0 {
		return fmt.Errorf("bosgame.loads.maxConcurrent debe ser >= 0")
	}
	if s.Loads.Memory.MinAvailableAfterLoadGiB < 0 || s.Loads.Memory.GTTReserveGiB < 0 {
		return fmt.Errorf("bosgame.loads.memory: los márgenes no pueden ser negativos")
	}
	for id, m := range s.Models {
		switch m.Kind {
		case "", KindLLM, KindTTS, KindSTT, KindEmbed, KindOther:
		default:
			return fmt.Errorf("bosgame.models.%s.kind: tipo %q desconocido (llm, tts, stt, embedding, other)", id, m.Kind)
		}
		switch m.HealthCheck.Type {
		case "", ProbeChat, ProbeCompletion, ProbeEmbedding, ProbeTTS, ProbeSTT, ProbeHTTP, ProbeNone:
		default:
			return fmt.Errorf("bosgame.models.%s.healthcheck.type: %q desconocido", id, m.HealthCheck.Type)
		}
		if m.HealthCheck.Type == ProbeHTTP && m.HealthCheck.Path == "" {
			return fmt.Errorf("bosgame.models.%s.healthcheck.path es obligatorio con type http", id)
		}
	}
	if s.Selectors.TTS != "" && s.Selectors.TTS == s.Selectors.STT {
		return fmt.Errorf("bosgame.selectors: tts y stt no pueden usar el mismo selector")
	}
	return nil
}

// ParseSettings reads the `bosgame:` section of a llama-swap config file.
// A missing section yields the defaults.
func ParseSettings(data []byte) (Settings, error) {
	var doc struct {
		Bosgame Settings `yaml:"bosgame"`
	}
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return Settings{}, fmt.Errorf("bosgame: %w", err)
	}
	if err := doc.Bosgame.Validate(); err != nil {
		return Settings{}, err
	}
	return doc.Bosgame.withDefaults(), nil
}

// LoadSettingsFile reads the section from path; an empty path gives defaults.
func LoadSettingsFile(path string) (Settings, error) {
	if path == "" {
		return Settings{}.withDefaults(), nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return Settings{}, err
	}
	return ParseSettings(data)
}

// KindOf returns the declared kind of a model, defaulting to llm.
func (s Settings) KindOf(modelID string) string {
	if k := s.Models[modelID].Kind; k != "" {
		return k
	}
	return KindLLM
}

// HealthCheckFor returns the health check of a model with its type resolved
// from the model kind when unset.
func (s Settings) HealthCheckFor(modelID string) HealthCheck {
	hc := s.Models[modelID].HealthCheck
	if hc.Type == "" {
		switch s.KindOf(modelID) {
		case KindTTS:
			hc.Type = ProbeTTS
		case KindSTT:
			hc.Type = ProbeSTT
		case KindEmbed:
			hc.Type = ProbeEmbedding
		case KindOther:
			hc.Type = ProbeNone
		default:
			hc.Type = ProbeChat
		}
	}
	if hc.ExpectStatus == 0 {
		hc.ExpectStatus = 200
	}
	return hc
}

func (h HealthSettings) interval() time.Duration {
	return time.Duration(h.IntervalSeconds) * time.Second
}

func (h HealthSettings) timeout() time.Duration {
	return time.Duration(h.TimeoutSeconds) * time.Second
}

func (h HealthSettings) window() time.Duration {
	return time.Duration(h.RestartWindowMinutes) * time.Minute
}

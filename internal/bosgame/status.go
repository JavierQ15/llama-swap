package bosgame

import (
	"fmt"
	"io"
	"slices"
	"sort"
	"time"

	"github.com/mostlygeek/llama-swap/internal/config"
	"github.com/mostlygeek/llama-swap/internal/process"
)

// Status is the live view polled by the "Reglas" page.
type Status struct {
	Time      time.Time     `json:"time"`
	Paused    bool          `json:"paused"`
	Host      HostView      `json:"host"`
	Loads     LoadSnapshot  `json:"loads"`
	Models    []ModelStatus `json:"models"`
	PoolTotal int64         `json:"poolTotal"`
	// DeclaredLoadedGiB sums the declared memory of loaded or loading models.
	DeclaredLoadedGiB int64        `json:"declaredLoadedGiB"`
	Limits            LimitsView   `json:"limits"`
	Health            HealthLimits `json:"health"`
}

type HostView struct {
	Available       bool    `json:"available"`
	Error           string  `json:"error,omitempty"`
	MemTotalGiB     float64 `json:"memTotalGiB"`
	MemAvailableGiB float64 `json:"memAvailableGiB"`
	HasGTT          bool    `json:"hasGTT"`
	GTTTotalGiB     float64 `json:"gttTotalGiB"`
	GTTUsedGiB      float64 `json:"gttUsedGiB"`
	GTTFreeGiB      float64 `json:"gttFreeGiB"`
}

type LimitsView struct {
	MemoryCheck              bool    `json:"memoryCheck"`
	MinAvailableAfterLoadGiB float64 `json:"minAvailableAfterLoadGiB"`
	GTTReserveGiB            float64 `json:"gttReserveGiB"`
	WarmupProbe              bool    `json:"warmupProbe"`
}

type HealthLimits struct {
	Enabled               bool `json:"enabled"`
	IntervalSeconds       int  `json:"intervalSeconds"`
	FailuresBeforeRestart int  `json:"failuresBeforeRestart"`
	MaxRestarts           int  `json:"maxRestarts"`
	RestartWindowMinutes  int  `json:"restartWindowMinutes"`
}

// ModelStatus is the live state of one model.
type ModelStatus struct {
	ID    string `json:"id"`
	Name  string `json:"name,omitempty"`
	Kind  string `json:"kind"`
	Fixed bool   `json:"fixed"`
	// State is the process state (ready, starting, stopping, stopped).
	State string `json:"state"`
	// Phase is the admission phase while a load is in progress.
	Phase      string    `json:"phase,omitempty"`
	ReadySince time.Time `json:"readySince,omitzero"`
	TTL        int       `json:"ttl"`
	// UnloadInSeconds is the time left before the TTL unloads the model;
	// absent when it is not loaded, has no TTL or is serving requests.
	UnloadInSeconds *int        `json:"unloadInSeconds,omitempty"`
	MemoryGiB       int64       `json:"memoryGiB"`
	Inflight        int         `json:"inflight"`
	Health          ModelHealth `json:"health"`
	ActiveFor       []string    `json:"activeFor,omitempty"`
}

func toGiB(b uint64) float64 { return float64(b) / gib }

// BuildStatus assembles the live status. rt may be nil while the server is
// being replaced.
func BuildStatus(now time.Time, rt Runtime, g *Guard, mon *Monitor) Status {
	s := g.Settings()
	st := Status{
		Time:  now,
		Loads: g.Snapshot(),
		Limits: LimitsView{
			MemoryCheck:              isTrue(s.Loads.Memory.Enabled),
			MinAvailableAfterLoadGiB: s.Loads.Memory.MinAvailableAfterLoadGiB,
			GTTReserveGiB:            s.Loads.Memory.GTTReserveGiB,
			WarmupProbe:              isTrue(s.Loads.WarmupProbe),
		},
		Health: HealthLimits{
			Enabled:               isTrue(s.Health.Enabled),
			IntervalSeconds:       s.Health.IntervalSeconds,
			FailuresBeforeRestart: s.Health.FailuresBeforeRestart,
			MaxRestarts:           s.Health.MaxRestarts,
			RestartWindowMinutes:  s.Health.RestartWindowMinutes,
		},
		Models: []ModelStatus{},
	}
	if mem, err := g.ReadMemory(); err != nil {
		st.Host.Error = err.Error()
	} else {
		st.Host = HostView{
			Available:       true,
			MemTotalGiB:     toGiB(mem.MemTotal),
			MemAvailableGiB: toGiB(mem.MemAvailable),
			HasGTT:          mem.HasGTT,
			GTTTotalGiB:     toGiB(mem.GTTTotal),
			GTTUsedGiB:      toGiB(mem.GTTUsed),
			GTTFreeGiB:      toGiB(mem.GTTFree()),
		}
	}
	if rt == nil {
		return st
	}
	cfg := rt.ExtConfig()
	st.Paused = rt.ExtPaused()
	pool := s.Loads.Memory.Pool
	if c := cfg.Routing.Router.Settings.Capacity; c != nil {
		st.PoolTotal = c.Pools[pool]
	}
	running := rt.ExtRunning()
	fixed := fixedSet(cfg)
	var health map[string]ModelHealth
	if mon != nil {
		health = mon.Snapshot()
	}
	activeFor := map[string][]string{}
	for selID, sel := range cfg.Selectors {
		if len(sel.Targets) > 0 && (sel.Strategy == config.SelectorStrategyPin || selID == s.Selectors.TTS || selID == s.Selectors.STT) {
			activeFor[sel.Targets[0]] = append(activeFor[sel.Targets[0]], selID)
		}
	}
	for _, id := range sortedKeys(cfg.Models) {
		mc := cfg.Models[id]
		ms := ModelStatus{
			ID: id, Name: mc.Name, Kind: s.KindOf(id), Fixed: fixed[id],
			State: string(process.StateStopped), TTL: mc.UnloadAfter,
			MemoryGiB: mc.Capacities[pool], Health: ModelHealth{State: HealthUnknown},
		}
		if h, ok := health[id]; ok {
			ms.Health = h
		}
		if a := activeFor[id]; len(a) > 0 {
			slices.Sort(a)
			ms.ActiveFor = a
		}
		if ps, ok := running[id]; ok {
			ms.State = string(ps.State)
			ms.ReadySince = ps.ReadySince
		}
		gp, hasGP := g.Process(id)
		if hasGP {
			ms.Phase = gp.Phase()
			ms.Inflight = gp.Inflight()
		}
		if ms.State == string(process.StateReady) && mc.UnloadAfter > 0 && ms.Inflight == 0 {
			last := ms.ReadySince
			if hasGP && gp.LastUse().After(last) {
				last = gp.LastUse()
			}
			if !last.IsZero() {
				left := max(int((time.Duration(mc.UnloadAfter)*time.Second-now.Sub(last))/time.Second), 0)
				ms.UnloadInSeconds = &left
			}
		}
		// Queued loads hold no memory yet; a load in progress already does.
		if ms.State != string(process.StateStopped) || ms.Phase == PhaseLoading || ms.Phase == PhaseWarmup {
			st.DeclaredLoadedGiB += ms.MemoryGiB
		}
		st.Models = append(st.Models, ms)
	}
	return st
}

// WriteMetrics writes Prometheus text exposition for the fork's state.
func WriteMetrics(w io.Writer, st Status) {
	p := func(format string, args ...any) { fmt.Fprintf(w, format+"\n", args...) }
	if st.Host.Available {
		p("# HELP bosgame_host_mem_available_bytes MemAvailable from /proc/meminfo.")
		p("# TYPE bosgame_host_mem_available_bytes gauge")
		p("bosgame_host_mem_available_bytes %.0f", st.Host.MemAvailableGiB*gib)
		if st.Host.HasGTT {
			p("# HELP bosgame_host_gtt_free_bytes Free amdgpu GTT.")
			p("# TYPE bosgame_host_gtt_free_bytes gauge")
			p("bosgame_host_gtt_free_bytes %.0f", st.Host.GTTFreeGiB*gib)
			p("# HELP bosgame_host_gtt_total_bytes Total amdgpu GTT.")
			p("# TYPE bosgame_host_gtt_total_bytes gauge")
			p("bosgame_host_gtt_total_bytes %.0f", st.Host.GTTTotalGiB*gib)
		}
	}
	p("# HELP bosgame_loads_active Model loads holding a load slot.")
	p("# TYPE bosgame_loads_active gauge")
	p("bosgame_loads_active %d", len(st.Loads.Active))
	p("# HELP bosgame_loads_waiting Model loads waiting for a load slot.")
	p("# TYPE bosgame_loads_waiting gauge")
	p("bosgame_loads_waiting %d", len(st.Loads.Waiting))
	p("# HELP bosgame_declared_loaded_gib Declared memory of loaded and loading models.")
	p("# TYPE bosgame_declared_loaded_gib gauge")
	p("bosgame_declared_loaded_gib %d", st.DeclaredLoadedGiB)

	models := append([]ModelStatus(nil), st.Models...)
	sort.Slice(models, func(i, j int) bool { return models[i].ID < models[j].ID })
	p("# HELP bosgame_model_ready 1 when the model process is ready.")
	p("# TYPE bosgame_model_ready gauge")
	for _, m := range models {
		v := 0
		if m.State == string(process.StateReady) {
			v = 1
		}
		p("bosgame_model_ready{model=%q} %d", m.ID, v)
	}
	p("# HELP bosgame_model_healthy 1 when the last inference check passed.")
	p("# TYPE bosgame_model_healthy gauge")
	for _, m := range models {
		v := 0
		if m.Health.State == HealthOK {
			v = 1
		}
		p("bosgame_model_healthy{model=%q} %d", m.ID, v)
	}
	p("# HELP bosgame_model_failed 1 when the restart budget is exhausted.")
	p("# TYPE bosgame_model_failed gauge")
	for _, m := range models {
		v := 0
		if m.Health.State == HealthFailed {
			v = 1
		}
		p("bosgame_model_failed{model=%q} %d", m.ID, v)
	}
	p("# HELP bosgame_model_consecutive_failures Consecutive failed inference checks.")
	p("# TYPE bosgame_model_consecutive_failures gauge")
	for _, m := range models {
		p("bosgame_model_consecutive_failures{model=%q} %d", m.ID, m.Health.ConsecutiveFailures)
	}
	p("# HELP bosgame_model_restarts_window Automatic restarts within the restart window.")
	p("# TYPE bosgame_model_restarts_window gauge")
	for _, m := range models {
		p("bosgame_model_restarts_window{model=%q} %d", m.ID, len(m.Health.Restarts))
	}
}

package bosgame

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"

	"github.com/mostlygeek/llama-swap/internal/config"
	"gopkg.in/yaml.v3"
)

// Rules is what the "Reglas" page reads and writes. Every field maps onto an
// upstream config key, or onto the `bosgame:` section, as documented in
// docs/bosgame/README.md.
type Rules struct {
	Revision   string      `json:"revision"`
	ConfigPath string      `json:"configPath,omitempty"`
	Router     string      `json:"router"`
	MemoryPool string      `json:"memoryPool"`
	PoolTotal  int64       `json:"poolTotal"`
	Models     []ModelRule `json:"models"`
	// FixedOrder is the load order of fixed models (hooks.on_startup.preload).
	FixedOrder []string     `json:"fixedOrder"`
	Aliases    []AliasRule  `json:"aliases"`
	TTS        *ActiveAudio `json:"tts,omitempty"`
	STT        *ActiveAudio `json:"stt,omitempty"`
}

// ModelRule is the editable policy of one model.
type ModelRule struct {
	ID        string `json:"id"`
	Name      string `json:"name,omitempty"`
	Kind      string `json:"kind"`
	Fixed     bool   `json:"fixed"`
	TTL       int    `json:"ttl"`
	MemoryGiB int64  `json:"memoryGiB"`
	EvictCost int64  `json:"evictCost"`
	Priority  int    `json:"priority"`
	Health    string `json:"health"`
}

// AliasRule is a logical model name served by a selector.
type AliasRule struct {
	ID          string   `json:"id"`
	Name        string   `json:"name,omitempty"`
	Description string   `json:"description,omitempty"`
	Strategy    string   `json:"strategy"`
	Targets     []string `json:"targets"`
	NoEvict     bool     `json:"noEvict"`
}

// ActiveAudio is the pin selector choosing the active TTS or STT model.
type ActiveAudio struct {
	Selector string   `json:"selector"`
	Active   string   `json:"active"`
	Options  []string `json:"options"`
}

// Change is one effective edit, shown before saving.
type Change struct {
	Path string `json:"path"`
	From string `json:"from"`
	To   string `json:"to"`
}

// Revision identifies a version of the config file for optimistic locking.
func Revision(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:8])
}

// BuildRules describes the current policy from the loaded config.
func BuildRules(raw []byte, cfg config.Config, s Settings) Rules {
	s = s.withDefaults()
	pool := s.Loads.Memory.Pool
	r := Rules{
		Revision:   Revision(raw),
		Router:     cfg.Routing.Router.Use,
		MemoryPool: pool,
		FixedOrder: append([]string{}, cfg.Hooks.OnStartup.Preload...),
		Models:     []ModelRule{},
		Aliases:    []AliasRule{},
	}
	if r.Router == "" {
		r.Router = "group"
	}
	if c := cfg.Routing.Router.Settings.Capacity; c != nil {
		r.PoolTotal = c.Pools[pool]
	}
	fixed := fixedSet(cfg)
	prio := cfg.Routing.Scheduler.Settings.Fifo.Priority
	for _, id := range sortedKeys(cfg.Models) {
		mc := cfg.Models[id]
		r.Models = append(r.Models, ModelRule{
			ID:        id,
			Name:      mc.Name,
			Kind:      s.KindOf(id),
			Fixed:     fixed[id],
			TTL:       mc.UnloadAfter,
			MemoryGiB: mc.Capacities[pool],
			EvictCost: mc.EvictCost,
			Priority:  prio[id],
			Health:    s.HealthCheckFor(id).Type,
		})
	}
	for _, id := range sortedKeys(cfg.Selectors) {
		if id == s.Selectors.TTS || id == s.Selectors.STT {
			continue
		}
		sel := cfg.Selectors[id]
		r.Aliases = append(r.Aliases, AliasRule{
			ID: id, Name: sel.Name, Description: sel.Description,
			Strategy: sel.Strategy, Targets: append([]string{}, sel.Targets...),
			NoEvict: sel.Settings.NoEvict,
		})
	}
	r.TTS = activeAudio(cfg, s, s.Selectors.TTS, KindTTS)
	r.STT = activeAudio(cfg, s, s.Selectors.STT, KindSTT)
	return r
}

func activeAudio(cfg config.Config, s Settings, selector, kind string) *ActiveAudio {
	a := &ActiveAudio{Selector: selector, Options: []string{}}
	for _, id := range sortedKeys(cfg.Models) {
		if s.KindOf(id) == kind {
			a.Options = append(a.Options, id)
		}
	}
	if sel, ok := cfg.Selectors[selector]; ok && len(sel.Targets) > 0 {
		a.Active = sel.Targets[0]
	}
	if len(a.Options) == 0 && a.Active == "" {
		return nil
	}
	return a
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

var (
	validKinds  = []string{KindLLM, KindTTS, KindSTT, KindEmbed, KindOther}
	validProbes = []string{ProbeChat, ProbeCompletion, ProbeEmbedding, ProbeTTS, ProbeSTT, ProbeHTTP, ProbeNone}
)

var validStrategies = []string{config.SelectorStrategyWarm, config.SelectorStrategyFit, config.SelectorStrategyPin, config.SelectorStrategySpillover}

// ApplyRules edits raw so that it expresses want. Only values that differ
// from the loaded config are written. It returns the new file content and
// the list of effective changes.
func ApplyRules(raw []byte, cfg config.Config, s Settings, want Rules) ([]byte, []Change, error) {
	s = s.withDefaults()
	doc, root, err := parseDocument(raw)
	if err != nil {
		return nil, nil, err
	}
	e := &editor{root: root, changes: []Change{}}
	pool := s.Loads.Memory.Pool
	current := BuildRules(raw, cfg, s)
	byID := map[string]ModelRule{}
	for _, m := range current.Models {
		byID[m.ID] = m
	}
	modelsNode := mapGet(root, "models")

	// Models.
	seen := map[string]bool{}
	for _, w := range want.Models {
		cur, ok := byID[w.ID]
		if !ok {
			return nil, nil, fmt.Errorf("modelo %q no existe en la configuración", w.ID)
		}
		if seen[w.ID] {
			return nil, nil, fmt.Errorf("modelo %q repetido", w.ID)
		}
		seen[w.ID] = true
		// A model becoming fixed must not be unloaded by its TTL.
		if w.Fixed && !cur.Fixed {
			w.TTL = 0
		}
		if w.TTL < 0 || w.MemoryGiB < 0 || w.EvictCost < 0 {
			return nil, nil, fmt.Errorf("modelo %q: ttl, memoria y coste de desalojo no pueden ser negativos", w.ID)
		}
		if w.Kind != "" && !slices.Contains(validKinds, w.Kind) {
			return nil, nil, fmt.Errorf("modelo %q: tipo %q no válido", w.ID, w.Kind)
		}
		if w.Health != "" && w.Health != cur.Health {
			if !slices.Contains(validProbes, w.Health) {
				return nil, nil, fmt.Errorf("modelo %q: comprobación %q no válida", w.ID, w.Health)
			}
			if w.Health == ProbeHTTP && s.Models[w.ID].HealthCheck.Path == "" {
				return nil, nil, fmt.Errorf("modelo %q: la comprobación http necesita bosgame.models.%s.healthcheck.path en el YAML", w.ID, w.ID)
			}
		}
		mnode := mapGet(modelsNode, w.ID)
		touches := w.TTL != cur.TTL || w.MemoryGiB != cur.MemoryGiB || w.EvictCost != cur.EvictCost
		if touches && (mnode == nil || resolveAlias(mnode).Kind != yaml.MappingNode) {
			return nil, nil, fmt.Errorf("modelo %q no está definido en este fichero (¿-config-dir?); edítalo a mano", w.ID)
		}
		if w.TTL != cur.TTL {
			mapSet(mnode, "ttl", intNode(int64(w.TTL)))
			e.change("models."+w.ID+".ttl", cur.TTL, w.TTL)
		}
		if w.MemoryGiB != cur.MemoryGiB {
			caps, err := mapEnsure(mnode, "capacities")
			if err != nil {
				return nil, nil, fmt.Errorf("models.%s: %w", w.ID, err)
			}
			if w.MemoryGiB == 0 {
				mapDelete(caps, pool)
				if len(caps.Content) == 0 {
					mapDelete(mnode, "capacities")
				}
			} else {
				mapSet(caps, pool, intNode(w.MemoryGiB))
			}
			e.change("models."+w.ID+".capacities."+pool, cur.MemoryGiB, w.MemoryGiB)
		}
		if w.EvictCost != cur.EvictCost {
			mapSet(mnode, "evict_cost", intNode(w.EvictCost))
			e.change("models."+w.ID+".evict_cost", cur.EvictCost, w.EvictCost)
		}
		if w.Priority != cur.Priority {
			if err := e.setPriority(w.ID, w.Priority); err != nil {
				return nil, nil, err
			}
			e.change("routing.scheduler.settings.fifo.priority."+w.ID, cur.Priority, w.Priority)
		}
		if w.Kind != "" && w.Kind != cur.Kind {
			if err := e.setBosgameModel(w.ID, "kind", strNode(w.Kind)); err != nil {
				return nil, nil, err
			}
			e.change("bosgame.models."+w.ID+".kind", cur.Kind, w.Kind)
		}
		if w.Health != "" && w.Health != cur.Health {
			if err := e.setBosgameHealth(w.ID, w.Health); err != nil {
				return nil, nil, err
			}
			e.change("bosgame.models."+w.ID+".healthcheck.type", cur.Health, w.Health)
		}
	}

	// Fixed models: keep the requested order, then the current order.
	fixedWanted := map[string]bool{}
	for _, w := range want.Models {
		if w.Fixed {
			fixedWanted[w.ID] = true
		}
	}
	for _, m := range current.Models {
		if !seen[m.ID] && m.Fixed {
			fixedWanted[m.ID] = true
		}
	}
	var order []string
	for _, src := range [][]string{want.FixedOrder, current.FixedOrder, sortedKeys(fixedWanted)} {
		for _, id := range src {
			if fixedWanted[id] && !slices.Contains(order, id) {
				order = append(order, id)
			}
		}
	}
	if !slices.Equal(order, current.FixedOrder) {
		hooks, err := mapEnsure(root, "hooks")
		if err != nil {
			return nil, nil, err
		}
		onStartup, err := mapEnsure(hooks, "on_startup")
		if err != nil {
			return nil, nil, err
		}
		if len(order) == 0 {
			mapDelete(onStartup, "preload")
		} else {
			mapSet(onStartup, "preload", seqNode(order))
		}
		e.change("hooks.on_startup.preload", strings.Join(current.FixedOrder, ", "), strings.Join(order, ", "))
	}

	// Aliases (selectors other than the TTS/STT ones).
	if err := e.applyAliases(cfg, s, current, want); err != nil {
		return nil, nil, err
	}
	// Kinds changed in this same edit count for the TTS/STT choice.
	kinds := s
	kinds.Models = map[string]ModelSettings{}
	for id, m := range s.Models {
		kinds.Models[id] = m
	}
	for _, w := range want.Models {
		if w.Kind != "" {
			m := kinds.Models[w.ID]
			m.Kind = w.Kind
			kinds.Models[w.ID] = m
		}
	}
	if err := e.applyAudio(cfg, kinds, KindTTS, s.Selectors.TTS, current.TTS, want.TTS); err != nil {
		return nil, nil, err
	}
	if err := e.applyAudio(cfg, kinds, KindSTT, s.Selectors.STT, current.STT, want.STT); err != nil {
		return nil, nil, err
	}

	if len(e.changes) == 0 {
		return raw, e.changes, nil
	}
	out, err := encodeDocument(doc)
	if err != nil {
		return nil, nil, err
	}
	return out, e.changes, nil
}

type editor struct {
	root    *yaml.Node
	changes []Change
}

func (e *editor) change(path string, from, to any) {
	e.changes = append(e.changes, Change{Path: path, From: fmt.Sprint(from), To: fmt.Sprint(to)})
}

func (e *editor) ensurePath(keys ...string) (*yaml.Node, error) {
	n := e.root
	for _, k := range keys {
		next, err := mapEnsure(n, k)
		if err != nil {
			return nil, err
		}
		n = next
	}
	return n, nil
}

func (e *editor) setPriority(id string, prio int) error {
	p, err := e.ensurePath("routing", "scheduler", "settings", "fifo", "priority")
	if err != nil {
		return err
	}
	if prio == 0 {
		mapDelete(p, id)
		return nil
	}
	mapSet(p, id, intNode(int64(prio)))
	return nil
}

func (e *editor) setBosgameModel(id, key string, v *yaml.Node) error {
	m, err := e.ensurePath("bosgame", "models", id)
	if err != nil {
		return err
	}
	mapSet(m, key, v)
	return nil
}

func (e *editor) setBosgameHealth(id, typ string) error {
	h, err := e.ensurePath("bosgame", "models", id, "healthcheck")
	if err != nil {
		return err
	}
	mapSet(h, "type", strNode(typ))
	return nil
}

func (e *editor) applyAliases(cfg config.Config, s Settings, current, want Rules) error {
	curByID := map[string]AliasRule{}
	for _, a := range current.Aliases {
		curByID[a.ID] = a
	}
	wantIDs := map[string]bool{}
	for _, a := range want.Aliases {
		a.ID = strings.TrimSpace(a.ID)
		if a.ID == "" {
			return fmt.Errorf("los alias necesitan nombre")
		}
		if wantIDs[a.ID] {
			return fmt.Errorf("alias %q repetido", a.ID)
		}
		wantIDs[a.ID] = true
		if a.ID == s.Selectors.TTS || a.ID == s.Selectors.STT {
			return fmt.Errorf("alias %q está reservado para el TTS/STT activo", a.ID)
		}
		if _, clash := cfg.Models[a.ID]; clash {
			return fmt.Errorf("alias %q coincide con un modelo", a.ID)
		}
		if !slices.Contains(validStrategies, a.Strategy) {
			return fmt.Errorf("alias %q: estrategia %q no válida (warm, fit, pin, spillover)", a.ID, a.Strategy)
		}
		if a.Strategy == config.SelectorStrategyFit && current.Router != "capacity" {
			return fmt.Errorf("alias %q: la estrategia fit necesita routing.router.use: capacity", a.ID)
		}
		if a.NoEvict && a.Strategy != config.SelectorStrategyFit {
			return fmt.Errorf("alias %q: «no desalojar» solo vale con la estrategia fit", a.ID)
		}
		if len(a.Targets) == 0 {
			return fmt.Errorf("alias %q: añade al menos un modelo destino", a.ID)
		}
		cur, exists := curByID[a.ID]
		if exists && cur.Strategy == a.Strategy && slices.Equal(cur.Targets, a.Targets) && cur.NoEvict == a.NoEvict && cur.Name == a.Name {
			continue
		}
		sels, err := mapEnsure(e.root, "selectors")
		if err != nil {
			return err
		}
		node, err := mapEnsure(sels, a.ID)
		if err != nil {
			return err
		}
		mapSet(node, "strategy", strNode(a.Strategy))
		mapSet(node, "targets", seqNode(a.Targets))
		if a.Name != "" {
			mapSet(node, "name", strNode(a.Name))
		}
		if a.NoEvict {
			settings, err := mapEnsure(node, "settings")
			if err != nil {
				return err
			}
			mapSet(settings, "no_evict", boolNode(true))
		} else if settings := mapGet(node, "settings"); settings != nil {
			mapDelete(settings, "no_evict")
			if len(settings.Content) == 0 {
				mapDelete(node, "settings")
			}
		}
		if exists {
			e.change("selectors."+a.ID, describeAlias(cur), describeAlias(a))
		} else {
			e.change("selectors."+a.ID, "(nuevo)", describeAlias(a))
		}
	}
	for _, a := range current.Aliases {
		if !wantIDs[a.ID] {
			mapDelete(mapGet(e.root, "selectors"), a.ID)
			e.change("selectors."+a.ID, describeAlias(a), "(borrado)")
		}
	}
	return nil
}

func describeAlias(a AliasRule) string {
	s := a.Strategy + ": " + strings.Join(a.Targets, " > ")
	if a.NoEvict {
		s += " (no desalojar)"
	}
	return s
}

func (e *editor) applyAudio(cfg config.Config, s Settings, kind, selector string, current, want *ActiveAudio) error {
	if want == nil || want.Active == "" {
		return nil
	}
	if current != nil && current.Active == want.Active {
		return nil
	}
	if _, ok := cfg.Models[want.Active]; !ok {
		return fmt.Errorf("%s activo: el modelo %q no existe", strings.ToUpper(kind), want.Active)
	}
	if s.KindOf(want.Active) != kind {
		return fmt.Errorf("%s activo: %q no está marcado como %s", strings.ToUpper(kind), want.Active, kind)
	}
	targets := []string{want.Active}
	if sel, ok := cfg.Selectors[selector]; ok {
		for _, t := range sel.Targets {
			if t != want.Active {
				targets = append(targets, t)
			}
		}
	} else if current != nil {
		for _, t := range current.Options {
			if t != want.Active {
				targets = append(targets, t)
			}
		}
	}
	sels, err := mapEnsure(e.root, "selectors")
	if err != nil {
		return err
	}
	node, err := mapEnsure(sels, selector)
	if err != nil {
		return err
	}
	if _, ok := cfg.Selectors[selector]; !ok {
		mapSet(node, "strategy", strNode(config.SelectorStrategyPin))
		mapSet(node, "name", strNode(strings.ToUpper(kind)+" activo"))
	}
	mapSet(node, "targets", seqNode(targets))
	from := ""
	if current != nil {
		from = current.Active
	}
	e.change("selectors."+selector+".targets[0]", from, want.Active)
	return nil
}

package bosgame

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/mostlygeek/llama-swap/internal/process"
)

// APIPrefix is where the manager's routes live.
const APIPrefix = "/api/bosgame/"

// AdminTokenHeader carries the admin token. A header, never a cookie, so a
// cross-site page cannot make the browser send it.
const AdminTokenHeader = "X-Admin-Token"

// Handler serves /api/bosgame/*. Read routes rely on llama-swap's own API
// key check (applied by the caller); every change also needs the admin token.
func (m *Manager) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/bosgame/auth", m.handleAuth)
	mux.HandleFunc("GET /api/bosgame/status", m.handleStatus)
	mux.HandleFunc("GET /api/bosgame/metrics", m.handleMetrics)
	mux.HandleFunc("GET /api/bosgame/rules", m.handleGetRules)
	mux.Handle("POST /api/bosgame/rules/validate", m.requireAdmin(http.HandlerFunc(m.handleValidateRules)))
	mux.Handle("PUT /api/bosgame/rules", m.requireAdmin(http.HandlerFunc(m.handlePutRules)))
	mux.Handle("POST /api/bosgame/models/{model}/reset", m.requireAdmin(http.HandlerFunc(m.handleReset)))
	mux.Handle("POST /api/bosgame/models/{model}/restart", m.requireAdmin(http.HandlerFunc(m.handleRestart)))
	return mux
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]any{"error": msg})
}

func tokenMatches(expected, provided string) bool {
	if expected == "" || provided == "" {
		return false
	}
	a := sha256.Sum256([]byte(expected))
	b := sha256.Sum256([]byte(provided))
	return subtle.ConstantTimeCompare(a[:], b[:]) == 1
}

func (m *Manager) requireAdmin(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token := m.adminToken()
		if token == "" {
			writeErr(w, http.StatusForbidden, "cambios desactivados: define "+AdminTokenEnv+" o "+AdminTokenFileEnv+" en el servidor")
			return
		}
		if site := r.Header.Get("Sec-Fetch-Site"); site != "" && site != "same-origin" && site != "none" {
			writeErr(w, http.StatusForbidden, "petición entre sitios rechazada")
			return
		}
		if !tokenMatches(token, r.Header.Get(AdminTokenHeader)) {
			writeErr(w, http.StatusUnauthorized, "token de administración no válido")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (m *Manager) handleAuth(w http.ResponseWriter, r *http.Request) {
	token := m.adminToken()
	writeJSON(w, http.StatusOK, map[string]any{
		"tokenConfigured": token != "",
		"valid":           tokenMatches(token, r.Header.Get(AdminTokenHeader)),
		"editable":        m.store != nil,
	})
}

func (m *Manager) handleStatus(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, BuildStatus(time.Now(), m.Runtime(), m.guard, m.monitor))
}

func (m *Manager) handleMetrics(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; version=0.0.4")
	WriteMetrics(w, BuildStatus(time.Now(), m.Runtime(), m.guard, m.monitor))
}

// currentFile loads the config file and its effective configuration.
func (m *Manager) currentFile() ([]byte, Rules, error) {
	raw, err := m.store.Read()
	if err != nil {
		return nil, Rules{}, err
	}
	cfg, s, err := m.store.Validate(raw)
	if err != nil {
		return raw, Rules{}, err
	}
	r := BuildRules(raw, cfg, s)
	r.ConfigPath = m.store.Path()
	return raw, r, nil
}

func (m *Manager) handleGetRules(w http.ResponseWriter, r *http.Request) {
	if m.store == nil {
		writeErr(w, http.StatusNotImplemented, "edición desactivada: arranca llama-swap con -config <fichero>")
		return
	}
	_, rules, err := m.currentFile()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "la configuración actual no es válida: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, rules)
}

// ApplyResult answers a validate or save.
type ApplyResult struct {
	OK        bool     `json:"ok"`
	Changes   []Change `json:"changes"`
	Revision  string   `json:"revision,omitempty"`
	Backup    string   `json:"backup,omitempty"`
	Reloading bool     `json:"reloading"`
	// Restarts lists the models that are loaded now; a config reload stops
	// every model, and fixed ones are loaded again one by one.
	Restarts []string `json:"restarts"`
	Error    string   `json:"error,omitempty"`
}

func (m *Manager) prepare(w http.ResponseWriter, r *http.Request) (raw, next []byte, res ApplyResult, ok bool) {
	res = ApplyResult{Changes: []Change{}, Restarts: m.loadedModels()}
	if m.store == nil {
		writeErr(w, http.StatusNotImplemented, "edición desactivada: arranca llama-swap con -config <fichero>")
		return nil, nil, res, false
	}
	var want Rules
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	if err := dec.Decode(&want); err != nil {
		writeErr(w, http.StatusBadRequest, "cuerpo JSON no válido: "+err.Error())
		return nil, nil, res, false
	}
	raw, err := m.store.Read()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return nil, nil, res, false
	}
	if want.Revision != Revision(raw) {
		writeErr(w, http.StatusConflict, ErrConflict.Error())
		return nil, nil, res, false
	}
	cfg, s, err := m.store.Validate(raw)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "la configuración actual no es válida: "+err.Error())
		return nil, nil, res, false
	}
	next, changes, err := ApplyRules(raw, cfg, s, want)
	if err != nil {
		res.Error = err.Error()
		writeJSON(w, http.StatusUnprocessableEntity, res)
		return nil, nil, res, false
	}
	res.Changes = changes
	if len(changes) > 0 {
		if _, _, err := m.store.Validate(next); err != nil {
			res.Error = err.Error()
			writeJSON(w, http.StatusUnprocessableEntity, res)
			return nil, nil, res, false
		}
	}
	res.OK = true
	res.Revision = Revision(next)
	return raw, next, res, true
}

func (m *Manager) handleValidateRules(w http.ResponseWriter, r *http.Request) {
	_, _, res, ok := m.prepare(w, r)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (m *Manager) handlePutRules(w http.ResponseWriter, r *http.Request) {
	raw, next, res, ok := m.prepare(w, r)
	if !ok {
		return
	}
	if len(res.Changes) == 0 {
		writeJSON(w, http.StatusOK, res)
		return
	}
	backup, err := m.store.Save(next, Revision(raw))
	if errors.Is(err, ErrConflict) {
		writeErr(w, http.StatusConflict, err.Error())
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "no se pudo guardar: "+err.Error())
		return
	}
	res.Backup = backup
	m.opts.Logger.Infof("bosgame: reglas guardadas (%d cambios, copia en %s)", len(res.Changes), backup)
	res.Reloading = m.triggerReload()
	writeJSON(w, http.StatusOK, res)
}

func (m *Manager) loadedModels() []string {
	out := []string{}
	rt := m.Runtime()
	if rt == nil {
		return out
	}
	for id, st := range rt.ExtRunning() {
		if st.State != process.StateStopped {
			out = append(out, id)
		}
	}
	slices.Sort(out)
	return out
}

func (m *Manager) modelFromPath(w http.ResponseWriter, r *http.Request) (string, Runtime, bool) {
	id := strings.TrimSpace(r.PathValue("model"))
	rt := m.Runtime()
	if rt == nil {
		writeErr(w, http.StatusServiceUnavailable, "el servidor se está recargando")
		return "", nil, false
	}
	if _, ok := rt.ExtConfig().Models[id]; !ok {
		writeErr(w, http.StatusNotFound, "modelo desconocido")
		return "", nil, false
	}
	return id, rt, true
}

func (m *Manager) handleReset(w http.ResponseWriter, r *http.Request) {
	id, _, ok := m.modelFromPath(w, r)
	if !ok {
		return
	}
	m.monitor.Reset(id)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// handleRestart stops a model and loads it again in the background. A manual
// restart also clears its failure record.
func (m *Manager) handleRestart(w http.ResponseWriter, r *http.Request) {
	id, rt, ok := m.modelFromPath(w, r)
	if !ok {
		return
	}
	m.monitor.Reset(id)
	go func() {
		rt.ExtUnload(id)
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
		defer cancel()
		if err := rt.ExtLoad(ctx, id); err != nil {
			m.opts.Logger.Warnf("bosgame: reinicio manual de %s falló: %v", id, err)
		}
	}()
	writeJSON(w, http.StatusAccepted, map[string]any{"ok": true})
}

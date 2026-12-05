package bosgame

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mostlygeek/llama-swap/docs"
	"github.com/mostlygeek/llama-swap/internal/process"
)

const testToken = "s3creto-de-prueba"

type apiFixture struct {
	m       *Manager
	h       http.Handler
	path    string
	rt      *fakeRuntime
	reloads atomic.Int32
}

func newAPIFixture(t *testing.T, token string, watch bool) *apiFixture {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(sampleConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	f := &apiFixture{path: path}
	m, err := NewManager(Options{
		ConfigPath: path, Schema: docs.ConfigSchema, AdminToken: token, WatchConfig: watch,
		MemoryReader: fixedMemory(80, 90), Probe: okProbe,
	})
	if err != nil {
		t.Fatal(err)
	}
	cfg, _ := loadSample(t, sampleConfig)
	f.rt = newFakeRuntime(cfg)
	f.rt.running["qwen36"] = process.Status{State: process.StateReady, ReadySince: time.Now().Add(-100 * time.Second)}
	m.SetRuntime(f.rt)
	m.SetReloader(func() { f.reloads.Add(1) })
	f.m, f.h = m, m.Handler()
	return f
}

func (f *apiFixture) do(t *testing.T, method, path, token string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var rd *bytes.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	} else {
		rd = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, path, rd)
	if token != "" {
		req.Header.Set(AdminTokenHeader, token)
	}
	rec := httptest.NewRecorder()
	f.h.ServeHTTP(rec, req)
	return rec
}

func (f *apiFixture) rules(t *testing.T) Rules {
	t.Helper()
	rec := f.do(t, "GET", "/api/bosgame/rules", "", nil)
	if rec.Code != 200 {
		t.Fatalf("GET rules: %d %s", rec.Code, rec.Body)
	}
	var r Rules
	if err := json.Unmarshal(rec.Body.Bytes(), &r); err != nil {
		t.Fatal(err)
	}
	return r
}

func TestBosgame_APIChangesNeedToken(t *testing.T) {
	f := newAPIFixture(t, testToken, false)
	r := f.rules(t)
	if r.ConfigPath != f.path {
		t.Fatalf("configPath = %s", r.ConfigPath)
	}
	if rec := f.do(t, "PUT", "/api/bosgame/rules", "", r); rec.Code != http.StatusUnauthorized {
		t.Fatalf("sin token: %d", rec.Code)
	}
	if rec := f.do(t, "PUT", "/api/bosgame/rules", "otro", r); rec.Code != http.StatusUnauthorized {
		t.Fatalf("token malo: %d", rec.Code)
	}
	for _, p := range []string{"/api/bosgame/rules/validate", "/api/bosgame/models/qwen36/reset", "/api/bosgame/models/qwen36/restart"} {
		if rec := f.do(t, "POST", p, "", r); rec.Code != http.StatusUnauthorized {
			t.Fatalf("%s sin token: %d", p, rec.Code)
		}
	}
	req := httptest.NewRequest("PUT", "/api/bosgame/rules", strings.NewReader("{}"))
	req.Header.Set(AdminTokenHeader, testToken)
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	rec := httptest.NewRecorder()
	f.h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("entre sitios: %d", rec.Code)
	}

	var auth map[string]bool
	_ = json.Unmarshal(f.do(t, "GET", "/api/bosgame/auth", testToken, nil).Body.Bytes(), &auth)
	if !auth["tokenConfigured"] || !auth["valid"] || !auth["editable"] {
		t.Fatalf("auth: %v", auth)
	}
}

func TestBosgame_APIWithoutTokenIsReadOnly(t *testing.T) {
	f := newAPIFixture(t, "", false)
	r := f.rules(t)
	if rec := f.do(t, "PUT", "/api/bosgame/rules", "cualquiera", r); rec.Code != http.StatusForbidden {
		t.Fatalf("sin token configurado: %d", rec.Code)
	}
}

func TestBosgame_APISaveRulesAndReload(t *testing.T) {
	f := newAPIFixture(t, testToken, false)
	r := f.rules(t)
	for i := range r.Models {
		if r.Models[i].ID == "qwen38" {
			r.Models[i].TTL = 120
		}
	}

	rec := f.do(t, "POST", "/api/bosgame/rules/validate", testToken, r)
	var res ApplyResult
	_ = json.Unmarshal(rec.Body.Bytes(), &res)
	if rec.Code != 200 || !res.OK || len(res.Changes) != 1 || res.Changes[0].Path != "models.qwen38.ttl" {
		t.Fatalf("validate: %d %s", rec.Code, rec.Body)
	}
	if strings.Join(res.Restarts, ",") != "qwen36" {
		t.Fatalf("restarts = %v", res.Restarts)
	}
	if b, _ := os.ReadFile(f.path); string(b) != sampleConfig {
		t.Fatal("validate escribió el fichero")
	}

	rec = f.do(t, "PUT", "/api/bosgame/rules", testToken, r)
	res = ApplyResult{}
	_ = json.Unmarshal(rec.Body.Bytes(), &res)
	if rec.Code != 200 || !res.OK || !res.Reloading || res.Backup == "" {
		t.Fatalf("PUT: %d %s", rec.Code, rec.Body)
	}
	waitFor(t, "recarga", func() bool { return f.reloads.Load() == 1 })
	b, _ := os.ReadFile(f.path)
	if !strings.Contains(string(b), "ttl: 120") || Revision(b) != res.Revision {
		t.Fatalf("fichero guardado:\n%s", b)
	}

	// The revision the client still holds is now stale.
	if rec := f.do(t, "PUT", "/api/bosgame/rules", testToken, r); rec.Code != http.StatusConflict {
		t.Fatalf("revisión antigua: %d", rec.Code)
	}
}

func TestBosgame_APIWatchConfigSkipsExplicitReload(t *testing.T) {
	f := newAPIFixture(t, testToken, true)
	r := f.rules(t)
	r.Models[0].EvictCost = 9
	rec := f.do(t, "PUT", "/api/bosgame/rules", testToken, r)
	if rec.Code != 200 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	time.Sleep(20 * time.Millisecond)
	if f.reloads.Load() != 0 {
		t.Fatal("con -watch-config no se debe recargar dos veces")
	}
}

func TestBosgame_APIRejectsInvalidRules(t *testing.T) {
	f := newAPIFixture(t, testToken, false)
	r := f.rules(t)
	r.Aliases[0].Strategy = "nada"
	rec := f.do(t, "PUT", "/api/bosgame/rules", testToken, r)
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "estrategia") {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if rec := f.do(t, "PUT", "/api/bosgame/rules", testToken, "no es un objeto"); rec.Code != http.StatusBadRequest {
		t.Fatalf("cuerpo malo: %d", rec.Code)
	}
	if b, _ := os.ReadFile(f.path); string(b) != sampleConfig {
		t.Fatal("se escribió una configuración inválida")
	}
}

func TestBosgame_APIStatusAndMetrics(t *testing.T) {
	f := newAPIFixture(t, testToken, false)
	rec := f.do(t, "GET", "/api/bosgame/status", "", nil)
	var st Status
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil || rec.Code != 200 {
		t.Fatalf("%d %v", rec.Code, err)
	}
	if !st.Host.Available || st.Host.MemAvailableGiB != 80 || st.PoolTotal != 100 {
		t.Fatalf("host: %+v pool %d", st.Host, st.PoolTotal)
	}
	var q ModelStatus
	for _, m := range st.Models {
		if m.ID == "qwen36" {
			q = m
		}
	}
	if q.State != "ready" || !q.Fixed || q.MemoryGiB != 40 || q.UnloadInSeconds == nil || *q.UnloadInSeconds > 500 || *q.UnloadInSeconds < 490 {
		t.Fatalf("qwen36: %+v", q)
	}
	if st.DeclaredLoadedGiB != 40 {
		t.Fatalf("memoria declarada cargada = %d", st.DeclaredLoadedGiB)
	}

	rec = f.do(t, "GET", "/api/bosgame/metrics", "", nil)
	for _, want := range []string{`bosgame_model_ready{model="qwen36"} 1`, "bosgame_host_gtt_free_bytes", "bosgame_loads_waiting 0"} {
		if !strings.Contains(rec.Body.String(), want) {
			t.Fatalf("falta %q en métricas:\n%s", want, rec.Body)
		}
	}
}

func TestBosgame_APIResetAndRestart(t *testing.T) {
	f := newAPIFixture(t, testToken, false)
	if rec := f.do(t, "POST", "/api/bosgame/models/nada/reset", testToken, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("modelo desconocido: %d", rec.Code)
	}
	if rec := f.do(t, "POST", "/api/bosgame/models/qwen38/reset", testToken, nil); rec.Code != 200 {
		t.Fatalf("reset: %d", rec.Code)
	}
	if rec := f.do(t, "POST", "/api/bosgame/models/qwen38/restart", testToken, nil); rec.Code != http.StatusAccepted {
		t.Fatalf("restart: %d", rec.Code)
	}
	waitFor(t, "reinicio manual", func() bool { return f.rt.Calls() == "unload:qwen38,load:qwen38" })
}

func TestBosgame_ManagerReloadUpdatesSettings(t *testing.T) {
	f := newAPIFixture(t, testToken, false)
	f.m.BeginReload()
	if !f.m.Guard().Snapshot().Held {
		t.Fatal("BeginReload no retuvo las cargas")
	}
	next := sampleConfig + "  loads:\n    maxConcurrent: 2\n"
	next = strings.Replace(next, "bosgame:\n  models:", "bosgame:\n  loads:\n    maxConcurrent: 2\n  models:", 1)
	next = strings.TrimSuffix(next, "  loads:\n    maxConcurrent: 2\n")
	if err := os.WriteFile(f.path, []byte(next), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, _ := loadSample(t, next)
	f.m.EndReload(&cfg)
	if f.m.Guard().Snapshot().Held || f.m.Guard().Settings().Loads.MaxConcurrent != 2 {
		t.Fatalf("tras recargar: %+v", f.m.Guard().Snapshot())
	}
}

func TestBosgame_APITokenFileIsReadEachTime(t *testing.T) {
	f := newAPIFixture(t, "", false)
	path := filepath.Join(t.TempDir(), "admin-token")
	f.m.opts.AdminTokenFile = path
	r := f.rules(t)
	if rec := f.do(t, "POST", "/api/bosgame/rules/validate", "uno", r); rec.Code != http.StatusForbidden {
		t.Fatalf("sin fichero: %d", rec.Code)
	}
	if err := os.WriteFile(path, []byte("uno\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if rec := f.do(t, "POST", "/api/bosgame/rules/validate", "uno", r); rec.Code != http.StatusOK {
		t.Fatalf("token del fichero: %d %s", rec.Code, rec.Body)
	}
	if err := os.WriteFile(path, []byte("dos"), 0o600); err != nil {
		t.Fatal(err)
	}
	if rec := f.do(t, "POST", "/api/bosgame/rules/validate", "uno", r); rec.Code != http.StatusUnauthorized {
		t.Fatalf("token renovado sin reiniciar: %d", rec.Code)
	}
}

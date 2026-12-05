package bosgame

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mostlygeek/llama-swap/internal/config"
)

// fakeUpstream is an OpenAI-compatible server recording what it received.
type fakeUpstream struct {
	*httptest.Server
	lastPath  string
	lastBody  map[string]any
	lastModel string
	status    int
	body      string
}

func newFakeUpstream(t *testing.T) *fakeUpstream {
	f := &fakeUpstream{status: http.StatusOK}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.lastPath = r.URL.Path
		f.lastBody, f.lastModel = nil, ""
		if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/") {
			if err := r.ParseMultipartForm(1 << 20); err == nil {
				f.lastModel = r.FormValue("model")
				if _, hdr, err := r.FormFile("file"); err == nil && hdr.Size < 44 {
					f.lastModel = "wav-corto"
				}
			}
		} else if r.Body != nil {
			b, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(b, &f.lastBody)
			if m, ok := f.lastBody["model"].(string); ok {
				f.lastModel = m
			}
		}
		w.WriteHeader(f.status)
		if f.body != "" {
			io.WriteString(w, f.body)
			return
		}
		switch r.URL.Path {
		case "/v1/chat/completions", "/v1/completions", "/v1/custom":
			io.WriteString(w, `{"choices":[{"index":0}]}`)
		case "/v1/embeddings":
			io.WriteString(w, `{"data":[{"embedding":[0.1]}]}`)
		case "/v1/audio/speech":
			w.Write(silenceWAV(8000, 1))
		case "/v1/audio/transcriptions":
			io.WriteString(w, `{"text":""}`)
		default:
			io.WriteString(w, "ok")
		}
	}))
	t.Cleanup(f.Close)
	return f
}

func TestBosgame_ProbeChat(t *testing.T) {
	up := newFakeUpstream(t)
	mc := config.ModelConfig{Proxy: up.URL + "/", UseModelName: "Qwen/Qwen3.6-35B-A3B"}
	if err := (Prober{}).Check(context.Background(), "qwen36", mc, HealthCheck{Type: ProbeChat}); err != nil {
		t.Fatal(err)
	}
	if up.lastPath != "/v1/chat/completions" || up.lastModel != "Qwen/Qwen3.6-35B-A3B" {
		t.Fatalf("path=%s model=%s", up.lastPath, up.lastModel)
	}
	if up.lastBody["max_tokens"].(float64) != 1 {
		t.Fatalf("max_tokens = %v", up.lastBody["max_tokens"])
	}
}

func TestBosgame_ProbeKinds(t *testing.T) {
	up := newFakeUpstream(t)
	mc := config.ModelConfig{Proxy: up.URL}
	for _, tc := range []struct {
		hc   HealthCheck
		path string
	}{
		{HealthCheck{Type: ProbeCompletion}, "/v1/completions"},
		{HealthCheck{Type: ProbeEmbedding}, "/v1/embeddings"},
		{HealthCheck{Type: ProbeTTS, Voice: "alberto"}, "/v1/audio/speech"},
		{HealthCheck{Type: ProbeSTT}, "/v1/audio/transcriptions"},
		{HealthCheck{Type: ProbeHTTP, Path: "/health"}, "/health"},
		{HealthCheck{Type: ProbeChat, Path: "/v1/custom", Model: "otro"}, "/v1/custom"},
	} {
		if err := (Prober{}).Check(context.Background(), "m", mc, tc.hc); err != nil {
			t.Fatalf("%s: %v", tc.hc.Type, err)
		}
		if up.lastPath != tc.path {
			t.Fatalf("%s: path %s, quiero %s", tc.hc.Type, up.lastPath, tc.path)
		}
	}
	if up.lastModel != "otro" {
		t.Fatalf("modelo explícito no usado: %s", up.lastModel)
	}
	_ = (Prober{}).Check(context.Background(), "whisper", mc, HealthCheck{Type: ProbeSTT})
	if up.lastModel != "whisper" {
		t.Fatalf("STT sin modelo/fichero: %q", up.lastModel)
	}
	if err := (Prober{}).Check(context.Background(), "m", mc, HealthCheck{Type: ProbeNone}); err != nil {
		t.Fatal(err)
	}
}

func TestBosgame_ProbeFailures(t *testing.T) {
	up := newFakeUpstream(t)
	mc := config.ModelConfig{Proxy: up.URL}
	up.status = http.StatusInternalServerError
	if err := (Prober{}).Check(context.Background(), "m", mc, HealthCheck{Type: ProbeChat}); err == nil || !strings.Contains(err.Error(), "500") {
		t.Fatalf("500: %v", err)
	}
	up.status = http.StatusOK
	up.body = `{"choices":[]}`
	if err := (Prober{}).Check(context.Background(), "m", mc, HealthCheck{Type: ProbeChat}); err == nil {
		t.Fatal("choices vacío aceptado")
	}
	up.body = `{"error":"voice not found","detail":"............................................................"}`
	if err := (Prober{}).Check(context.Background(), "m", mc, HealthCheck{Type: ProbeTTS}); err == nil {
		t.Fatal("JSON aceptado como audio")
	}
	up.body = "x"
	if err := (Prober{}).Check(context.Background(), "m", mc, HealthCheck{Type: ProbeTTS}); err == nil {
		t.Fatal("audio vacío aceptado")
	}
	up.body = "no json"
	if err := (Prober{}).Check(context.Background(), "m", mc, HealthCheck{Type: ProbeSTT}); err == nil {
		t.Fatal("STT sin JSON aceptado")
	}
	if err := (Prober{}).Check(context.Background(), "m", config.ModelConfig{}, HealthCheck{Type: ProbeChat}); err == nil {
		t.Fatal("sin proxy aceptado")
	}
	if err := (Prober{}).Check(context.Background(), "m", mc, HealthCheck{Type: "raro"}); err == nil {
		t.Fatal("tipo desconocido aceptado")
	}
	up.Close()
	if err := (Prober{}).Check(context.Background(), "m", mc, HealthCheck{Type: ProbeChat}); err == nil {
		t.Fatal("servidor caído aceptado")
	}
}

func TestBosgame_ProbeSendsBearerFromEnv(t *testing.T) {
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Get("Authorization")
		io.WriteString(w, `{"choices":[{}]}`)
	}))
	defer srv.Close()
	t.Setenv("PRUEBA_VLLM_KEY", "clave-vllm")
	mc := config.ModelConfig{Proxy: srv.URL}
	if err := (Prober{}).Check(context.Background(), "m", mc, HealthCheck{Type: ProbeChat, BearerEnv: "PRUEBA_VLLM_KEY"}); err != nil {
		t.Fatal(err)
	}
	if got != "Bearer clave-vllm" {
		t.Fatalf("Authorization = %q", got)
	}
	_ = (Prober{}).Check(context.Background(), "m", mc, HealthCheck{Type: ProbeChat})
	if got != "" {
		t.Fatalf("sin bearerEnv se envió %q", got)
	}
}

func TestBosgame_SilenceWAV(t *testing.T) {
	w := silenceWAV(16000, 1)
	if len(w) != 44+32000 || string(w[:4]) != "RIFF" || string(w[8:12]) != "WAVE" {
		t.Fatalf("cabecera WAV incorrecta (%d bytes)", len(w))
	}
}

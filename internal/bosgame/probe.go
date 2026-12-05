package bosgame

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"strings"

	"github.com/mostlygeek/llama-swap/internal/config"
)

// Prober runs a minimal real inference against a model's upstream. It talks
// to the upstream directly, never through llama-swap, so a probe neither
// keeps the model alive (TTL) nor queues behind a swap.
type Prober struct {
	Client *http.Client
}

func (p Prober) client() *http.Client {
	if p.Client != nil {
		return p.Client
	}
	return http.DefaultClient
}

// upstreamModelName is the name the upstream expects in the request body.
func upstreamModelName(modelID string, mc config.ModelConfig, hc HealthCheck) string {
	if hc.Model != "" {
		return hc.Model
	}
	if mc.UseModelName != "" {
		return mc.UseModelName
	}
	return modelID
}

// Check runs hc against the model. A nil error means the upstream answered
// a real inference correctly.
func (p Prober) Check(ctx context.Context, modelID string, mc config.ModelConfig, hc HealthCheck) error {
	if hc.Type == ProbeNone {
		return nil
	}
	base := strings.TrimRight(mc.Proxy, "/")
	if base == "" {
		return fmt.Errorf("el modelo no tiene proxy")
	}
	name := upstreamModelName(modelID, mc, hc)
	expect := hc.ExpectStatus
	if expect == 0 {
		expect = http.StatusOK
	}

	var (
		method      = http.MethodPost
		path        string
		body        io.Reader
		contentType = "application/json"
		validate    func([]byte) error
	)
	jsonBody := func(v any) io.Reader {
		b, _ := json.Marshal(v)
		return bytes.NewReader(b)
	}
	switch hc.Type {
	case ProbeChat:
		path = "/v1/chat/completions"
		body = jsonBody(map[string]any{
			"model":       name,
			"messages":    []map[string]string{{"role": "user", "content": "Responde solo: ok"}},
			"max_tokens":  1,
			"temperature": 0,
			"stream":      false,
		})
		validate = expectChoices
	case ProbeCompletion:
		path = "/v1/completions"
		body = jsonBody(map[string]any{"model": name, "prompt": "ok", "max_tokens": 1, "temperature": 0})
		validate = expectChoices
	case ProbeEmbedding:
		path = "/v1/embeddings"
		body = jsonBody(map[string]any{"model": name, "input": "ok"})
		validate = expectJSONField("data")
	case ProbeTTS:
		path = "/v1/audio/speech"
		req := map[string]any{"model": name, "input": "Hola.", "response_format": "wav"}
		if hc.Voice != "" {
			req["voice"] = hc.Voice
		}
		body = jsonBody(req)
		validate = expectAudio
	case ProbeSTT:
		path = "/v1/audio/transcriptions"
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		_ = mw.WriteField("model", name)
		fw, _ := mw.CreateFormFile("file", "silencio.wav")
		_, _ = fw.Write(silenceWAV(16000, 1))
		_ = mw.Close()
		body, contentType = &buf, mw.FormDataContentType()
		validate = expectJSONField("text")
	case ProbeHTTP:
		method, body, contentType = http.MethodGet, nil, ""
	default:
		return fmt.Errorf("tipo de comprobación %q desconocido", hc.Type)
	}
	if hc.Path != "" {
		path = hc.Path
	}

	req, err := http.NewRequestWithContext(ctx, method, base+path, body)
	if err != nil {
		return err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if hc.BearerEnv != "" {
		if key := strings.TrimSpace(os.Getenv(hc.BearerEnv)); key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
	}
	resp, err := p.client().Do(req)
	if err != nil {
		return fmt.Errorf("%s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return fmt.Errorf("%s %s: leyendo respuesta: %w", method, path, err)
	}
	if resp.StatusCode != expect {
		return &StatusError{Method: method, Path: path, Status: resp.StatusCode, Expected: expect, Body: snippet(data)}
	}
	if validate != nil {
		if err := validate(data); err != nil {
			return fmt.Errorf("%s %s: %w", method, path, err)
		}
	}
	return nil
}

// StatusError is a probe answered with an unexpected HTTP status.
type StatusError struct {
	Method, Path string
	Status       int
	Expected     int
	Body         string
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("%s %s: estado %d (esperado %d): %s", e.Method, e.Path, e.Status, e.Expected, e.Body)
}

// isClientError reports a probe the upstream rejected as malformed (wrong
// voice, path or model name). Retrying it cannot succeed.
func isClientError(err error) bool {
	var se *StatusError
	return errors.As(err, &se) && se.Status >= 400 && se.Status < 500 && se.Status != 408 && se.Status != 429
}

func snippet(b []byte) string {
	s := strings.TrimSpace(string(b))
	if len(s) > 200 {
		s = s[:200] + "…"
	}
	return s
}

func expectChoices(b []byte) error {
	var r struct {
		Choices []json.RawMessage `json:"choices"`
	}
	if err := json.Unmarshal(b, &r); err != nil {
		return fmt.Errorf("respuesta no es JSON: %s", snippet(b))
	}
	if len(r.Choices) == 0 {
		return fmt.Errorf("respuesta sin choices: %s", snippet(b))
	}
	return nil
}

func expectJSONField(field string) func([]byte) error {
	return func(b []byte) error {
		var r map[string]json.RawMessage
		if err := json.Unmarshal(b, &r); err != nil {
			return fmt.Errorf("respuesta no es JSON: %s", snippet(b))
		}
		if _, ok := r[field]; !ok {
			return fmt.Errorf("respuesta sin %q: %s", field, snippet(b))
		}
		return nil
	}
}

// expectAudio accepts any non trivial body that is not a JSON error.
func expectAudio(b []byte) error {
	if len(b) < 64 {
		return fmt.Errorf("audio demasiado corto (%d bytes)", len(b))
	}
	if t := bytes.TrimSpace(b); len(t) > 0 && t[0] == '{' {
		return fmt.Errorf("se esperaba audio y llegó JSON: %s", snippet(b))
	}
	return nil
}

// silenceWAV returns a mono 16 bit PCM WAV of the given length in seconds.
func silenceWAV(rate, seconds int) []byte {
	samples := rate * seconds
	dataLen := samples * 2
	var b bytes.Buffer
	b.WriteString("RIFF")
	_ = binary.Write(&b, binary.LittleEndian, uint32(36+dataLen))
	b.WriteString("WAVEfmt ")
	_ = binary.Write(&b, binary.LittleEndian, uint32(16))
	_ = binary.Write(&b, binary.LittleEndian, uint16(1)) // PCM
	_ = binary.Write(&b, binary.LittleEndian, uint16(1)) // mono
	_ = binary.Write(&b, binary.LittleEndian, uint32(rate))
	_ = binary.Write(&b, binary.LittleEndian, uint32(rate*2))
	_ = binary.Write(&b, binary.LittleEndian, uint16(2))
	_ = binary.Write(&b, binary.LittleEndian, uint16(16))
	b.WriteString("data")
	_ = binary.Write(&b, binary.LittleEndian, uint32(dataLen))
	b.Write(make([]byte, dataLen))
	return b.Bytes()
}

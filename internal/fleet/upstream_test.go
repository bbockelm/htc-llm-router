package fleet

import (
	"bufio"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bbockelm/htc-llm-router/internal/config"
)

// vllm is a server that knows the model as openai/gpt-oss-20b, under /api/v1.
type vllm struct {
	t       *testing.T
	release chan struct{}
	got     chan *http.Request
	bodies  chan map[string]any
}

const served = "openai/gpt-oss-20b"

func (v *vllm) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer s3cret" {
		http.Error(w, "no key", http.StatusUnauthorized)
		return
	}
	if r.URL.Path == "/api/v1/models" {
		_, _ = io.WriteString(w, `{"object":"list","data":[{"id":"`+served+`","object":"model"}]}`)
		return
	}
	var body map[string]any
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		v.t.Error(err)
	}
	v.got <- r
	v.bodies <- body
	if body["model"] != served {
		http.Error(w, `{"error":"The model does not exist."}`, http.StatusNotFound)
		return
	}
	// The text quotes the served name, as JSON inside JSON.
	text := `{\"model\": \"` + served + `\"}`
	switch {
	case r.URL.Path == "/api/v1/chat/completions" && body["stream"] != true:
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"c1","object":"chat.completion","model": "`+served+`","choices":[{"message":{"role":"assistant","content":"`+text+`"}}],"usage":{"prompt_tokens":3,"completion_tokens":2}}`)
	case r.URL.Path == "/api/v1/chat/completions":
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, `data: {"id":"c1","model":"`+served+`","choices":[{"delta":{"content":"`+text+`"}}]}`+"\n\n")
		w.(http.Flusher).Flush()
		<-v.release
		_, _ = io.WriteString(w, `data: {"id":"c1","model":"`+served+`","choices":[{"delta":{},"finish_reason":"stop"}]}`+"\n\ndata: [DONE]\n\n")
	case r.URL.Path == "/api/v1/messages":
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: message_start\n"+`data: {"type":"message_start","message":{"id":"m1","type":"message","role":"assistant","model":"`+served+`","content":[]}}`+"\n\n")
	default:
		http.NotFound(w, r)
	}
}

func newVLLM(t *testing.T) (*vllm, *upstream) {
	t.Helper()
	v := &vllm{t: t, release: make(chan struct{}), got: make(chan *http.Request, 10), bodies: make(chan map[string]any, 10)}
	srv := httptest.NewServer(v)
	t.Cleanup(srv.Close)
	key := filepath.Join(t.TempDir(), "key")
	if err := os.WriteFile(key, []byte("s3cret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	up, err := newUpstream(&config.Model{Name: "gpt-oss-20b"},
		&config.Deployment{URL: srv.URL + "/api/v1", UpstreamModel: served, APIKeyFile: key, Slots: 4})
	if err != nil {
		t.Fatal(err)
	}
	return v, up
}

func post(t *testing.T, rt http.RoundTripper, path, body string) *http.Response {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://worker"+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := rt.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

func TestUpstreamWhole(t *testing.T) {
	v, up := newVLLM(t)
	resp := post(t, up, "/v1/chat/completions", `{"model":"gpt-oss-20b","messages":[{"role":"user","content":"hi"}],"max_tokens":8}`)
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if r := <-v.got; r.URL.Path != "/api/v1/chat/completions" || r.Header.Get("Content-Type") != "application/json" {
		t.Errorf("sent to %s with %v", r.URL.Path, r.Header)
	}
	if b := <-v.bodies; b["model"] != served || b["max_tokens"] != 8.0 || len(b["messages"].([]any)) != 1 {
		t.Errorf("sent %v", b)
	}
	if resp.StatusCode != http.StatusOK || resp.ContentLength != -1 || resp.Header.Get("Content-Length") != "" {
		t.Errorf("status %d, length %d, headers %v", resp.StatusCode, resp.ContentLength, resp.Header)
	}
	var v1 struct {
		Model   string
		Choices []struct{ Message struct{ Content string } }
	}
	if err := json.Unmarshal(raw, &v1); err != nil {
		t.Fatalf("%v: %s", err, raw)
	}
	if v1.Model != "gpt-oss-20b" || v1.Choices[0].Message.Content != `{"model": "`+served+`"}` {
		t.Errorf("answer %s", raw)
	}
}

// Events pass as they arrive, renamed; the text is left alone.
func TestUpstreamStream(t *testing.T) {
	v, up := newVLLM(t)
	resp := post(t, up, "/v1/chat/completions", `{"model":"gpt-oss-20b","stream":true,"messages":[]}`)
	br := bufio.NewReader(resp.Body)
	line, err := br.ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	if want := `data: {"id":"c1","model":"gpt-oss-20b","choices":[{"delta":{"content":"{\"model\": \"` + served + `\"}"}}]}` + "\n"; line != want {
		t.Errorf("first event\n%s\nwant\n%s", line, want)
	}
	close(v.release)
	rest, err := io.ReadAll(br)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rest), served) || !strings.Contains(string(rest), `"model":"gpt-oss-20b"`) || !strings.HasSuffix(string(rest), "data: [DONE]\n\n") {
		t.Errorf("rest %q", rest)
	}

	resp = post(t, up, "/v1/messages", `{"model":"gpt-oss-20b","stream":true,"messages":[]}`)
	raw, _ := io.ReadAll(resp.Body)
	if strings.Contains(string(raw), served) || !strings.Contains(string(raw), `"model":"gpt-oss-20b"`) {
		t.Errorf("messages %q", raw)
	}
	if r := <-v.got; r.URL.Path != "/api/v1/chat/completions" {
		t.Error(r.URL.Path)
	}
	if r := <-v.got; r.URL.Path != "/api/v1/messages" {
		t.Error(r.URL.Path)
	}
}

func TestUpstreamCheck(t *testing.T) {
	_, up := newVLLM(t)
	if err := up.check(t.Context()); err != nil {
		t.Fatal(err)
	}
	up.model = "other"
	if err := up.check(t.Context()); err == nil || !strings.Contains(err.Error(), "does not list other") {
		t.Errorf("a server without the model: %v", err)
	}
	up.model, up.key = served, "wrong"
	if err := up.check(t.Context()); err == nil || !strings.Contains(err.Error(), "401") {
		t.Errorf("refused: %v", err)
	}
}

// With the same name on both sides, bodies pass untouched.
func TestUpstreamSameName(t *testing.T) {
	v, _ := newVLLM(t)
	srv := httptest.NewServer(v)
	defer srv.Close()
	up, err := newUpstream(&config.Model{Name: served}, &config.Deployment{URL: srv.URL + "/api/v1/", UpstreamModel: served, Slots: 1})
	if err != nil {
		t.Fatal(err)
	}
	up.key = "s3cret"
	body := `{"model":"openai/gpt-oss-20b",   "messages":[]}`
	resp := post(t, up, "/v1/chat/completions", body)
	if resp.StatusCode != http.StatusOK || resp.ContentLength <= 0 {
		t.Errorf("status %d, length %d", resp.StatusCode, resp.ContentLength)
	}
	if r := <-v.got; r.ContentLength != int64(len(body)) {
		t.Errorf("body rewritten: %d bytes", r.ContentLength)
	}
}

func TestUpstreamAt(t *testing.T) {
	for base, want := range map[string]string{"http://h/api/v1": "http://h/api/v1/chat/completions", "http://h/api/v1/": "http://h/api/v1/chat/completions", "http://h": "http://h/chat/completions"} {
		up, err := newUpstream(&config.Model{Name: "m"}, &config.Deployment{URL: base, UpstreamModel: "m", Slots: 1})
		if err != nil {
			t.Fatal(err)
		}
		if got, err := up.at("/v1/chat/completions"); err != nil || got.String() != want {
			t.Errorf("%s: %v %v", base, got, err)
		}
	}
	up, _ := newUpstream(&config.Model{Name: "m"}, &config.Deployment{URL: "http://h/api/v1", UpstreamModel: "m", Slots: 1})
	for _, p := range []string{"/v1/../admin", "/v1/a/../../x", "/v2/models", "/models"} {
		if got, err := up.at(p); err == nil {
			t.Errorf("%s: %v", p, got)
		}
	}
}

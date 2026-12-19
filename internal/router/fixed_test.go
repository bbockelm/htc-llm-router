package router

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bbockelm/htc-llm-router/internal/fakeengine"
)

// fakeVLLM serves the fake engine as openai/gpt-oss-20b, with a key, as a
// vLLM in a cluster does.
func fakeVLLM(t *testing.T) *httptest.Server {
	e := &fakeengine.Engine{PrefillTPS: 1e5, DecodeTPS: 2000, Slots: 4, Key: "k8s-key"}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer k8s-key" {
			http.Error(w, "no key", http.StatusUnauthorized)
			return
		}
		if r.URL.Path == "/v1/models" {
			_, _ = io.WriteString(w, `{"object":"list","data":[{"id":"openai/gpt-oss-20b"}]}`)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		var b struct{ Model string }
		if err := json.Unmarshal(raw, &b); err != nil || b.Model != "openai/gpt-oss-20b" {
			http.Error(w, `{"error":{"message":"no such model"}}`, http.StatusNotFound)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(raw))
		e.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// A request for a cold model falls back to one at a fixed address, through
// the API, and the answer names the model the router knows it by.
func TestFallbackToFixedAddress(t *testing.T) {
	srv := fakeVLLM(t)
	key := filepath.Join(t.TempDir(), "key")
	if err := os.WriteFile(key, []byte("k8s-key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	e := start(t, opts{maxWorkers: 1, slots: 2, engine: "/bin/sleep 600", extra: fmt.Sprintf(`
LLM_ROUTER_MODELS = test gpt
LLM_MODEL_test_FALLBACK = gpt
LLM_MODEL_test_FALLBACK_AFTER = 0
LLM_MODEL_gpt_NAME = gpt-oss-20b
LLM_MODEL_gpt_APIS = chat completions messages
LLM_MODEL_gpt_DEPLOYMENTS = k8s
LLM_DEPLOYMENT_gpt_k8s_URL = %s/v1
LLM_DEPLOYMENT_gpt_k8s_UPSTREAM_MODEL = openai/gpt-oss-20b
LLM_DEPLOYMENT_gpt_k8s_API_KEY_FILE = %s
LLM_DEPLOYMENT_gpt_k8s_HARDWARE = Cluster GPU
LLM_DEPLOYMENT_gpt_k8s_SLOTS = 4
`, srv.URL, key)})
	e.eventually("the fixed-address model is ready", func() bool {
		return strings.Contains(e.get(e.API, "/v1/models/gpt-oss-20b"), `"state": "ready"`)
	})

	for _, stream := range []bool{false, true} {
		resp := e.post("/v1/chat/completions", "alice", "interactive", chat("hello there", 20, stream))
		body := read(t, resp)
		if resp.StatusCode != http.StatusOK || resp.Header.Get("X-HTC-Fallback-From") != "test-model" {
			t.Fatalf("stream %v: %d %v %s", stream, resp.StatusCode, resp.Header, body)
		}
		if strings.Contains(body, "openai/") || !strings.Contains(body, `"model":"gpt-oss-20b"`) {
			t.Errorf("stream %v: %s", stream, body)
		}
		if stream {
			if s := readStream(t, strings.NewReader(body), nil); s.text != words(20) || !s.done {
				t.Errorf("stream: %+v", s)
			}
		}
	}
	if n := e.metric(`htc_llm_fallbacks_total{from="test-model",to="gpt-oss-20b"}`); n != 2 {
		t.Errorf("%v fallbacks", n)
	}
	// Asked for by name, over the Anthropic API.
	resp := e.post("/v1/messages", "bob", "batch", map[string]any{"model": "gpt-oss-20b", "max_tokens": 5,
		"messages": []map[string]string{{"role": "user", "content": "hi"}}})
	if body := read(t, resp); resp.StatusCode != http.StatusOK || !strings.Contains(body, `"model":"gpt-oss-20b"`) {
		t.Errorf("messages: %d %s", resp.StatusCode, body)
	}
	if n := e.metric(`htc_llm_workers{deployment="k8s",model="gpt-oss-20b",state="in_service"}`); n != 1 {
		t.Errorf("%v in service", n)
	}

	u, _ := url.Parse(srv.URL)
	public := e.get(e.Admin, "/public/api/status")
	if !strings.Contains(public, `"Cluster GPU"`) || strings.Contains(public, u.Host) {
		t.Errorf("public status: %s", public)
	}
}

package router

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// send posts body to url with key and headers.
func (e *env) send(url, key string, body any, headers ...string) (int, string) {
	e.t.Helper()
	raw, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(e.t.Context(), http.MethodPost, url, bytes.NewReader(raw))
	if err != nil {
		e.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	return resp.StatusCode, read(e.t, resp)
}

// TestTokenWarmsAModel: an admin creates a token that may warm the model; a
// lease with it starts a worker for a model nobody has asked, and the token
// is its user for requests.
func TestTokenWarmsAModel(t *testing.T) {
	e := start(t, opts{minWorkers: 0, maxWorkers: 1, slots: 1, decode: 2000})
	code, body := e.send("http://"+e.Admin+"/admin/tokens", "",
		map[string]any{"kind": "user", "user": "alice", "warm": []string{"gpt-test"}}, "X-Forwarded-Email", "admin@example.org")
	if code != http.StatusCreated {
		t.Fatalf("create: %d %s", code, body)
	}
	var created struct {
		Secret string
		Token  struct{ ID string }
	}
	if err := json.Unmarshal([]byte(body), &created); err != nil {
		t.Fatal(err)
	}

	code, body = e.send("http://"+e.API+"/v1/models/gpt-test/warm", created.Secret, map[string]any{"seconds": 300})
	if code != 200 || !strings.Contains(body, `"user": "alice"`) || !strings.Contains(body, `"state": "starting"`) {
		t.Fatalf("warm: %d %s", code, body)
	}
	e.waitWorkers(1)
	if st := e.get(e.Admin, "/status"); !strings.Contains(st, `"warm_leases"`) || !strings.Contains(st, `"alice"`) {
		t.Errorf("status lacks the lease:\n%s", st)
	}

	code, body = e.send("http://"+e.API+"/v1/chat/completions", created.Secret, chat("hello", 3, false))
	if code != 200 {
		t.Fatalf("chat: %d %s", code, body)
	}
	if code, body = e.send("http://"+e.API+"/v1/chat/completions", created.Secret, chat("hello", 3, false), "X-HTC-User", "bob"); code != http.StatusForbidden {
		t.Errorf("alice's token as bob: %d %s", code, body)
	}
	// The key file still works, as a gateway.
	if code, body = e.send("http://"+e.API+"/v1/chat/completions", "sesame", chat("hello", 3, false), "X-HTC-User", "bob"); code != 200 {
		t.Errorf("the key file: %d %s", code, body)
	}
	// A key-file caller may not warm.
	if code, body = e.send("http://"+e.API+"/v1/models/gpt-test/warm", "sesame", nil, "X-HTC-User", "bob"); code != http.StatusForbidden {
		t.Errorf("warm with the key file: %d %s", code, body)
	}
	// Revoking the token ends its lease at once.
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodDelete, "http://"+e.Admin+"/admin/tokens/"+created.Token.ID, nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("revoke: %v %v", resp, err)
	}
	read(t, resp)
	if l := e.get(e.Admin, "/admin/leases"); strings.Contains(l, "alice") {
		t.Errorf("leases after revoking: %s", l)
	}
}

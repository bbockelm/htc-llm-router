package router

import (
	"bytes"
	"encoding/base64"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestAdminKey(t *testing.T) {
	keys := "# staff proxy\nadmin-sesame\n"
	e := start(t, opts{minWorkers: 0, maxWorkers: 1, slots: 1, adminKeys: &keys})
	client := &http.Client{
		Timeout:       10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	do := func(method, path, auth string, headers ...string) (int, http.Header, string) {
		t.Helper()
		var body *bytes.Reader
		if method == http.MethodPost {
			body = bytes.NewReader([]byte(`{"kind":"user","user":"alice"}`))
		} else {
			body = bytes.NewReader(nil)
		}
		req, err := http.NewRequestWithContext(t.Context(), method, "http://"+e.Admin+path, body)
		if err != nil {
			t.Fatal(err)
		}
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		if method == http.MethodPost {
			req.Header.Set("Content-Type", "application/json")
		}
		for i := 0; i+1 < len(headers); i += 2 {
			req.Header.Set(headers[i], headers[i+1])
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp.StatusCode, resp.Header, read(t, resp)
	}
	bearer := "Bearer admin-sesame"
	basic := "Basic " + base64.StdEncoding.EncodeToString([]byte("http://idp.example.org/users/1:admin-sesame"))

	for _, path := range []string{"/", "/metrics", "/status", "/admin/tokens", "/admin/leases", "/ui/", "/ui/api/stats", "/healthz", "/nothing"} {
		if code, h, _ := do(http.MethodGet, path, ""); code != 401 || h.Get("WWW-Authenticate") != "Bearer" {
			t.Errorf("GET %s without a key: %d %v", path, code, h)
		}
		if code, _, _ := do(http.MethodGet, path, "Bearer sesame"); code != 401 {
			t.Errorf("GET %s with an API key: %d", path, code)
		}
	}
	// The proxy's user headers grant nothing.
	if code, _, body := do(http.MethodPost, "/admin/tokens", "", "X-Forwarded-User", "staff", "X-Auth-Request-Email", "staff@example.org"); code != 401 {
		t.Errorf("POST /admin/tokens with X-Forwarded-User and no key: %d %s", code, body)
	}
	if code, _, body := do(http.MethodGet, "/public/../admin/tokens", ""); code == 200 || strings.Contains(body, `"tokens"`) {
		t.Errorf("a path through /public/: %d %s", code, body)
	}

	for _, auth := range []string{bearer, basic} {
		for path, want := range map[string]int{"/": 302, "/metrics": 200, "/status": 200, "/admin/tokens": 200, "/admin/leases": 200,
			"/ui/api/stats": 200, "/public/api/status": 200} {
			if code, _, body := do(http.MethodGet, path, auth); code != want {
				t.Errorf("GET %s with %s: %d %s", path, auth, code, body)
			}
		}
	}
	if code, _, body := do(http.MethodPost, "/admin/tokens", basic, "X-Forwarded-User", "staff"); code != 201 && code != 200 {
		t.Errorf("POST /admin/tokens with a key: %d %s", code, body)
	}

	// The public page and its data need no key.
	for _, path := range []string{"/public/api/status", "/public/", "/public/api/models/no-such-model/wait"} {
		if code, _, body := do(http.MethodGet, path, ""); code == 401 {
			t.Errorf("GET %s: %d %s", path, code, body)
		}
	}
	if code, _, _ := do(http.MethodGet, "/public/api/status", ""); code != 200 {
		t.Errorf("GET /public/api/status: %d", code)
	}
}

func TestAdminKeyFileMustHoldKeys(t *testing.T) {
	empty, comments, colon := "", "# none yet\n\n", "good\nhas:colon\n"
	for name, keys := range map[string]*string{"empty": &empty, "comments": &comments, "colon": &colon} {
		cfg, workers := configure(t, opts{maxWorkers: 1, slots: 1, adminKeys: keys})
		if r, err := startOn(t.Context(), cfg, testLogger(t), workers); err == nil {
			_ = r.Stop()
			t.Errorf("%s: the router started", name)
		} else if !strings.Contains(err.Error(), "LLM_ROUTER_ADMIN_KEY_FILE") {
			t.Errorf("%s: %v", name, err)
		}
	}
	cfg, workers := configure(t, opts{maxWorkers: 1, slots: 1})
	cfg.API.AdminKeyFile = filepath.Join(t.TempDir(), "missing")
	if r, err := startOn(t.Context(), cfg, testLogger(t), workers); err == nil {
		_ = r.Stop()
		t.Error("missing file: the router started")
	} else if !strings.Contains(err.Error(), "LLM_ROUTER_ADMIN_KEY_FILE") {
		t.Error(err)
	}
}

// TestCheckReadsAdminKeyFile: -check fails as startup would, without showing a
// key.
func TestCheckReadsAdminKeyFile(t *testing.T) {
	good, empty, comments, colon := "# proxy\nadmin-sesame\n", "", "# none yet\n\n", "good-key\nhas:colon\n"
	cfg, _ := configure(t, opts{maxWorkers: 1, slots: 1, adminKeys: &good})
	if err := Check(cfg); err != nil {
		t.Errorf("good: %v", err)
	}
	unreadable := filepath.Join(t.TempDir(), "unreadable")
	if err := os.WriteFile(unreadable, []byte(good), 0o000); err != nil {
		t.Fatal(err)
	}
	for name, keys := range map[string]*string{"empty": &empty, "comments": &comments, "colon": &colon, "missing": nil, "unreadable": nil} {
		cfg, _ := configure(t, opts{maxWorkers: 1, slots: 1, adminKeys: keys})
		switch name {
		case "missing":
			cfg.API.AdminKeyFile = filepath.Join(t.TempDir(), "missing")
		case "unreadable":
			if f, err := os.Open(unreadable); err == nil { //nolint:gosec // the test made it; readable only as root
				_ = f.Close()
				continue
			}
			cfg.API.AdminKeyFile = unreadable
		}
		err := Check(cfg)
		if err == nil || !strings.Contains(err.Error(), "LLM_ROUTER_ADMIN_KEY_FILE") {
			t.Errorf("%s: %v", name, err)
		} else if strings.Contains(err.Error(), "sesame") ||
			strings.Contains(err.Error(), "good-key") || strings.Contains(err.Error(), "has:colon") {
			t.Errorf("%s: the error shows a key: %v", name, err)
		}
	}
	cfg, _ = configure(t, opts{maxWorkers: 1, slots: 1})
	if err := Check(cfg); err != nil {
		t.Errorf("no key file: %v", err)
	}
}

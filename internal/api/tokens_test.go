package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bbockelm/htc-llm-router/internal/auth"
	"github.com/bbockelm/htc-llm-router/internal/config"
	"github.com/bbockelm/htc-llm-router/internal/fleet"
	"github.com/bbockelm/htc-llm-router/internal/sched"
	"github.com/bbockelm/htc-llm-router/internal/store"
)

type tokenEnv struct {
	t      *testing.T
	s      *Server
	api    http.Handler
	admin  *http.ServeMux
	mu     sync.Mutex
	leases []fleet.WarmLease
	ended  []string
	full   bool
}

func newTokenEnv(t *testing.T) *tokenEnv {
	t.Helper()
	cfg := loadFallbackConfig(t)
	cfg.API.DefaultUser = ""
	cfg.API.WarmMax = config.Duration(10 * time.Minute)
	cfg.Model("big").Aliases = []string{"large"}
	st, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "router.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	e := &tokenEnv{t: t, s: newFallbackEnv(t, cfg).s}
	e.s.Auth = auth.New(cfg.API, auth.NewTokens(st), nil)
	e.s.Auth.Require = true
	e.s.Warm = func(l fleet.WarmLease) (fleet.WarmLease, error) {
		e.mu.Lock()
		defer e.mu.Unlock()
		if e.full {
			return fleet.WarmLease{}, fleet.ErrTooManyLeases
		}
		if !l.Until.After(time.Now()) {
			return fleet.WarmLease{}, nil
		}
		l.Since = time.Now()
		e.leases = append(e.leases, l)
		return l, nil
	}
	e.s.EndToken = func(token string) {
		e.mu.Lock()
		defer e.mu.Unlock()
		e.ended = append(e.ended, token)
	}
	e.s.Leases = func() []fleet.WarmLease {
		e.mu.Lock()
		defer e.mu.Unlock()
		return append([]fleet.WarmLease(nil), e.leases...)
	}
	e.api = e.s.Handler()
	e.admin = http.NewServeMux()
	e.s.RegisterAdmin(e.admin)
	return e
}

func (e *tokenEnv) do(h http.Handler, method, path string, body any, headers ...string) *httptest.ResponseRecorder {
	e.t.Helper()
	var raw []byte
	if body != nil {
		raw, _ = json.Marshal(body)
	}
	// A request let through by mistake would wait for a worker that never comes.
	ctx, cancel := context.WithTimeout(e.t.Context(), 5*time.Second)
	defer cancel()
	r := httptest.NewRequestWithContext(ctx, method, path, bytes.NewReader(raw))
	if body != nil {
		r.Header.Set("Content-Type", "application/json")
	}
	for i := 0; i+1 < len(headers); i += 2 {
		r.Header.Add(headers[i], headers[i+1])
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

// create makes a token through the admin API and returns its secret.
func (e *tokenEnv) create(spec map[string]any) (string, map[string]any) {
	e.t.Helper()
	w := e.do(e.admin, http.MethodPost, "/admin/tokens", spec, "X-Forwarded-Email", "admin@example.org")
	if w.Code != http.StatusCreated {
		e.t.Fatalf("create %v: %d %s", spec, w.Code, w.Body)
	}
	var v struct {
		Secret string
		Token  map[string]any
	}
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
		e.t.Fatal(err)
	}
	return v.Secret, v.Token
}

func TestAdminTokens(t *testing.T) {
	e := newTokenEnv(t)
	secret, tok := e.create(map[string]any{"kind": "user", "user": "alice", "models": []string{"small"}, "note": "for a test"})
	if !strings.HasPrefix(secret, auth.Prefix) || tok["created_by"] != "admin@example.org" || tok["state"] != "active" {
		t.Errorf("created %s %v", secret, tok)
	}
	for _, bad := range []map[string]any{
		{"kind": "user"},
		{"kind": "user", "user": "a", "models": []string{"nonesuch"}},
		{"kind": "user", "user": "a", "extra": true},
	} {
		if w := e.do(e.admin, http.MethodPost, "/admin/tokens", bad); w.Code != http.StatusBadRequest {
			t.Errorf("%v: %d %s", bad, w.Code, w.Body)
		}
	}
	// Another site's page may not create tokens through an admin's browser.
	if w := e.do(e.admin, http.MethodPost, "/admin/tokens", map[string]any{"kind": "user", "user": "x"}, "Sec-Fetch-Site", "cross-site"); w.Code != http.StatusForbidden {
		t.Errorf("cross-site create: %d", w.Code)
	}

	w := e.do(e.admin, http.MethodGet, "/admin/tokens", nil)
	if w.Code != 200 || strings.Contains(w.Body.String(), secret) || strings.Contains(w.Body.String(), "hash") || !strings.Contains(w.Body.String(), `"alice"`) {
		t.Errorf("list: %d %s", w.Code, w.Body)
	}
	// The page reads the list again after a change: no cache may answer.
	if got := w.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("list: Cache-Control %q", got)
	}
	var list struct{ Tokens []map[string]any }
	if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil || len(list.Tokens) != 1 || list.Tokens[0]["id"] != tok["id"] || list.Tokens[0]["state"] != "active" {
		t.Errorf("list: %v %+v", err, list)
	}

	if w := e.do(e.api, http.MethodGet, "/v1/models", nil, "Authorization", "Bearer "+secret); w.Code != 200 ||
		!strings.Contains(w.Body.String(), `"small"`) || strings.Contains(w.Body.String(), `"big"`) {
		t.Errorf("models for a scoped token: %d %s", w.Code, w.Body)
	}
	w = e.do(e.admin, http.MethodDelete, "/admin/tokens/"+tok["id"].(string), nil, "X-Forwarded-User", "root")
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"revoked_by": "root"`) {
		t.Errorf("revoke: %d %s", w.Code, w.Body)
	}
	if w := e.do(e.api, http.MethodGet, "/v1/models", nil, "Authorization", "Bearer "+secret); w.Code != http.StatusUnauthorized {
		t.Errorf("revoked token: %d %s", w.Code, w.Body)
	}
	if w := e.do(e.admin, http.MethodDelete, "/admin/tokens/nonesuch", nil); w.Code != http.StatusNotFound {
		t.Errorf("revoke unknown: %d", w.Code)
	}
	if w := e.do(e.api, http.MethodGet, "/v1/models", nil); w.Code != http.StatusUnauthorized {
		t.Errorf("no token with tokens required: %d", w.Code)
	}
}

func TestTokenScopesRequests(t *testing.T) {
	e := newTokenEnv(t)
	secret, _ := e.create(map[string]any{"kind": "gateway", "gateway": "litellm", "models": []string{"small"}})
	chat := func(model string, headers ...string) *httptest.ResponseRecorder {
		return e.do(e.api, http.MethodPost, "/v1/chat/completions", map[string]any{"model": model, "max_tokens": 1,
			"messages": []map[string]string{{"role": "user", "content": "hi"}}}, append([]string{"Authorization", "Bearer " + secret}, headers...)...)
	}
	if w := chat("big", "X-HTC-User", "alice"); w.Code != http.StatusForbidden {
		t.Errorf("a model out of scope: %d %s", w.Code, w.Body)
	}
	if w := chat("small"); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "no user") {
		t.Errorf("a gateway that names nobody: %d %s", w.Code, w.Body)
	}

	user, _ := e.create(map[string]any{"kind": "user", "user": "alice"})
	w := e.do(e.api, http.MethodPost, "/v1/messages", map[string]any{"model": "small"}, "Authorization", "Bearer "+user, "X-HTC-User", "bob")
	if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), `"type":"error"`) {
		t.Errorf("a user token naming someone else: %d %s", w.Code, w.Body)
	}
}

func TestWarm(t *testing.T) {
	e := newTokenEnv(t)
	plain, _ := e.create(map[string]any{"kind": "user", "user": "alice"})
	warmer, tok := e.create(map[string]any{"kind": "gateway", "gateway": "litellm", "warm": []string{"big"}})
	warm := func(secret, model string, body any, headers ...string) *httptest.ResponseRecorder {
		return e.do(e.api, http.MethodPost, "/v1/models/"+model+"/warm", body, append([]string{"Authorization", "Bearer " + secret}, headers...)...)
	}
	if w := warm(plain, "big", nil); w.Code != http.StatusForbidden {
		t.Errorf("a token that may not warm: %d %s", w.Code, w.Body)
	}
	if w := warm(warmer, "small", nil, "X-HTC-User", "bob"); w.Code != http.StatusForbidden {
		t.Errorf("a model out of warm scope: %d %s", w.Code, w.Body)
	}
	if w := warm(warmer, "nonesuch", nil, "X-HTC-User", "bob"); w.Code != http.StatusNotFound {
		t.Errorf("no such model: %d", w.Code)
	}
	if w := warm(warmer, "big", map[string]any{"seconds": -1}, "X-HTC-User", "bob"); w.Code != http.StatusBadRequest {
		t.Errorf("negative seconds: %d", w.Code)
	}
	if w := warm(warmer, "big", nil); w.Code != http.StatusBadRequest {
		t.Errorf("nobody named: %d", w.Code)
	}

	w := warm(warmer, "big", map[string]any{"seconds": 3600}, "X-HTC-User", "bob")
	var v warmResponse
	if err := json.Unmarshal(w.Body.Bytes(), &v); w.Code != 200 || err != nil {
		t.Fatalf("warm: %d %s", w.Code, w.Body)
	}
	if v.Model != "big" || v.User != "bob" || v.Gateway != "litellm" || v.Seconds != 600 || v.Availability.State != "cold" {
		t.Errorf("response %+v, want bob's lease of the most, 600 s", v)
	}
	ls := e.s.Leases()
	if len(ls) != 1 || ls[0].User != "bob" || ls[0].Gateway != "litellm" || ls[0].Token != tok["id"] || ls[0].Model != "big" || !ls[0].Vouched {
		t.Errorf("leases %+v", ls)
	}
	if w := e.do(e.admin, http.MethodGet, "/admin/leases", nil); w.Code != 200 || !strings.Contains(w.Body.String(), `"bob"`) {
		t.Errorf("admin leases: %d %s", w.Code, w.Body)
	}
	if w := warm(warmer, "large", map[string]any{"seconds": 30}, "X-HTC-User", "bob"); w.Code != 200 || !strings.Contains(w.Body.String(), `"seconds": 30`) {
		t.Errorf("by alias, 30 s: %d %s", w.Code, w.Body)
	}
}

// TestFallbacksInScope: a request falls back only to models its token may use.
func TestFallbacksInScope(t *testing.T) {
	e := newTokenEnv(t)
	for _, x := range []struct {
		models []string
		want   int
	}{{[]string{"*"}, 2}, {[]string{"big", "small"}, 1}, {[]string{"big"}, 0}} {
		secret, _ := e.create(map[string]any{"kind": "user", "user": "alice", "models": x.models})
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/chat/completions", nil)
		r.Header.Set("Authorization", "Bearer "+secret)
		c, err := e.s.Auth.Identify(r)
		if err != nil {
			t.Fatal(err)
		}
		call := newCall(e.s, config.APIChat, c, sched.Interactive, e.s.Config.Model("big"), false, body{})
		if call.req.User != "alice" || len(call.req.Fallbacks) != x.want {
			t.Errorf("%v: user %q, fallbacks %+v, want %d", x.models, call.req.User, call.req.Fallbacks, x.want)
		}
	}
}

// TestRequestCarriesGateway: the scheduler learns which gateway vouched for
// the user.
func TestRequestCarriesGateway(t *testing.T) {
	e := newTokenEnv(t)
	secret, _ := e.create(map[string]any{"kind": "gateway", "gateway": "litellm-chtc"})
	r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/chat/completions", nil)
	r.Header.Set("Authorization", "Bearer "+secret)
	r.Header.Set("X-HTC-User", "erin")
	c, err := e.s.Auth.Identify(r)
	if err != nil {
		t.Fatal(err)
	}
	call := newCall(e.s, config.APIChat, c, sched.Interactive, e.s.Config.Model("big"), false, body{})
	if call.req.User != "erin" || call.req.Gateway != "litellm-chtc" || !call.req.Vouched {
		t.Errorf("request user %q gateway %q vouched %v", call.req.User, call.req.Gateway, call.req.Vouched)
	}
	// An anonymous caller names itself.
	anon := newCall(e.s, config.APIChat, auth.Caller{Kind: auth.Anonymous, User: "erin"}, sched.Interactive, e.s.Config.Model("big"), false, body{})
	if anon.req.User != "erin" || anon.req.Vouched {
		t.Errorf("anonymous request user %q vouched %v", anon.req.User, anon.req.Vouched)
	}
}

// TestWarmSaysStarting: a lease that will make the scaler submit a worker
// answers starting, not cold, though the scaler has not run yet.
func TestWarmSaysStarting(t *testing.T) {
	e := newTokenEnv(t)
	secret, _ := e.create(map[string]any{"kind": "user", "user": "alice", "warm": []string{"*"}})
	for _, x := range []struct {
		willStart bool
		seconds   float64
		want      string
	}{{true, 60, "starting"}, {false, 60, "cold"}, {true, 0, "cold"}} {
		e.s.WillStart = func(string, config.Access) bool { return x.willStart }
		w := e.do(e.api, http.MethodPost, "/v1/models/big/warm", map[string]any{"seconds": x.seconds}, "Authorization", "Bearer "+secret)
		var v warmResponse
		if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil || v.Availability.State != x.want {
			t.Errorf("will start %v, %v s: %d %s, want %s", x.willStart, x.seconds, w.Code, w.Body, x.want)
		}
	}
}

// TestAdminTokenChecks: lists come back as lists, empty scopes are refused,
// and the proxy's user is preferred to its email.
func TestAdminTokenChecks(t *testing.T) {
	e := newTokenEnv(t)
	w := e.do(e.admin, http.MethodPost, "/admin/tokens", map[string]any{"kind": "user", "user": "alice"},
		"X-Forwarded-Email", "alice@example.org", "X-Forwarded-User", "sub-123")
	if w.Code != http.StatusCreated || !strings.Contains(w.Body.String(), `"created_by": "sub-123"`) || !strings.Contains(w.Body.String(), `"warm": []`) {
		t.Errorf("created by: %d %s", w.Code, w.Body)
	}
	if w := e.do(e.admin, http.MethodGet, "/admin/tokens", nil); !strings.Contains(w.Body.String(), `"warm": []`) || strings.Contains(w.Body.String(), "null") {
		t.Errorf("a token without warm scope: %s", w.Body)
	}
	for _, bad := range []map[string]any{
		{"kind": "user", "user": "a", "models": []string{}},
		{"kind": "user", "user": "a", "models": []string{"small"}, "warm": []string{"big"}},
		{"kind": "user", "user": "a", "models": []string{"small"}, "warm": []string{"*"}},
		{"kind": "gateway", "gateway": "key-file"},
		{"kind": "user", "user": " alice"},
		{"kind": "user", "user": "a", "expires_in": int64(1) << 62},
	} {
		if w := e.do(e.admin, http.MethodPost, "/admin/tokens", bad); w.Code != http.StatusBadRequest {
			t.Errorf("%v: %d %s", bad, w.Code, w.Body)
		}
	}
	r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/admin/tokens", strings.NewReader(`{"kind": "user", "user": "a"} {"kind": "user", "user": "b"}`))
	r.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	e.admin.ServeHTTP(rec, r)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("trailing data: %d %s", rec.Code, rec.Body)
	}
}

// TestWarmLeaseBounds: a full lease table answers 429, a lease ends with its
// token, and revoking a token ends its leases.
func TestWarmLeaseBounds(t *testing.T) {
	e := newTokenEnv(t)
	secret, tok := e.create(map[string]any{"kind": "user", "user": "alice", "warm": []string{"*"}, "expires_in": 30})
	warm := func() *httptest.ResponseRecorder {
		return e.do(e.api, http.MethodPost, "/v1/models/big/warm", map[string]any{"seconds": 600}, "Authorization", "Bearer "+secret)
	}
	w := warm()
	var v warmResponse
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil || v.Seconds > 30 || v.Seconds < 29 {
		t.Errorf("a lease past its token's expiry: %d %s", w.Code, w.Body)
	}
	e.full = true
	if w := warm(); w.Code != http.StatusTooManyRequests {
		t.Errorf("full: %d %s", w.Code, w.Body)
	}
	e.do(e.admin, http.MethodDelete, "/admin/tokens/"+tok["id"].(string), nil)
	if len(e.ended) != 1 || e.ended[0] != tok["id"] {
		t.Errorf("revoking ended the leases of %v", e.ended)
	}
}

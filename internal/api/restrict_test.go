package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/bbockelm/htc-llm-router/internal/auth"
	"github.com/bbockelm/htc-llm-router/internal/config"
	"github.com/bbockelm/htc-llm-router/internal/fakeengine"
	"github.com/bbockelm/htc-llm-router/internal/fleet"
	"github.com/bbockelm/htc-llm-router/internal/perf"
	"github.com/bbockelm/htc-llm-router/internal/sched"
	"github.com/bbockelm/htc-llm-router/internal/store"
)

// mixed runs on lab, which allows alice and the gateway lab-gw, and on d.
// closed runs only on lab and falls back to open; sealed runs only on lab and
// has no fallback.
const restrictedConfig = `
LLM_ROUTER_WORKER_LISTEN = :1
LLM_ROUTER_WORKER_ADVERTISE = h:1
LLM_ROUTER_WORKER_BINARIES = linux/arm64=/w
LLM_ROUTER_STATE_DIR = /s
LLM_ROUTER_MODELS = mixed closed sealed open
LLM_MODEL_mixed_DEPLOYMENTS = lab d
LLM_MODEL_closed_DEPLOYMENTS = lab
LLM_MODEL_closed_FALLBACK = open
LLM_MODEL_sealed_DEPLOYMENTS = lab
LLM_MODEL_open_DEPLOYMENTS = d
LLM_DEPLOYMENT_lab_ALLOWED_USERS = alice
LLM_DEPLOYMENT_lab_ALLOWED_GATEWAYS = lab-gw
LLM_DEPLOYMENT_lab_ENGINE_COMMAND = x
LLM_DEPLOYMENT_d_ENGINE_COMMAND = x
LLM_DEPLOYMENT_lab_SLOTS = 1
`

type restrictEnv struct {
	*fbEnv
	tokens *auth.Tokens
	// secret is presented with every request, if set.
	secret string
	leases []fleet.WarmLease
}

// restrictedEnv has a worker on lab for each model that runs there, and one
// on d for open. With keyFile, LLM_ROUTER_API_KEY_FILE holds "key" and the
// front end presents it; without, callers without a token are anonymous.
func restrictedEnv(t *testing.T, keyFile bool) *restrictEnv {
	t.Helper()
	f := filepath.Join(t.TempDir(), "condor_config")
	if err := os.WriteFile(f, []byte(restrictedConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(config.Options{File: f})
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "router.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	e := &restrictEnv{fbEnv: newFallbackEnv(t, cfg), tokens: auth.NewTokens(st)}
	var keys []string
	if keyFile {
		keys = []string{"key"}
		e.secret = "key"
	}
	e.s.Auth = auth.New(cfg.API, e.tokens, keys)
	e.s.Warm = func(l fleet.WarmLease) (fleet.WarmLease, error) {
		l.Since = time.Now()
		e.leases = append(e.leases, l)
		return l, nil
	}
	add := func(m, dep string) {
		e.sched.AddWorker(&sched.Worker{ID: m + "-" + dep, Key: perf.Key{Hardware: "h", Model: m, Deployment: dep}, Slots: 1, KVBlocks: 100,
			Transport: engine{&fakeengine.Engine{PrefillTPS: 1e6, DecodeTPS: 1000, Slots: 1}}})
	}
	for _, m := range []string{"mixed", "closed", "sealed"} {
		add(m, "lab")
	}
	add("open", "d")
	return e
}

// token makes an API token that may use and warm every model, and presents it
// from then on.
func (e *restrictEnv) token(kind auth.Kind, name string) {
	e.t.Helper()
	spec := auth.Spec{Kind: kind, Warm: []string{"*"}}
	if kind == auth.User {
		spec.User = name
	} else {
		spec.Gateway = name
	}
	secret, _, err := e.tokens.Create(e.t.Context(), e.s.Config, spec, "test")
	if err != nil {
		e.t.Fatal(err)
	}
	e.secret = secret
}

// do sends a request naming user, if not empty, in the user header.
func (e *restrictEnv) do(method, path, user, priority string, body any) *httptest.ResponseRecorder {
	var raw []byte
	if body != nil {
		raw, _ = json.Marshal(body)
	}
	r := httptest.NewRequestWithContext(e.t.Context(), method, path, bytes.NewReader(raw))
	if user != "" {
		r.Header.Set("X-HTC-User", user)
	}
	if priority != "" {
		r.Header.Set("X-HTC-Priority", priority)
	}
	if e.secret != "" {
		r.Header.Set("Authorization", "Bearer "+e.secret)
	}
	w := httptest.NewRecorder()
	e.s.Handler().ServeHTTP(w, r)
	return w
}

func chatFor(model string) map[string]any {
	return map[string]any{"model": model, "max_tokens": 8, "messages": []map[string]string{{"role": "user", "content": "hi"}}}
}

func forbidden(t *testing.T, w *httptest.ResponseRecorder) bool {
	t.Helper()
	var v struct{ Error struct{ Type string } }
	return w.Code == http.StatusForbidden && json.Unmarshal(w.Body.Bytes(), &v) == nil && v.Error.Type == "permission_error"
}

// A model whose every deployment is restricted to others, with no fallback
// the caller may use, refuses at once. A user the caller names itself, with
// no key from the key file, is no one's.
func TestAllRestrictedRefuses(t *testing.T) {
	e := restrictedEnv(t, true)
	if w := e.do(http.MethodPost, "/v1/chat/completions", "bob", "", chatFor("sealed")); !forbidden(t, w) {
		t.Fatalf("bob: %d %s", w.Code, w.Body)
	}
	if w := e.do(http.MethodPost, "/v1/chat/completions", "alice", "", chatFor("sealed")); w.Code != http.StatusOK {
		t.Fatalf("alice: %d %s", w.Code, w.Body)
	}
	anon := restrictedEnv(t, false)
	if w := anon.do(http.MethodPost, "/v1/chat/completions", "alice", "", chatFor("sealed")); !forbidden(t, w) {
		t.Fatalf("alice, unvouched: %d %s", w.Code, w.Body)
	}
}

// A request for a model closed to the caller goes to a fallback it may use at
// once; one that may not fall back is refused.
func TestClosedModelFallsBack(t *testing.T) {
	e := restrictedEnv(t, true)
	w := e.do(http.MethodPost, "/v1/chat/completions", "bob", "", chatFor("closed"))
	var v struct{ Model string }
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &v) != nil || v.Model != "open" {
		t.Fatalf("bob: %d %s", w.Code, w.Body)
	}
	if w := e.do(http.MethodPost, "/v1/chat/completions", "bob", "batch", chatFor("closed")); !forbidden(t, w) {
		t.Fatalf("bob, batch: %d %s", w.Code, w.Body)
	}
	if w := e.do(http.MethodPost, "/v1/chat/completions", "alice", "", chatFor("closed")); w.Code != http.StatusOK ||
		json.Unmarshal(w.Body.Bytes(), &v) != nil || v.Model != "closed" {
		t.Fatalf("alice: %d %s", w.Code, w.Body)
	}
}

// /v1/models lists the models the caller may use and counts the workers it
// may use; a model it may not use is not found.
func TestModelsShowWhatTheCallerMayUse(t *testing.T) {
	for _, c := range []struct {
		user    string
		vouched bool
		models  []string
		mixed   int
	}{
		{"bob", true, []string{"mixed", "open"}, 0},
		{"alice", true, []string{"mixed", "closed", "sealed", "open"}, 1},
		{"alice", false, []string{"mixed", "open"}, 0},
	} {
		e := restrictedEnv(t, c.vouched)
		var v struct {
			Data []struct {
				ID           string
				Availability availability
			}
		}
		w := e.do(http.MethodGet, "/v1/models", c.user, "", nil)
		if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
			t.Fatalf("%s: %v %s", c.user, err, w.Body)
		}
		var ids []string
		for _, m := range v.Data {
			ids = append(ids, m.ID)
			if m.ID == "mixed" && m.Availability.Workers != c.mixed {
				t.Errorf("%s, vouched %v, sees %d workers of mixed", c.user, c.vouched, m.Availability.Workers)
			}
		}
		if !slices.Equal(ids, c.models) {
			t.Errorf("%s, vouched %v: models %v, want %v", c.user, c.vouched, ids, c.models)
		}
		want := http.StatusNotFound
		if slices.Contains(c.models, "sealed") {
			want = http.StatusOK
		}
		if w := e.do(http.MethodGet, "/v1/models/sealed", c.user, "", nil); w.Code != want {
			t.Errorf("%s, vouched %v: /v1/models/sealed: %d", c.user, c.vouched, w.Code)
		}
	}
}

// An API token vouches for its caller: a user token for its user, a gateway
// token for its gateway and the user its front end names. A caller without
// one names itself and matches no allowed user.
func TestTokensMatchAllowedLists(t *testing.T) {
	for _, c := range []struct {
		name    string
		kind    auth.Kind
		token   string
		user    string
		keyFile bool
		mayUse  bool
	}{
		{name: "alice's user token", kind: auth.User, token: "alice", mayUse: true},
		{name: "bob's user token", kind: auth.User, token: "bob"},
		{name: "the lab's gateway, for bob", kind: auth.Gateway, token: "lab-gw", user: "bob", mayUse: true},
		{name: "another gateway, for alice", kind: auth.Gateway, token: "other-gw", user: "alice", mayUse: true},
		{name: "another gateway, for bob", kind: auth.Gateway, token: "other-gw", user: "bob"},
		{name: "the key file, for alice", keyFile: true, user: "alice", mayUse: true},
		{name: "the key file, for bob", keyFile: true, user: "bob"},
		{name: "anonymous, naming alice", user: "alice"},
		{name: "anonymous, naming the lab's gateway", user: "lab-gw"},
	} {
		e := restrictedEnv(t, c.keyFile)
		if c.token != "" {
			e.token(c.kind, c.token)
		}
		w := e.do(http.MethodPost, "/v1/chat/completions", c.user, "", chatFor("sealed"))
		if c.mayUse && w.Code != http.StatusOK || !c.mayUse && !forbidden(t, w) {
			t.Errorf("%s: %d %s", c.name, w.Code, w.Body)
		}
	}
}

// Warming a model whose deployments are all closed to the caller is refused
// as /v1/models/<id> is, with 404; warming one it may use counts only the
// workers it may use, and the lease carries what the scaler needs to start
// only those.
func TestWarmRestricted(t *testing.T) {
	e := restrictedEnv(t, false)
	e.token(auth.User, "bob")
	for _, m := range []string{"sealed", "closed"} {
		if w := e.do(http.MethodPost, "/v1/models/"+m+"/warm", "", "", nil); w.Code != http.StatusNotFound {
			t.Errorf("bob warms %s: %d %s", m, w.Code, w.Body)
		}
	}
	var v warmResponse
	w := e.do(http.MethodPost, "/v1/models/mixed/warm", "", "", nil)
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &v) != nil || v.Availability.Workers != 0 {
		t.Errorf("bob warms mixed: %d %s", w.Code, w.Body)
	}
	if len(e.leases) != 1 || e.leases[0].User != "bob" || !e.leases[0].Vouched {
		t.Errorf("leases %+v", e.leases)
	}

	e.token(auth.User, "alice")
	w = e.do(http.MethodPost, "/v1/models/sealed/warm", "", "", nil)
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &v) != nil || v.Availability.Workers != 1 {
		t.Errorf("alice warms sealed: %d %s", w.Code, w.Body)
	}

	e.token(auth.Gateway, "lab-gw")
	w = e.do(http.MethodPost, "/v1/models/sealed/warm", "bob", "", nil)
	if w.Code != http.StatusOK || len(e.leases) != 3 || e.leases[2].Gateway != "lab-gw" || e.leases[2].User != "bob" {
		t.Errorf("lab-gw warms sealed for bob: %d %s %+v", w.Code, w.Body, e.leases)
	}
}

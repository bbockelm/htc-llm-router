package auth

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bbockelm/htc-llm-router/internal/config"
	"github.com/bbockelm/htc-llm-router/internal/store"
)

const testConfig = `
LLM_ROUTER_WORKER_LISTEN = :1
LLM_ROUTER_WORKER_ADVERTISE = h:1
LLM_ROUTER_WORKER_BINARIES = linux/arm64=/w
LLM_ROUTER_STATE_DIR = /s
LLM_ROUTER_USER_HEADERS = X-HTC-User X-OpenWebUI-User-Email
LLM_ROUTER_MODELS = big small
LLM_MODEL_big_ALIASES = large
LLM_MODEL_big_DEPLOYMENTS = d
LLM_MODEL_small_DEPLOYMENTS = d
LLM_DEPLOYMENT_d_ENGINE_COMMAND = x
`

func testEnv(t *testing.T) (*config.Config, *Tokens, *time.Time) {
	t.Helper()
	dir := t.TempDir()
	f := filepath.Join(dir, "condor_config")
	if err := os.WriteFile(f, []byte(testConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(config.Options{File: f})
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(t.Context(), filepath.Join(dir, "router.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	tk := NewTokens(st)
	tk.now = func() time.Time { return now }
	return cfg, tk, &now
}

func create(t *testing.T, cfg *config.Config, tk *Tokens, s Spec) (string, store.Token) {
	t.Helper()
	secret, tok, err := tk.Create(t.Context(), cfg, s, "admin@example.org")
	if err != nil {
		t.Fatal(err)
	}
	return secret, tok
}

func TestCreateVerifyRevokeExpire(t *testing.T) {
	cfg, tk, now := testEnv(t)
	secret, tok := create(t, cfg, tk, Spec{Kind: User, User: "alice", ExpiresIn: 3600})
	if !strings.HasPrefix(secret, Prefix) || len(secret) < len(Prefix)+20 {
		t.Errorf("secret %q", secret)
	}
	if !slices.Equal(tok.Models, []string{"*"}) || len(tok.Warm) != 0 || tok.CreatedBy != "admin@example.org" {
		t.Errorf("defaults: %+v", tok)
	}
	got, err := tk.Verify(t.Context(), secret)
	if err != nil || got.ID != tok.ID || got.User != "alice" {
		t.Fatalf("verify: %+v %v", got, err)
	}
	if _, err := tk.Verify(t.Context(), secret+"x"); !errors.Is(err, ErrInvalid) {
		t.Errorf("a wrong secret: %v", err)
	}

	// The last use is kept until saved, and listed before.
	ts, err := tk.List(t.Context())
	if err != nil || len(ts) != 1 || !ts[0].LastUsed.Equal(*now) {
		t.Fatalf("list: %+v %v", ts, err)
	}
	if err := tk.Save(t.Context()); err != nil {
		t.Fatal(err)
	}
	if saved, _, _ := tk.store.Token(t.Context(), tok.ID); !saved.LastUsed.Equal(*now) {
		t.Errorf("last use saved as %v", saved.LastUsed)
	}

	*now = now.Add(time.Hour)
	if _, err := tk.Verify(t.Context(), secret); !errors.Is(err, ErrInvalid) {
		t.Errorf("expired: %v", err)
	}
	if s := tk.State(tok); s != "expired" {
		t.Errorf("state %s", s)
	}

	secret2, tok2 := create(t, cfg, tk, Spec{Kind: Gateway, Gateway: "litellm-chtc"})
	revoked, err := tk.Revoke(t.Context(), tok2.ID, "root")
	if err != nil || revoked.RevokedBy != "root" || tk.State(revoked) != "revoked" {
		t.Fatalf("revoke: %+v %v", revoked, err)
	}
	if _, err := tk.Verify(t.Context(), secret2); !errors.Is(err, ErrInvalid) {
		t.Errorf("revoked: %v", err)
	}
	// Revoking again keeps the first record.
	if again, err := tk.Revoke(t.Context(), tok2.ID, "someone else"); err != nil || again.RevokedBy != "root" {
		t.Errorf("revoked twice: %+v %v", again, err)
	}
	if _, err := tk.Revoke(t.Context(), "nonesuch", ""); !errors.Is(err, ErrNotFound) {
		t.Errorf("revoke unknown: %v", err)
	}
}

func TestSpecChecks(t *testing.T) {
	cfg, tk, now := testEnv(t)
	for _, s := range []Spec{
		{Kind: "root", User: "a"},
		{Kind: User},
		{Kind: User, User: "a", Gateway: "g"},
		{Kind: Gateway, Gateway: "has space"},
		{Kind: Gateway, Gateway: "g", User: "a"},
		{Kind: User, User: "a\nb"},
		{Kind: User, User: "a", Models: []string{"nonesuch"}},
		{Kind: User, User: "a", Warm: []string{"nonesuch"}},
		{Kind: User, User: "a", ExpiresIn: -1},
		{Kind: User, User: "a", ExpiresIn: 5, ExpiresAt: now.Add(time.Hour)},
		{Kind: User, User: "a", ExpiresAt: now.Add(-time.Hour)},
		{Kind: User, User: "a", ExpiresIn: maxExpiresIn + 1},
		{Kind: User, User: "a", Models: []string{}},
		{Kind: User, User: "a", Models: []string{"small"}, Warm: []string{"big"}},
		{Kind: User, User: "a", Models: []string{"small"}, Warm: []string{"*"}},
		{Kind: User, User: "alice "},
		{Kind: Gateway, Gateway: "key-file"},
		{Kind: Gateway, Gateway: "KEY-FILE"},
	} {
		var se *SpecError
		if _, _, err := tk.Create(t.Context(), cfg, s, ""); !errors.As(err, &se) {
			t.Errorf("%+v: %v", s, err)
		}
	}
	if _, tok := create(t, cfg, tk, Spec{Kind: User, User: "a", Models: []string{"small", "large", "small"}, Warm: []string{"big"}}); !slices.Equal(tok.Models, []string{"large", "small"}) {
		t.Errorf("models %v", tok.Models)
	}
	create(t, cfg, tk, Spec{Kind: User, User: "a", Warm: []string{"*"}})
	// Stored and read back, lists are never nil.
	ts, err := tk.List(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, tok := range ts {
		if tok.Models == nil || tok.Warm == nil {
			t.Errorf("nil list in %+v", tok)
		}
	}
	if err := tk.store.PutToken(t.Context(), store.Token{ID: "nils", Kind: "user", User: "z", Hash: []byte("h")}); err != nil {
		t.Fatal(err)
	}
	if tok, _, _ := tk.store.Token(t.Context(), "nils"); tok.Models == nil || tok.Warm == nil {
		t.Errorf("nil lists read back as %+v", tok)
	}
}

func TestScopes(t *testing.T) {
	cfg, _, _ := testEnv(t)
	big, small := cfg.Model("big"), cfg.Model("small")
	for _, x := range []struct {
		c                       Caller
		useBig, useSmall, warmB bool
	}{
		{Caller{Kind: User, models: []string{"*"}}, true, true, false},
		{Caller{Kind: User, models: []string{"large"}, warm: []string{"big"}}, true, false, true},
		{Caller{Kind: Gateway, models: []string{"small"}, warm: []string{"*"}}, false, true, false},
		{Caller{Kind: Gateway, models: []string{"*"}, warm: []string{"large"}}, true, true, true},
		{Caller{Kind: KeyFile}, true, true, false},
		{Caller{Kind: Anonymous}, true, true, false},
	} {
		if x.c.MayUse(big) != x.useBig || x.c.MayUse(small) != x.useSmall || x.c.MayWarm(big) != x.warmB {
			t.Errorf("%+v: big %v small %v warm %v", x.c, x.c.MayUse(big), x.c.MayUse(small), x.c.MayWarm(big))
		}
	}
}

func TestIdentify(t *testing.T) {
	cfg, tk, now := testEnv(t)
	user, _ := create(t, cfg, tk, Spec{Kind: User, User: "alice"})
	gw, gwTok := create(t, cfg, tk, Spec{Kind: Gateway, Gateway: "litellm-chtc", Models: []string{"small"}})
	expiring, _ := create(t, cfg, tk, Spec{Kind: User, User: "bob", ExpiresIn: 60})
	revoked, revTok := create(t, cfg, tk, Spec{Kind: User, User: "carol"})
	if _, err := tk.Revoke(t.Context(), revTok.ID, ""); err != nil {
		t.Fatal(err)
	}
	*now = now.Add(time.Minute)

	type want struct {
		status        int
		kind          Kind
		user, gateway string
	}
	for _, x := range []struct {
		name    string
		a       *Authenticator
		key     string
		headers map[string][]string
		want    want
	}{
		{"open, nothing", &Authenticator{Tokens: tk}, "", nil, want{0, Anonymous, "", ""}},
		{"open, a placeholder key", &Authenticator{Tokens: tk}, "sk-anything", map[string][]string{"X-Htc-User": {"dave"}}, want{0, Anonymous, "dave", ""}},
		{"open, default user", &Authenticator{Tokens: tk, DefaultUser: "nobody"}, "", nil, want{0, Anonymous, "nobody", ""}},
		{"required, nothing", &Authenticator{Tokens: tk, Require: true}, "", nil, want{401, "", "", ""}},
		{"required, a placeholder", &Authenticator{Tokens: tk, Require: true}, "sk-anything", nil, want{401, "", "", ""}},
		{"keys, no key", &Authenticator{Tokens: tk, Keys: []string{"sesame"}}, "", nil, want{401, "", "", ""}},
		{"keys, wrong key", &Authenticator{Tokens: tk, Keys: []string{"sesame"}}, "open", nil, want{401, "", "", ""}},
		{"key file", &Authenticator{Tokens: tk, Keys: []string{"sesame"}}, "sesame", map[string][]string{"X-Htc-User": {"dave"}}, want{0, KeyFile, "dave", KeyFileGateway}},
		{"user token", &Authenticator{Tokens: tk, Require: true}, user, nil, want{0, User, "alice", ""}},
		{"user token, its own name", &Authenticator{Tokens: tk, Require: true}, user, map[string][]string{"X-Htc-User": {"alice"}}, want{0, User, "alice", ""}},
		{"user token, another name", &Authenticator{Tokens: tk, Require: true}, user, map[string][]string{"X-Htc-User": {"mallory"}}, want{403, "", "", ""}},
		{"user token, another name in a later header", &Authenticator{Tokens: tk, Require: true}, user, map[string][]string{"X-Openwebui-User-Email": {"mallory"}}, want{403, "", "", ""}},
		{"user token, default user ignored", &Authenticator{Tokens: tk, DefaultUser: "nobody"}, user, nil, want{0, User, "alice", ""}},
		{"gateway token", &Authenticator{Tokens: tk, Require: true}, gw, map[string][]string{"X-Htc-User": {"erin"}}, want{0, Gateway, "erin", "litellm-chtc"}},
		{"gateway token, second header", &Authenticator{Tokens: tk, Require: true}, gw, map[string][]string{"X-Openwebui-User-Email": {"erin@x"}}, want{0, Gateway, "erin@x", "litellm-chtc"}},
		{"gateway token, no user", &Authenticator{Tokens: tk, Require: true}, gw, nil, want{0, Gateway, "", "litellm-chtc"}},
		{"gateway token, two users", &Authenticator{Tokens: tk, Require: true}, gw, map[string][]string{"X-Htc-User": {"erin", "mallory"}}, want{400, "", "", ""}},
		{"expired token, even when open", &Authenticator{Tokens: tk}, expiring, nil, want{401, "", "", ""}},
		{"revoked token, even when open", &Authenticator{Tokens: tk}, revoked, nil, want{401, "", "", ""}},
		{"unknown token, even when open", &Authenticator{Tokens: tk}, Prefix + "NOTATOKEN", nil, want{401, "", "", ""}},
	} {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/models", nil)
		if x.key != "" {
			r.Header.Set("Authorization", "Bearer "+x.key)
		}
		for h, vs := range x.headers {
			for _, v := range vs {
				r.Header.Add(h, v)
			}
		}
		x.a.UserHeaders = cfg.API.UserHeaders
		c, err := x.a.Identify(r)
		var ae *Error
		switch {
		case x.want.status != 0:
			if !errors.As(err, &ae) || ae.Status != x.want.status {
				t.Errorf("%s: %+v %v, want status %d", x.name, c, err, x.want.status)
			}
		case err != nil:
			t.Errorf("%s: %v", x.name, err)
		case c.Kind != x.want.kind || c.User != x.want.user || c.Gateway != x.want.gateway:
			t.Errorf("%s: %+v, want %+v", x.name, c, x.want)
		}
	}

	// The scheme is case-insensitive; others are not bearer tokens.
	for scheme, ok := range map[string]bool{"Bearer": true, "bearer": true, "BEARER": true, "Basic": false} {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil)
		r.Header.Set("Authorization", scheme+" "+user)
		c, err := (&Authenticator{Tokens: tk, Require: true}).Identify(r)
		if got := err == nil && c.User == "alice"; got != ok {
			t.Errorf("scheme %s: %+v %v", scheme, c, err)
		}
	}

	// The X-Api-Key header works too, and the caller carries the scopes.
	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil)
	r.Header.Set("X-Api-Key", gw)
	c, err := (&Authenticator{Tokens: tk, Require: true}).Identify(r)
	if err != nil || c.Token != gwTok.ID || c.MayUse(cfg.Model("big")) || !c.MayUse(cfg.Model("small")) {
		t.Errorf("X-Api-Key: %+v %v", c, err)
	}
}

// TestVerifyCache: a verified token is remembered for a few seconds, not past
// its expiry, and not past a revoke, even one that raced a lookup.
func TestVerifyCache(t *testing.T) {
	cfg, tk, now := testEnv(t)
	secret, _ := create(t, cfg, tk, Spec{Kind: User, User: "alice", ExpiresIn: 4})
	other, otherTok := create(t, cfg, tk, Spec{Kind: User, User: "bob"})
	for _, s := range []string{secret, other} {
		if _, err := tk.Verify(t.Context(), s); err != nil {
			t.Fatal(err)
		}
	}
	// With the database gone, the cache answers.
	if err := tk.store.Close(); err != nil {
		t.Fatal(err)
	}
	*now = now.Add(cacheFor - time.Second)
	if got, err := tk.Verify(t.Context(), other); err != nil || got.ID != otherTok.ID {
		t.Fatalf("cached: %+v %v", got, err)
	}
	if _, err := tk.Verify(t.Context(), secret); !errors.Is(err, ErrInvalid) {
		t.Errorf("expired while cached: %v", err)
	}
	*now = now.Add(time.Second)
	if _, err := tk.Verify(t.Context(), other); err == nil || errors.Is(err, ErrInvalid) {
		t.Errorf("after the cache time, the database is asked: %v", err)
	}
}

// TestRevokeBeatsCache: a revoke here refuses the token at once, even if a
// lookup that began before it put the token back in the cache.
func TestRevokeBeatsCache(t *testing.T) {
	cfg, tk, now := testEnv(t)
	secret, tok := create(t, cfg, tk, Spec{Kind: User, User: "alice"})
	if _, err := tk.Verify(t.Context(), secret); err != nil {
		t.Fatal(err)
	}
	if _, err := tk.Revoke(t.Context(), tok.ID, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := tk.Verify(t.Context(), secret); !errors.Is(err, ErrInvalid) {
		t.Errorf("revoked: %v", err)
	}
	tk.mu.Lock()
	tk.cache[string(hash(secret))] = cached{tok, *now}
	tk.mu.Unlock()
	if _, err := tk.Verify(t.Context(), secret); !errors.Is(err, ErrInvalid) {
		t.Errorf("revoked, but cached by a racing lookup: %v", err)
	}
}

// Only a token or a key vouches for a caller; a caller of no known kind, such
// as the zero Caller, does not.
func TestVouched(t *testing.T) {
	for _, c := range []struct {
		kind Kind
		want bool
	}{{User, true}, {Gateway, true}, {KeyFile, true}, {Anonymous, false}, {"", false}, {"other", false}} {
		if got := (Caller{Kind: c.kind, User: "alice"}).Vouched(); got != c.want {
			t.Errorf("%q: %v", c.kind, got)
		}
	}
	m := &config.Model{Deployments: []*config.Deployment{{Name: "lab", AllowedUsers: []string{"alice"}}}}
	if a := (Caller{User: "alice"}).Access(m); a != 0 {
		t.Errorf("a zero caller naming alice: access %b", a)
	}
	if a := (Caller{Kind: User, User: "alice"}).Access(m); a != 1 {
		t.Errorf("alice's user token: access %b", a)
	}
}

// TestVerifyCachesMisses: a secret that matches no token is refused from
// memory for a while, so that guessing costs no database lookup; a token
// minted meanwhile works at once.
func TestVerifyCachesMisses(t *testing.T) {
	cfg, tk, now := testEnv(t)
	bogus := Prefix + "nonesuch"
	if _, err := tk.Verify(t.Context(), bogus); !errors.Is(err, ErrInvalid) {
		t.Fatalf("bogus: %v", err)
	}
	// A minted token is not shadowed by a miss for its hash.
	secret, _ := create(t, cfg, tk, Spec{Kind: User, User: "alice"})
	tk.mu.Lock()
	tk.missed[string(hash(secret))] = *now
	tk.mu.Unlock()
	secret2, _ := create(t, cfg, tk, Spec{Kind: User, User: "bob"})
	if _, err := tk.Verify(t.Context(), secret2); err != nil {
		t.Errorf("minted after a miss: %v", err)
	}

	if err := tk.store.Close(); err != nil {
		t.Fatal(err)
	}
	*now = now.Add(cacheFor - time.Second)
	if _, err := tk.Verify(t.Context(), bogus); !errors.Is(err, ErrInvalid) {
		t.Errorf("a recent miss asked the database: %v", err)
	}
	*now = now.Add(time.Second)
	if _, err := tk.Verify(t.Context(), bogus); err == nil || errors.Is(err, ErrInvalid) {
		t.Errorf("after the cache time, the database is asked: %v", err)
	}
}

// TestMissCacheIsBounded: misses beyond missMax do not grow memory without
// bound.
func TestMissCacheIsBounded(t *testing.T) {
	_, tk, _ := testEnv(t)
	for i := range missMax + 10 {
		_, _ = tk.Verify(t.Context(), fmt.Sprintf("%sguess%d", Prefix, i))
	}
	tk.mu.Lock()
	n := len(tk.missed)
	tk.mu.Unlock()
	if n > missMax {
		t.Errorf("%d misses kept", n)
	}
}

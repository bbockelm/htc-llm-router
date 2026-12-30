package stats

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bbockelm/htc-llm-router/internal/auth"
	"github.com/bbockelm/htc-llm-router/internal/config"
	"github.com/bbockelm/htc-llm-router/internal/store"
)

// tokenFixture is a router with a model on an open deployment and a lab one
// that allows alice and the gateway lab-gw, a model only on such a lab, and
// a big model that falls back to the second.
type tokenFixture struct {
	*waitFixture
	tokens *auth.Tokens
}

func newTokenFixture(t *testing.T, api config.API) *tokenFixture {
	t.Helper()
	lab := func() *config.Deployment {
		d := deployment("lab", 1, "", time.Minute)
		d.AllowedUsers, d.AllowedGateways = []string{"alice"}, []string{"lab-gw"}
		return d
	}
	private := &config.Model{Name: "private", MaxWorkers: 1, Deployments: []*config.Deployment{lab()}}
	mixed := &config.Model{Name: "mixed", MaxWorkers: 2, Deployments: []*config.Deployment{lab(), deployment("shared", 1, "", time.Minute)}}
	big := &config.Model{Name: "big", MaxWorkers: 1, Fallback: []string{"private"},
		FallbackAfter: new(config.Duration(20 * time.Second)), Fallbacks: []*config.Model{private},
		Deployments: []*config.Deployment{deployment("b", 1, "", 10*time.Minute)}}
	other := &config.Model{Name: "other", MaxWorkers: 1, Deployments: []*config.Deployment{deployment("o", 1, "", time.Minute)}}
	if api.UserHeaders == nil {
		api.UserHeaders = []string{"X-Remote-User"}
	}
	f := newWaitFixtureWith(t, api, []*config.Model{big, private, mixed, other})
	st, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "router.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	tokens := auth.NewTokens(st)
	f.s.Auth = auth.New(api, tokens, nil)
	return &tokenFixture{waitFixture: f, tokens: tokens}
}

func (f *tokenFixture) token(s auth.Spec) (string, string) {
	f.t.Helper()
	secret, tok, err := f.tokens.Create(f.t.Context(), f.s.Config, s, "admin")
	if err != nil {
		f.t.Fatal(err)
	}
	return secret, tok.ID
}

// get answers a request at once.
func (f *tokenFixture) get(path string, header http.Header) *httptest.ResponseRecorder {
	f.t.Helper()
	// Bounded, so that a stream let in by mistake fails the test.
	ctx, cancel := context.WithTimeout(f.t.Context(), 10*time.Second)
	defer cancel()
	req := httptest.NewRequestWithContext(ctx, "GET", path, nil)
	for k, vs := range header {
		for _, v := range vs {
			req.Header.Add(k, v)
		}
	}
	rec := httptest.NewRecorder()
	f.mux.ServeHTTP(rec, req)
	if b := rec.Body.String(); strings.Contains(b, "alice") || strings.Contains(b, "lab-gw") || strings.Contains(b, `"lab"`) || strings.Contains(b, "shared") {
		f.t.Errorf("%s names a user, gateway or deployment: %s", path, b)
	}
	return rec
}

func bearer(secret string) http.Header { return http.Header{"Authorization": {"Bearer " + secret}} }

const (
	mixedWait       = "/public/api/models/mixed/wait"
	bigFallbackWait = "/public/api/models/big/wait"
)

// Without a token, the view is the public page's; a caller the lab allows,
// by user or by gateway, sees the lab as well; anyone else sees the public
// view.
func TestWaitWithToken(t *testing.T) {
	f := newTokenFixture(t, config.API{})
	alice, _ := f.token(auth.Spec{Kind: auth.User, User: "alice"})
	gw, _ := f.token(auth.Spec{Kind: auth.Gateway, Gateway: "lab-gw"})
	bob, _ := f.token(auth.Spec{Kind: auth.User, User: "bob"})
	aliceElsewhere, _ := f.token(auth.Spec{Kind: auth.User, User: "alice", Models: []string{"other"}})
	type view struct {
		name   string
		header http.Header
		lab    bool
	}
	views := []view{
		{"anonymous", nil, false},
		{"a user header without a token", http.Header{"X-Remote-User": {"alice"}}, false},
		{"alice", bearer(alice), true},
		{"alice by X-Api-Key", http.Header{"X-Api-Key": {alice}}, true},
		{"lab-gw", bearer(gw), true},
		{"lab-gw for bob", http.Header{"Authorization": {"Bearer " + gw}, "X-Remote-User": {"bob"}}, true},
		{"bob", bearer(bob), false},
		{"alice, scoped to another model", bearer(aliceElsewhere), false},
	}

	// Alice's demand brings up the lab.
	f.triggerVia("mixed", "lab")
	for _, v := range views {
		rec := f.get(mixedWait+"?if=triggered&timeout=0", v.header)
		r := result(t, rec)
		if v.lab && (rec.Code != 200 || r.Outcome != "timeout" || !r.Triggered) {
			t.Errorf("%s, lab starting: %d %+v", v.name, rec.Code, r)
		}
		if !v.lab && (rec.Code != http.StatusConflict || r.Outcome != "not_triggered" || r.Triggered) {
			t.Errorf("%s, lab starting: %d %+v", v.name, rec.Code, r)
		}
	}

	// A lab copy, of the mixed model and of the fallback.
	f.readyOn("mixed", "lab")
	f.readyOn("private", "lab")
	time.Sleep(rebuildGap)
	for _, v := range views {
		rec := f.get(mixedWait+"?timeout=0", v.header)
		r := result(t, rec)
		if v.lab && (rec.Code != 200 || r.Outcome != "ready" || r.CopiesReady != 1) {
			t.Errorf("%s, lab copy: %d %+v", v.name, rec.Code, r)
		}
		if !v.lab && (rec.Code != 200 || r.Outcome != "timeout" || r.State != "asleep" || r.CopiesReady != 0) {
			t.Errorf("%s, lab copy: %d %+v", v.name, rec.Code, r)
		}
		rec = f.get(bigFallbackWait+"?accept=fallback&timeout=0", v.header)
		r = result(t, rec)
		if v.lab && (r.Outcome != "fallback" || r.Serving != "private" || !r.Fallback.Active) {
			t.Errorf("%s, fallback: %d %+v", v.name, rec.Code, r)
		}
		if !v.lab && (r.Outcome != "timeout" || len(r.Fallback.Ready) != 0) {
			t.Errorf("%s, fallback: %d %+v", v.name, rec.Code, r)
		}
	}
}

// A token that is not valid is refused as the API refuses it, never taken
// for no token.
func TestWaitBadToken(t *testing.T) {
	f := newTokenFixture(t, config.API{})
	revoked, id := f.token(auth.Spec{Kind: auth.User, User: "alice"})
	if _, err := f.tokens.Revoke(t.Context(), id, "admin"); err != nil {
		t.Fatal(err)
	}
	for name, h := range map[string]http.Header{
		"unknown":      bearer(auth.Prefix + "nonesuch"),
		"revoked":      bearer(revoked),
		"by X-Api-Key": {"X-Api-Key": {auth.Prefix + "nonesuch"}},
	} {
		for _, path := range []string{mixedWait, "/public/api/models/mixed/events", "/public/api/models/nonesuch/wait"} {
			rec := f.get(path, h)
			var body struct {
				Error struct{ Type string } `json:"error"`
			}
			_ = json.Unmarshal(rec.Body.Bytes(), &body)
			if rec.Code != http.StatusUnauthorized || body.Error.Type != "authentication_error" {
				t.Errorf("%s token, %s: %d %s", name, path, rec.Code, rec.Body)
			}
		}
	}
	// With keys required, presenting nothing is still anonymous here.
	g := newTokenFixture(t, config.API{RequireToken: true})
	if rec := g.get(mixedWait+"?timeout=0", nil); rec.Code != 200 {
		t.Errorf("no token, tokens required: %d %s", rec.Code, rec.Body)
	}
	if rec := g.get(mixedWait+"?timeout=0", bearer("placeholder")); rec.Code != http.StatusUnauthorized {
		t.Errorf("a key that is not one, tokens required: %d %s", rec.Code, rec.Body)
	}
}

// Callers with tokens share LLM_ROUTER_PUBLIC_WAITERS with everyone else.
func TestWaitTokenSharesTheCap(t *testing.T) {
	f := newTokenFixture(t, config.API{PublicWaiters: new(1)})
	alice, _ := f.token(auth.Spec{Kind: auth.User, User: "alice"})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		rec := httptest.NewRecorder()
		f.mux.ServeHTTP(rec, httptest.NewRequestWithContext(ctx, "GET", mixedWait+"?timeout=30", nil))
	}()
	for {
		f.s.watch.mu.Lock()
		open := f.s.watch.open
		f.s.watch.mu.Unlock()
		if open == 1 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if rec := f.get(mixedWait+"?timeout=0", bearer(alice)); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("over the cap with a token: %d %s", rec.Code, rec.Body)
	}
	cancel()
	<-done
}

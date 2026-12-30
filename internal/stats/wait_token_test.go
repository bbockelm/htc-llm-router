package stats

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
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
	return newTokenFixtureWith(t, api, []*config.Model{big, private, mixed, other})
}

// newTokenFixtureWith is a router with these models.
func newTokenFixtureWith(t *testing.T, api config.API, ms []*config.Model) *tokenFixture {
	t.Helper()
	if api.UserHeaders == nil {
		api.UserHeaders = []string{"X-Remote-User"}
	}
	f := newWaitFixtureWith(t, api, ms)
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

// A fallback the token may not use does not count, as the API never falls
// back to it for the token.
func TestWaitFallbackOutsideScope(t *testing.T) {
	small := &config.Model{Name: "small", MaxWorkers: 1, Deployments: []*config.Deployment{deployment("s", 1, "", time.Minute)}}
	big := &config.Model{Name: "big", MaxWorkers: 1, Fallback: []string{"small"},
		FallbackAfter: new(config.Duration(20 * time.Second)), Fallbacks: []*config.Model{small},
		Deployments: []*config.Deployment{deployment("b", 1, "", 10*time.Minute)}}
	f := newTokenFixtureWith(t, config.API{}, []*config.Model{big, small})
	scoped, _ := f.token(auth.Spec{Kind: auth.User, User: "alice", Models: []string{"big"}})
	both, _ := f.token(auth.Spec{Kind: auth.User, User: "alice", Models: []string{"big", "small"}})
	f.readyOn("small", "s")
	for _, c := range []struct {
		name   string
		header http.Header
		want   string
	}{{"anonymous", nil, "fallback"}, {"scoped to big", bearer(scoped), "timeout"}, {"big and small", bearer(both), "fallback"}} {
		r := result(t, f.get("/public/api/models/big/wait?accept=fallback&timeout=0", c.header))
		if r.Outcome != c.want || (c.want == "timeout") != (len(r.Fallback.Ready) == 0 && !r.Fallback.Active) {
			t.Errorf("%s: %+v %+v", c.name, r, r.Fallback)
		}
	}
}

// views counts the views the watcher keeps.
func views(f *waitFixture) (int, []string) {
	f.s.watch.mu.Lock()
	defer f.s.watch.mu.Unlock()
	var keys []string
	for k := range f.s.watch.views {
		keys = append(keys, k)
	}
	return len(keys), keys
}

// Callers with the same access share a view; a token that adds nothing shares
// the anonymous one.
func TestWaitViewsShared(t *testing.T) {
	f := newTokenFixture(t, config.API{})
	alice, _ := f.token(auth.Spec{Kind: auth.User, User: "alice"})
	gw, _ := f.token(auth.Spec{Kind: auth.Gateway, Gateway: "lab-gw"})
	bob, _ := f.token(auth.Spec{Kind: auth.User, User: "bob"})
	for _, h := range []http.Header{nil, bearer(alice), bearer(gw), bearer(bob)} {
		f.get(mixedWait+"?timeout=0", h)
	}
	if n, keys := views(f.waitFixture); n != 2 {
		t.Errorf("%d views: %q", n, keys)
	}
}

// A token's expiry cuts a wait short and ends a stream; after it, the token
// is refused.
func TestWaitTokenExpiry(t *testing.T) {
	f := newTokenFixture(t, config.API{})
	expiring := func() string {
		secret, _, err := f.tokens.Create(t.Context(), f.s.Config, auth.Spec{Kind: auth.User, User: "alice", ExpiresAt: time.Now().Add(1500 * time.Millisecond)}, "admin")
		if err != nil {
			t.Fatal(err)
		}
		return secret
	}
	secret := expiring()
	start := time.Now()
	r := result(t, f.get(mixedWait+"?timeout=30", bearer(secret)))
	if took := time.Since(start); r.Outcome != "timeout" || took < time.Second || took > 3*time.Second {
		t.Errorf("wait: %v, %+v", took, r)
	}
	secret = expiring()
	start = time.Now()
	rec := f.get("/public/api/models/mixed/events", bearer(secret))
	if took := time.Since(start); rec.Code != 200 || took < time.Second || took > 3*time.Second {
		t.Errorf("events: %v, %d", took, rec.Code)
	}
	if h := rec.Header(); h.Get("Cache-Control") != "private, no-store" || h.Get("Vary") != "Authorization, X-Api-Key" {
		t.Errorf("events with a token: headers %v", h)
	}
	time.Sleep(100 * time.Millisecond)
	if rec := f.get(mixedWait+"?timeout=0", bearer(secret)); rec.Code != http.StatusUnauthorized {
		t.Errorf("expired: %d %s", rec.Code, rec.Body)
	}
}

// An answer for a caller who presented a token or key is kept by no cache;
// every answer varies by the credentials.
func TestWaitCacheHeaders(t *testing.T) {
	f := newTokenFixture(t, config.API{})
	alice, _ := f.token(auth.Spec{Kind: auth.User, User: "alice"})
	for _, c := range []struct {
		name   string
		header http.Header
		cache  string
	}{
		{"anonymous", nil, "no-cache"},
		{"token", bearer(alice), "private, no-store"},
		{"X-Api-Key", http.Header{"X-Api-Key": {alice}}, "private, no-store"},
		{"bad token", bearer(auth.Prefix + "nonesuch"), "private, no-store"},
	} {
		h := f.get(mixedWait+"?timeout=0", c.header).Header()
		if h.Get("Cache-Control") != c.cache || h.Get("Vary") != "Authorization, X-Api-Key" {
			t.Errorf("%s: Cache-Control %q, Vary %q", c.name, h.Get("Cache-Control"), h.Get("Vary"))
		}
	}
}

// In open mode a placeholder key is anonymous, though the user headers are
// still checked. With a key file, a key vouches for the user its headers
// name, and anything else presented is refused.
func TestWaitPlaceholderAndKeyFile(t *testing.T) {
	f := newTokenFixture(t, config.API{})
	f.triggerVia("mixed", "lab")
	for name, c := range map[string]struct {
		h    http.Header
		code int
	}{
		"placeholder naming alice": {http.Header{"Authorization": {"Bearer sk-placeholder"}, "X-Remote-User": {"alice"}}, http.StatusConflict},
		"placeholder, bad header":  {http.Header{"Authorization": {"Bearer sk-placeholder"}, "X-Remote-User": {"bad\x01"}}, http.StatusBadRequest},
	} {
		if rec := f.get(mixedWait+"?if=triggered&timeout=0", c.h); rec.Code != c.code {
			t.Errorf("open, %s: %d %s", name, rec.Code, rec.Body)
		}
	}

	api := config.API{UserHeaders: []string{"X-Remote-User"}}
	g := newTokenFixture(t, api)
	g.s.Auth = auth.New(api, g.tokens, []string{"k1"})
	g.triggerVia("mixed", "lab")
	for name, c := range map[string]struct {
		h    http.Header
		code int
	}{
		"key naming alice":      {http.Header{"X-Api-Key": {"k1"}, "X-Remote-User": {"alice"}}, 200},
		"key naming bob":        {http.Header{"X-Api-Key": {"k1"}, "X-Remote-User": {"bob"}}, http.StatusConflict},
		"key naming nobody":     {http.Header{"X-Api-Key": {"k1"}}, http.StatusConflict},
		"not a key":             {http.Header{"X-Api-Key": {"k2"}, "X-Remote-User": {"alice"}}, http.StatusUnauthorized},
		"dummy bearer":          {http.Header{"Authorization": {"Bearer EMPTY"}}, http.StatusUnauthorized},
		"nothing, naming alice": {http.Header{"X-Remote-User": {"alice"}}, http.StatusConflict},
		"empty bearer and key":  {http.Header{"Authorization": {"Bearer "}, "X-Api-Key": {"k1"}, "X-Remote-User": {"alice"}}, http.StatusUnauthorized},
		"basic":                 {http.Header{"Authorization": {"Basic azE="}, "X-Remote-User": {"alice"}}, http.StatusConflict},
		"bearer with a tab":     {http.Header{"Authorization": {"Bearer\tk1"}, "X-Remote-User": {"alice"}}, http.StatusConflict},
	} {
		if rec := g.get(mixedWait+"?if=triggered&timeout=0", c.h); rec.Code != c.code {
			t.Errorf("key file, %s: %d %s", name, rec.Code, rec.Body)
		}
	}
}

// flushRecorder is a recorder an event stream can flush.
type flushRecorder struct{ *httptest.ResponseRecorder }

// Views no one waits in are forgotten; one with an open stream is kept.
func TestWaitViewsForgotten(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ds := []*config.Deployment{}
		for i := range 20 {
			d := deployment(fmt.Sprint("lab-u", i), 1, "", time.Minute)
			d.AllowedUsers = []string{fmt.Sprint("u", i)}
			ds = append(ds, d)
		}
		ds = append(ds, deployment("open", 1, "", time.Minute))
		api := config.API{UserHeaders: []string{"X-Remote-User"}}
		f := newWaitFixtureWith(t, api, []*config.Model{{Name: "m", MaxWorkers: 1, Deployments: ds}})
		f.s.Auth = auth.New(api, nil, []string{"k1"})
		req := func(ctx context.Context, path, user string) *http.Request {
			r := httptest.NewRequestWithContext(ctx, "GET", path, nil)
			r.Header.Set("X-Api-Key", "k1")
			r.Header.Set("X-Remote-User", user)
			return r
		}
		var wg sync.WaitGroup
		for i := range 20 {
			wg.Go(func() {
				f.mux.ServeHTTP(httptest.NewRecorder(), req(t.Context(), "/public/api/models/m/wait?timeout=1", fmt.Sprint("u", i)))
			})
		}
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			defer close(done)
			f.mux.ServeHTTP(flushRecorder{httptest.NewRecorder()}, req(ctx, "/public/api/models/m/events", "u0"))
		}()
		wg.Wait()
		if n, _ := views(f); n != 20 {
			t.Errorf("%d views after the waits", n)
		}
		time.Sleep(time.Minute)
		synctest.Wait()
		if n, keys := views(f); n != 1 {
			t.Errorf("%d views a minute later: %q", n, keys)
		}
		time.Sleep(10 * time.Minute)
		synctest.Wait()
		if n, keys := views(f); n != 1 {
			t.Errorf("%d views with a stream open: %q", n, keys)
		}
		cancel()
		<-done
		time.Sleep(time.Minute)
		synctest.Wait()
		if n, keys := views(f); n != 0 {
			t.Errorf("%d views at the end: %q", n, keys)
		}
	})
}

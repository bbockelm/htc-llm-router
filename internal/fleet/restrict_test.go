package fleet

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/bbockelm/htc-llm-router/internal/config"
	"github.com/bbockelm/htc-llm-router/internal/fairshare"
	"github.com/bbockelm/htc-llm-router/internal/sched"
)

// m runs on lab, which allows alice and the gateway lab-gw, and on d, which is
// open.
func newRestrictedFleet(t *testing.T) (*Fleet, *removals) {
	t.Helper()
	platform := runtime.GOOS + "/" + runtime.GOARCH
	f, p := newTestFleet(t, fmt.Sprintf(`LLM_MODEL_m_DEPLOYMENTS = lab d
LLM_MODEL_m_MAX_WORKERS = 4
LLM_DEPLOYMENT_m_lab_PLATFORM = %s
LLM_DEPLOYMENT_m_lab_ENGINE_COMMAND = /bin/true
LLM_DEPLOYMENT_m_lab_ALLOWED_USERS = alice
LLM_DEPLOYMENT_m_lab_ALLOWED_GATEWAYS = lab-gw`, platform))
	ledgers := fairshare.Ledgers{"m": fairshare.New(time.Hour, 1, nil)}
	f.SetScheduler(sched.New(f.cfg.Models, f.cfg.Queue, f.book, ledgers, f.Outlook, sched.Events{FellBack: f.FellBack}), "pin")
	return f, p
}

// A queued request starts a worker of the first deployment that allows it.
func TestRestrictedStartsOnlyForItsCallers(t *testing.T) {
	for _, c := range []struct {
		user    string
		vouched bool
		want    string
	}{{"bob", true, "d"}, {"alice", true, "lab"}, {"alice", false, "d"}} {
		f, p := newRestrictedFleet(t)
		ctx, cancel := context.WithCancel(t.Context())
		go func() {
			_, _ = f.sched.Acquire(ctx, &sched.Request{ID: "r", User: c.user, Vouched: c.vouched, Model: "m", PromptTokens: 1, ExpectedOutput: 1})
		}()
		for f.sched.Stats("m").Queued[sched.Interactive] == 0 {
			runtime.Gosched()
		}
		f.scale(t.Context(), f.cfg.Model("m"))
		cancel()
		if !slices.Equal(p.deployments, []string{c.want}) {
			t.Errorf("%s, vouched %v: submitted to %v, want %s", c.user, c.vouched, p.deployments, c.want)
		}
	}
}

// A warm lease starts a worker of the first deployment its holder may use, and
// only that one: a lease of a caller outside the lab never starts the lab.
func TestRestrictedLeaseStartsOnlyForItsHolder(t *testing.T) {
	for _, c := range []struct {
		user, gateway string
		vouched       bool
		want          string
	}{
		{"bob", "", true, "d"}, {"alice", "", true, "lab"}, {"alice", "", false, "d"},
		{"bob", "lab-gw", true, "lab"}, {"bob", "other-gw", true, "d"},
	} {
		f, p := newRestrictedFleet(t)
		m := f.cfg.Model("m")
		mustWarm(t, f, WarmLease{Model: "m", User: c.user, Gateway: c.gateway, Vouched: c.vouched, Until: time.Now().Add(time.Minute)})
		// An outsider is told a worker is on its way only if it may use it.
		if got, want := f.WillStart("m", 0), c.want == "d"; got != want {
			t.Errorf("%s through %q: will start a worker for others %v", c.user, c.gateway, got)
		}
		f.scale(t.Context(), m)
		if !slices.Equal(p.deployments, []string{c.want}) {
			t.Errorf("%s through %q, vouched %v: submitted to %v, want %s", c.user, c.gateway, c.vouched, p.deployments, c.want)
		}
	}
}

// A request that went to another model starts a worker its caller may use.
func TestRestrictedFallbackStartsForItsCallers(t *testing.T) {
	m := &config.Model{Deployments: []*config.Deployment{{Name: "lab", AllowedUsers: []string{"alice"}}, {Name: "d"}}}
	for _, c := range []struct {
		user string
		want string
	}{{"bob", "d"}, {"alice", "lab"}} {
		f, p := newRestrictedFleet(t)
		f.FellBack("m", "other", m.Access(c.user, "", true))
		f.scale(t.Context(), f.cfg.Model("m"))
		if !slices.Equal(p.deployments, []string{c.want}) {
			t.Errorf("%s: submitted to %v, want %s", c.user, p.deployments, c.want)
		}
	}
}

// The scheduler is told what each deployment may still add.
func TestRestrictedOutlook(t *testing.T) {
	f, _ := newRestrictedFleet(t)
	o := f.Outlook("m")
	if !o.Growable || len(o.Deployments) != 2 || !o.Deployments["lab"].Growable || !o.Deployments["d"].Growable {
		t.Errorf("%+v", o)
	}
	f.mu.Lock()
	f.deps["m/d"] = &depState{failures: 1, until: time.Now().Add(time.Hour)}
	f.mu.Unlock()
	if o := f.Outlook("m"); !o.Growable || o.Deployments["d"].Growable {
		t.Errorf("with d held back: %+v", o)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if _, err := f.sched.Acquire(ctx, &sched.Request{ID: "r", User: "bob", Model: "m", PromptTokens: 1, ExpectedOutput: 1}); !errors.Is(err, sched.ErrUnavailable) {
		t.Errorf("bob, with only the lab able to grow: %v", err)
	}
}

// A request for a model closed to its caller starts its fallback, not the
// model.
func TestClosedModelStartsItsFallback(t *testing.T) {
	platform := runtime.GOOS + "/" + runtime.GOARCH
	f, p := newTestFleet(t, fmt.Sprintf(`LLM_ROUTER_MODELS = m o
LLM_MODEL_m_DEPLOYMENTS = lab
LLM_MODEL_m_FALLBACK = o
LLM_MODEL_o_DEPLOYMENTS = d
LLM_DEPLOYMENT_o_d_PLATFORM = %[1]s
LLM_DEPLOYMENT_o_d_ENGINE_COMMAND = /bin/true
LLM_DEPLOYMENT_m_lab_PLATFORM = %[1]s
LLM_DEPLOYMENT_m_lab_ENGINE_COMMAND = /bin/true
LLM_DEPLOYMENT_m_lab_ALLOWED_USERS = alice`, platform))
	ledgers := fairshare.Ledgers{"m": fairshare.New(time.Hour, 1, nil), "o": fairshare.New(time.Hour, 1, nil)}
	f.SetScheduler(sched.New(f.cfg.Models, f.cfg.Queue, f.book, ledgers, f.Outlook, sched.Events{FellBack: f.FellBack}), "pin")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		_, _ = f.sched.Acquire(ctx, &sched.Request{ID: "r", User: "bob", Vouched: true, Model: "m", Class: sched.Interactive, PromptTokens: 1, ExpectedOutput: 1,
			FallbackAfter: time.Hour, Fallbacks: []sched.Alternative{{Model: "o", PromptTokens: 1, ExpectedOutput: 1}}})
	}()
	for f.sched.Stats("m").Queued[sched.Interactive] == 0 {
		runtime.Gosched()
	}
	f.scale(t.Context(), f.cfg.Model("m"))
	f.scale(t.Context(), f.cfg.Model("o"))
	if !slices.Equal(p.deployments, []string{"d"}) {
		t.Errorf("submitted to %v", p.deployments)
	}
}

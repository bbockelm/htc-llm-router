package fleet

import (
	"context"
	"fmt"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/bbockelm/htc-llm-router/internal/fairshare"
	"github.com/bbockelm/htc-llm-router/internal/sched"
)

// Triggered reads the scaler's own demand and supply, and starts nothing.
func TestFleetTriggered(t *testing.T) {
	f, p := newTestFleet(t, "")
	ledgers := fairshare.Ledgers{"m": fairshare.New(time.Hour, 1, nil)}
	f.SetScheduler(sched.New(f.cfg.Models, f.cfg.Queue, f.book, ledgers, func(string) sched.Outlook { return sched.Outlook{Growable: true} }, sched.Events{}), "pin")
	if f.Triggered("m", nil) || f.Triggered("nonesuch", nil) {
		t.Fatal("triggered with nothing to do")
	}

	// A waiting request.
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = f.sched.Acquire(ctx, &sched.Request{User: "u", Model: "m", Class: sched.Interactive, PromptTokens: 10, ExpectedOutput: 10})
	}()
	for f.sched.Stats("m").Queued[sched.Interactive] == 0 {
		time.Sleep(time.Millisecond)
	}
	if !f.Triggered("m", nil) {
		t.Error("a waiting request does not trigger the model")
	}
	if len(p.submitted) != 0 {
		t.Errorf("Triggered submitted %v", p.submitted)
	}
	select {
	case <-f.kick:
		t.Error("Triggered woke the scaler")
	default:
	}

	// The job the scaler submits for it.
	f.scale(t.Context(), f.cfg.Model("m"))
	cancel()
	<-done
	if len(p.submitted) != 1 {
		t.Fatalf("submitted %v", p.submitted)
	}
	f.sched = sched.New(f.cfg.Models, f.cfg.Queue, f.book, ledgers, func(string) sched.Outlook { return sched.Outlook{} }, sched.Events{})
	if !f.Triggered("m", nil) {
		t.Error("a job on its way does not trigger the model")
	}
	f.mu.Lock()
	for _, w := range f.workers {
		w.removing = true
	}
	f.mu.Unlock()
	if f.Triggered("m", nil) {
		t.Error("a job being removed triggers the model")
	}
}

func TestFleetTriggeredByMinWorkers(t *testing.T) {
	f, _ := newTestFleet(t, "LLM_MODEL_m_MIN_WORKERS = 1")
	ledgers := fairshare.Ledgers{"m": fairshare.New(time.Hour, 1, nil)}
	f.SetScheduler(sched.New(f.cfg.Models, f.cfg.Queue, f.book, ledgers, f.Outlook, sched.Events{}), "pin")
	if !f.Triggered("m", nil) {
		t.Error("MIN_WORKERS does not trigger the model")
	}
}

// A warm lease triggers an idle model, as it would start a worker, and only
// while it lasts.
func TestFleetTriggeredByWarmLease(t *testing.T) {
	f, p := warmFleet(t)
	if f.Triggered("m", nil) {
		t.Fatal("triggered with nothing to do")
	}
	mustWarm(t, f, WarmLease{Model: "m", User: "alice", Vouched: true, Until: time.Now().Add(time.Minute)})
	if !f.Triggered("m", nil) {
		t.Error("a warm lease does not trigger the model")
	}
	if len(p.submitted) != 0 {
		t.Errorf("Triggered submitted %v", p.submitted)
	}
	mustWarm(t, f, WarmLease{Model: "m", User: "alice", Vouched: true, Until: time.Now()})
	if f.Triggered("m", nil) {
		t.Error("an ended lease triggers the model")
	}
}

// queue holds a request from user for m until the test ends.
func queue(t *testing.T, f *Fleet, user string) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	t.Cleanup(func() { cancel(); <-done })
	go func() {
		defer close(done)
		_, _ = f.sched.Acquire(ctx, &sched.Request{ID: "r-" + user, User: user, Vouched: true, Model: "m", Class: sched.Interactive, PromptTokens: 1, ExpectedOutput: 1})
	}()
	for f.sched.Stats("m").Queued[sched.Interactive] == 0 {
		runtime.Gosched()
	}
}

// A model whose only deployment is restricted is triggered by its allowed
// callers' demand and leases, and not by anyone else's.
func TestFleetTriggeredRestrictedOnly(t *testing.T) {
	restricted := func(t *testing.T) *Fleet {
		platform := runtime.GOOS + "/" + runtime.GOARCH
		f, _ := newTestFleet(t, fmt.Sprintf(`LLM_MODEL_m_DEPLOYMENTS = lab
LLM_DEPLOYMENT_m_lab_PLATFORM = %s
LLM_DEPLOYMENT_m_lab_ENGINE_COMMAND = /bin/true
LLM_DEPLOYMENT_m_lab_ALLOWED_USERS = alice`, platform))
		ledgers := fairshare.Ledgers{"m": fairshare.New(time.Hour, 1, nil)}
		f.SetScheduler(sched.New(f.cfg.Models, f.cfg.Queue, f.book, ledgers, f.Outlook, sched.Events{FellBack: f.FellBack}), "pin")
		return f
	}

	f := restricted(t)
	mustWarm(t, f, WarmLease{Model: "m", User: "bob", Vouched: true, Until: time.Now().Add(time.Minute)})
	if f.Triggered("m", nil) {
		t.Error("a lease of a caller the model refuses triggers it")
	}
	mustWarm(t, f, WarmLease{Model: "m", User: "alice", Vouched: true, Until: time.Now().Add(time.Minute)})
	if !f.Triggered("m", nil) {
		t.Error("an allowed caller's lease does not trigger the model")
	}

	f = restricted(t)
	queue(t, f, "alice")
	if !f.Triggered("m", nil) {
		t.Error("an allowed caller's queued request does not trigger the model")
	}
}

// On a model with an open deployment, demand that only starts the restricted
// one triggers it only where restricted deployments are counted.
func TestFleetTriggeredCountsDeployments(t *testing.T) {
	open := func(d string) bool { return d != "lab" }
	for _, c := range []struct {
		user         string
		all, counted bool
	}{{"alice", true, false}, {"bob", true, true}} {
		f, p := newRestrictedFleet(t)
		queue(t, f, c.user)
		if got := f.Triggered("m", nil); got != c.all {
			t.Errorf("%s, every deployment: triggered %v", c.user, got)
		}
		if got := f.Triggered("m", open); got != c.counted {
			t.Errorf("%s, open deployments: triggered %v", c.user, got)
		}
		// Once its job is on its way, the same.
		f.scale(t.Context(), f.cfg.Model("m"))
		if len(p.submitted) != 1 {
			t.Fatalf("%s: submitted %v", c.user, p.submitted)
		}
		f.sched = sched.New(f.cfg.Models, f.cfg.Queue, f.book, fairshare.Ledgers{"m": fairshare.New(time.Hour, 1, nil)}, f.Outlook, sched.Events{})
		if got := f.Triggered("m", nil); !got {
			t.Errorf("%s: a job on its way does not trigger the model", c.user)
		}
		if got := f.Triggered("m", open); got != c.counted {
			t.Errorf("%s, open deployments, job on its way: triggered %v", c.user, got)
		}
	}
}

// With the lab in backoff, a lab caller's lease starts the open deployment,
// and Triggered says so before the scaler runs.
func TestFleetTriggeredAgreesWithBackoff(t *testing.T) {
	open := func(d string) bool { return d != "lab" }
	f, p := newRestrictedFleet(t)
	f.mu.Lock()
	f.deps["m/lab"] = &depState{failures: 1, until: time.Now().Add(time.Hour)}
	f.mu.Unlock()
	mustWarm(t, f, WarmLease{Model: "m", User: "alice", Vouched: true, Until: time.Now().Add(time.Minute)})
	if !f.Triggered("m", open) {
		t.Error("not triggered on the open deployment")
	}
	f.scale(t.Context(), f.cfg.Model("m"))
	if !slices.Equal(p.deployments, []string{"d"}) {
		t.Errorf("submitted to %v", p.deployments)
	}
}

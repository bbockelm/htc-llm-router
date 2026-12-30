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
	"github.com/bbockelm/htc-llm-router/internal/perf"
	"github.com/bbockelm/htc-llm-router/internal/pool"
	"github.com/bbockelm/htc-llm-router/internal/sched"
	"github.com/bbockelm/htc-llm-router/internal/store"
	"github.com/bbockelm/htc-llm-router/internal/tunnel"
)

// m runs on lab, which allows alice and the gateway lab-gw, and on d, which is
// open.
func newRestrictedFleet(t *testing.T) (*Fleet, *removals) {
	t.Helper()
	return restrictedFleet(t, "")
}

// restrictedFleet is newRestrictedFleet with more configuration.
func restrictedFleet(t *testing.T, extra string) (*Fleet, *removals) {
	t.Helper()
	platform := runtime.GOOS + "/" + runtime.GOARCH
	f, p := newTestFleet(t, fmt.Sprintf(`LLM_MODEL_m_DEPLOYMENTS = lab d
LLM_MODEL_m_MAX_WORKERS = 4
LLM_DEPLOYMENT_m_lab_PLATFORM = %s
LLM_DEPLOYMENT_m_lab_ENGINE_COMMAND = /bin/true
LLM_DEPLOYMENT_m_lab_ALLOWED_USERS = alice
LLM_DEPLOYMENT_m_lab_ALLOWED_GATEWAYS = lab-gw
%s`, platform, extra))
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

// readyWorker puts an idle worker of m's deployment dep into service.
func readyWorker(f *Fleet, id, dep string) *member {
	now := time.Now()
	w := &member{
		Worker: store.Worker{ID: id, Model: "m", Deployment: dep, JobID: id + ".0"},
		job:    pool.Job{ID: id + ".0", WorkerID: id, State: pool.Running, Machine: "ep-" + id, StartedAt: now},
		seen:   true, connected: true, ready: true, readyAt: now, status: tunnel.Ready,
		conn: &tunnel.Conn{Hello: tunnel.Hello{WorkerID: id, Machine: "ep-" + id, Hardware: "Test GPU"}},
	}
	f.mu.Lock()
	f.workers[id] = w
	f.mu.Unlock()
	f.sched.AddWorker(&sched.Worker{ID: id, Key: perf.Key{Hardware: "Test GPU", Model: "m", Deployment: dep}, Machine: "ep-" + id, Slots: 4})
	return w
}

// shrinkFor runs the shrinker at the start and at the end of an idle timeout
// from now.
func shrinkFor(f *Fleet, m *config.Model, now time.Time) {
	for _, at := range []time.Time{now, now.Add(f.cfg.Scaling.IdleTimeout.D())} {
		p := f.plan(m, at)
		f.shrink(m, p.ds, p.deps, p.inService, p.ready, at)
	}
}

// MIN_WORKERS workers go to the open deployment; a lab worker does not count.
func TestRestrictedMinWorkersAreOpen(t *testing.T) {
	f, p := restrictedFleet(t, "LLM_MODEL_m_MIN_WORKERS = 1")
	readyWorker(f, "wl", "lab")
	f.scale(t.Context(), f.cfg.Model("m"))
	if !slices.Equal(p.deployments, []string{"d"}) {
		t.Errorf("submitted to %v, want d", p.deployments)
	}
}

// The open worker that MIN_WORKERS keeps stays; an idle lab worker goes.
func TestRestrictedMinWorkersKeepTheOpenOne(t *testing.T) {
	f, _ := restrictedFleet(t, "LLM_MODEL_m_MIN_WORKERS = 1")
	wl := readyWorker(f, "wl", "lab")
	wd := readyWorker(f, "wd", "d")
	shrinkFor(f, f.cfg.Model("m"), time.Now())
	if !wd.drainBy.IsZero() || wl.drainBy.IsZero() {
		t.Errorf("open worker given up %v, lab worker given up %v", !wd.drainBy.IsZero(), !wl.drainBy.IsZero())
	}
}

// A lease from a caller the lab does not allow keeps no lab worker, even when
// the open deployment cannot start one.
func TestRestrictedOutsiderLeaseKeepsNoLabWorker(t *testing.T) {
	for _, user := range []string{"bob", "alice"} {
		f, _ := newRestrictedFleet(t)
		m := f.cfg.Model("m")
		wl := readyWorker(f, "wl", "lab")
		f.mu.Lock()
		f.deps["m/d"] = &depState{failures: 1, until: time.Now().Add(24 * time.Hour)}
		f.mu.Unlock()
		mustWarm(t, f, WarmLease{Model: "m", User: user, Vouched: true, Until: time.Now().Add(2 * time.Hour)})
		shrinkFor(f, m, time.Now())
		if gone := !wl.drainBy.IsZero(); gone != (user == "bob") {
			t.Errorf("%s's lease: lab worker given up %v", user, gone)
		}
	}
}

// A request that went elsewhere holds only workers its callers may use.
func TestRestrictedFallbackHoldsOnlyWhatItsCallersMayUse(t *testing.T) {
	for _, user := range []string{"bob", "alice"} {
		f, _ := newRestrictedFleet(t)
		m := f.cfg.Model("m")
		wl := readyWorker(f, "wl", "lab")
		now := time.Now()
		f.want("m", m.Access(user, "", true), now.Add(f.cfg.Scaling.IdleTimeout.D()/2))
		shrinkFor(f, m, now)
		if gone := !wl.drainBy.IsZero(); gone != (user == "bob") {
			t.Errorf("%s fell back: lab worker given up %v", user, gone)
		}
	}
}

// Callers who may not use a model at all do not want it: they neither hold
// its workers nor raise the priority of its jobs.
func TestClosedModelIsNotWanted(t *testing.T) {
	platform := runtime.GOOS + "/" + runtime.GOARCH
	f, _ := newTestFleet(t, fmt.Sprintf(`LLM_MODEL_m_DEPLOYMENTS = lab
LLM_DEPLOYMENT_m_lab_PLATFORM = %s
LLM_DEPLOYMENT_m_lab_ENGINE_COMMAND = /bin/true
LLM_DEPLOYMENT_m_lab_ALLOWED_USERS = alice`, platform))
	ledgers := fairshare.Ledgers{"m": fairshare.New(time.Hour, 1, nil)}
	f.SetScheduler(sched.New(f.cfg.Models, f.cfg.Queue, f.book, ledgers, f.Outlook, sched.Events{FellBack: f.FellBack}), "pin")
	m := f.cfg.Model("m")
	wl := readyWorker(f, "wl", "lab")
	now := time.Now()
	f.want("m", 0, now.Add(f.cfg.Scaling.IdleTimeout.D()/2))
	if ds := f.plan(m, now).ds; slices.ContainsFunc(ds, func(d demand) bool { return d.wanted }) {
		t.Errorf("demands %+v", ds)
	}
	shrinkFor(f, m, now)
	if wl.drainBy.IsZero() {
		t.Error("an outsider's fallback kept the lab worker")
	}
}

// An open worker held for outsiders who want the model does not shield the
// idle lab worker no one wants.
func TestRestrictedHeldWorkerShieldsNoOther(t *testing.T) {
	f, _ := newRestrictedFleet(t)
	m := f.cfg.Model("m")
	wl := readyWorker(f, "wl", "lab")
	wd := readyWorker(f, "wd", "d")
	now := time.Now()
	idle := f.cfg.Scaling.IdleTimeout.D()
	for _, at := range []time.Time{now, now.Add(idle), now.Add(idle * 5 / 4)} {
		f.want("m", 0, at.Add(-time.Second))
		p := f.plan(m, at)
		f.shrink(m, p.ds, p.deps, p.inService, p.ready, at)
	}
	if wl.drainBy.IsZero() || !wd.drainBy.IsZero() {
		t.Errorf("lab worker given up %v, open worker given up %v", !wl.drainBy.IsZero(), !wd.drainBy.IsZero())
	}
}

// Outsiders waiting for the open deployment do not keep an idle lab job, with
// no worker ready; a request the lab allows does.
func TestRestrictedOutsidersKeepNoLabJob(t *testing.T) {
	for _, c := range []struct {
		user string
		kept bool
	}{{"bob", false}, {"alice", true}} {
		f, _ := newRestrictedFleet(t)
		m := f.cfg.Model("m")
		now := time.Now()
		w := &member{Worker: store.Worker{ID: "wl", Model: "m", Deployment: "lab", JobID: "1.0"},
			job: pool.Job{ID: "1.0", WorkerID: "wl", State: pool.Idle}, idle: now}
		f.mu.Lock()
		f.workers["wl"] = w
		f.mu.Unlock()
		ctx, cancel := context.WithCancel(t.Context())
		go func() {
			_, _ = f.sched.Acquire(ctx, &sched.Request{ID: "r", User: c.user, Vouched: true, Model: "m", PromptTokens: 1, ExpectedOutput: 1})
		}()
		for f.sched.Stats("m").Queued[sched.Interactive] == 0 {
			runtime.Gosched()
		}
		shrinkFor(f, m, now)
		cancel()
		if kept := w.drainBy.IsZero(); kept != c.kept {
			t.Errorf("%s waiting: lab job kept %v", c.user, kept)
		}
	}
}

// The model's MAX_WORKERS counts only open workers: with the open deployment
// at it, the lab may still grow, and the open deployment may not.
func TestRestrictedLabIsOutsideTheMaximum(t *testing.T) {
	f, _ := restrictedFleet(t, "LLM_MODEL_m_MAX_WORKERS = 3\nLLM_DEPLOYMENT_m_lab_MAX_WORKERS = 2")
	for i := range 3 {
		readyWorker(f, fmt.Sprintf("wd%d", i), "d")
	}
	o := f.Outlook("m")
	if !o.Deployments["lab"].Growable || o.Deployments["d"].Growable {
		t.Errorf("with the open deployment at the maximum: %+v", o.Deployments)
	}
	readyWorker(f, "wl0", "lab")
	readyWorker(f, "wl1", "lab")
	if o := f.Outlook("m"); o.Growable {
		t.Errorf("with the lab at its own maximum: %+v", o.Deployments)
	}
}

// Open workers at the model's maximum do not make a lab job one too many.
func TestRestrictedLabJobIsNotOverTheMaximum(t *testing.T) {
	f, _ := restrictedFleet(t, "LLM_MODEL_m_MAX_WORKERS = 3")
	for i := range 3 {
		readyWorker(f, fmt.Sprintf("wd%d", i), "d")
	}
	now := time.Now()
	w := &member{Worker: store.Worker{ID: "wl", Model: "m", Deployment: "lab", JobID: "1.0"},
		job: pool.Job{ID: "1.0", WorkerID: "wl", State: pool.Idle}, idle: now}
	f.mu.Lock()
	f.workers["wl"] = w
	f.mu.Unlock()
	m := f.cfg.Model("m")
	p := f.plan(m, now)
	f.shrink(m, p.ds, p.deps, p.inService, p.ready, now)
	if !w.drainBy.IsZero() {
		t.Error("the lab job was given up as over the model's maximum")
	}
}

// A model with only restricted deployments keeps its MAX_WORKERS over them.
func TestRestrictedOnlyModelKeepsItsMaximum(t *testing.T) {
	platform := runtime.GOOS + "/" + runtime.GOARCH
	f, _ := newTestFleet(t, fmt.Sprintf(`LLM_MODEL_m_DEPLOYMENTS = lab
LLM_MODEL_m_MAX_WORKERS = 1
LLM_DEPLOYMENT_m_lab_MAX_WORKERS = 4
LLM_DEPLOYMENT_m_lab_PLATFORM = %s
LLM_DEPLOYMENT_m_lab_ENGINE_COMMAND = /bin/true
LLM_DEPLOYMENT_m_lab_ALLOWED_USERS = alice`, platform))
	ledgers := fairshare.Ledgers{"m": fairshare.New(time.Hour, 1, nil)}
	f.SetScheduler(sched.New(f.cfg.Models, f.cfg.Queue, f.book, ledgers, f.Outlook, sched.Events{}), "pin")
	readyWorker(f, "wl", "lab")
	if o := f.Outlook("m"); o.Growable || o.Deployments["lab"].Growable {
		t.Errorf("at the model's maximum: %+v", o)
	}
}

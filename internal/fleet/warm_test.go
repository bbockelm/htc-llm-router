package fleet

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/bbockelm/htc-llm-router/internal/fairshare"
	"github.com/bbockelm/htc-llm-router/internal/perf"
	"github.com/bbockelm/htc-llm-router/internal/pool"
	"github.com/bbockelm/htc-llm-router/internal/sched"
	"github.com/bbockelm/htc-llm-router/internal/store"
	"github.com/bbockelm/htc-llm-router/internal/tunnel"
)

func mustWarm(t *testing.T, f *Fleet, l WarmLease) WarmLease {
	t.Helper()
	l, err := f.Warm(l)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func warmFleet(t *testing.T) (*Fleet, *removals) {
	t.Helper()
	f, p := newTestFleet(t, "LLM_MODEL_m_MAX_WORKERS = 2")
	sc := sched.New(f.cfg.Models, f.cfg.Queue, f.book, fairshare.Ledgers{"m": fairshare.New(time.Hour, 1, nil)}, f.Outlook, sched.Events{})
	f.SetScheduler(sc, "pin")
	return f, p
}

// TestWarmLeaseStartsAWorker: a lease on an idle model submits one worker,
// through the same planning as a request; an ended lease does not.
func TestWarmLeaseStartsAWorker(t *testing.T) {
	f, p := warmFleet(t)
	f.scale(t.Context(), f.cfg.Model("m"))
	if len(p.submitted) != 0 {
		t.Fatalf("submitted %v with nothing to do", p.submitted)
	}
	// An ended lease is forgotten and wants nothing.
	f.leases[leaseKey{"m", "alice", ""}] = WarmLease{Model: "m", User: "alice", Until: time.Now().Add(-time.Second)}
	f.scale(t.Context(), f.cfg.Model("m"))
	if len(p.submitted) != 0 || len(f.Leases()) != 0 {
		t.Fatalf("an ended lease: submitted %v, leases %v", p.submitted, f.Leases())
	}

	if f.WillStart("m", 0) {
		t.Error("will start a worker with nothing to do")
	}
	l := mustWarm(t, f, WarmLease{Model: "m", User: "alice", Gateway: "gw", Token: "t1", Until: time.Now().Add(time.Minute)})
	if l.Since.IsZero() || len(f.Leases()) != 1 {
		t.Fatalf("lease %+v, leases %v", l, f.Leases())
	}
	if !f.WillStart("m", 0) {
		t.Error("a lease on an idle model: will not start a worker")
	}
	f.scale(t.Context(), f.cfg.Model("m"))
	if len(p.submitted) != 1 {
		t.Fatalf("submitted %v for a lease, want one worker", p.submitted)
	}
	if f.WillStart("m", 0) {
		t.Error("will start another worker with one on its way")
	}
	// One is enough, however many hold leases.
	mustWarm(t, f, WarmLease{Model: "m", User: "bob", Until: time.Now().Add(time.Minute)})
	f.scale(t.Context(), f.cfg.Model("m"))
	if len(p.submitted) != 1 {
		t.Errorf("submitted %v for two leases, want one worker", p.submitted)
	}

	// Renewing keeps the start; a past Until ends the lease.
	again := mustWarm(t, f, WarmLease{Model: "m", User: "alice", Gateway: "gw", Until: time.Now().Add(time.Hour)})
	if !again.Since.Equal(l.Since) || !again.Until.After(l.Until) {
		t.Errorf("renewed %+v from %+v", again, l)
	}
	if ended := mustWarm(t, f, WarmLease{Model: "m", User: "alice", Gateway: "gw", Until: time.Now()}); !ended.Until.IsZero() {
		t.Errorf("ended lease %+v", ended)
	}
	if ls := f.Leases(); len(ls) != 1 || ls[0].User != "bob" {
		t.Errorf("leases %v, want bob's", ls)
	}
}

// TestWarmLeaseKeepsTheLastWorker: an idle worker is given up after the idle
// timeout, but not while a lease holds it.
func TestWarmLeaseKeepsTheLastWorker(t *testing.T) {
	for _, leased := range []bool{true, false} {
		f, _ := warmFleet(t)
		now := time.Now()
		w := &member{
			Worker: store.Worker{ID: "w", Model: "m", Deployment: "d", JobID: "1.0"},
			job:    pool.Job{ID: "1.0", WorkerID: "w", State: pool.Running, Machine: "ep1", StartedAt: now},
			seen:   true, connected: true, ready: true, readyAt: now, status: tunnel.Ready,
			conn: &tunnel.Conn{Hello: tunnel.Hello{WorkerID: "w", Machine: "ep1", Hardware: "Test GPU"}},
		}
		f.workers["w"] = w
		f.sched.AddWorker(&sched.Worker{ID: "w", Key: perf.Key{Hardware: "Test GPU", Model: "m", Deployment: "d"}, Machine: "ep1", Slots: 4})
		ds := []demand{{leased: leased}}
		ready := f.sched.Stats("m").Workers
		deps := []supply{{name: "d", ready: 1, speed: 1}}
		m := f.cfg.Model("m")
		f.shrink(m, ds, deps, []float64{1}, ready, now)
		f.shrink(m, ds, deps, []float64{1}, ready, now.Add(f.cfg.Scaling.IdleTimeout.D()))
		if gone := !w.drainBy.IsZero(); gone == leased {
			t.Errorf("leased %v: worker given up %v", leased, gone)
		}
	}
}

// TestWarmLeaseGivesUpExtraJobs: while a lease waits for its worker, idle jobs
// beyond the one it keeps may go.
func TestWarmLeaseGivesUpExtraJobs(t *testing.T) {
	for _, n := range []int{2, 1} {
		f, _ := warmFleet(t)
		m := f.cfg.Model("m")
		now := time.Now()
		for i := range n {
			id := fmt.Sprintf("w%d", i)
			f.workers[id] = &member{Worker: store.Worker{ID: id, Model: "m", Deployment: "d", JobID: id + ".0"},
				job: pool.Job{ID: id + ".0", WorkerID: id, State: pool.Idle}, idle: now}
		}
		mustWarm(t, f, WarmLease{Model: "m", User: "alice", Vouched: true, Until: now.Add(time.Hour)})
		for _, at := range []time.Time{now, now.Add(f.cfg.Scaling.IdleTimeout.D())} {
			p := f.plan(m, at)
			f.shrink(m, p.ds, p.deps, p.inService, p.ready, at)
		}
		gone := 0
		for _, w := range f.workers {
			if !w.drainBy.IsZero() {
				gone++
			}
		}
		if gone != n-1 {
			t.Errorf("%d idle jobs and a lease: %d given up, want %d", n, gone, n-1)
		}
	}
}

// TestWarmLeaseCaps: a token may hold so many leases, and all tokens so many;
// renewing or ending one is always allowed.
func TestWarmLeaseCaps(t *testing.T) {
	f, _ := warmFleet(t)
	f.cfg.API.WarmMaxLeasesPerToken, f.cfg.API.WarmMaxLeases = 2, 3
	soon := time.Now().Add(time.Minute)
	lease := func(user, token string, until time.Time) error {
		_, err := f.Warm(WarmLease{Model: "m", User: user, Gateway: "gw", Token: token, Until: until})
		return err
	}
	for _, x := range []struct {
		user, token string
		until       time.Time
		ok          bool
	}{
		{"a", "t1", soon, true},
		{"b", "t1", soon, true},
		{"c", "t1", soon, false},               // past the token's cap
		{"a", "t1", soon.Add(time.Hour), true}, // a renewal
		{"c", "t2", soon, true},
		{"d", "t3", soon, false},      // past the total
		{"a", "t2", soon, true},       // a's lease passes to t2, its second
		{"b", "t2", soon, false},      // t2's third
		{"b", "t1", time.Now(), true}, // ending one
		{"d", "t3", soon, true},
	} {
		err := lease(x.user, x.token, x.until)
		if (err == nil) != x.ok {
			t.Errorf("%s with %s: %v, want ok %v", x.user, x.token, err, x.ok)
		}
		if err != nil && !errors.Is(err, ErrTooManyLeases) {
			t.Errorf("%s with %s: %v", x.user, x.token, err)
		}
	}
}

// TestWarmLeaseEndsWithItsToken: revoking a token ends its leases and refuses
// it new ones; others' leases stay.
func TestWarmLeaseEndsWithItsToken(t *testing.T) {
	f, _ := warmFleet(t)
	soon := time.Now().Add(time.Minute)
	mustWarm(t, f, WarmLease{Model: "m", User: "a", Token: "t1", Until: soon})
	mustWarm(t, f, WarmLease{Model: "m", User: "b", Token: "t2", Until: soon})
	f.EndToken("t1")
	if ls := f.Leases(); len(ls) != 1 || ls[0].Token != "t2" {
		t.Errorf("leases after revoking t1: %+v", ls)
	}
	if _, err := f.Warm(WarmLease{Model: "m", User: "a", Token: "t1", Until: soon}); err == nil {
		t.Error("a revoked token renewed its lease")
	}
	if f.WillStart("m", 0) != true {
		t.Error("t2's lease no longer wants a worker")
	}
	f.EndToken("t2")
	if f.WillStart("m", 0) {
		t.Error("a revoked token's lease still wants a worker")
	}
}

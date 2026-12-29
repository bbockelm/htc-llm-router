package fleet

import (
	"testing"
	"time"

	"github.com/bbockelm/htc-llm-router/internal/fairshare"
	"github.com/bbockelm/htc-llm-router/internal/perf"
	"github.com/bbockelm/htc-llm-router/internal/pool"
	"github.com/bbockelm/htc-llm-router/internal/sched"
	"github.com/bbockelm/htc-llm-router/internal/store"
	"github.com/bbockelm/htc-llm-router/internal/tunnel"
)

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

	if f.WillStart("m") {
		t.Error("will start a worker with nothing to do")
	}
	l := f.Warm(WarmLease{Model: "m", User: "alice", Gateway: "gw", Token: "t1", Until: time.Now().Add(time.Minute)})
	if l.Since.IsZero() || len(f.Leases()) != 1 {
		t.Fatalf("lease %+v, leases %v", l, f.Leases())
	}
	if !f.WillStart("m") {
		t.Error("a lease on an idle model: will not start a worker")
	}
	f.scale(t.Context(), f.cfg.Model("m"))
	if len(p.submitted) != 1 {
		t.Fatalf("submitted %v for a lease, want one worker", p.submitted)
	}
	if f.WillStart("m") {
		t.Error("will start another worker with one on its way")
	}
	// One is enough, however many hold leases.
	f.Warm(WarmLease{Model: "m", User: "bob", Until: time.Now().Add(time.Minute)})
	f.scale(t.Context(), f.cfg.Model("m"))
	if len(p.submitted) != 1 {
		t.Errorf("submitted %v for two leases, want one worker", p.submitted)
	}

	// Renewing keeps the start; a past Until ends the lease.
	again := f.Warm(WarmLease{Model: "m", User: "alice", Gateway: "gw", Until: time.Now().Add(time.Hour)})
	if !again.Since.Equal(l.Since) || !again.Until.After(l.Until) {
		t.Errorf("renewed %+v from %+v", again, l)
	}
	if ended := f.Warm(WarmLease{Model: "m", User: "alice", Gateway: "gw", Until: time.Now()}); !ended.Until.IsZero() {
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
		var d demand
		if leased {
			d.leases = []WarmLease{{Model: "m", User: "alice"}}
		}
		ready := f.sched.Stats("m").Workers
		deps := []supply{{name: "d", ready: 1, speed: 1}}
		m := f.cfg.Model("m")
		f.shrink(m, d, 1, ready, deps, now)
		f.shrink(m, d, 1, ready, deps, now.Add(f.cfg.Scaling.IdleTimeout.D()))
		if gone := !w.drainBy.IsZero(); gone == leased {
			t.Errorf("leased %v: worker given up %v", leased, gone)
		}
	}
}

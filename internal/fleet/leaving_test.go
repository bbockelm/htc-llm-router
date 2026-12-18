package fleet

import (
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/bbockelm/htc-llm-router/internal/fairshare"
	"github.com/bbockelm/htc-llm-router/internal/perf"
	"github.com/bbockelm/htc-llm-router/internal/pool"
	"github.com/bbockelm/htc-llm-router/internal/sched"
	"github.com/bbockelm/htc-llm-router/internal/store"
	"github.com/bbockelm/htc-llm-router/internal/tunnel"
)

// inService is a fleet with one worker, w, in service as job 1.0, and a model
// that wants exactly one.
func inService(t *testing.T) (*Fleet, *removals, *member) {
	t.Helper()
	f, p := newTestFleet(t, "LLM_MODEL_m_MIN_WORKERS = 1\nLLM_MODEL_m_MAX_WORKERS = 1")
	sc := sched.New(f.cfg.Models, f.cfg.Queue, f.book, fairshare.Ledgers{"m": fairshare.New(time.Hour, 1, nil)}, f.Outlook, sched.Events{})
	f.SetScheduler(sc, "pin")
	now := time.Now()
	w := &member{
		Worker: store.Worker{ID: "w", Model: "m", Deployment: "d", JobID: "1.0"},
		job:    pool.Job{ID: "1.0", WorkerID: "w", State: pool.Running, Machine: "ep1", StartedAt: now},
		seen:   true, connected: true, ready: true, readyAt: now, status: tunnel.Ready,
		conn: &tunnel.Conn{Hello: tunnel.Hello{WorkerID: "w", Machine: "ep1", Hardware: "Test GPU"}},
	}
	f.workers["w"] = w
	sc.AddWorker(&sched.Worker{ID: "w", Key: perf.Key{Hardware: "Test GPU", Model: "m", Deployment: "d"}, Machine: "ep1", Slots: 4})
	f.scale(t.Context(), f.cfg.Model("m"))
	if len(p.submitted) != 0 {
		t.Fatalf("submitted %v with the one worker wanted in service", p.submitted)
	}
	return f, p, w
}

func schedState(f *Fleet, id string) string {
	for _, w := range f.sched.Stats("m").Workers {
		if w.ID == id {
			return w.State
		}
	}
	return "absent"
}

// disconnect is what Handle does when the connection ends.
func disconnect(f *Fleet, w *member) {
	f.sched.RemoveWorker(w.ID)
	f.mu.Lock()
	w.conn, w.ready, w.idle = nil, false, time.Now()
	w.job.State = pool.Idle
	f.mu.Unlock()
}

// TestWorkerLeavingItsMachine: a worker whose machine reclaims its slot gets no
// more requests and no longer counts, so a replacement is submitted; its job is
// removed once it is idle, and nothing counts as a failure.
func TestWorkerLeavingItsMachine(t *testing.T) {
	f, p, w := inService(t)
	m := f.cfg.Model("m")
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	var starting sync.WaitGroup
	f.observe(t.Context(), log, w, w.conn, &starting, tunnel.Status{State: tunnel.Draining, Detail: "the machine is draining: Defrag", Exiting: true})
	starting.Wait()

	if s := schedState(f, "w"); s != sched.Draining.String() {
		t.Errorf("scheduler state %s, want draining", s)
	}
	f.mu.Lock()
	ready := f.supply(m, time.Now())[0].ready
	f.mu.Unlock()
	if ready != 0 {
		t.Errorf("%d ready in the supply, want 0", ready)
	}
	f.scale(t.Context(), m)
	if len(p.submitted) != 1 {
		t.Fatalf("submitted %v, want one replacement", p.submitted)
	}

	// With no request running, its job is removed.
	f.reconcile(t.Context(), []pool.Job{
		{ID: "1.0", WorkerID: "w", State: pool.Running, Machine: "ep1", StartedAt: w.job.StartedAt},
		{ID: p.submitted[0], WorkerID: f.idleWorker(t), State: pool.Idle},
	})
	if len(p.removed) != 1 || p.removed[0] != "1.0" {
		t.Fatalf("removed %v, want 1.0", p.removed)
	}

	// The worker exits and the job leaves the queue.
	disconnect(f, w)
	f.reconcile(t.Context(), []pool.Job{
		{ID: "1.0", WorkerID: "w", State: pool.Done, Removed: true, Machine: "ep1"},
		{ID: p.submitted[0], WorkerID: f.idleWorker(t), State: pool.Idle},
	})
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.workers["w"] != nil {
		t.Error("the worker is still known")
	}
	if len(f.strikes) != 0 || len(f.deps) != 0 {
		t.Errorf("strikes %v, backoff %v; want none", f.strikes, f.deps)
	}
	if n := series(t, f, "htc_llm_worker_failures_total"); n != 0 {
		t.Errorf("%d failure series", n)
	}
	if n := series(t, f, "htc_llm_workers_lost_total"); n != 0 {
		t.Errorf("%d lost-worker series", n)
	}
}

// TestWorkerThatEndsItsJobFirst: the job may end before the router removes it,
// with exit code 0.
func TestWorkerThatEndsItsJobFirst(t *testing.T) {
	f, p, w := inService(t)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	var starting sync.WaitGroup
	f.observe(t.Context(), log, w, w.conn, &starting, tunnel.Status{State: tunnel.Draining, Detail: "the slot is retiring", Exiting: true})
	disconnect(f, w)
	f.reconcile(t.Context(), []pool.Job{{ID: "1.0", WorkerID: "w", State: pool.Done, ExitCode: 0, Machine: "ep1"}})
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.workers["w"] != nil || len(f.strikes) != 0 || len(f.deps) != 0 || series(t, f, "htc_llm_worker_failures_total") != 0 {
		t.Errorf("known %v, strikes %v, backoff %v, failures %d; want none", f.workers["w"] != nil, f.strikes, f.deps,
			series(t, f, "htc_llm_worker_failures_total"))
	}
	if len(p.removed) != 1 || p.removed[0] != "1.0" {
		t.Errorf("removed %v, want the finished 1.0", p.removed)
	}
}

// TestEvictedWorkerStillCounts: a worker draining because of SIGTERM comes
// back, since HTCondor runs its job again, so it is not replaced.
func TestEvictedWorkerStillCounts(t *testing.T) {
	f, p, w := inService(t)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	var starting sync.WaitGroup
	f.observe(t.Context(), log, w, w.conn, &starting, tunnel.Status{State: tunnel.Draining, Detail: "evicted"})
	if s := schedState(f, "w"); s != sched.Draining.String() {
		t.Errorf("scheduler state %s, want draining", s)
	}
	f.scale(t.Context(), f.cfg.Model("m"))
	if len(p.submitted) != 0 || w.expiring || !w.drainBy.IsZero() {
		t.Errorf("submitted %v, expiring %v, retiring %v; want none", p.submitted, w.expiring, !w.drainBy.IsZero())
	}
}

// idleWorker is the ID of the worker submitted as a replacement.
func (f *Fleet) idleWorker(t *testing.T) string {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	for id, w := range f.workers {
		if id != "w" {
			return w.ID
		}
	}
	t.Fatal("no replacement")
	return ""
}

// series counts the series of a metric.
func series(t *testing.T, f *Fleet, name string) int {
	t.Helper()
	mfs, err := f.met.Registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, mf := range mfs {
		if mf.GetName() == name {
			return len(mf.GetMetric())
		}
	}
	return 0
}

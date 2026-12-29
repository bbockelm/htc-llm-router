package fleet

import (
	"testing"
	"time"

	"github.com/bbockelm/htc-llm-router/internal/fairshare"
	"github.com/bbockelm/htc-llm-router/internal/pool"
	"github.com/bbockelm/htc-llm-router/internal/sched"
	"github.com/bbockelm/htc-llm-router/internal/store"
)

// A model whose request went to another one gets a worker, with nothing in
// its queue.
func TestFallbackStartsTheModel(t *testing.T) {
	f, p := newTestFleet(t, "")
	m := f.cfg.Model("m")
	ledgers := fairshare.Ledgers{"m": fairshare.New(time.Hour, 1, nil)}
	f.SetScheduler(sched.New(f.cfg.Models, f.cfg.Queue, f.book, ledgers, f.Outlook, sched.Events{}), "pin")
	f.scale(t.Context(), m)
	if len(p.submitted) != 0 {
		t.Fatalf("submitted %v with nothing to do", p.submitted)
	}
	f.FellBack("m", "other", 0)
	select {
	case <-f.kick:
	default:
		t.Error("the scaler was not woken")
	}
	f.scale(t.Context(), m)
	if len(p.submitted) != 1 {
		t.Fatalf("submitted %v", p.submitted)
	}
}

// The idle timeout counts from the last request that went to another model.
func TestFallbackCountsAsUse(t *testing.T) {
	f, _ := newTestFleet(t, "")
	m := f.cfg.Model("m")
	idle := f.cfg.Scaling.IdleTimeout.D()
	w := &member{Worker: store.Worker{ID: "w", Model: "m", Deployment: "d"}, job: pool.Job{ID: "1.0", WorkerID: "w", State: pool.Idle}}
	f.workers = map[string]*member{"w": w}
	deps := []supply{{name: "d", max: 1, pending: 1, idle: 1, speed: 1}}
	t0 := time.Now()
	fellBack := t0.Add(10 * time.Minute)
	inService := []float64{1}
	ds := []demand{{wanted: true, wantedAt: fellBack}}
	f.shrink(m, ds, deps, inService, nil, t0)
	f.shrink(m, ds, deps, inService, nil, t0.Add(idle))
	if !w.drainBy.IsZero() {
		t.Fatalf("given up %v after the surplus began, %v after a request went elsewhere", idle, idle-10*time.Minute)
	}
	f.shrink(m, ds, deps, inService, nil, fellBack.Add(idle))
	if w.drainBy.IsZero() {
		t.Fatal("kept past the idle timeout")
	}
}

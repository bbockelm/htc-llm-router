package fleet

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/bbockelm/htc-llm-router/internal/config"
	"github.com/bbockelm/htc-llm-router/internal/metrics"
	"github.com/bbockelm/htc-llm-router/internal/perf"
	"github.com/bbockelm/htc-llm-router/internal/pool"
	"github.com/bbockelm/htc-llm-router/internal/sched"
	"github.com/bbockelm/htc-llm-router/internal/store"
	"github.com/bbockelm/htc-llm-router/internal/tunnel"
)

// removals is a pool that records what is submitted and removed.
type removals struct {
	mu          sync.Mutex
	submitted   []string
	deployments []string
	removed     []string
}

func (p *removals) Submit(_ context.Context, s pool.Spec) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	id := fmt.Sprintf("%d.0", 100+len(p.submitted))
	p.submitted = append(p.submitted, id)
	p.deployments = append(p.deployments, s.Deployment)
	return id, nil
}
func (p *removals) List(context.Context) ([]pool.Job, error)    { return nil, nil }
func (p *removals) Log(context.Context, string) (string, error) { return "", nil }
func (p *removals) Remove(_ context.Context, ids []string, _ string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.removed = append(p.removed, ids...)
	return nil
}

// newTestFleet builds a fleet with one model, m, and one deployment, d, whose
// knobs extra may add to.
func newTestFleet(t *testing.T, extra string) (*Fleet, *removals) {
	t.Helper()
	dir := t.TempDir()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	platform := runtime.GOOS + "/" + runtime.GOARCH
	file := filepath.Join(dir, "condor_config")
	text := fmt.Sprintf(`
LLM_ROUTER_INSTANCE = reconcile
LLM_ROUTER_STATE_DIR = %s
LLM_ROUTER_WORKER_LISTEN = 127.0.0.1:0
LLM_ROUTER_WORKER_ADVERTISE = localhost:7443
LLM_ROUTER_WORKER_BINARIES = %s=%s
LLM_ROUTER_MODELS = m
LLM_MODEL_m_DEPLOYMENTS = d
LLM_DEPLOYMENT_m_d_PLATFORM = %s
LLM_DEPLOYMENT_m_d_ENGINE_COMMAND = /bin/true
%s
`, dir, platform, self, platform, extra)
	if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(config.Options{File: file})
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(t.Context(), filepath.Join(dir, "router.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	p := &removals{}
	f, err := New(t.Context(), cfg, p, st, perf.NewBook(cfg.Models, cfg.Hardware), metrics.New(),
		slog.New(slog.NewTextHandler(io.Discard, nil)), func() tunnel.Endpoints { return tunnel.Endpoints{Direct: []string{"localhost:7443"}} })
	if err != nil {
		t.Fatal(err)
	}
	return f, p
}

func TestReconcileRemovesJobsOnce(t *testing.T) {
	f, p := newTestFleet(t, "")
	f.reconcile(t.Context(), []pool.Job{
		{ID: "1.0", WorkerID: "gone", State: pool.Running},
		{ID: "2.0", WorkerID: "gone", State: pool.Done, ExitCode: 1},
		{ID: "3.0", WorkerID: "gone", State: pool.Done, Removed: true},
	})
	slices.Sort(p.removed)
	if !slices.Equal(p.removed, []string{"1.0", "2.0"}) {
		t.Errorf("removed %v, want 1.0 and 2.0", p.removed)
	}
}

// TestRuntimeLimit: with a one-hour limit, a ten-minute startup and the
// ten-minute drain, a worker stops counting at 40 minutes and drains at 50.
func TestRuntimeLimit(t *testing.T) {
	f, _ := newTestFleet(t, "LLM_DEPLOYMENT_m_d_MAX_RUNTIME = 3600\nLLM_DEPLOYMENT_m_d_EXPECT_STARTUP = 600")
	m := f.cfg.Model("m")
	now := time.Now()
	for _, c := range []struct {
		ran              time.Duration
		expiring, drains bool
	}{
		{35 * time.Minute, false, false},
		{45 * time.Minute, true, false},
		{55 * time.Minute, true, true},
	} {
		w := &member{Worker: store.Worker{ID: "w", Model: "m", Deployment: "d"}, ready: true}
		f.workers = map[string]*member{"w": w}
		f.mu.Lock()
		f.expire(w, m.Deployment("d"), pool.Job{ID: "1.0", WorkerID: "w", State: pool.Running, StartedAt: now.Add(-c.ran)}, now)
		counted := f.supply(m, now)[0].ready
		f.mu.Unlock()
		if w.expiring != c.expiring || !w.drainBy.IsZero() != c.drains {
			t.Errorf("after %v: expiring %v, draining %v; want %v, %v", c.ran, w.expiring, !w.drainBy.IsZero(), c.expiring, c.drains)
		}
		if want := map[bool]int{false: 1, true: 0}[c.expiring]; counted != want {
			t.Errorf("after %v: %d ready in the supply, want %d", c.ran, counted, want)
		}
	}
}

// TestShrinkByDeploymentOrder: with deployment d listed before e, the worker
// of e is given up, though it is faster and busy. When the load needs e's
// worker, d's goes instead.
func TestShrinkByDeploymentOrder(t *testing.T) {
	platform := runtime.GOOS + "/" + runtime.GOARCH
	f, _ := newTestFleet(t, fmt.Sprintf(`LLM_MODEL_m_DEPLOYMENTS = d e
LLM_MODEL_m_MIN_WORKERS = 1
LLM_MODEL_m_MAX_WORKERS = 2
LLM_DEPLOYMENT_m_e_PLATFORM = %s
LLM_DEPLOYMENT_m_e_ENGINE_COMMAND = /bin/true`, platform))
	m := f.cfg.Model("m")
	const slow, fast = 0.2, 0.9
	for _, c := range []struct {
		name string
		d    demand
		want string
	}{
		{"idle", demand{inflight: 1}, "e"},
		{"the fast worker is needed", demand{interactiveRate: 0.5 * f.cfg.Scaling.TargetUtilization, inflight: 1}, "d"},
	} {
		wd := &member{Worker: store.Worker{ID: "wd", Model: "m", Deployment: "d"}, ready: true}
		we := &member{Worker: store.Worker{ID: "we", Model: "m", Deployment: "e"}, ready: true}
		f.workers = map[string]*member{"wd": wd, "we": we}
		ready := []sched.WorkerStat{
			{ID: "wd", Key: perf.Key{Model: "m", Deployment: "d"}, Speed: slow, Reliable: true},
			{ID: "we", Key: perf.Key{Model: "m", Deployment: "e"}, Speed: fast, Reliable: true, Inflight: 1},
		}
		deps := []supply{{name: "d", ready: 1, speed: slow}, {name: "e", ready: 1, speed: fast}}
		inService := []float64{slow, fast}
		now := time.Now()
		f.shrink(m, []demand{c.d}, time.Time{}, deps, inService, slices.Clone(ready), now)
		f.shrink(m, []demand{c.d}, time.Time{}, deps, inService, slices.Clone(ready), now.Add(f.cfg.Scaling.IdleTimeout.D()))
		var gone []string
		for _, w := range []*member{wd, we} {
			if !w.drainBy.IsZero() {
				gone = append(gone, w.Deployment)
			}
		}
		if !slices.Equal(gone, []string{c.want}) {
			t.Errorf("%s: gave up workers of %v, want %s", c.name, gone, c.want)
		}
	}
}

// TestStartupMeasuredOnlyWhenSeen: a worker that reports starting and then
// ready has its startup recorded. One that is ready when it connects, as
// after the router restarts, has been running for longer than it took to
// start, and is not measured.
func TestStartupMeasuredOnlyWhenSeen(t *testing.T) {
	for _, sawStart := range []bool{true, false} {
		f, _ := newTestFleet(t, "LLM_DEPLOYMENT_m_d_EXPECT_STARTUP = 600")
		now := time.Now()
		c := &tunnel.Conn{Hello: tunnel.Hello{Hardware: "H"}}
		w := &member{Worker: store.Worker{ID: "w", Model: "m", Deployment: "d", JobID: "1.0"}, conn: c,
			status: tunnel.Starting, ready: true, readyAt: now.Add(-time.Minute)}
		f.workers = map[string]*member{"w": w}
		// Its benchmark, as when it was put in service.
		f.book.SetBenchmark(perf.Key{Hardware: "H", Model: "m", Deployment: "d"}, 1, 500, map[int]float64{1: 50}, now)
		if sawStart {
			var wg sync.WaitGroup
			f.observe(t.Context(), slog.New(slog.DiscardHandler), w, c, &wg, tunnel.Status{State: tunnel.Starting})
		}
		f.reconcile(t.Context(), []pool.Job{{ID: "1.0", WorkerID: "w", State: pool.Running, StartedAt: now.Add(-6 * time.Minute)}})
		p, _ := f.book.Measured(perf.Key{Hardware: "H", Model: "m", Deployment: "d"})
		got := f.book.Get(perf.Key{Hardware: "H", Model: "m", Deployment: "d"}).StartupSeconds
		switch {
		case sawStart && (!p.StartupMeasured || math.Abs(got-300) > 1):
			t.Errorf("seen starting: startup %v, measured %v; want 300, true", got, p.StartupMeasured)
		case !sawStart && (p.StartupMeasured || got != 600):
			t.Errorf("ready on connecting: startup %v, measured %v; want the configured 600, false", got, p.StartupMeasured)
		}
	}
}

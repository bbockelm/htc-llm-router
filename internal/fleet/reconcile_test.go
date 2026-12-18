package fleet

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"testing"

	"github.com/bbockelm/htc-llm-router/internal/config"
	"github.com/bbockelm/htc-llm-router/internal/metrics"
	"github.com/bbockelm/htc-llm-router/internal/perf"
	"github.com/bbockelm/htc-llm-router/internal/pool"
	"github.com/bbockelm/htc-llm-router/internal/store"
	"github.com/bbockelm/htc-llm-router/internal/tunnel"
)

// removals is a pool that records what is removed.
type removals struct {
	mu      sync.Mutex
	removed []string
}

func (p *removals) Submit(context.Context, pool.Spec) (string, error) { return "", nil }
func (p *removals) List(context.Context) ([]pool.Job, error)          { return nil, nil }
func (p *removals) Log(context.Context, string) (string, error)       { return "", nil }
func (p *removals) Remove(_ context.Context, ids []string, _ string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.removed = append(p.removed, ids...)
	return nil
}

func TestReconcileRemovesJobsOnce(t *testing.T) {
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
`, dir, platform, self, platform)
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
	defer func() { _ = st.Close() }()
	p := &removals{}
	f, err := New(t.Context(), cfg, p, st, perf.NewBook(cfg.Models, cfg.Hardware), metrics.New(),
		slog.New(slog.NewTextHandler(io.Discard, nil)), func() tunnel.Endpoints { return tunnel.Endpoints{} })
	if err != nil {
		t.Fatal(err)
	}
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

package router

import (
	"bytes"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/htcondor/cedar/security"
	htcondor "github.com/htcondor/golang-htcondor"

	"github.com/bbockelm/htc-llm-router/internal/config"
	"github.com/bbockelm/htc-llm-router/internal/testbin"
)

// TestHTCondor runs workers as jobs of a real pool, which reach the router only
// through the collector's connection broker.
func TestHTCondor(t *testing.T) {
	if testing.Short() {
		t.Skip("starts an HTCondor pool")
	}
	p := newPool(t)
	h, collector, tokenFile := p.h, p.collector, p.tokenFile
	dir := t.TempDir()
	weights := filepath.Join(dir, "weights.gguf")
	if err := os.WriteFile(weights, []byte("not really"), 0o600); err != nil {
		t.Fatal(err)
	}
	platform := runtime.GOOS + "/" + runtime.GOARCH
	// The engine only starts if the weights have been transferred.
	// The router's knobs go on top of the pool's own configuration.
	text := fmt.Sprintf(`
include : %s
LLM_ROUTER_INSTANCE = integration
LLM_ROUTER_STATE_DIR = $(CONFIG_ROOT)/state
LLM_ROUTER_API_LISTEN = 127.0.0.1:0
LLM_ROUTER_METRICS_LISTEN = 127.0.0.1:0
LLM_ROUTER.CCB_ADDRESS = %s
LLM_ROUTER_WORKER_CCB_TOKEN_FILE = %s
LLM_ROUTER_WORKER_BINARIES = %s=%s
LLM_ROUTER_SCALING_INTERVAL = 2
LLM_ROUTER_INTERACTIVE_TIMEOUT = 3 * $(MINUTE)
LLM_ROUTER_MODELS = test
LLM_MODEL_test_NAME = test-model
LLM_MODEL_test_ALIASES = gpt-test
LLM_MODEL_test_MAX_WORKERS = 1
LLM_MODEL_test_DEPLOYMENTS = fake
LLM_DEPLOYMENT_test_fake_PLATFORM = %s
LLM_DEPLOYMENT_test_fake_SLOTS = 2
LLM_DEPLOYMENT_test_fake_MODEL_URL = file://%s
LLM_DEPLOYMENT_test_fake_REQUIREMENTS = TARGET.LLMReliable
LLM_DEPLOYMENT_test_fake_SUBMIT @=end
    request_cpus = 1
    request_memory = 128MB
    request_disk = 64MB
@end
LLM_DEPLOYMENT_test_fake_ENGINE_COMMAND = /bin/sh -c 'grep -q really {{.ModelPath}} && exec %s -listen 127.0.0.1:{{.Port}} -decode 2000'
`, h.GetConfigFile(), collector, tokenFile, platform, testbin.Path(t, "htc-llm-worker"), platform, weights, testbin.Path(t, "htc-llm-fake-engine"))
	file := filepath.Join(dir, "condor_config")
	if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(config.Options{File: file})
	if err != nil {
		t.Fatal(err)
	}
	r, err := Start(t.Context(), cfg, testLogger(t))
	if err != nil {
		t.Fatal(err)
	}
	e := &env{Router: r, t: t, cfg: cfg}
	defer func() {
		if t.Failed() {
			h.PrintStarterLogs()
		}
		_ = e.Stop()
	}()

	resp := e.post("/v1/chat/completions", "alice", "", chat("hello", 5, false))
	if b := read(t, resp); resp.StatusCode != 200 || !strings.Contains(b, words(5)) {
		t.Fatalf("%d %s", resp.StatusCode, b)
	}
	resp = e.post("/v1/chat/completions", "alice", "", chat("hello", 200, true))
	defer func() { _ = resp.Body.Close() }()
	if s := readStream(t, resp.Body, nil); s.text != words(200) || !s.done {
		t.Errorf("stream: %+v", s)
	}
	st := e.get(e.Admin, "/status")
	for _, want := range []string{`"via": "ccb"`, `"reliable": true`} {
		if !strings.Contains(st, want) {
			t.Errorf("no %s in %s", want, st)
		}
	}
	e.eventually("startup time recorded", func() bool {
		return strings.Contains(e.get(e.Admin, "/metrics"), "htc_llm_worker_startup_seconds_count")
	})

	// After a restart the broker gives the router a new address. The old job
	// cannot find it, so it is replaced by one that can.
	if err := e.Stop(); err != nil {
		t.Fatal(err)
	}
	if r, err = Start(t.Context(), cfg, testLogger(t)); err != nil {
		t.Fatal(err)
	}
	e.Router = r
	resp = e.post("/v1/chat/completions", "bob", "", chat("again", 5, false))
	if b := read(t, resp); resp.StatusCode != 200 {
		t.Fatalf("after a restart: %d %s", resp.StatusCode, b)
	}
	if st := e.get(e.Admin, "/status"); !strings.Contains(st, `"user": "alice"`) {
		t.Errorf("usage was not kept: %s", st)
	}
	if err := e.Stop(); err != nil {
		t.Fatal(err)
	}
	t.Run("unreachable", func(t *testing.T) { testUnreachable(t, text) })
	t.Run("broken worker", func(t *testing.T) { testBrokenWorker(t, text) })
	t.Run("failing engine", func(t *testing.T) { testFailingEngine(t, text) })
}

// testPool is a personal HTCondor pool with one partitionable, reliable slot.
type testPool struct {
	h *htcondor.CondorTestHarness
	// collector is the collector's host:port, which is also the broker's.
	collector string
	// tokenFile holds an IDTOKEN with READ authorization for the broker.
	tokenFile string
}

func newPool(t *testing.T) testPool {
	t.Helper()
	h := htcondor.SetupCondorHarnessWithConfig(t, `
NUM_CPUS = 2
MEMORY = 4096
SLOT_TYPE_1 = 100%
SLOT_TYPE_1_PARTITIONABLE = True
NUM_SLOTS_TYPE_1 = 1
LLMReliable = True
STARTD_ATTRS = $(STARTD_ATTRS) LLMReliable
`)
	t.Setenv("CONDOR_CONFIG", h.GetConfigFile())
	if err := h.WaitForSchedd(60 * time.Second); err != nil {
		t.Fatal(err)
	}
	if err := h.WaitForStartd(60 * time.Second); err != nil {
		t.Fatal(err)
	}
	collector := strings.Trim(h.GetCollectorAddr(), "<>")
	collector, _, _ = strings.Cut(collector, "?")

	dir := t.TempDir()
	// This pool authenticates everyone, so workers need a token for the broker.
	now := time.Now().Unix()
	token, err := security.GenerateJWT(h.GetPasswordDir(), "POOL", "llm-worker@"+htcondor.HarnessTrustDomain,
		htcondor.HarnessTrustDomain, now-60, now+3600, []string{"READ"})
	if err != nil {
		t.Fatal(err)
	}
	tokenFile := filepath.Join(dir, "worker.token")
	if err := os.WriteFile(tokenFile, []byte(token), 0o600); err != nil {
		t.Fatal(err)
	}
	return testPool{h: h, collector: collector, tokenFile: tokenFile}
}

// testUnreachable starts workers that the broker refuses. The reason has to
// survive the job.
func testUnreachable(t *testing.T, text string) {
	file := filepath.Join(t.TempDir(), "condor_config")
	if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(config.Options{File: file})
	if err != nil {
		t.Fatal(err)
	}
	cfg.Workers.CCB.WorkerTokenFile = ""
	cfg.Workers.OrphanTimeout = config.Duration(3 * time.Second)
	cfg.Instance = "unreachable"
	cfg.Models[0].MinWorkers = 1
	var logged syncBuffer
	r, err := Start(t.Context(), cfg, slog.New(slog.NewTextHandler(&logged, nil)))
	if err != nil {
		t.Fatal(err)
	}
	e := &env{Router: r, t: t, cfg: cfg}
	defer func() { _ = e.Stop() }()
	e.eventually("failure counted", func() bool {
		return strings.Contains(e.get(e.Admin, "/metrics"), `stage="connect"} 1`)
	})
	if !strings.Contains(logged.String(), "server requires authentication") {
		t.Errorf("the log does not say why: %s", logged.String())
	}
	out, err := exec.Command("condor_q", "-allusers", "-constraint", `HTCLLMInstance == "unreachable" && JobStatus == 4`, "-af", "ExitCode").CombinedOutput()
	if err != nil || strings.TrimSpace(string(out)) != "" {
		t.Errorf("finished job still in the queue: %v %q", err, out)
	}
}

// syncBuffer is a log that can be read while it is written.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// testBrokenWorker runs a worker that cannot start, as when a container
// image's entry point takes the place of the worker. The router reports what
// the job wrote and cleans up after it.
func testBrokenWorker(t *testing.T, text string) {
	dir := t.TempDir()
	broken := filepath.Join(dir, "broken-worker")
	if err := os.WriteFile(broken, []byte("#!/bin/sh\necho 'no such engine' >&2\nexit 127\n"), 0o755); err != nil { //nolint:gosec // a test executable
		t.Fatal(err)
	}
	file := filepath.Join(dir, "condor_config")
	if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(config.Options{File: file})
	if err != nil {
		t.Fatal(err)
	}
	for platform := range cfg.Workers.Binaries {
		cfg.Workers.Binaries[platform] = broken
	}
	cfg.Instance = "broken"
	cfg.Models[0].MinWorkers = 1
	var logged syncBuffer
	r, err := Start(t.Context(), cfg, slog.New(slog.NewTextHandler(&logged, nil)))
	if err != nil {
		t.Fatal(err)
	}
	e := &env{Router: r, t: t, cfg: cfg}
	defer func() { _ = e.Stop() }()
	e.eventually("failure counted", func() bool {
		return strings.Contains(e.get(e.Admin, "/metrics"), `stage="connect"} 1`)
	})
	if l := logged.String(); !strings.Contains(l, "no such engine") || !strings.Contains(l, "exit_code=127") {
		t.Errorf("the log does not say why: %s", l)
	}
	e.eventually("finished job removed", func() bool {
		out, err := exec.Command("condor_q", "-allusers", "-constraint", `HTCLLMInstance == "broken" && JobStatus == 4`, "-af", "ExitCode").CombinedOutput()
		return err == nil && strings.TrimSpace(string(out)) == ""
	})
}

// testFailingEngine runs a worker whose engine exits. The router reports what
// the engine wrote and removes the job.
func testFailingEngine(t *testing.T, text string) {
	file := filepath.Join(t.TempDir(), "condor_config")
	if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(config.Options{File: file})
	if err != nil {
		t.Fatal(err)
	}
	cfg.Models[0].Deployments[0].Engine.Command = config.Args{"/bin/sh", "-c", "echo no libraries >&2; exit 127"}
	cfg.Instance = "failing"
	cfg.Models[0].MinWorkers = 1
	var logged syncBuffer
	r, err := Start(t.Context(), cfg, slog.New(slog.NewTextHandler(&logged, nil)))
	if err != nil {
		t.Fatal(err)
	}
	e := &env{Router: r, t: t, cfg: cfg}
	defer func() { _ = e.Stop() }()
	e.eventually("engine failure reported", func() bool {
		return strings.Contains(logged.String(), "no libraries")
	})
	e.eventually("job gone", func() bool {
		out, err := exec.Command("condor_q", "-allusers", "-constraint", `HTCLLMInstance == "failing" && JobStatus != 1 && JobStatus != 2`, "-af", "ClusterId").CombinedOutput()
		return err == nil && strings.TrimSpace(string(out)) == ""
	})
}

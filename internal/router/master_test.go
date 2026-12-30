package router

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"

	htcondor "github.com/htcondor/golang-htcondor"

	"github.com/bbockelm/htc-llm-router/internal/testbin"
)

// TestUnderMaster has condor_master run the router as one of its daemons. The
// router's ad reaches the collector, and condor_off stops it and withdraws
// the ad.
func TestUnderMaster(t *testing.T) {
	if testing.Short() {
		t.Skip("starts an HTCondor pool")
	}
	platform := runtime.GOOS + "/" + runtime.GOARCH
	h := htcondor.SetupCondorHarnessWithConfig(t, "")
	if err := h.WaitForSchedd(60 * time.Second); err != nil {
		t.Fatal(err)
	}
	// The pool's collector picks its port when it starts, so the router joins
	// afterwards, told where the collector is.
	collector := strings.Trim(h.GetCollectorAddr(), "<>")
	collector, _, _ = strings.Cut(collector, "?")
	f, err := os.OpenFile(h.GetConfigFile(), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, err = fmt.Fprintf(f, `
DAEMON_LIST = $(DAEMON_LIST) LLM_ROUTER
DC_DAEMON_LIST = + LLM_ROUTER
LLM_ROUTER = %s
LLM_ROUTER.COLLECTOR_HOST = %s
LLM_ROUTER_UPDATE_INTERVAL = 2
LLM_ROUTER_API_LISTEN = 127.0.0.1:0
LLM_ROUTER_METRICS_LISTEN = 127.0.0.1:0
LLM_ROUTER_WORKER_LISTEN = 127.0.0.1:0
LLM_ROUTER_WORKER_ADVERTISE = 127.0.0.1:1
LLM_ROUTER_WORKER_BINARIES = %s=%s
LLM_ROUTER_MODELS = test
LLM_MODEL_test_NAME = test-model
LLM_MODEL_test_DEPLOYMENTS = fake
LLM_DEPLOYMENT_test_fake_PLATFORM = %s
LLM_DEPLOYMENT_test_fake_ENGINE_COMMAND = /bin/true
`, testbin.Path(t, "htc-llm-router"), collector, platform, testbin.Path(t, "htc-llm-worker"), platform)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if t.Failed() {
			b, _ := os.ReadFile(filepath.Join(h.GetLogDir(), "LlmRouterLog"))
			t.Logf("LlmRouterLog:\n%s", b)
			b, _ = os.ReadFile(filepath.Join(h.GetLogDir(), "MasterLog"))
			t.Logf("MasterLog:\n%s", b)
		}
	}()
	condor := func(args ...string) string {
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, args[0], args[1:]...) //nolint:gosec // test
		cmd.Env = append(os.Environ(), "CONDOR_CONFIG="+h.GetConfigFile())
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %v\n%s", args, err, out)
		}
		return string(out)
	}
	ad := func() string {
		return condor("condor_status", "-any", "-constraint", `MyType == "LLMRouter"`,
			"-af", "Name", "LLMRouterURL", "LLMModels", "LLMModelAds[0].State")
	}
	wait := func(what string, f func() bool) {
		t.Helper()
		for deadline := time.Now().Add(60 * time.Second); time.Now().Before(deadline); time.Sleep(500 * time.Millisecond) {
			if f() {
				return
			}
		}
		t.Fatalf("timed out: %s; router ads: %q", what, ad())
	}

	condor("condor_reconfig")
	// The router picks its API port; the ad gives the address it listens on.
	adRE := regexp.MustCompile(`^llm_router@\S+ (http://127\.0\.0\.1:\d+/v1) \{ "test-model" \} cold$`)
	var url string
	wait("router ad", func() bool {
		m := adRE.FindStringSubmatch(strings.TrimSpace(ad()))
		if m != nil {
			url = m[1]
		}
		return m != nil
	})
	want := url + ` { "test-model" } cold`
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url+"/models", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("the advertised URL does not answer: %v", err)
	}
	_ = resp.Body.Close()
	log := func() string {
		b, _ := os.ReadFile(filepath.Join(h.GetLogDir(), "LlmRouterLog"))
		return string(b)
	}
	wait("ready sent to the master", func() bool { return strings.Contains(log(), "DC_SET_READY sent") })

	// A reconfiguration leaves the router running.
	condor("condor_reconfig")
	wait("reconfiguration noticed", func() bool { return strings.Contains(log(), "take effect when the router restarts") })
	if !strings.Contains(ad(), want) {
		t.Errorf("after condor_reconfig: %q", ad())
	}

	condor("condor_off", "-daemon", "LLM_ROUTER")
	wait("ad withdrawn", func() bool { return strings.TrimSpace(ad()) == "" })
	wait("router stopped", func() bool { return strings.Contains(log(), "stopping") })
}

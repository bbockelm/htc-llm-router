package router

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/bbockelm/htc-llm-router/internal/config"
	"github.com/bbockelm/htc-llm-router/internal/testbin"
)

// TestHTCondorLlamaCpp is the whole path: a request starts an HTCondor job,
// file transfer brings the weights, llama.cpp serves them, and the worker
// dials the router by host name. It needs condor_master and llama-server on
// PATH and the absolute path of a GGUF in HTC_LLM_TEST_TINY_GGUF. `make test`
// fetches stories260K (1.2 MB), whose text is nonsense but whose replies are real.
func TestHTCondorLlamaCpp(t *testing.T) {
	if testing.Short() {
		t.Skip("starts an HTCondor pool")
	}
	model := os.Getenv("HTC_LLM_TEST_TINY_GGUF")
	if model == "" {
		t.Skip("HTC_LLM_TEST_TINY_GGUF is not set")
	}
	if !filepath.IsAbs(model) {
		t.Fatalf("HTC_LLM_TEST_TINY_GGUF must be an absolute path, not %q", model)
	}
	// Jobs do not inherit PATH.
	server, err := exec.LookPath("llama-server")
	if err != nil {
		t.Skip("llama-server is not on PATH")
	}
	p := newPool(t)
	workers := listenLocal(t)
	_, port, _ := net.SplitHostPort(workers.Addr().String())
	platform := runtime.GOOS + "/" + runtime.GOARCH
	text := fmt.Sprintf(`
include : %s
LLM_ROUTER_INSTANCE = llamacpp
LLM_ROUTER_STATE_DIR = $(CONFIG_ROOT)/state-llamacpp
LLM_ROUTER_API_LISTEN = 127.0.0.1:0
LLM_ROUTER_METRICS_LISTEN = 127.0.0.1:0
LLM_ROUTER_WORKER_LISTEN = 127.0.0.1:%s
LLM_ROUTER_WORKER_ADVERTISE = localhost:%s
LLM_ROUTER_WORKER_BINARIES = %s=%s
LLM_ROUTER_SCALING_INTERVAL = 2
LLM_ROUTER_INTERACTIVE_TIMEOUT = 3 * $(MINUTE)
LLM_ROUTER_MODELS = hello
LLM_MODEL_hello_NAME = hello
LLM_MODEL_hello_CONTEXT_LENGTH = 256
LLM_MODEL_hello_MAX_WORKERS = 1
LLM_MODEL_hello_DEPLOYMENTS = cpu
LLM_DEPLOYMENT_hello_cpu_PLATFORM = %s
LLM_DEPLOYMENT_hello_cpu_SLOTS = 2
LLM_DEPLOYMENT_hello_cpu_MODEL_URL = file://%s
LLM_DEPLOYMENT_hello_cpu_REQUIREMENTS = TARGET.LLMReliable
LLM_DEPLOYMENT_hello_cpu_SUBMIT @=end
    request_cpus = 1
    request_memory = 256MB
    request_disk = 64MB
@end
LLM_DEPLOYMENT_hello_cpu_ENGINE_CONTINUATION = llama.cpp
LLM_DEPLOYMENT_hello_cpu_ENGINE_COMMAND = %s -m {{.ModelPath}} --alias {{.Model}} --host 127.0.0.1 --port {{.Port}} -np {{.Slots}} -c {{.TotalContext}} -t 1
`, p.h.GetConfigFile(), port, port, platform, testbin.Path(t, "htc-llm-worker"), platform, model, server)
	file := filepath.Join(t.TempDir(), "condor_config")
	if err := os.WriteFile(file, []byte(text), 0o600); err != nil { //nolint:gosec // a test directory; the model path is the tester's
		t.Fatal(err)
	}
	cfg, err := config.Load(config.Options{File: file})
	if err != nil {
		t.Fatal(err)
	}
	r, err := startOn(t.Context(), cfg, testLogger(t), workers)
	if err != nil {
		t.Fatal(err)
	}
	e := &env{Router: r, t: t, cfg: cfg}
	defer func() {
		if t.Failed() {
			p.h.PrintStarterLogs()
		}
		_ = e.Stop()
	}()

	// No worker exists yet: this request starts the job.
	req := chat("Hello", 8, false)
	req["model"] = "hello"
	resp := e.post("/v1/chat/completions", "alice", "", req)
	var out struct {
		Model   string
		Choices []struct{ Message struct{ Content string } }
		Usage   struct {
			CompletionTokens int `json:"completion_tokens"`
		}
	}
	body := read(t, resp)
	if err := json.Unmarshal([]byte(body), &out); err != nil || resp.StatusCode != 200 || len(out.Choices) == 0 {
		t.Fatalf("%d %v: %s", resp.StatusCode, err, body)
	}
	if out.Model != "hello" || out.Usage.CompletionTokens == 0 || out.Choices[0].Message.Content == "" {
		t.Errorf("model %q, %d tokens: %s", out.Model, out.Usage.CompletionTokens, body)
	}

	req = chat("Once upon a time", 16, true)
	req["model"] = "hello"
	req["stream_options"] = map[string]any{"include_usage": true}
	resp = e.post("/v1/chat/completions", "bob", "", req)
	defer func() { _ = resp.Body.Close() }()
	if s := readStream(t, resp.Body, nil); !s.done || s.text == "" || s.usage["completion_tokens"] == nil {
		t.Errorf("stream: %+v", s)
	}

	st := e.get(e.Admin, "/status")
	for _, want := range []string{`"via": "direct"`, `"user": "alice"`, `"user": "bob"`} {
		if !strings.Contains(st, want) {
			t.Errorf("no %s in %s", want, st)
		}
	}
	jobs, err := exec.Command("condor_q", "-allusers", "-constraint", `HTCLLMInstance == "llamacpp" && JobStatus == 2`, "-af", "ClusterId").CombinedOutput()
	if err != nil || strings.TrimSpace(string(jobs)) == "" {
		t.Errorf("no running job: %v %q", err, jobs)
	}
}

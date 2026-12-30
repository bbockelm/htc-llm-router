package router

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/bbockelm/htc-llm-router/internal/config"
	"github.com/bbockelm/htc-llm-router/internal/testbin"
)

func TestMain(m *testing.M) {
	code := m.Run()
	testbin.Cleanup()
	os.Exit(code)
}

type testLog struct{ t *testing.T }

func (l testLog) Write(b []byte) (int, error) {
	l.t.Log(strings.TrimSpace(string(b)))
	return len(b), nil
}

func testLogger(t *testing.T) *slog.Logger {
	return slog.New(slog.NewTextHandler(testLog{t}, &slog.HandlerOptions{Level: slog.LevelDebug}))
}

// env is a router on this machine with workers as local processes.
type env struct {
	*Router
	t   *testing.T
	cfg *config.Config
}

type opts struct {
	minWorkers, maxWorkers, slots int
	decode                        float64
	continuation                  string
	// engine replaces the fake engine's command.
	engine string
	extra  string
	// adminKeys, when not nil, is written to LLM_ROUTER_ADMIN_KEY_FILE.
	adminKeys *string
}

// listenLocal is a listener on a port the system picks, open until the test
// ends, for the router to serve workers on.
func listenLocal(t *testing.T) net.Listener {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	return l
}

func start(t *testing.T, o opts) *env {
	t.Helper()
	cfg, workers := configure(t, o)
	r, err := startOn(t.Context(), cfg, testLogger(t), workers)
	if err != nil {
		t.Fatal(err)
	}
	e := &env{Router: r, t: t, cfg: cfg}
	t.Cleanup(func() {
		if err := r.Stop(); err != nil {
			t.Error(err)
		}
	})
	return e
}

// configure is the configuration start uses, and the listener for workers.
func configure(t *testing.T, o opts) (*config.Config, net.Listener) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "keys"), []byte("# front end\nsesame\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if o.adminKeys != nil {
		if err := os.WriteFile(filepath.Join(dir, "admin-keys"), []byte(*o.adminKeys), 0o600); err != nil {
			t.Fatal(err)
		}
		o.extra += "\nLLM_ROUTER_ADMIN_KEY_FILE = $(CONFIG_ROOT)/admin-keys\n"
	}
	platform := runtime.GOOS + "/" + runtime.GOARCH
	workers := listenLocal(t)
	addr := workers.Addr().String()
	engine := o.engine
	if engine == "" {
		engine = fmt.Sprintf("%s -listen unix:{{.Socket}} -slots {{.Slots}} -decode %g -prefill 20000 -load 200ms",
			testbin.Path(t, "htc-llm-fake-engine"), o.decode)
	}
	text := fmt.Sprintf(`
LLM_ROUTER_INSTANCE = test
LLM_ROUTER_STATE_DIR = $(CONFIG_ROOT)/state
LLM_ROUTER_POOL = local
LLM_ROUTER_API_LISTEN = 127.0.0.1:0
LLM_ROUTER_METRICS_LISTEN = 127.0.0.1:0
LLM_ROUTER_API_KEY_FILE = $(CONFIG_ROOT)/keys
LLM_ROUTER_WORKER_LISTEN = %s
LLM_ROUTER_WORKER_ADVERTISE = %s
LLM_ROUTER_WORKER_BINARIES = %s=%s
LLM_ROUTER_WORKER_GRACE = 5
LLM_ROUTER_SCALING_INTERVAL = 1
LLM_ROUTER_IDLE_TIMEOUT = $(HOUR)
LLM_ROUTER_MODELS = test
LLM_MODEL_test_NAME = test-model
LLM_MODEL_test_ALIASES = gpt-test
LLM_MODEL_test_APIS = chat completions messages embeddings
LLM_MODEL_test_MIN_WORKERS = %d
LLM_MODEL_test_MAX_WORKERS = %d
LLM_MODEL_test_DEPLOYMENTS = fake
LLM_DEPLOYMENT_fake_PLATFORM = %s
LLM_DEPLOYMENT_fake_SLOTS = %d
LLM_DEPLOYMENT_fake_HARDWARE = Test GPU
LLM_DEPLOYMENT_fake_ENGINE_COMMAND = %s
LLM_DEPLOYMENT_fake_ENGINE_CONTINUATION = %s
%s
`, addr, addr, platform, testbin.Path(t, "htc-llm-worker"), o.minWorkers, o.maxWorkers, platform, o.slots,
		engine, o.continuation, o.extra)
	file := filepath.Join(dir, "condor_config")
	if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(config.Options{File: file})
	if err != nil {
		t.Fatal(err)
	}
	return cfg, workers
}

func (e *env) post(path, user, prio string, body map[string]any) *http.Response {
	e.t.Helper()
	raw, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(e.t.Context(), http.MethodPost, "http://"+e.API+path, bytes.NewReader(raw))
	if err != nil {
		e.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer sesame")
	req.Header.Set("X-HTC-User", user)
	if prio != "" {
		req.Header.Set("X-HTC-Priority", prio)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Error(err)
		return &http.Response{StatusCode: 0, Body: http.NoBody}
	}
	return resp
}

func chat(text string, tokens int, stream bool) map[string]any {
	return map[string]any{"model": "gpt-test", "max_tokens": tokens, "stream": stream,
		"messages": []map[string]string{{"role": "user", "content": text}}}
}

func read(t *testing.T, r *http.Response) string {
	t.Helper()
	defer func() { _ = r.Body.Close() }()
	b, err := io.ReadAll(r.Body)
	if err != nil {
		t.Error(err)
	}
	return string(b)
}

// words is what the fake engine says when it is never interrupted.
func words(n int) string {
	var b strings.Builder
	for i := range n {
		fmt.Fprintf(&b, "w%d ", i)
	}
	return b.String()
}

type streamed struct {
	text, ids string
	usage     map[string]any
	done      bool
	events    int
}

func readStream(t *testing.T, r io.Reader, each func(text string)) streamed {
	t.Helper()
	var s streamed
	seen := map[string]bool{}
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		data, ok := strings.CutPrefix(sc.Text(), "data: ")
		if !ok {
			continue
		}
		if data == "[DONE]" {
			s.done = true
			continue
		}
		var c struct {
			ID      string
			Choices []struct{ Delta struct{ Content string } }
			Usage   map[string]any
			Error   any
		}
		if err := json.Unmarshal([]byte(data), &c); err != nil {
			t.Fatalf("%v in %q", err, data)
		}
		if c.Error != nil {
			t.Fatalf("error event: %s", data)
		}
		s.events++
		if !seen[c.ID] {
			seen[c.ID] = true
			s.ids += c.ID + " "
		}
		if len(c.Choices) > 0 {
			s.text += c.Choices[0].Delta.Content
		}
		if c.Usage != nil {
			s.usage = c.Usage
		}
		if each != nil {
			each(s.text)
		}
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	return s
}

func (e *env) get(addr, path string) string {
	e.t.Helper()
	req, _ := http.NewRequestWithContext(e.t.Context(), http.MethodGet, "http://"+addr+path, nil)
	req.Header.Set("Authorization", "Bearer sesame")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	return read(e.t, resp)
}

func (e *env) metric(line string) float64 {
	e.t.Helper()
	m := regexp.MustCompile(`(?m)^` + regexp.QuoteMeta(line) + ` (\S+)$`).FindStringSubmatch(e.get(e.Admin, "/metrics"))
	if m == nil {
		return 0
	}
	v, _ := strconv.ParseFloat(m[1], 64)
	return v
}

func (e *env) eventually(what string, f func() bool) {
	e.t.Helper()
	for deadline := time.Now().Add(60 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if f() {
			return
		}
	}
	e.t.Fatalf("timed out: %s\n%s", what, e.get(e.Admin, "/status"))
}

func (e *env) waitWorkers(n int) {
	e.t.Helper()
	e.eventually(fmt.Sprintf("%d workers in service", n), func() bool {
		return e.metric(`htc_llm_workers{deployment="fake",model="test-model",state="in_service"}`) == float64(n)
	})
}

// killBusy kills, without warning, a worker that is running a request, as if its
// machine had been unplugged. The engine goes with it.
func (e *env) killBusy() {
	e.t.Helper()
	var st struct {
		Models []struct {
			InService []struct {
				ID       string
				Inflight int
			} `json:"in_service"`
		}
	}
	if err := json.Unmarshal([]byte(e.get(e.Admin, "/status")), &st); err != nil {
		e.t.Fatal(err)
	}
	for _, w := range st.Models[0].InService {
		if w.Inflight == 0 {
			continue
		}
		dir := filepath.Join(e.cfg.StateDir, "workers", w.ID)
		out, err := exec.Command("pgrep", "-f", e.cfg.Workers.Binaries[runtime.GOOS+"/"+runtime.GOARCH]).Output() //nolint:gosec // test
		if err != nil {
			e.t.Fatal(err)
		}
		for f := range strings.FieldsSeq(string(out)) {
			pid, _ := strconv.Atoi(f)
			if cwd(pid) != resolved(dir) {
				continue
			}
			kids, _ := exec.Command("pgrep", "-P", f).Output() //nolint:gosec // test
			_ = syscall.Kill(pid, syscall.SIGKILL)
			for k := range strings.FieldsSeq(string(kids)) {
				n, _ := strconv.Atoi(k)
				_ = syscall.Kill(n, syscall.SIGKILL)
			}
			e.t.Logf("killed worker %s (pid %d)", w.ID, pid)
			return
		}
	}
	e.t.Fatal("no busy worker found")
}

func resolved(p string) string {
	r, err := filepath.EvalSymlinks(p)
	if err != nil {
		return p
	}
	return r
}

func cwd(pid int) string {
	if d, err := os.Readlink(fmt.Sprintf("/proc/%d/cwd", pid)); err == nil {
		return d
	}
	out, _ := exec.Command("lsof", "-a", "-p", strconv.Itoa(pid), "-d", "cwd", "-Fn").Output() //nolint:gosec // test
	for l := range strings.Lines(string(out)) {
		if n, ok := strings.CutPrefix(l, "n"); ok {
			return resolved(strings.TrimSpace(n))
		}
	}
	return ""
}

func TestColdStartAndEveryAPI(t *testing.T) {
	e := start(t, opts{maxWorkers: 1, slots: 4, decode: 2000})

	if got := e.get(e.API, "/v1/models"); !strings.Contains(got, `"state": "cold"`) || !strings.Contains(got, `"id": "gpt-test"`) {
		t.Fatalf("models before the first request: %s", got)
	}
	// The first request starts the first worker and waits for it.
	resp := e.post("/v1/chat/completions", "alice", "", chat("hello there", 5, false))
	var c struct {
		Model   string
		Choices []struct{ Message struct{ Content string } }
		Usage   struct {
			Completion int `json:"completion_tokens"`
		}
	}
	body := read(t, resp)
	if err := json.Unmarshal([]byte(body), &c); err != nil || resp.StatusCode != 200 {
		t.Fatalf("%d %v %s", resp.StatusCode, err, body)
	}
	if c.Choices[0].Message.Content != words(5) || c.Usage.Completion != 5 || c.Model != "test-model" {
		t.Fatalf("answer: %+v", c)
	}
	if got := e.get(e.API, "/v1/models/test-model"); !strings.Contains(got, `"state": "ready"`) {
		t.Fatalf("model after: %s", got)
	}

	resp = e.post("/v1/chat/completions", "alice", "", chat("hello", 20, true))
	defer func() { _ = resp.Body.Close() }()
	s := readStream(t, resp.Body, nil)
	if s.text != words(20) || !s.done {
		t.Fatalf("stream: %+v", s)
	}
	if s.usage != nil {
		t.Errorf("client got a usage event it did not ask for: %v", s.usage)
	}
	asked := chat("hello", 20, true)
	asked["stream_options"] = map[string]any{"include_usage": true}
	resp = e.post("/v1/chat/completions", "alice", "", asked)
	if s = readStream(t, resp.Body, nil); s.usage["completion_tokens"] != 20.0 {
		t.Errorf("usage asked for: %v", s.usage)
	}

	got := read(t, e.post("/v1/completions", "alice", "", map[string]any{"model": "test-model", "prompt": "x", "max_tokens": 3}))
	if !strings.Contains(got, words(3)) {
		t.Errorf("completions: %s", got)
	}
	got = read(t, e.post("/v1/messages", "alice", "", chat("x", 3, true)))
	if !strings.Contains(got, "event: message_stop") || !strings.Contains(got, `"text":"w2 "`) {
		t.Errorf("messages: %s", got)
	}
	got = read(t, e.post("/v1/embeddings", "alice", "", map[string]any{"model": "test-model", "input": "x"}))
	if !strings.Contains(got, "embedding") {
		t.Errorf("embeddings: %s", got)
	}

	// Streams held for batch clients arrive whole.
	resp = e.post("/v1/chat/completions", "bob", "batch", chat("hello", 20, true))
	if s = readStream(t, resp.Body, nil); s.text != words(20) || !s.done {
		t.Errorf("batch stream: %+v", s)
	}

	for _, x := range []struct {
		name, path, user, prio string
		body                   map[string]any
		code                   int
	}{
		{"no user", "/v1/chat/completions", "", "", chat("x", 1, false), 400},
		{"bad priority", "/v1/chat/completions", "a", "urgent", chat("x", 1, false), 400},
		{"unknown model", "/v1/chat/completions", "a", "", map[string]any{"model": "nope"}, 404},
		{"unsupported API", "/v1/responses", "a", "", map[string]any{"model": "test-model"}, 400},
		{"engine refuses", "/v1/chat/completions", "a", "", chat("REJECT", 1, true), 400},
	} {
		r := e.post(x.path, x.user, x.prio, x.body)
		if b := read(t, r); r.StatusCode != x.code || !strings.Contains(b, `"error"`) {
			t.Errorf("%s: %d %s", x.name, r.StatusCode, b)
		}
	}
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+e.API+"/v1/models", nil)
	r, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if read(t, r); r.StatusCode != http.StatusUnauthorized {
		t.Errorf("no key: %d", r.StatusCode)
	}

	if st := e.get(e.Admin, "/status"); !strings.Contains(st, `"user": "alice"`) || !strings.Contains(st, `"hardware": "Test GPU"`) {
		t.Errorf("status: %s", st)
	}
	// The stats page reads the same state.
	var page struct {
		Workers []struct {
			Status     string   `json:"status"`
			PrefillTPS *float64 `json:"prefill_tps"`
		} `json:"workers"`
		Usage struct {
			Rows []struct {
				User       string  `json:"user"`
				GPUSeconds float64 `json:"gpu_seconds"`
			} `json:"rows"`
		} `json:"usage"`
	}
	if err := json.Unmarshal([]byte(e.get(e.Admin, "/ui/api/stats?window=day")), &page); err != nil {
		t.Fatal(err)
	}
	alice := 0.0
	for _, u := range page.Usage.Rows {
		if u.User == "alice" {
			alice = u.GPUSeconds
		}
	}
	if len(page.Workers) == 0 || page.Workers[0].Status != "In service" || page.Workers[0].PrefillTPS == nil || alice <= 0 {
		t.Errorf("stats page: %+v", page)
	}
	// So does the public page, without naming anyone.
	if pub := e.get(e.Admin, "/public/api/status"); !strings.Contains(pub, `"name":"test-model"`) || !strings.Contains(pub, `"state":"ready"`) ||
		!strings.Contains(pub, `"Test GPU"`) || strings.Contains(pub, "alice") {
		t.Errorf("public status: %s", pub)
	}
	if n := e.metric(`htc_llm_output_tokens_per_second_count{hardware="Test GPU",model="test-model"}`); n < 1 {
		t.Errorf("output speeds observed: %v", n)
	}
	if v := e.metric(`htc_llm_tokens_total{class="interactive",kind="output",model="test-model"}`); v != 5+20+20+3+3 {
		t.Errorf("output tokens counted: %v", v)
	}
	// Alone on the model, alice got exactly her share.
	used, fair := e.metric(`htc_llm_user_gpu_seconds_total{class="interactive",model="test-model",user="alice"}`), e.metric(`htc_llm_user_fair_gpu_seconds_total{class="interactive",model="test-model",user="alice"}`)
	if used <= 0 || math.Abs(used-fair) > 1e-6*used {
		t.Errorf("alice got %v GPU-seconds of a fair %v", used, fair)
	}
	slots, busy := e.metric(`htc_llm_slot_seconds_total{model="test-model"}`), e.metric(`htc_llm_busy_slot_seconds_total{class="interactive",model="test-model"}`)
	if busy <= 0 || slots <= busy {
		t.Errorf("busy %v of %v slot-seconds", busy, slots)
	}
	if n := e.metric(`htc_llm_user_queue_wait_seconds_count{class="interactive",model="test-model",user="alice"}`); n < 5 {
		t.Errorf("waits counted for alice: %v", n)
	}
}

// TestDeprecatedEnginePort runs an engine command that still uses {{.Port}}.
func TestDeprecatedEnginePort(t *testing.T) {
	e := start(t, opts{maxWorkers: 1, slots: 1, engine: fmt.Sprintf("%s -listen 127.0.0.1:{{.Port}} -decode 2000 -load 200ms",
		testbin.Path(t, "htc-llm-fake-engine"))})
	resp := e.post("/v1/chat/completions", "alice", "", chat("hello", 3, false))
	if body := read(t, resp); resp.StatusCode != 200 || !strings.Contains(body, words(3)) {
		t.Fatalf("%d %s", resp.StatusCode, body)
	}
}

func TestStreamSurvivesLostWorker(t *testing.T) {
	e := start(t, opts{minWorkers: 2, maxWorkers: 2, slots: 2, decode: 100, continuation: "vllm"})
	e.waitWorkers(2)
	body := chat("tell me a story", 120, true)
	body["stream_options"] = map[string]any{"include_usage": true}
	resp := e.post("/v1/chat/completions", "alice", "", body)
	var once sync.Once
	s := readStream(t, resp.Body, func(text string) {
		if strings.Contains(text, "w30 ") {
			once.Do(e.killBusy)
		}
	})
	if s.text != words(120) || !s.done {
		t.Errorf("stream is not whole: %+v", s)
	}
	if strings.Count(s.ids, " ") != 1 {
		t.Errorf("the client saw two streams: %s", s.ids)
	}
	if s.usage["completion_tokens"] != 120.0 {
		t.Errorf("usage: %v", s.usage)
	}
	if v := e.metric(`htc_llm_resumed_streams_total{model="test-model",result="resumed"}`); v != 1 {
		t.Errorf("resumed: %v", v)
	}
	// The lost worker is replaced.
	e.waitWorkers(2)
}

func TestStreamThatCannotResumeEndsInAnError(t *testing.T) {
	e := start(t, opts{minWorkers: 2, maxWorkers: 2, slots: 2, decode: 100})
	e.waitWorkers(2)
	resp := e.post("/v1/chat/completions", "alice", "", chat("tell me a story", 300, true))
	br := bufio.NewReader(resp.Body)
	var all strings.Builder
	var once sync.Once
	for {
		l, err := br.ReadString('\n')
		all.WriteString(l)
		if strings.Contains(l, "w10 ") {
			once.Do(e.killBusy)
		}
		if err != nil {
			break
		}
	}
	if !strings.Contains(all.String(), `data: {"error"`) || strings.Contains(all.String(), "[DONE]") {
		t.Errorf("end of stream: %s", all.String()[max(0, all.Len()-500):])
	}
}

func TestBufferedRequestsSurviveLostWorker(t *testing.T) {
	e := start(t, opts{minWorkers: 2, maxWorkers: 2, slots: 2, decode: 100})
	e.waitWorkers(2)
	var wg sync.WaitGroup
	for i, x := range []struct {
		prio   string
		stream bool
	}{{"batch", true}, {"interactive", false}} {
		wg.Go(func() {
			r := e.post("/v1/chat/completions", fmt.Sprintf("user%d", i), x.prio, chat("long one", 100, x.stream))
			if x.stream {
				if s := readStream(t, r.Body, nil); s.text != words(100) || !s.done {
					t.Errorf("%+v: %+v", x, s)
				}
			} else if b := read(t, r); r.StatusCode != 200 || !strings.Contains(b, words(100)) {
				t.Errorf("%+v: %d %s", x, r.StatusCode, b)
			}
		})
	}
	e.eventually("both running", func() bool { return strings.Count(e.get(e.Admin, "/status"), `"inflight": 1`) == 2 })
	e.killBusy()
	wg.Wait()
}

func TestInteractivePreemptsBatch(t *testing.T) {
	e := start(t, opts{minWorkers: 1, maxWorkers: 1, slots: 1, decode: 100})
	e.waitWorkers(1)
	var wg sync.WaitGroup
	wg.Go(func() {
		r := e.post("/v1/chat/completions", "bulk", "batch", chat("big", 300, false))
		if b := read(t, r); r.StatusCode != 200 || !strings.Contains(b, words(300)) {
			t.Errorf("batch: %d %s", r.StatusCode, b)
		}
	})
	e.eventually("batch running", func() bool { return strings.Contains(e.get(e.Admin, "/status"), `"inflight": 1`) })
	began := time.Now()
	r := e.post("/v1/chat/completions", "alice", "interactive", chat("quick", 10, false))
	if b := read(t, r); r.StatusCode != 200 {
		t.Errorf("interactive: %d %s", r.StatusCode, b)
	}
	if took := time.Since(began); took > 2*time.Second {
		t.Errorf("interactive request waited for batch: %s", took)
	}
	wg.Wait()
	if v := e.metric(`htc_llm_preemptions_total{model="test-model"}`); v != 1 {
		t.Errorf("preemptions: %v", v)
	}
}

// TestHeadersFromAProxy sends what LiteLLM sends when it passes on the client's
// own headers next to the ones it sets.
func TestHeadersFromAProxy(t *testing.T) {
	e := start(t, opts{minWorkers: 1, maxWorkers: 1, slots: 2, decode: 2000})
	e.waitWorkers(1)
	send := func(users, prios []string) *http.Response {
		raw, _ := json.Marshal(chat("hello", 5, false))
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://"+e.API+"/v1/chat/completions", bytes.NewReader(raw))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer sesame")
		for _, u := range users {
			req.Header.Add("X-HTC-User", u)
		}
		for _, p := range prios {
			req.Header.Add("X-HTC-Priority", p)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	for _, prios := range [][]string{{"interactive", "batch"}, {"interactive, batch"}} {
		before := e.metric(`htc_llm_requests_total{api="chat",class="batch",code="200",model="test-model"}`)
		if resp := send([]string{"alice"}, prios); resp.StatusCode != 200 {
			t.Fatalf("%q: %d %s", prios, resp.StatusCode, read(t, resp))
		} else {
			read(t, resp)
		}
		if e.metric(`htc_llm_requests_total{api="chat",class="batch",code="200",model="test-model"}`) != before+1 {
			t.Errorf("%q was not batch:\n%s", prios, e.get(e.Admin, "/metrics"))
		}
	}
	if resp := send([]string{"alice", "alice"}, nil); resp.StatusCode != 200 {
		t.Errorf("the same user twice: %d %s", resp.StatusCode, read(t, resp))
	} else {
		read(t, resp)
	}
	if resp := send([]string{"alice", "mallory"}, nil); resp.StatusCode != 400 {
		t.Errorf("two users: %d %s", resp.StatusCode, read(t, resp))
	} else {
		read(t, resp)
	}
}

// TestWorkerLeavesADrainingMachine: when the slot's ad says the machine is
// draining, the worker gets no new requests, a replacement starts, the running
// request finishes, and the worker leaves without counting as a failure.
func TestWorkerLeavesADrainingMachine(t *testing.T) {
	e := start(t, opts{minWorkers: 1, maxWorkers: 1, slots: 2, decode: 40})
	e.waitWorkers(1)
	var st struct {
		Workers []struct {
			ID, State string
			InService bool `json:"in_service"`
		}
	}
	workers := func() map[string]string {
		if err := json.Unmarshal([]byte(e.get(e.Admin, "/status")), &st); err != nil {
			t.Fatal(err)
		}
		m := map[string]string{}
		for _, w := range st.Workers {
			m[w.ID] = w.State
		}
		return m
	}
	var first string
	for id := range workers() {
		first = id
	}

	resp := e.post("/v1/chat/completions", "alice", "", chat("tell me a long story", 400, true))
	got := make(chan streamed, 1)
	go func() { got <- readStream(t, resp.Body, nil) }()
	e.eventually("request running", func() bool { return strings.Contains(e.get(e.Admin, "/status"), `"inflight": 1`) })

	ad := "MyType = \"Machine\"\nActivity = \"Retiring\"\nDraining = true\nDrainReason = \"test\"\nRetirementTimeRemaining = 3600\n"
	if err := os.WriteFile(filepath.Join(e.cfg.StateDir, "workers", first, ".update.ad"), []byte(ad), 0o600); err != nil {
		t.Fatal(err)
	}
	e.eventually("the worker drains and a replacement is submitted", func() bool {
		w := workers()
		return len(w) == 2 && w[first] == "draining"
	})
	s := <-got
	if s.text != words(400) || !s.done || strings.Count(s.ids, " ") != 1 {
		t.Errorf("the running request did not finish on its worker: %+v", s)
	}
	e.eventually("the worker is gone and its replacement in service", func() bool {
		w := workers()
		_, there := w[first]
		return !there && len(w) == 1 && e.metric(`htc_llm_workers{deployment="fake",model="test-model",state="in_service"}`) == 1
	})
	m := e.get(e.Admin, "/metrics")
	for _, name := range []string{"htc_llm_worker_failures_total", "htc_llm_workers_lost_total"} {
		if strings.Contains(m, name+"{") {
			t.Errorf("%s:\n%s", name, m)
		}
	}
}

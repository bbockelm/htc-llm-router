package config

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestExamplesAreValid(t *testing.T) {
	for _, f := range []string{"htc-llm-router.conf", "local.conf"} {
		c, err := Load(Options{File: filepath.Join("..", "..", "examples", f)})
		if err != nil {
			t.Error(err)
			continue
		}
		if len(c.Warnings) > 0 {
			t.Errorf("%s: %v", f, c.Warnings)
		}
		if !filepath.IsAbs(c.StateDir) {
			t.Errorf("%s: state directory %s is relative", f, c.StateDir)
		}
	}
	c, _ := Load(Options{File: filepath.Join("..", "..", "examples", "htc-llm-router.conf")})
	m := c.Model("default")
	spark, mac := m.Deployment("spark"), m.Deployment("mac")
	if m.Name != "qwen3-30b" || spark.Slots != 8 || spark.MaxWorkers != 4 || spark.Submit["request_gpus"] != "1" ||
		spark.Expect.Startup.D() != 10*time.Minute || spark.Engine.Command[2] != "{{.ModelPath}}" || len(spark.Engine.Command) != 13 ||
		mac.Engine.Env["PATH"] != "/opt/homebrew/bin:/usr/bin:/bin" || c.Hardware["NVIDIA GB10"].Weight != 1 || c.Fairshare.Weights["teaching"] != 3 {
		t.Errorf("%+v\n%+v\n%+v", m, spark, mac)
	}
}

const small = `
LLM_ROUTER_WORKER_LISTEN = :1
LLM_ROUTER_WORKER_ADVERTISE = h:1
LLM_ROUTER_WORKER_BINARIES = linux/arm64=/w
LLM_ROUTER_STATE_DIR = /s
LLM_ROUTER_MODELS = m
LLM_MODEL_m_DEPLOYMENTS = d
LLM_DEPLOYMENT_m_d_MODEL_URL = osdf:///a/b/model.gguf?x=1
LLM_DEPLOYMENT_m_d_ENGINE_COMMAND = x
`

func load(t *testing.T, text string) (*Config, error) {
	t.Helper()
	f := filepath.Join(t.TempDir(), "condor_config")
	if err := os.WriteFile(f, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return Load(Options{File: f})
}

func TestDefaults(t *testing.T) {
	c, err := load(t, small)
	if err != nil {
		t.Fatal(err)
	}
	d := c.Models[0].Deployments[0]
	if d.ModelPath != "model.gguf" || d.Platform != "linux/arm64" || d.Slots != 4 || *c.Queue.InteractiveReserve != 1 ||
		c.Fairshare.HalfLife.D() != time.Hour || c.Models[0].Name != "m" || c.API.Listen != "127.0.0.1:8080" {
		t.Errorf("%+v", d)
	}
}

func TestHTCondorSyntax(t *testing.T) {
	t.Setenv("_CONDOR_LLM_ROUTER_MAX_ATTEMPTS", "7")
	c, err := load(t, small+`
LLM_ROUTER_INTERACTIVE_MAX_WAIT = 2 * $(MINUTE)
LLM_ROUTER_BATCH_TIMEOUT = 90m
LLM_ROUTER_USER_METRICS = false
LLM_ROUTER_INTERACTIVE_RESERVE = 0
LLM_ROUTER_KEEPALIVE = 15
LLM_ROUTER.LLM_ROUTER_DEFAULT_USER_WEIGHT = 0.5
LLM_ROUTER_DEFAULT_USER_WEIGHT = 0.25
CCB_ADDRESS = cm.example.org
LLM_ROUTER_USER_WEIGHTS = alice@example.org = 2, bob=0.5
LLM_DEPLOYMENT_d_SLOTS = 6
LLM_DEPLOYMENT_m_d_ENGINE_COMMAND = /bin/sh -c 'exec x --name ''{{.Model}}'' -c {{.TotalContext}}'
LLM_DEPLOYMENT_m_d_ENGINE_ENV = A=1 B='x y'
LLM_DEPLOYMENT_m_d_SUBMIT @=end
  # resources
  request_gpus = 1
  +Project = "llm"
@end
`)
	if err != nil {
		t.Fatal(err)
	}
	d := c.Models[0].Deployments[0]
	if c.Queue.Interactive.MaxWait.D() != 2*time.Minute || c.Queue.Batch.Timeout.D() != 90*time.Minute ||
		*c.API.UserMetrics || *c.Queue.InteractiveReserve != 0 || c.API.Keepalive.D() != 15*time.Second ||
		c.Fairshare.DefaultWeight != 0.5 || c.API.MaxAttempts != 7 {
		t.Errorf("router: %+v %+v %+v", c.Queue, c.API, c.Fairshare)
	}
	if !slices.Equal(c.Workers.CCB.Brokers, []string{"cm.example.org:9618"}) || c.Fairshare.Weights["alice@example.org"] != 2 {
		t.Errorf("brokers %v, weights %v", c.Workers.CCB.Brokers, c.Fairshare.Weights)
	}
	if want := []string{"/bin/sh", "-c", "exec x --name '{{.Model}}' -c {{.TotalContext}}"}; !slices.Equal(d.Engine.Command, want) {
		t.Errorf("command %q", d.Engine.Command)
	}
	if d.Slots != 6 || d.Engine.Env["B"] != "x y" || d.Submit["request_gpus"] != "1" || d.Submit["+Project"] != `"llm"` || len(d.Submit) != 2 {
		t.Errorf("deployment %+v", d)
	}
}

func TestMistakesAreReported(t *testing.T) {
	for _, x := range []struct{ extra, want string }{
		{"LLM_DEPLOYMENT_m_d_PLATFORM = linux/riscv64", "LLM_ROUTER_WORKER_BINARIES has no entry"},
		{"LLM_DEPLOYMENT_m_d_SUBMIT = Requirements = x", "set by the router"},
		{"LLM_DEPLOYMENT_m_d_SLOTS = many", "LLM_DEPLOYMENT_m_d_SLOTS = many: not a number"},
		{"LLM_ROUTER_SCALING_INTERVAL = soon", "LLM_ROUTER_SCALING_INTERVAL"},
		{"LLM_ROUTER_STATE_DIR = state", "absolute path"},
		{"LLM_ROUTER_MODELS = m m-2", "letters and digits"},
		{"LLM_DEPLOYMENT_m_d_ENGINE_COMMAND = x 'y", "unbalanced"},
		{"LLM_DEPLOYMENT_m_d_ENGINE_COMMAND = x --host 127.0.0.1 --port {{.Port}}", "ENGINE_COMMAND: uses {{.Port}}, which was removed"},
		{"LLM_DEPLOYMENT_m_d_ENGINE_COMMAND = x --host {{.Socket}}\nLLM_DEPLOYMENT_m_d_ENGINE_ENV = PORT={{.Port}}", "which was removed"},
		{"LLM_DEPLOYMENT_m_d_ENGINE_COMMAND = x --host {{.Socket", "ENGINE_COMMAND: template"},
	} {
		_, err := load(t, small+x.extra+"\n")
		if err == nil || !strings.Contains(err.Error(), x.want) {
			t.Errorf("%s: %v", x.extra, err)
		}
	}
}

func TestUnusedKnobsAreReported(t *testing.T) {
	c, err := load(t, small+`
LLM_ROUTER_SCALING_INTERVALL = 5
LLM_MODEL_old_NAME = gone
LLM_VLLM_IMAGE = something
LLM_ROUTER_LOG = $(LOG)/LLMRouterLog
LLM_ROUTER_UPDATE_INTERVAL = 60
`)
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Warnings) != 2 || !strings.Contains(c.Warnings[0], "LLM_MODEL_old_NAME") || !strings.Contains(c.Warnings[1], "INTERVALL") {
		t.Errorf("%q", c.Warnings)
	}
}

const twoModels = small + `
LLM_ROUTER_MODELS = m small tiny
LLM_MODEL_small_NAME = small-chat
LLM_MODEL_small_DEPLOYMENTS = d
LLM_MODEL_tiny_DEPLOYMENTS = d
LLM_DEPLOYMENT_d_ENGINE_COMMAND = x
`

func TestFallback(t *testing.T) {
	c, err := load(t, twoModels+`
LLM_MODEL_m_FALLBACK = TINY, small
LLM_MODEL_m_FALLBACK_AFTER = 90s
`)
	if err != nil {
		t.Fatal(err)
	}
	m, s := c.Model("m"), c.Model("small-chat")
	if len(m.Fallbacks) != 2 || m.Fallbacks[0] != c.Model("tiny") || m.Fallbacks[1] != s || m.FallbackAfter.D() != 90*time.Second {
		t.Errorf("m: %+v", m)
	}
	if len(s.Fallbacks) != 0 || s.FallbackAfter.D() != time.Minute {
		t.Errorf("small: %+v", s)
	}
	c, err = load(t, twoModels+"LLM_MODEL_m_FALLBACK = small\nLLM_MODEL_m_FALLBACK_AFTER = 0\n")
	if err != nil || c.Model("m").FallbackAfter.D() != 0 || c.Model("m").FallbackWhenBusy {
		t.Errorf("FALLBACK_AFTER = 0: %v", err)
	}
	c, err = load(t, twoModels+"LLM_MODEL_m_FALLBACK = small\nLLM_MODEL_m_FALLBACK_WHEN_BUSY = true\n")
	if err != nil || !c.Model("m").FallbackWhenBusy {
		t.Errorf("FALLBACK_WHEN_BUSY = true: %v", err)
	}

	for _, x := range []struct{ extra, want string }{
		{"LLM_MODEL_m_FALLBACK = small-chat", `"small-chat" is not a model tag`},
		{"LLM_MODEL_m_FALLBACK = big", `"big" is not a model tag`},
		{"LLM_MODEL_m_FALLBACK = small m", "cannot fall back to itself"},
		{"LLM_MODEL_m_FALLBACK = small SMALL", "lists SMALL twice"},
		{"LLM_MODEL_m_FALLBACK = small\nLLM_MODEL_m_FALLBACK_AFTER = soon", "LLM_MODEL_m_FALLBACK_AFTER = soon"},
		{"LLM_MODEL_m_FALLBACK_WHEN_BUSY = true", "LLM_MODEL_m_FALLBACK_WHEN_BUSY needs LLM_MODEL_m_FALLBACK"},
	} {
		_, err := load(t, twoModels+x.extra+"\n")
		if err == nil || !strings.Contains(err.Error(), x.want) {
			t.Errorf("%s: %v", x.extra, err)
		}
	}
}

func TestAuto(t *testing.T) {
	c, err := load(t, twoModels+"LLM_MODEL_m_AUTO = SMALL\n")
	if err != nil {
		t.Fatal(err)
	}
	m, s := c.Model("m"), c.Model("small-chat")
	if m.AutoModel != s || m.AutoName() != "m-auto" || s.AutoName() != "" {
		t.Errorf("m auto %v %q, small %q", m.AutoModel, m.AutoName(), s.AutoName())
	}
	if c.AutoFor("m-auto") != m || c.AutoFor("small-chat-auto") != nil || c.AutoFor("m") != nil || c.Model("m-auto") != nil {
		t.Error("AutoFor or Model finds the wrong model")
	}

	for _, x := range []struct{ extra, want string }{
		{"LLM_MODEL_m_AUTO = small-chat", `LLM_MODEL_m_AUTO: "small-chat" is not a model tag`},
		{"LLM_MODEL_m_AUTO = m", "cannot be its own auto model"},
		{"LLM_MODEL_m_AUTO = tiny\nLLM_MODEL_tiny_APIS = embeddings", "LLM_MODEL_m_AUTO: tiny supports none of LLM_MODEL_m_APIS"},
		{"LLM_MODEL_m_AUTO = tiny\nLLM_MODEL_tiny_NAME = m-auto", `LLM_MODEL_m_AUTO: "m-auto" is already a model name or alias`},
		{"LLM_MODEL_m_AUTO = tiny\nLLM_MODEL_small_ALIASES = m-auto", `LLM_MODEL_m_AUTO: "m-auto" is already a model name or alias`},
	} {
		_, err := load(t, twoModels+x.extra+"\n")
		if err == nil || !strings.Contains(err.Error(), x.want) {
			t.Errorf("%s: %v", x.extra, err)
		}
	}
}

const fixed = `
LLM_ROUTER_STATE_DIR = /s
LLM_ROUTER_MODELS = gpt
LLM_MODEL_gpt_NAME = gpt-oss-20b
LLM_MODEL_gpt_DEPLOYMENTS = k8s
LLM_DEPLOYMENT_gpt_k8s_URL = http://gpt-oss-20b.chtc.svc.cluster.local:80/v1/
LLM_DEPLOYMENT_gpt_k8s_HARDWARE = NVIDIA A100
`

func TestFixedAddress(t *testing.T) {
	// With no job anywhere, workers need no way in.
	c, err := load(t, fixed)
	if err != nil {
		t.Fatal(err)
	}
	m := c.Model("gpt-oss-20b")
	d := m.Deployment("k8s")
	if !d.Fixed() || m.RunsJobs() || d.URL != "http://gpt-oss-20b.chtc.svc.cluster.local:80/v1" || d.UpstreamModel != "gpt-oss-20b" ||
		d.Slots != 4 || d.Platform != "" || d.MaxWorkers != 0 || d.Engine.Health != "" || d.Expect.Startup != 0 || d.Expect.DecodeTPS != 50 ||
		d.Engine.KVCacheTokens != 4*8192 {
		t.Errorf("%+v", d)
	}
	c, err = load(t, fixed+`
LLM_DEPLOYMENT_gpt_k8s_UPSTREAM_MODEL = openai/gpt-oss-20b
LLM_DEPLOYMENT_gpt_k8s_SLOTS = 16
LLM_DEPLOYMENT_gpt_k8s_API_KEY_FILE = /etc/key
LLM_DEPLOYMENT_gpt_k8s_ENGINE_CONTINUATION = vllm
`)
	if err != nil {
		t.Fatal(err)
	}
	if d := c.Models[0].Deployments[0]; d.UpstreamModel != "openai/gpt-oss-20b" || d.Slots != 16 || d.APIKeyFile != "/etc/key" || len(c.Warnings) > 0 {
		t.Errorf("%+v %v", d, c.Warnings)
	}
	// Mixed with a job deployment, which does need a way in.
	_, err = load(t, small+"LLM_MODEL_m_DEPLOYMENTS = d k8s\nLLM_DEPLOYMENT_m_k8s_URL = https://h/v1\nLLM_DEPLOYMENT_m_k8s_HARDWARE = X\n")
	if err != nil {
		t.Error(err)
	}
	if _, err := load(t, fixed+"LLM_ROUTER_MODELS = gpt m\n"+strings.Join(strings.Split(small, "\n")[5:], "\n")); err == nil ||
		!strings.Contains(err.Error(), "no worker can connect") {
		t.Errorf("a job deployment without a way in: %v", err)
	}

	for _, x := range []struct{ extra, want string }{
		{"LLM_DEPLOYMENT_gpt_k8s_ENGINE_COMMAND = vllm serve", "cannot have ENGINE_COMMAND"},
		{"LLM_DEPLOYMENT_k8s_SUBMIT = request_gpus = 1", "cannot have SUBMIT"},
		{"LLM_DEPLOYMENT_gpt_k8s_MODEL_URL = osdf:///m\nLLM_DEPLOYMENT_gpt_k8s_PLATFORM = linux/amd64", "cannot have MODEL_URL, PLATFORM"},
		{"LLM_DEPLOYMENT_gpt_k8s_MAX_WORKERS = 2", "cannot have MAX_WORKERS"},
		{"LLM_DEPLOYMENT_gpt_k8s_EXPECT_STARTUP = 60", "cannot have EXPECT_STARTUP"},
		{"LLM_DEPLOYMENT_gpt_k8s_ENGINE_HEALTH = /health", "cannot have ENGINE_HEALTH"},
		{"LLM_DEPLOYMENT_gpt_k8s_MAX_RUNTIME = 7200", "cannot have MAX_RUNTIME"},
		{"LLM_DEPLOYMENT_gpt_k8s_HARDWARE =", "LLM_DEPLOYMENT_gpt_k8s_HARDWARE: name the hardware"},
		{"LLM_DEPLOYMENT_gpt_k8s_URL = gpt-oss-20b:80/v1", "want http://host/path"},
		{"LLM_DEPLOYMENT_gpt_k8s_URL = ftp://h/v1", "want http://host/path"},
		{"LLM_DEPLOYMENT_gpt_k8s_URL = http://h/v1?key=x", "no user, query or fragment"},
		{"LLM_DEPLOYMENT_gpt_k8s_URL = http://u:p@h/v1", "no user, query or fragment"},
		{"LLM_DEPLOYMENT_gpt_k8s_API_KEY_FILE = key", "API_KEY_FILE \"key\": write an absolute path"},
		{`LLM_DEPLOYMENT_gpt_k8s_UPSTREAM_MODEL = a"b`, "no quotes"},
		{"LLM_DEPLOYMENT_gpt_k8s_SLOTS = -1", "LLM_DEPLOYMENT_gpt_k8s_SLOTS must be at least 1"},
	} {
		_, err := load(t, fixed+x.extra+"\n")
		if err == nil || !strings.Contains(err.Error(), x.want) {
			t.Errorf("%s: %v", x.extra, err)
		}
	}
	for _, extra := range []string{"LLM_DEPLOYMENT_m_d_UPSTREAM_MODEL = x", "LLM_DEPLOYMENT_d_API_KEY_FILE = /k"} {
		if _, err := load(t, small+extra+"\n"); err == nil || !strings.Contains(err.Error(), "go with URL") {
			t.Errorf("%s: %v", extra, err)
		}
	}
}

func TestRestricted(t *testing.T) {
	c, err := load(t, small+`
LLM_ROUTER_API_KEY_FILE = /keys
LLM_MODEL_m_DEPLOYMENTS = d lab
LLM_DEPLOYMENT_lab_ENGINE_COMMAND = x
LLM_DEPLOYMENT_lab_ALLOWED_USERS = alice, bob@example.org
LLM_DEPLOYMENT_lab_ALLOWED_GATEWAYS = gw
`)
	if err != nil {
		t.Fatal(err)
	}
	m := c.Models[0]
	d, lab := m.Deployment("d"), m.Deployment("lab")
	if d.Restricted() || !lab.Restricted() || !slices.Equal(lab.AllowedUsers, []string{"alice", "bob@example.org"}) || len(c.Warnings) != 0 {
		t.Fatalf("%+v %+v %q", d, lab, c.Warnings)
	}
	for _, x := range []struct {
		user, gateway string
		vouched, want bool
	}{
		{"alice", "", true, true}, {"bob@example.org", "other", true, true}, {"carol", "gw", true, true}, {"carol", "gw", false, true},
		{"carol", "", true, false}, {"", "", true, false}, {"Alice", "", true, false}, {"gw", "alice", true, false},
		// A user the caller names itself matches no one.
		{"alice", "", false, false},
	} {
		if got := lab.Allows(x.user, x.gateway, x.vouched); got != x.want || !d.Allows(x.user, x.gateway, x.vouched) {
			t.Errorf("%q through %q, vouched %v: %v", x.user, x.gateway, x.vouched, got)
		}
	}
	if a := m.Access("alice", "", false); a != 0 {
		t.Errorf("alice's access, unvouched: %b", a)
	}
	if a := m.Access("alice", "", true); a != 2 || !a.May(m.OnlyFor("lab")) || !a.May(m.OnlyFor("d")) || !m.Serves(0) {
		t.Errorf("alice's access %b", a)
	}
	if a := m.Access("carol", "", true); a != 0 || a.May(m.OnlyFor("lab")) || !a.May(m.OnlyFor("d")) || !a.May(m.OnlyFor("gone")) {
		t.Errorf("carol's access %b", a)
	}
}

func TestRestrictedMistakes(t *testing.T) {
	for _, x := range []struct{ extra, want string }{
		{"LLM_DEPLOYMENT_m_d_ALLOWED_USERS = $(NOBODY)", "LLM_DEPLOYMENT_m_d_ALLOWED_USERS is set but names no one"},
		{"LLM_DEPLOYMENT_m_d_ALLOWED_GATEWAYS =", "LLM_DEPLOYMENT_m_d_ALLOWED_GATEWAYS is set but names no one"},
		{"LLM_DEPLOYMENT_m_d_ALLOWED_USERS = ,", "names no one"},
		// The model's own knob, though empty, is the one that counts.
		{"LLM_DEPLOYMENT_d_ALLOWED_USERS = alice\nLLM_DEPLOYMENT_m_d_ALLOWED_USERS = $(NOBODY)", "LLM_DEPLOYMENT_m_d_ALLOWED_USERS is set"},
		{"LLM_DEPLOYMENT_m_d_ALLOWED_USERS = *@example.org", "wildcards are not supported"},
	} {
		_, err := load(t, small+x.extra+"\n")
		if err == nil || !strings.Contains(err.Error(), x.want) {
			t.Errorf("%s: %v", x.extra, err)
		}
	}
}

func TestRestrictedWarnings(t *testing.T) {
	c, err := load(t, small+`
LLM_ROUTER_DEFAULT_USER = anon
LLM_DEPLOYMENT_m_d_ALLOWED_USERS = alice anon
`)
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Warnings) != 3 || !strings.Contains(c.Warnings[0], "without LLM_ROUTER_API_KEY_FILE") ||
		!strings.Contains(c.Warnings[1], "model m: every deployment is restricted") ||
		!strings.Contains(c.Warnings[2], "LLM_ROUTER_DEFAULT_USER anon") {
		t.Errorf("%q", c.Warnings)
	}
	if m := c.Models[0]; m.Serves(0) || !m.Serves(m.Access("alice", "", true)) {
		t.Error("Serves")
	}
	// With every caller holding a token or key, ALLOWED_USERS can match.
	c, err = load(t, small+`
LLM_ROUTER_REQUIRE_TOKEN = true
LLM_MODEL_m_DEPLOYMENTS = d lab
LLM_DEPLOYMENT_lab_ENGINE_COMMAND = x
LLM_DEPLOYMENT_lab_ALLOWED_USERS = alice
`)
	if err != nil || len(c.Warnings) != 0 {
		t.Errorf("%v %q", err, c.Warnings)
	}
}

// LLM_ROUTER_PUBLIC_WAITERS defaults to 1000, and 0 is kept: it turns waiting
// off.
func TestPublicWaiters(t *testing.T) {
	for extra, want := range map[string]int{"": 1000, "LLM_ROUTER_PUBLIC_WAITERS = 0\n": 0, "LLM_ROUTER_PUBLIC_WAITERS = 5\n": 5} {
		c, err := load(t, small+extra)
		if err != nil {
			t.Fatal(err)
		}
		if *c.API.PublicWaiters != want {
			t.Errorf("%q: %d", extra, *c.API.PublicWaiters)
		}
	}
	if _, err := load(t, small+"LLM_ROUTER_PUBLIC_WAITERS = -1\n"); err == nil {
		t.Error("-1 accepted")
	}
}

func TestAdminListenerWarning(t *testing.T) {
	for listen, warn := range map[string]bool{
		"127.0.0.1:9090": false, "[::1]:9090": false, "localhost:9090": false,
		"0.0.0.0:9090": true, ":9090": true, "192.0.2.1:9090": true, "router.example.org:9090": true,
	} {
		c, err := load(t, small+"LLM_ROUTER_METRICS_LISTEN = "+listen+"\n")
		if err != nil {
			t.Fatal(err)
		}
		if got := slices.ContainsFunc(c.Warnings, func(w string) bool { return strings.Contains(w, "LLM_ROUTER_ADMIN_KEY_FILE") }); got != warn {
			t.Errorf("%s: %q", listen, c.Warnings)
		}
		c, err = load(t, small+"LLM_ROUTER_METRICS_LISTEN = "+listen+"\nLLM_ROUTER_ADMIN_KEY_FILE = /etc/admin-keys\n")
		if err != nil || len(c.Warnings) != 0 {
			t.Errorf("%s with a key file: %v %q", listen, err, c.Warnings)
		}
	}
	if _, err := load(t, small+"LLM_ROUTER_ADMIN_KEY_FILE = admin-keys\n"); err == nil || !strings.Contains(err.Error(), "LLM_ROUTER_ADMIN_KEY_FILE") {
		t.Errorf("relative path: %v", err)
	}
}

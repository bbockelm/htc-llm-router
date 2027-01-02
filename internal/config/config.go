// Package config reads the router's settings from the HTCondor configuration.
//
// Router settings are LLM_ROUTER_* knobs, read with the subsystem LLM_ROUTER,
// so that LLM_ROUTER.<knob> and _CONDOR_<knob> work as for any daemon. Models
// are listed in LLM_ROUTER_MODELS and described by LLM_MODEL_<tag>_* knobs;
// their deployments by LLM_DEPLOYMENT_<model>_<deployment>_* knobs, or
// LLM_DEPLOYMENT_<deployment>_* to share one between models.
package config

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	hconfig "github.com/htcondor/golang-htcondor/config"

	"github.com/bbockelm/htc-llm-router/internal/enginecmd"
)

// Duration is a time.Duration. In the configuration it is a number of seconds,
// which may be an expression such as 15 * $(MINUTE), or a Go duration such as
// 90s.
type Duration time.Duration

// D returns the value as a time.Duration.
func (d Duration) D() time.Duration { return time.Duration(d) }

// Config is the router's configuration.
type Config struct {
	// Instance tags the jobs this router owns, so that two routers can share
	// one access point.
	Instance string `knob:"INSTANCE"`
	// StateDir holds the SQLite database and the worker-facing TLS key.
	StateDir string `knob:"STATE_DIR"`
	// Pool is where workers run: "htcondor", or "local" for processes on this
	// machine.
	Pool string `knob:"POOL"`

	API       API       `knob:"*"`
	Workers   Workers   `knob:"*"`
	HTCondor  HTCondor  `knob:"*"`
	Fairshare Fairshare `knob:"*"`
	Queue     Queue     `knob:"*"`
	Scaling   Scaling   `knob:"*"`
	// Hardware is LLM_ROUTER_HARDWARE_WEIGHTS: "name = weight" pairs, comma
	// separated, since hardware names have spaces.
	Hardware HardwareMap `knob:"HARDWARE_WEIGHTS"`
	// Models are listed by tag in LLM_ROUTER_MODELS.
	Models []*Model

	// Warnings name knobs that look like the router's but are not used.
	Warnings []string
	htc      *hconfig.Config
}

// API configures the client-facing HTTP server.
type API struct {
	Listen string `knob:"API_LISTEN"`
	// URL is where clients reach the API, for the collector ad.
	URL string `knob:"API_URL"`
	// MetricsListen serves /metrics and /status.
	MetricsListen string `knob:"METRICS_LISTEN"`
	TLSCert       string `knob:"API_TLS_CERT"`
	TLSKey        string `knob:"API_TLS_KEY"`
	// KeyFile holds the bearer keys the front end may present, one per line.
	KeyFile string `knob:"API_KEY_FILE"`
	// AdminKeyFile holds the keys the admin listener requires, one per line.
	// Only /public/ is served without one.
	AdminKeyFile string `knob:"ADMIN_KEY_FILE"`
	// RequireToken refuses requests without an API token or key.
	RequireToken bool `knob:"REQUIRE_TOKEN"`
	// WarmMax bounds a warm lease. WarmMaxLeases bounds the leases in force,
	// and WarmMaxLeasesPerToken those one token holds, since a gateway token
	// may name any user.
	WarmMax               Duration `knob:"WARM_MAX"`
	WarmMaxLeases         int      `knob:"WARM_MAX_LEASES"`
	WarmMaxLeasesPerToken int      `knob:"WARM_MAX_LEASES_PER_TOKEN"`
	// UserHeaders are tried in order; the first one present names the user.
	UserHeaders     []string `knob:"USER_HEADERS"`
	DefaultUser     string   `knob:"DEFAULT_USER"`
	PriorityHeader  string   `knob:"PRIORITY_HEADER"`
	DefaultPriority string   `knob:"DEFAULT_PRIORITY"`
	MaxBodyBytes    int64    `knob:"MAX_BODY_BYTES"`
	// Keepalive is how long a streaming client waits in silence before the
	// router commits to a 200 and starts sending SSE comments.
	Keepalive Duration `knob:"KEEPALIVE"`
	// MaxAttempts bounds how many workers one request may be tried on.
	MaxAttempts int `knob:"MAX_ATTEMPTS"`
	// UserMetrics publishes per-user series.
	UserMetrics *bool `knob:"USER_METRICS"`
	// PublicWaiters bounds the public event streams and waits open at once.
	// Zero turns them off.
	PublicWaiters *int `knob:"PUBLIC_WAITERS"`
	// PublicWaitTimeout is the longest a public wait blocks.
	PublicWaitTimeout Duration `knob:"PUBLIC_WAIT_TIMEOUT"`
	// PublicStreamMax is how long a public event stream stays open.
	PublicStreamMax Duration `knob:"PUBLIC_STREAM_MAX"`
}

// Workers configures how workers reach the router.
type Workers struct {
	// Listen accepts worker connections directly. Empty disables it.
	Listen string `knob:"WORKER_LISTEN"`
	// Advertise are the host:port addresses workers dial.
	Advertise []string `knob:"WORKER_ADVERTISE"`
	CCB       CCB      `knob:"*"`
	// Binaries maps GOOS/GOARCH to the htc-llm-worker built for it, written
	// platform=path.
	Binaries Pairs `knob:"WORKER_BINARIES"`
	// OrphanTimeout is how long a worker lives without the router.
	OrphanTimeout Duration `knob:"WORKER_ORPHAN_TIMEOUT"`
	// Grace is how long a worker told to leave lets its requests finish.
	Grace Duration `knob:"WORKER_GRACE"`
	// ReliableAttr is the machine ad attribute that marks a host as one that
	// does not disappear.
	ReliableAttr string `knob:"RELIABLE_ATTR"`
}

// CCB registers the router with HTCondor connection brokers, for a router that
// cannot accept connections.
type CCB struct {
	// Brokers come from CCB_ADDRESS, as for any daemon. Empty disables CCB.
	Brokers []string `knob:"=CCB_ADDRESS"`
	// WorkerTokenFile is an IDTOKEN given to workers for the broker. It needs
	// READ and nothing else. Without one, workers connect unauthenticated,
	// which a broker that requires authentication refuses.
	WorkerTokenFile string `knob:"WORKER_CCB_TOKEN_FILE"`
}

// HTCondor locates the access point. Authentication comes from the ordinary
// HTCondor configuration.
type HTCondor struct {
	// Schedd is the schedd's name; empty means the local one.
	Schedd string `knob:"SCHEDD_NAME"`
	// Collector is COLLECTOR_HOST.
	Collector string `knob:"=COLLECTOR_HOST"`
	// ScheddAddress skips the collector.
	ScheddAddress string `knob:"SCHEDD_ADDRESS"`
}

// Fairshare configures how usage is accounted.
type Fairshare struct {
	HalfLife Duration `knob:"FAIRSHARE_HALF_LIFE"`
	// Weights are the users' shares; a user with weight 2 gets twice as much.
	// Written user = weight, comma separated.
	Weights       Weights `knob:"USER_WEIGHTS"`
	DefaultWeight float64 `knob:"DEFAULT_USER_WEIGHT"`
}

// ClassLimits bound one priority class's queue.
type ClassLimits struct {
	// MaxWait is the predicted wait above which a saturated model throttles.
	MaxWait Duration `knob:"MAX_WAIT"`
	// MaxQueued bounds one user's waiting requests for one model.
	MaxQueued int `knob:"MAX_QUEUED_PER_USER"`
	// Timeout is the longest a request waits before it is refused.
	Timeout Duration `knob:"TIMEOUT"`
}

// Queue configures admission and preemption.
type Queue struct {
	Interactive ClassLimits `knob:"INTERACTIVE_*"`
	Batch       ClassLimits `knob:"BATCH_*"`
	// InteractiveReserve is how many slots of each worker batch may not use.
	InteractiveReserve *int `knob:"INTERACTIVE_RESERVE"`
	// MaxPreemptions is how often one batch request may be pushed off a
	// worker by interactive ones.
	MaxPreemptions *int `knob:"MAX_PREEMPTIONS"`
}

// Scaling configures the number of workers.
type Scaling struct {
	Interval Duration `knob:"SCALING_INTERVAL"`
	// TargetUtilization is the load interactive capacity is sized for.
	TargetUtilization float64 `knob:"TARGET_UTILIZATION"`
	// InteractiveDrain and BatchDrain are how soon a backlog should be gone.
	InteractiveDrain Duration `knob:"INTERACTIVE_DRAIN"`
	BatchDrain       Duration `knob:"BATCH_DRAIN"`
	// IdleTimeout is how long surplus capacity is kept.
	IdleTimeout Duration `knob:"IDLE_TIMEOUT"`
	// StarvedAfter is how long a job may sit idle before the next deployment
	// is tried.
	StarvedAfter Duration `knob:"STARVED_AFTER"`
	// StartupTimeout bounds job start to engine ready, download included.
	StartupTimeout Duration `knob:"STARTUP_TIMEOUT"`
	// MaxIdleJobs bounds the idle jobs of one deployment.
	MaxIdleJobs int `knob:"MAX_IDLE_JOBS"`
	// ProfileMaxAge is how old a benchmark may be before it is repeated.
	ProfileMaxAge Duration `knob:"PROFILE_MAX_AGE"`
}

// Hardware describes one kind of machine.
type Hardware struct {
	// Weight is what an hour of this GPU is worth in normalized GPU hours.
	Weight float64
}

// Model is one model offered to clients.
type Model struct {
	// Tag names the model in knob names. Name, by default the tag, is what
	// clients ask for.
	Tag           string
	Name          string   `knob:"NAME"`
	Aliases       []string `knob:"ALIASES"`
	Description   string   `knob:"DESCRIPTION"`
	APIs          []string `knob:"APIS"`
	ContextLength int      `knob:"CONTEXT_LENGTH"`
	MinWorkers    int      `knob:"MIN_WORKERS"`
	MaxWorkers    int      `knob:"MAX_WORKERS"`
	// ReferenceHardware is the hardware whose speed prices this model.
	ReferenceHardware string `knob:"REFERENCE_HARDWARE"`
	// Fallback lists the tags of models that may answer an interactive
	// request for this one, in order of preference, once it has waited
	// FallbackAfter and this model has no ready worker, or, with
	// FallbackWhenBusy, no free slot.
	Fallback         []string  `knob:"FALLBACK"`
	FallbackAfter    *Duration `knob:"FALLBACK_AFTER"`
	FallbackWhenBusy bool      `knob:"FALLBACK_WHEN_BUSY"`
	// Fallbacks are the models Fallback names.
	Fallbacks []*Model
	// Auto is the tag of a model that answers requests for AutoName while
	// this model has no ready worker.
	Auto string `knob:"AUTO"`
	// AutoModel is the model Auto names.
	AutoModel *Model
	// Deployments are listed by tag in LLM_MODEL_<tag>_DEPLOYMENTS.
	Deployments []*Deployment
}

// Deployment is one way to run a model: an engine, its weights, and the
// machines that suit them; or a server that is always running at a fixed
// address.
type Deployment struct {
	// Name is the deployment's tag.
	Name string
	// URL is the base of an OpenAI-compatible API that is always running, such
	// as http://host/v1. A deployment with a URL runs no jobs.
	URL string `knob:"URL"`
	// UpstreamModel is the model name the server at URL knows. It defaults to
	// the model's name.
	UpstreamModel string `knob:"UPSTREAM_MODEL"`
	// APIKeyFile holds the bearer key the server at URL wants.
	APIKeyFile string `knob:"API_KEY_FILE"`
	Platform   string `knob:"PLATFORM"`
	MaxWorkers int    `knob:"MAX_WORKERS"`
	// Slots is how many requests the engine runs at once.
	Slots int `knob:"SLOTS"`
	// ModelURL is fetched by HTCondor file transfer, e.g. osdf:///...
	ModelURL string `knob:"MODEL_URL"`
	// ModelPath is where the weights are in the job's scratch directory. It
	// defaults to the last element of ModelURL.
	ModelPath string `knob:"MODEL_PATH"`
	// Hardware overrides the hardware name workers detect. A deployment with
	// a URL must name it.
	Hardware     string `knob:"HARDWARE"`
	Requirements string `knob:"REQUIREMENTS"`
	// Submit holds submit commands, one per line, usually written as a
	// heredoc: LLM_DEPLOYMENT_x_SUBMIT @=end ... @end.
	Submit SubmitLines `knob:"SUBMIT"`
	Engine Engine      `knob:"ENGINE_*"`
	// Expect is used until a benchmark has been made.
	Expect Expect `knob:"EXPECT_*"`
	// MaxRuntime is how long a job may run, as the pool enforces it. A worker
	// is replaced and drained before then. Zero is no limit.
	MaxRuntime Duration `knob:"MAX_RUNTIME"`
	// AllowedUsers and AllowedGateways restrict the deployment to requests
	// from these users or through these gateways. Both empty is open to all.
	AllowedUsers    []string `knob:"ALLOWED_USERS"`
	AllowedGateways []string `knob:"ALLOWED_GATEWAYS"`
}

// Engine is the inference server a worker starts.
type Engine struct {
	// Command is split like the submit command arguments: whitespace
	// separates words, single quotes group them. Each word is a template:
	// {{.Model}}, {{.ModelPath}}, {{.Socket}}, {{.Slots}}, {{.ContextLength}},
	// {{.TotalContext}}.
	Command Args `knob:"COMMAND"`
	// Env is NAME=value words, split like Command.
	Env    Pairs  `knob:"ENV"`
	Health string `knob:"HEALTH"`
	// Continuation names how the engine is asked to go on with a partial
	// answer: "vllm", "llama.cpp", or empty for never.
	Continuation string `knob:"CONTINUATION"`
	// CacheSalt keeps users from sharing KV-cache entries. vLLM only.
	CacheSalt bool `knob:"CACHE_SALT"`
	// KVCacheTokens is how many tokens the prefix cache holds.
	KVCacheTokens int `knob:"KV_CACHE_TOKENS"`
}

// Expect is a guess at performance.
type Expect struct {
	PrefillTPS float64  `knob:"PREFILL_TPS"`
	DecodeTPS  float64  `knob:"DECODE_TPS"`
	Startup    Duration `knob:"STARTUP"`
}

// API names a model may list.
const (
	APIChat        = "chat"
	APICompletions = "completions"
	APIResponses   = "responses"
	APIMessages    = "messages"
	APIEmbeddings  = "embeddings"
)

var (
	allAPIs = []string{APIChat, APICompletions, APIResponses, APIMessages, APIEmbeddings}
	nameRE  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/@+-]*$`)
	// tagRE is for names that are written into job ads and file names.
	tagRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
	// submitOwned are the submit commands the router writes itself.
	submitOwned = []string{"executable", "arguments", "transfer_input_files", "transfer_output_files",
		"should_transfer_files", "when_to_transfer_output", "transfer_executable", "requirements",
		"queue", "leave_in_queue", "kill_sig", "output", "error", "initialdir"}
)

func def[T comparable](p *T, v T) {
	var zero T
	if *p == zero {
		*p = v
	}
}

func (c *Config) setDefaults() {
	def(&c.Instance, "default")
	def(&c.Pool, "htcondor")

	a := &c.API
	def(&a.Listen, "127.0.0.1:8080")
	def(&a.MetricsListen, "127.0.0.1:9090")
	def(&a.PriorityHeader, "X-HTC-Priority")
	def(&a.DefaultPriority, "interactive")
	def(&a.MaxBodyBytes, 64<<20)
	def(&a.Keepalive, Duration(15*time.Second))
	def(&a.MaxAttempts, 4)
	def(&a.WarmMax, Duration(time.Hour))
	def(&a.WarmMaxLeases, 500)
	def(&a.WarmMaxLeasesPerToken, 20)
	if len(a.UserHeaders) == 0 {
		a.UserHeaders = []string{"X-HTC-User"}
	}
	if a.UserMetrics == nil {
		a.UserMetrics = new(true)
	}
	if a.PublicWaiters == nil {
		a.PublicWaiters = new(1000)
	}
	def(&a.PublicWaitTimeout, Duration(50*time.Second))
	def(&a.PublicStreamMax, Duration(30*time.Minute))

	w := &c.Workers
	def(&w.OrphanTimeout, Duration(10*time.Minute))
	def(&w.Grace, Duration(50*time.Second))
	def(&w.ReliableAttr, "LLMReliable")

	def(&c.Fairshare.HalfLife, Duration(time.Hour))
	def(&c.Fairshare.DefaultWeight, 1)

	q := &c.Queue
	def(&q.Interactive.MaxWait, Duration(30*time.Second))
	def(&q.Interactive.MaxQueued, 64)
	def(&q.Interactive.Timeout, Duration(10*time.Minute))
	def(&q.Batch.MaxWait, Duration(30*time.Minute))
	def(&q.Batch.MaxQueued, 1000)
	def(&q.Batch.Timeout, Duration(2*time.Hour))
	if q.InteractiveReserve == nil {
		q.InteractiveReserve = new(1)
	}
	if q.MaxPreemptions == nil {
		q.MaxPreemptions = new(3)
	}

	s := &c.Scaling
	def(&s.Interval, Duration(10*time.Second))
	def(&s.TargetUtilization, 0.7)
	def(&s.InteractiveDrain, Duration(30*time.Second))
	def(&s.BatchDrain, Duration(15*time.Minute))
	def(&s.IdleTimeout, Duration(15*time.Minute))
	def(&s.StarvedAfter, Duration(10*time.Minute))
	def(&s.StartupTimeout, Duration(time.Hour))
	def(&s.MaxIdleJobs, 2)
	def(&s.ProfileMaxAge, Duration(30*24*time.Hour))

	for _, m := range c.Models {
		if m == nil {
			continue
		}
		if len(m.APIs) == 0 {
			m.APIs = []string{APIChat, APICompletions}
		}
		def(&m.ContextLength, 8192)
		def(&m.MaxWorkers, 1)
		if m.FallbackAfter == nil {
			m.FallbackAfter = new(Duration(time.Minute))
		}
		for _, d := range m.Deployments {
			if d == nil {
				continue
			}
			def(&d.Slots, 4)
			def(&d.Engine.KVCacheTokens, m.ContextLength*d.Slots)
			def(&d.Expect.PrefillTPS, 500)
			def(&d.Expect.DecodeTPS, 50)
			if d.Fixed() {
				def(&d.UpstreamModel, m.Name)
				d.URL = strings.TrimRight(d.URL, "/")
				continue
			}
			def(&d.Platform, "linux/arm64")
			def(&d.MaxWorkers, m.MaxWorkers)
			def(&d.Engine.Health, "/health")
			def(&d.Expect.Startup, Duration(10*time.Minute))
			if d.ModelPath == "" && d.ModelURL != "" {
				d.ModelPath = urlBase(d.ModelURL)
			}
		}
	}
}

func urlBase(s string) string {
	if u, err := url.Parse(s); err == nil {
		return path.Base(u.Path)
	}
	return path.Base(s)
}

func (c *Config) validate() error {
	var errs []error
	bad := func(f string, a ...any) { errs = append(errs, fmt.Errorf(f, a...)) }

	if !tagRE.MatchString(c.Instance) {
		bad("LLM_ROUTER_INSTANCE %q: use letters, digits, '.', '_' and '-'", c.Instance)
	}
	if c.Pool != "htcondor" && c.Pool != "local" {
		bad("LLM_ROUTER_POOL %q: want htcondor or local", c.Pool)
	}
	if p := c.API.DefaultPriority; p != "interactive" && p != "batch" {
		bad("LLM_ROUTER_DEFAULT_PRIORITY %q: want interactive or batch", p)
	}
	if (c.API.TLSCert == "") != (c.API.TLSKey == "") {
		bad("LLM_ROUTER_API_TLS_CERT and LLM_ROUTER_API_TLS_KEY go together")
	}
	if c.API.MaxAttempts < 1 {
		bad("LLM_ROUTER_MAX_ATTEMPTS must be at least 1")
	}
	if c.API.WarmMax.D() < time.Second {
		bad("LLM_ROUTER_WARM_MAX must be at least a second")
	}
	if c.API.WarmMaxLeases < 1 || c.API.WarmMaxLeasesPerToken < 1 {
		bad("LLM_ROUTER_WARM_MAX_LEASES and LLM_ROUTER_WARM_MAX_LEASES_PER_TOKEN must be at least 1")
	}
	if *c.API.PublicWaiters < 0 || c.API.PublicWaitTimeout < 0 || c.API.PublicStreamMax < 0 {
		bad("LLM_ROUTER_PUBLIC_WAITERS, _PUBLIC_WAIT_TIMEOUT and _PUBLIC_STREAM_MAX cannot be negative")
	}
	if c.Workers.Listen == "" && len(c.Workers.CCB.Brokers) == 0 && slices.ContainsFunc(c.Models, (*Model).RunsJobs) {
		bad("set LLM_ROUTER_WORKER_LISTEN, CCB_ADDRESS or both; otherwise no worker can connect")
	}
	if c.Workers.Listen != "" && len(c.Workers.Advertise) == 0 {
		bad("LLM_ROUTER_WORKER_ADVERTISE: give the address workers dial to reach LLM_ROUTER_WORKER_LISTEN")
	}
	if c.Fairshare.DefaultWeight < 0 {
		bad("LLM_ROUTER_DEFAULT_USER_WEIGHT must be positive")
	}
	for u, w := range c.Fairshare.Weights {
		if w <= 0 {
			bad("LLM_ROUTER_USER_WEIGHTS: the weight of %s must be positive", u)
		}
	}
	if u := c.Scaling.TargetUtilization; u <= 0 || u > 1 {
		bad("LLM_ROUTER_TARGET_UTILIZATION must be in (0, 1]")
	}
	if *c.Queue.InteractiveReserve < 0 || *c.Queue.MaxPreemptions < 0 {
		bad("LLM_ROUTER_INTERACTIVE_RESERVE and LLM_ROUTER_MAX_PREEMPTIONS cannot be negative")
	}
	for h, v := range c.Hardware {
		if v.Weight <= 0 {
			bad("LLM_ROUTER_HARDWARE_WEIGHTS: the weight of %s must be positive", h)
		}
	}
	for knob, p := range map[string]string{"STATE_DIR": c.StateDir, "API_KEY_FILE": c.API.KeyFile, "ADMIN_KEY_FILE": c.API.AdminKeyFile, "API_TLS_CERT": c.API.TLSCert,
		"API_TLS_KEY": c.API.TLSKey, "WORKER_CCB_TOKEN_FILE": c.Workers.CCB.WorkerTokenFile} {
		if p != "" && !filepath.IsAbs(p) {
			bad("LLM_ROUTER_%s %q: write an absolute path; $(CONFIG_ROOT) is the configuration's directory", knob, p)
		}
	}
	for platform, p := range c.Workers.Binaries {
		if !filepath.IsAbs(p) {
			bad("LLM_ROUTER_WORKER_BINARIES: the path for %s, %q, is not absolute", platform, p)
		}
	}
	if len(c.Models) == 0 {
		bad("LLM_ROUTER_MODELS lists no models")
	}
	seen := map[string]bool{}
	byTag := map[string]*Model{}
	for _, m := range c.Models {
		if m != nil {
			byTag[strings.ToUpper(m.Tag)] = m
		}
	}
	for i, m := range c.Models {
		if m == nil {
			bad("model %d is empty", i)
			continue
		}
		for _, n := range append([]string{m.Name}, m.Aliases...) {
			if !nameRE.MatchString(n) {
				bad("LLM_MODEL_%s_NAME or _ALIASES: bad name %q", m.Tag, n)
			}
			if seen[n] {
				bad("model name %q is used twice", n)
			}
			seen[n] = true
		}
		for _, a := range m.APIs {
			if !slices.Contains(allAPIs, a) {
				bad("LLM_MODEL_%s_APIS: unknown api %q (known: %s)", m.Tag, a, strings.Join(allAPIs, ", "))
			}
		}
		if m.MinWorkers < 0 || m.MinWorkers > m.MaxWorkers {
			bad("LLM_MODEL_%s_MIN_WORKERS must be between 0 and LLM_MODEL_%[1]s_MAX_WORKERS", m.Tag)
		}
		if len(m.Deployments) == 0 {
			bad("LLM_MODEL_%s_DEPLOYMENTS lists no deployments", m.Tag)
		}
		if len(m.Deployments) > MaxDeployments {
			bad("LLM_MODEL_%s_DEPLOYMENTS: at most %d deployments", m.Tag, MaxDeployments)
		}
		m.Fallbacks = nil
		if m.FallbackWhenBusy && len(m.Fallback) == 0 {
			bad("LLM_MODEL_%s_FALLBACK_WHEN_BUSY needs LLM_MODEL_%[1]s_FALLBACK", m.Tag)
		}
		for _, tag := range m.Fallback {
			fb := byTag[strings.ToUpper(tag)]
			switch {
			case fb == nil:
				bad("LLM_MODEL_%s_FALLBACK: %q is not a model tag in LLM_ROUTER_MODELS", m.Tag, tag)
			case fb == m:
				bad("LLM_MODEL_%s_FALLBACK: a model cannot fall back to itself", m.Tag)
			case slices.Contains(m.Fallbacks, fb):
				bad("LLM_MODEL_%s_FALLBACK lists %s twice", m.Tag, tag)
			default:
				m.Fallbacks = append(m.Fallbacks, fb)
			}
		}
		m.AutoModel = nil
		if m.Auto != "" {
			switch a := byTag[strings.ToUpper(m.Auto)]; a {
			case nil:
				bad("LLM_MODEL_%s_AUTO: %q is not a model tag in LLM_ROUTER_MODELS", m.Tag, m.Auto)
			case m:
				bad("LLM_MODEL_%s_AUTO: a model cannot be its own auto model", m.Tag)
			default:
				if !slices.ContainsFunc(m.APIs, func(api string) bool { return slices.Contains(a.APIs, api) }) {
					bad("LLM_MODEL_%s_AUTO: %s supports none of LLM_MODEL_%[1]s_APIS", m.Tag, a.Tag)
				}
				m.AutoModel = a
			}
		}
		names := map[string]bool{}
		for j, d := range m.Deployments {
			if d == nil {
				bad("model %s: deployment %d is empty", m.Tag, j)
				continue
			}
			where := fmt.Sprintf("LLM_DEPLOYMENT_%s_%s", m.Tag, d.Name)
			if !tagRE.MatchString(d.Name) {
				bad("%s: deployment tags are letters and digits", where)
			}
			if names[d.Name] {
				bad("%s: defined twice", where)
			}
			names[d.Name] = true
			if d.Slots < 1 {
				bad("%s_SLOTS must be at least 1", where)
			}
			for knob, names := range map[string][]string{"ALLOWED_USERS": d.AllowedUsers, "ALLOWED_GATEWAYS": d.AllowedGateways} {
				for _, n := range names {
					if strings.ContainsAny(n, "*?") {
						bad("%s_%s: %q: wildcards are not supported; list each name", where, knob, n)
					}
				}
			}
			if d.Fixed() {
				c.validateFixed(where, d, bad)
				continue
			}
			if d.UpstreamModel != "" || d.APIKeyFile != "" {
				bad("%s: UPSTREAM_MODEL and API_KEY_FILE go with URL", where)
			}
			if len(d.Engine.Command) == 0 {
				bad("%s_ENGINE_COMMAND is empty", where)
			} else if err := enginecmd.Check(d.Engine.Command, d.Engine.Env); err != nil {
				bad("%s_ENGINE_COMMAND: %v", where, err)
			}
			if d.MaxWorkers < 1 {
				bad("%s_MAX_WORKERS must be at least 1", where)
			}
			if d.MaxRuntime != 0 && d.MaxRuntime.D() < 30*time.Minute {
				bad("%s_MAX_RUNTIME: at least 30 minutes, or 0 for no limit", where)
			}
			if c.Workers.Binaries[d.Platform] == "" {
				bad("%s_PLATFORM: LLM_ROUTER_WORKER_BINARIES has no entry for %s", where, d.Platform)
			}
			if !slices.Contains([]string{"", "vllm", "llama.cpp"}, d.Engine.Continuation) {
				bad("%s_ENGINE_CONTINUATION %q: want vllm, llama.cpp or nothing", where, d.Engine.Continuation)
			}
			if strings.ContainsAny(d.ModelURL+d.Requirements, "\r\n") {
				bad("%s: MODEL_URL and REQUIREMENTS must be one line", where)
			}
			if strings.ContainsAny(d.ModelURL, ", ") {
				bad("%s_MODEL_URL must be a single URL", where)
			}
			for k, v := range d.Submit {
				if slices.Contains(submitOwned, strings.ToLower(strings.TrimSpace(k))) {
					bad("%s_SUBMIT: submit command %q is set by the router", where, k)
				}
				if strings.ContainsAny(k+v, "\r\n") {
					bad("%s_SUBMIT: submit command %q must be one line", where, k)
				}
			}
		}
	}
	for _, m := range c.Models {
		if n := m.AutoName(); n != "" && seen[n] {
			bad("LLM_MODEL_%s_AUTO: %q is already a model name or alias", m.Tag, n)
		}
	}
	return errors.Join(errs...)
}

// loopback reports whether a listen address takes connections only from this
// machine.
func loopback(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// warnings are about settings that are valid but probably not meant.
func (c *Config) warnings() []string {
	var out []string
	if c.API.KeyFile == "" && !c.API.RequireToken && slices.ContainsFunc(c.Models, func(m *Model) bool {
		return slices.ContainsFunc(m.Deployments, func(d *Deployment) bool { return len(d.AllowedUsers) > 0 })
	}) {
		out = append(out, "ALLOWED_USERS is set, but without LLM_ROUTER_API_KEY_FILE or LLM_ROUTER_REQUIRE_TOKEN "+
			"requests without an API token are let in and name their own user, which matches no allowed user")
	}
	if c.API.AdminKeyFile == "" && !loopback(c.API.MetricsListen) {
		out = append(out, fmt.Sprintf("LLM_ROUTER_METRICS_LISTEN %s is not loopback only, and without LLM_ROUTER_ADMIN_KEY_FILE "+
			"anyone who can connect to it can read the stats page and create API tokens", c.API.MetricsListen))
	}
	for _, m := range c.Models {
		if len(m.Deployments) > 0 && !m.Serves(0) {
			out = append(out, fmt.Sprintf("model %s: every deployment is restricted; requests from anyone else are refused", m.Tag))
		}
		for _, d := range m.Deployments {
			if u := c.API.DefaultUser; u != "" && slices.Contains(d.AllowedUsers, u) {
				out = append(out, fmt.Sprintf("LLM_DEPLOYMENT_%s_%s_ALLOWED_USERS lists LLM_ROUTER_DEFAULT_USER %s, so requests without a user may use it",
					m.Tag, d.Name, u))
			}
		}
	}
	return out
}

// validateFixed checks a deployment with a URL, which has no job.
func (c *Config) validateFixed(where string, d *Deployment, bad func(string, ...any)) {
	u, err := url.Parse(d.URL)
	switch {
	case err != nil || strings.ContainsAny(d.URL, " \r\n"):
		bad("%s_URL %q is not a URL", where, d.URL)
	case u.Scheme != "http" && u.Scheme != "https", u.Host == "":
		bad("%s_URL %q: want http://host/path or https://host/path", where, d.URL)
	case u.User != nil || u.RawQuery != "" || u.Fragment != "":
		bad("%s_URL %q: no user, query or fragment; put a key in %[1]s_API_KEY_FILE", where, d.URL)
	}
	if strings.ContainsFunc(d.UpstreamModel, func(r rune) bool { return r == '"' || r == '\\' || r < ' ' }) {
		bad("%s_UPSTREAM_MODEL %q: no quotes, backslashes or control characters", where, d.UpstreamModel)
	}
	if d.Hardware == "" {
		bad("%s_HARDWARE: name the hardware behind %[1]s_URL", where)
	}
	if d.APIKeyFile != "" && !filepath.IsAbs(d.APIKeyFile) {
		bad("%s_API_KEY_FILE %q: write an absolute path", where, d.APIKeyFile)
	}
	var job []string
	for knob, set := range map[string]bool{
		"PLATFORM": d.Platform != "", "MAX_WORKERS": d.MaxWorkers != 0, "MODEL_URL": d.ModelURL != "", "MODEL_PATH": d.ModelPath != "",
		"REQUIREMENTS": d.Requirements != "", "SUBMIT": len(d.Submit) > 0, "ENGINE_COMMAND": len(d.Engine.Command) > 0,
		"ENGINE_ENV": len(d.Engine.Env) > 0, "ENGINE_HEALTH": d.Engine.Health != "", "EXPECT_STARTUP": d.Expect.Startup != 0,
		"MAX_RUNTIME": d.MaxRuntime != 0,
	} {
		if set {
			job = append(job, knob)
		}
	}
	if len(job) > 0 {
		slices.Sort(job)
		bad("%s_URL: a deployment at a fixed address runs no jobs, so it cannot have %s", where, strings.Join(job, ", "))
	}
}

// Fixed reports whether the deployment is a server at a fixed address, which
// runs no jobs.
func (d *Deployment) Fixed() bool { return d.URL != "" }

// Restricted reports whether only some callers may use the deployment.
func (d *Deployment) Restricted() bool { return len(d.AllowedUsers)+len(d.AllowedGateways) > 0 }

// Allows reports whether a request from user, through gateway, may use the
// deployment. Either may be empty. vouched says that something the router
// trusts names the user; a user the caller names itself matches no one.
func (d *Deployment) Allows(user, gateway string, vouched bool) bool {
	return !d.Restricted() || (vouched && user != "" && slices.Contains(d.AllowedUsers, user)) ||
		(gateway != "" && slices.Contains(d.AllowedGateways, gateway))
}

// Access is the set of a model's restricted deployments that a caller may
// use: bit i stands for Deployments[i]. Open deployments have no bit.
type Access uint64

// MaxDeployments is how many deployments a model may have.
const MaxDeployments = 64

// Access returns what a request from user, through gateway, may use, as
// Allows has it.
func (m *Model) Access(user, gateway string, vouched bool) Access {
	var a Access
	for i, d := range m.Deployments {
		if d.Restricted() && d.Allows(user, gateway, vouched) {
			a |= 1 << i
		}
	}
	return a
}

// Only is the bit of deployment i: zero if the deployment is open.
func (m *Model) Only(i int) Access {
	if i < 0 || i >= len(m.Deployments) || !m.Deployments[i].Restricted() {
		return 0
	}
	return 1 << i
}

// OnlyFor is the bit of the named deployment: zero if it is open, or not one of
// the model's.
func (m *Model) OnlyFor(deployment string) Access {
	return m.Only(slices.IndexFunc(m.Deployments, func(d *Deployment) bool { return d.Name == deployment }))
}

// May reports whether a caller with this access may use a deployment whose
// bit is only.
func (a Access) May(only Access) bool { return only == 0 || a&only != 0 }

// Serves reports whether a caller with this access may use the model at all:
// one of its deployments is open, or allows the caller.
func (m *Model) Serves(a Access) bool {
	if !m.Restricted() {
		return true
	}
	for i := range m.Deployments {
		if a.May(m.Only(i)) {
			return true
		}
	}
	return false
}

// Restricted reports whether any of the model's deployments is restricted.
func (m *Model) Restricted() bool {
	return slices.ContainsFunc(m.Deployments, (*Deployment).Restricted)
}

// RunsJobs reports whether any of the model's deployments runs jobs.
func (m *Model) RunsJobs() bool {
	return m != nil && slices.ContainsFunc(m.Deployments, func(d *Deployment) bool { return d != nil && !d.Fixed() })
}

// Model returns the model with this name or alias.
func (c *Config) Model(name string) *Model {
	for _, m := range c.Models {
		if m.Name == name || slices.Contains(m.Aliases, name) {
			return m
		}
	}
	return nil
}

// AutoSuffix makes a model's AutoName.
const AutoSuffix = "-auto"

// AutoName is the name clients ask for to get the model, or its AutoModel
// while it has no ready worker; empty for a model without one.
func (m *Model) AutoName() string {
	if m == nil || m.AutoModel == nil {
		return ""
	}
	return m.Name + AutoSuffix
}

// AutoFor returns the model whose AutoName is name.
func (c *Config) AutoFor(name string) *Model {
	base, ok := strings.CutSuffix(name, AutoSuffix)
	if !ok {
		return nil
	}
	for _, m := range c.Models {
		if m.Name == base && m.AutoModel != nil {
			return m
		}
	}
	return nil
}

// Deployment returns the named deployment.
func (m *Model) Deployment(name string) *Deployment {
	for _, d := range m.Deployments {
		if d.Name == name {
			return d
		}
	}
	return nil
}

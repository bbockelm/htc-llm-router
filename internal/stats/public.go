package stats

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/bbockelm/htc-llm-router/internal/config"
	"github.com/bbockelm/htc-llm-router/internal/fleet"
	"github.com/bbockelm/htc-llm-router/internal/perf"
	"github.com/bbockelm/htc-llm-router/internal/sched"
	"github.com/bbockelm/htc-llm-router/internal/store"
)

// The public page has no sign-in. Its data is a separate set of types, each
// field set explicitly below, so that nothing added to the operators' data
// reaches it.

const (
	// publicEvery is the most often the public status is built.
	publicEvery = 10 * time.Second
	day         = 24 * time.Hour
	week        = 7 * day
)

// Model states on the public page.
const (
	stateReady    = "ready"
	stateStarting = "starting"
	stateAsleep   = "asleep"
	// stateUnavailable is a model that has no copy ready and cannot start
	// one: its deployments are at fixed addresses, and none answers.
	stateUnavailable = "unavailable"
)

// PublicStatus is everything the public page shows.
type PublicStatus struct {
	GeneratedAt time.Time     `json:"generated_at"`
	Models      []PublicModel `json:"models"`
}

// PublicModel is one model's state and use.
type PublicModel struct {
	Name          string   `json:"name"`
	Description   string   `json:"description"`
	ContextLength *int     `json:"context_length"`
	GPUs          []string `json:"gpus"`
	// State is ready, starting, asleep or unavailable.
	State string `json:"state"`
	// Triggered and Fallback are as for those waiting for the model.
	Triggered      bool            `json:"triggered"`
	Fallback       *PublicFallback `json:"fallback"`
	CopiesReady    int             `json:"copies_ready"`
	CopiesStarting int             `json:"copies_starting"`
	// StartsIn is, while starting, the time until the first copy should be
	// ready. When WaitingForGPU, that copy has no GPU yet and StartsIn is the
	// time it takes once it has one.
	StartsIn      *float64 `json:"starts_in_seconds"`
	WaitingForGPU bool     `json:"waiting_for_gpu"`
	// Startup is the usual time from a GPU being free to a copy being ready.
	Startup *float64      `json:"usual_startup_seconds"`
	Running int           `json:"requests_running"`
	Waiting PublicWaiting `json:"requests_waiting"`
	Day     PublicTotals  `json:"last_24_hours"`
	Week    PublicTotals  `json:"last_7_days"`
}

// PublicWaiting counts waiting requests by priority.
type PublicWaiting struct {
	Interactive int `json:"interactive"`
	Batch       int `json:"batch"`
}

// PublicTotals is a model's use over a time range. Requests and the medians
// count from MeasuredSince, tokens and GPU-hours from UsageSince; each is the
// start of the range or, if later, the earliest data the router has.
type PublicTotals struct {
	MeasuredSince time.Time `json:"measured_since"`
	UsageSince    time.Time `json:"usage_since"`
	Requests      int64     `json:"requests"`
	PromptTokens  int64     `json:"prompt_tokens"`
	OutputTokens  int64     `json:"output_tokens"`
	GPUHours      float64   `json:"gpu_hours"`
	TTFT          *float64  `json:"median_time_to_first_token_seconds"`
	OutputSpeed   *float64  `json:"median_output_tokens_per_second"`
}

// publicCache holds the last public status built.
type publicCache struct {
	at   time.Time
	body []byte
	err  error
}

var publicFiles = map[string]string{
	"":          "static/public.html",
	"public.js": "static/public.js",
	"common.js": "static/common.js",
	"style.css": "static/style.css",
}

// RegisterPublic adds the public page and its data under /public/. Nothing
// else is served under that prefix.
func (s *Server) RegisterPublic(mux *http.ServeMux) {
	mux.Handle("GET /public/api/status", secure(http.HandlerFunc(s.servePublic)))
	mux.Handle("GET /public/api/models/{path...}", secure(http.HandlerFunc(s.serveModel)))
	mux.Handle("GET /public/{file...}", secure(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name, ok := publicFiles[r.PathValue("file")]
		if !ok {
			http.NotFound(w, r)
			return
		}
		http.ServeFileFS(w, r, static, name)
	})))
}

func (s *Server) servePublic(w http.ResponseWriter, r *http.Request) {
	body, err := s.publicBody(r.Context())
	if err != nil {
		http.Error(w, "status unavailable", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(body)
}

func (s *Server) now() time.Time {
	if s.clock != nil {
		return s.clock()
	}
	return time.Now()
}

// publicBody returns the public status as JSON, built at most every
// publicEvery. A failed build keeps the last good one.
func (s *Server) publicBody(ctx context.Context) ([]byte, error) {
	s.pubMu.Lock()
	defer s.pubMu.Unlock()
	now := s.now()
	if c := s.pub; (c.body != nil || c.err != nil) && !now.Before(c.at) && now.Sub(c.at) < publicEvery {
		return c.body, c.err
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), publicEvery)
	defer cancel()
	st, err := s.BuildPublic(ctx, now)
	var body []byte
	if err == nil {
		body, err = json.Marshal(st)
	}
	if err != nil {
		s.Log.Error("building the public status", "err", err)
		if s.pub.body != nil {
			s.pub.at = now
			return s.pub.body, nil
		}
		s.pub = publicCache{at: now, err: err}
		return nil, err
	}
	s.pub = publicCache{at: now, body: body}
	return body, nil
}

// BuildPublic assembles the public status at now.
func (s *Server) BuildPublic(ctx context.Context, now time.Time) (*PublicStatus, error) {
	cur := s.take(now)
	members := s.Members()
	profiles := s.Book.All()
	stats := map[string]sched.Stats{}
	for _, m := range s.Config.Models {
		stats[m.Name] = s.Sched.Stats(m.Name)
	}

	windows := []time.Duration{day, week}
	bases := make([]sample, len(windows))
	s.mu.Lock()
	s.rings()
	for i, w := range windows {
		bases[i] = s.baseline(now.Add(-w))
	}
	s.mu.Unlock()
	spent := make([]map[string]store.Totals, len(windows))
	spentSince := make([]time.Time, len(windows))
	for i, w := range windows {
		u, err := s.usage(ctx, now.Add(-w), now, stats)
		if err != nil {
			return nil, err
		}
		spent[i], spentSince[i] = map[string]store.Totals{}, u.Since
		for _, r := range u.Rows {
			t := spent[i][r.Model]
			t.GPUSeconds += r.GPUSeconds
			t.Prompt += r.Prompt
			t.Output += r.Output
			spent[i][r.Model] = t
		}
	}

	av := s.availability(now, stats, members, view{})
	out := &PublicStatus{GeneratedAt: now, Models: []PublicModel{}}
	for _, m := range s.Config.Models {
		st := stats[m.Name]
		pm := PublicModel{Name: m.Name, Description: m.Description, GPUs: gpus(m, members, profiles),
			Waiting: waiting(st)}
		if m.ContextLength > 0 {
			n := m.ContextLength
			pm.ContextLength = &n
		}
		if d := usualDeployment(m); d != nil {
			v := s.Book.ForDeployment(m.Name, d.Name).StartupSeconds
			pm.Startup = &v
		}
		a := av[m.Name]
		pm.State, pm.Triggered, pm.Fallback = a.State, a.Triggered, a.Fallback
		pm.CopiesReady, pm.CopiesStarting, pm.StartsIn, pm.WaitingForGPU = a.CopiesReady, a.CopiesStarting, a.StartsIn, a.WaitingForGPU
		for _, w := range st.Workers {
			pm.Running += w.Inflight
		}
		for i := range windows {
			t := totals(cur.models[m.Name], bases[i], m.Name, spent[i][m.Name], spentSince[i])
			if i == 0 {
				pm.Day = t
			} else {
				pm.Week = t
			}
		}
		out.Models = append(out.Models, pm)
	}
	return out, nil
}

// waiting counts a model's waiting requests by priority.
func waiting(st sched.Stats) PublicWaiting {
	return PublicWaiting{Interactive: st.Queued[sched.Interactive], Batch: st.Queued[sched.Batch]}
}

// publicDeployment reports whether the page counts a deployment's copies and
// hardware: the open deployments of a model that has any, or else all of them.
func publicDeployment(m *config.Model) func(deployment string) bool {
	if !m.Serves(0) {
		return func(string) bool { return true }
	}
	return func(d string) bool { return m.OnlyFor(d) == 0 }
}

// usualDeployment is the deployment a model starts on first: the first shown
// on the page that may run at all, as the scaler picks. A model whose
// deployments are all at fixed addresses has none.
func usualDeployment(m *config.Model) *config.Deployment {
	var first *config.Deployment
	shown := publicDeployment(m)
	for _, d := range m.Deployments {
		if d.Fixed() || !shown(d.Name) {
			continue
		}
		if d.MaxWorkers > 0 {
			return d
		}
		if first == nil {
			first = d
		}
	}
	return first
}

// usualStartup is how long a copy usually takes from job start to ready, on
// its hardware if that is known.
func (s *Server) usualStartup(w fleet.Member) float64 {
	if w.Hardware != "" {
		return s.Book.Get(perf.Key{Hardware: w.Hardware, Model: w.Model, Deployment: w.Deployment}).StartupSeconds
	}
	return s.Book.ForDeployment(w.Model, w.Deployment).StartupSeconds
}

// classify puts a model in one of the public states. A model with a copy
// taking requests is ready; one with copies on their way is starting, and
// startsIn is the soonest any of them should be ready; any other is asleep.
// A copy whose job is not running waits for a GPU and has all of its startup
// ahead of it.
func classify(now time.Time, ready int, starting []fleet.Member, usual func(fleet.Member) float64) (state string, startsIn *float64, waiting bool) {
	if ready > 0 {
		return stateReady, nil, false
	}
	if len(starting) == 0 {
		return stateAsleep, nil, false
	}
	for _, w := range starting {
		left, wait := usual(w), true
		if w.JobState == "running" && !w.JobStartedAt.IsZero() {
			left, wait = max(0, left-now.Sub(w.JobStartedAt).Seconds()), false
		}
		if startsIn == nil || left < *startsIn || (left == *startsIn && waiting && !wait) {
			startsIn, waiting = &left, wait
		}
	}
	return stateStarting, startsIn, waiting
}

// publicHardware is how the page names hardware. A copy with no GPU names
// its platform, such as linux/amd64.
func publicHardware(h string) string {
	if os, arch, ok := strings.Cut(h, "/"); ok && os != "" && arch != "" && !strings.ContainsAny(h, " \t") {
		return "CPU only"
	}
	return h
}

// gpus names the hardware a model runs on: what each deployment shown
// configures, or else what its copies report now and have reported before.
func gpus(m *config.Model, members []fleet.Member, profiles []perf.Profile) []string {
	out := []string{}
	add := func(h string) {
		h = publicHardware(h)
		if h != "" && !slices.Contains(out, h) {
			out = append(out, h)
		}
	}
	shown := publicDeployment(m)
	for _, d := range m.Deployments {
		if !shown(d.Name) {
			continue
		}
		if d.Hardware != "" {
			add(d.Hardware)
			continue
		}
		for _, w := range members {
			if w.Model == m.Name && w.Deployment == d.Name {
				add(w.Hardware)
			}
		}
		for _, p := range profiles {
			if p.Model == m.Name && p.Deployment == d.Name {
				add(p.Hardware)
			}
		}
	}
	return out
}

// totals is a model's use since base, and the usage u recorded since
// usageSince.
func totals(cur *modelSample, base sample, model string, u store.Totals, usageSince time.Time) PublicTotals {
	b := base.models[model]
	if b == nil {
		b = &modelSample{}
	}
	if cur == nil {
		cur = &modelSample{}
	}
	t := PublicTotals{MeasuredSince: base.at, UsageSince: usageSince, Requests: int64(math.Round(cur.requests - b.requests)),
		PromptTokens: u.Prompt, OutputTokens: u.Output, GPUHours: u.GPUSeconds / 3600}
	if v, ok := cur.ttft.minus(b.ttft).quantile(.5); ok {
		t.TTFT = &v
	}
	if v, ok := cur.speed.minus(b.speed).quantile(.5); ok {
		t.OutputSpeed = &v
	}
	return t
}

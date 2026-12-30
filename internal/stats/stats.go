// Package stats serves a web page with the router's performance and usage, for
// operators, and a public page with what anyone may see. Both belong on the
// admin listener; only the public one's prefix may be published.
package stats

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/bbockelm/htc-llm-router/internal/auth"
	"github.com/bbockelm/htc-llm-router/internal/config"
	"github.com/bbockelm/htc-llm-router/internal/fairshare"
	"github.com/bbockelm/htc-llm-router/internal/fleet"
	"github.com/bbockelm/htc-llm-router/internal/metrics"
	"github.com/bbockelm/htc-llm-router/internal/perf"
	"github.com/bbockelm/htc-llm-router/internal/sched"
	"github.com/bbockelm/htc-llm-router/internal/store"
	"github.com/bbockelm/htc-llm-router/internal/webui"
)

const (
	// The page's charts come from samples this often, kept for a day, and
	// sparser ones kept for longer windows.
	sampleEvery = 30 * time.Second
	sampleKeep  = 24 * time.Hour
	coarseEvery = 10 * time.Minute
	coarseKeep  = 8 * 24 * time.Hour
	// Usage totals are recorded this often and kept this long.
	recordEvery = 5 * time.Minute
	recordKeep  = 8 * 24 * time.Hour
	// recent is the span of the current request rate.
	recent = 5 * time.Minute
	// maxPoints bounds a chart's points.
	maxPoints = 120
)

// Windows are the spans the page can show.
var Windows = map[string]time.Duration{"hour": time.Hour, "day": 24 * time.Hour, "week": 7 * 24 * time.Hour}

// Server samples the router and serves the page. Set the exported fields, then
// call Register and Run.
type Server struct {
	Config  *config.Config
	Sched   *sched.Scheduler
	Book    *perf.Book
	Ledgers fairshare.Ledgers
	Members func() []fleet.Member
	Outlook func(model string) sched.Outlook
	// Triggered reports whether the scaler is bringing up a worker of a
	// model on a deployment that counts says to count; nil is never.
	Triggered func(model string, counts func(deployment string) bool) bool
	// Auth identifies public waiters that present an API token or key; nil
	// treats every waiter as anonymous.
	Auth    *auth.Authenticator
	Metrics *metrics.Metrics
	Store   *store.Store
	Log     *slog.Logger
	Started time.Time
	// Pages are the web pages; nil is those built into the binary.
	Pages *webui.Pages

	mu           sync.Mutex
	fine, coarse ring

	// The public status, and the clock that dates it; nil is time.Now.
	pubMu sync.Mutex
	pub   publicCache
	clock func() time.Time

	// What those waiting for models are told.
	watch watcher
}

// Register adds the page, its files and its data to an admin mux.
func (s *Server) Register(mux *http.ServeMux) {
	mux.Handle("GET /{$}", secure(http.RedirectHandler("/ui/", http.StatusFound)))
	mux.Handle("GET /ui/", secure(http.StripPrefix("/ui", s.pages().Admin())))
	mux.Handle("GET /ui/api/stats", secure(http.HandlerFunc(s.serveStats)))
}

var defaultPages = sync.OnceValue(webui.Default)

func (s *Server) pages() *webui.Pages {
	if s.Pages != nil {
		return s.Pages
	}
	return defaultPages()
}

// secure adds the headers every response of the page carries.
func secure(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hd := w.Header()
		hd.Set("Content-Security-Policy", webui.Policy)
		hd.Set("X-Content-Type-Options", "nosniff")
		hd.Set("Referrer-Policy", "no-referrer")
		hd.Set("Cache-Control", "no-cache")
		h.ServeHTTP(w, r)
	})
}

// Run samples until ctx ends.
func (s *Server) Run(ctx context.Context) {
	var watching sync.WaitGroup
	defer watching.Wait()
	watching.Go(func() { s.watchLoop(ctx) })
	tick := time.NewTicker(sampleEvery)
	defer tick.Stop()
	var recorded time.Time
	for {
		now := time.Now()
		s.add(s.take(now))
		if now.Sub(recorded) >= recordEvery {
			if err := s.Store.RecordUsage(ctx, s.Ledgers.Snapshot(now), now, recordKeep); err != nil {
				if ctx.Err() == nil {
					s.Log.Warn("cannot record usage history", "err", err)
				}
			} else {
				recorded = now
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func (s *Server) add(x sample) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rings()
	s.fine.add(x)
	s.coarse.add(x)
}

// rings sets up the sample rings. The caller holds the lock.
func (s *Server) rings() {
	if s.fine.keep == 0 {
		// A tick that comes a little early still counts.
		s.fine = ring{every: sampleEvery - time.Second, keep: sampleKeep}
		s.coarse = ring{every: coarseEvery, keep: coarseKeep}
	}
}

// Dist summarizes durations, in seconds.
type Dist struct {
	Count float64  `json:"count"`
	P50   *float64 `json:"p50"`
	P90   *float64 `json:"p90"`
	P99   *float64 `json:"p99"`
}

func dist(h hist) Dist {
	d := Dist{Count: h.n}
	for _, x := range []struct {
		q float64
		p **float64
	}{{.5, &d.P50}, {.9, &d.P90}, {.99, &d.P99}} {
		if v, ok := h.quantile(x.q); ok {
			*x.p = &v
		}
	}
	return d
}

// Series is a model's recent history. Each point covers the step before T;
// TTFT is null where no stream started.
type Series struct {
	Step     float64    `json:"step_seconds"`
	T        []int64    `json:"t"`
	Requests []float64  `json:"requests_per_minute"`
	TTFT     []*float64 `json:"ttft_p50_seconds"`
	Queued   []int      `json:"queued"`
}

// Model is one model's state, and its figures since Since.
type Model struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	MinWorkers  int            `json:"min_workers"`
	MaxWorkers  int            `json:"max_workers"`
	Workers     map[string]int `json:"workers"`
	Slots       int            `json:"slots"`
	Running     int            `json:"running"`
	Queued      map[string]int `json:"queued"`
	// OldestQueued is in seconds.
	OldestQueued map[string]float64 `json:"oldest_queued_seconds"`
	// Demand and Capacity are in GPUs of the model's reference hardware.
	Demand   map[string]float64 `json:"demand_gpus"`
	Capacity float64            `json:"capacity_gpus"`
	CanGrow  bool               `json:"can_grow"`
	// RecentRate is requests per minute over the last few minutes.
	RecentRate   float64   `json:"recent_requests_per_minute"`
	Since        time.Time `json:"since"`
	Requests     float64   `json:"requests"`
	Failed       float64   `json:"failed"`
	OutputTokens float64   `json:"output_tokens"`
	TTFT         Dist      `json:"time_to_first_token"`
	QueueWait    Dist      `json:"queue_wait"`
	Startup      Dist      `json:"startup"`
	Series       Series    `json:"series"`
}

// Deployment is one way a model runs.
type Deployment struct {
	Model      string         `json:"model"`
	Name       string         `json:"name"`
	Hardware   string         `json:"hardware,omitempty"`
	MaxWorkers int            `json:"max_workers"`
	Slots      int            `json:"slots"`
	Workers    map[string]int `json:"workers"`
	// Fixed marks a deployment at a fixed address, which runs no jobs.
	Fixed bool `json:"fixed,omitempty"`
	// AllowedUsers and AllowedGateways are who may use a restricted
	// deployment.
	AllowedUsers    []string `json:"allowed_users,omitempty"`
	AllowedGateways []string `json:"allowed_gateways,omitempty"`
	// StartupSeconds is the usual time from job start to ready, measured or,
	// before any worker has started, configured.
	StartupSeconds  float64 `json:"usual_startup_seconds"`
	StartupMeasured bool    `json:"startup_measured"`
}

// Worker is one worker job.
type Worker struct {
	ID         string `json:"id"`
	Job        string `json:"job,omitempty"`
	Model      string `json:"model"`
	Deployment string `json:"deployment"`
	Machine    string `json:"machine,omitempty"`
	Hardware   string `json:"hardware,omitempty"`
	Phase      string `json:"phase"`
	// Status is the state in words.
	Status         string    `json:"status"`
	SubmittedAt    time.Time `json:"submitted_at"`
	InServiceSince time.Time `json:"in_service_since,omitzero"`
	Slots          int       `json:"slots"`
	Running        int       `json:"running"`
	// The worker's benchmark, in tokens per second: prompt, output of one
	// request alone, and output of all requests together at the most
	// concurrency measured.
	PrefillTPS     *float64  `json:"prefill_tps"`
	DecodeTPS      *float64  `json:"decode_tps"`
	DecodeTotalTPS *float64  `json:"decode_total_tps"`
	BenchmarkedAt  time.Time `json:"benchmarked_at,omitzero"`
	// SpeedRatio is observed speed over expected while in service.
	SpeedRatio *float64 `json:"speed_ratio"`
}

// UsageRow is one user of one model.
type UsageRow struct {
	User  string `json:"user"`
	Model string `json:"model"`
	// GPUSeconds and the tokens are in the window, and Share is of the
	// model's GPU time in it.
	GPUSeconds float64 `json:"gpu_seconds"`
	fairshare.Tokens
	Share  float64 `json:"share"`
	Weight float64 `json:"weight"`
	// RecentGPUs is the decayed average that orders users.
	RecentGPUs float64 `json:"recent_gpus"`
	// Received and Fair are GPU-seconds since the router started; Fair divides
	// what was delivered by weight among the users with requests at the time.
	Received float64 `json:"received_gpu_seconds"`
	Fair     float64 `json:"fair_gpu_seconds"`
	Queued   int     `json:"queued"`
	Running  int     `json:"running"`
}

// Usage is GPU time and tokens per user since Since.
type Usage struct {
	Since time.Time  `json:"since"`
	Rows  []UsageRow `json:"rows"`
}

// Stats is everything the page shows.
type Stats struct {
	GeneratedAt time.Time `json:"generated_at"`
	StartedAt   time.Time `json:"started_at"`
	Window      string    `json:"window"`
	WindowStart time.Time `json:"window_start"`
	// HalfLife is the fairshare half-life, in seconds.
	HalfLife    float64      `json:"half_life_seconds"`
	Models      []Model      `json:"models"`
	Deployments []Deployment `json:"deployments"`
	Workers     []Worker     `json:"workers"`
	Usage       Usage        `json:"usage"`
}

func (s *Server) serveStats(w http.ResponseWriter, r *http.Request) {
	name := r.URL.Query().Get("window")
	if name == "" {
		name = "hour"
	}
	window, ok := Windows[name]
	if !ok {
		http.Error(w, "window must be hour, day or week", http.StatusBadRequest)
		return
	}
	st, err := s.Build(r.Context(), time.Now(), name, window)
	if err != nil {
		s.Log.Error("building stats", "err", err)
		http.Error(w, "cannot read the usage history", http.StatusInternalServerError)
		return
	}
	var b bytes.Buffer
	if err := json.NewEncoder(&b).Encode(st); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(b.Bytes())
}

// Build assembles the page's data for the window that ends now.
func (s *Server) Build(ctx context.Context, now time.Time, name string, window time.Duration) (*Stats, error) {
	start := now.Add(-window)
	cur := s.take(now)
	members := s.Members()
	out := &Stats{GeneratedAt: now, StartedAt: s.Started, Window: name, WindowStart: start, HalfLife: s.Config.Fairshare.HalfLife.D().Seconds()}

	s.mu.Lock()
	s.rings()
	base := s.baseline(start)
	rbase := s.baseline(now.Add(-recent))
	series := s.series(start, now, cur)
	s.mu.Unlock()

	stats := map[string]sched.Stats{}
	for _, m := range s.Config.Models {
		stats[m.Name] = s.Sched.Stats(m.Name)
	}
	phases := map[[2]string]map[string]int{}
	count := func(model, dep string) map[string]int {
		k := [2]string{model, dep}
		if phases[k] == nil {
			phases[k] = map[string]int{"idle": 0, "starting": 0, "in_service": 0, "removing": 0}
		}
		return phases[k]
	}
	for _, w := range members {
		count(w.Model, w.Deployment)[w.Phase()]++
		count(w.Model, "")[w.Phase()]++
	}
	measured := map[[2]string]bool{}
	for _, p := range s.Book.All() {
		measured[[2]string{p.Model, p.Deployment}] = measured[[2]string{p.Model, p.Deployment}] || p.StartupMeasured
	}

	for _, m := range s.Config.Models {
		st, c := stats[m.Name], cur.models[m.Name]
		b, rb := base.models[m.Name], rbase.models[m.Name]
		if b == nil {
			b = &modelSample{}
		}
		if rb == nil {
			rb = &modelSample{}
		}
		mv := Model{Name: m.Name, Description: m.Description, MinWorkers: m.MinWorkers, MaxWorkers: m.MaxWorkers,
			Workers: count(m.Name, ""), Running: c.running, Capacity: c.capacity, CanGrow: s.Outlook(m.Name).Growable,
			Queued: map[string]int{}, OldestQueued: map[string]float64{}, Demand: map[string]float64{},
			Since: base.at, Requests: c.requests - b.requests, Failed: c.failed - b.failed, OutputTokens: c.output - b.output,
			TTFT: dist(c.ttft.minus(b.ttft)), QueueWait: dist(c.wait.minus(b.wait)), Startup: dist(c.startup.minus(b.startup)),
			Series: series[m.Name]}
		if d := now.Sub(rbase.at).Minutes(); d > 0 {
			mv.RecentRate = (c.requests - rb.requests) / d
		}
		for _, cl := range sched.Classes {
			mv.Queued[cl.String()] = st.Queued[cl]
			mv.OldestQueued[cl.String()] = st.Oldest[cl].Seconds()
			mv.Demand[cl.String()] = st.Rate[cl]
		}
		for _, w := range st.Workers {
			if w.State == sched.Ready.String() {
				mv.Slots += w.Slots
			}
		}
		out.Models = append(out.Models, mv)
		for _, d := range m.Deployments {
			p := s.Book.ForDeployment(m.Name, d.Name)
			out.Deployments = append(out.Deployments, Deployment{Model: m.Name, Name: d.Name, Hardware: d.Hardware,
				MaxWorkers: d.MaxWorkers, Slots: d.Slots, Workers: count(m.Name, d.Name), Fixed: d.Fixed(),
				AllowedUsers: d.AllowedUsers, AllowedGateways: d.AllowedGateways,
				StartupSeconds: p.StartupSeconds, StartupMeasured: measured[[2]string{m.Name, d.Name}]})
		}
	}
	out.Workers = s.workers(members, stats)
	fillHardware(out.Deployments, out.Workers)

	u, err := s.usage(ctx, start, now, stats)
	if err != nil {
		return nil, err
	}
	out.Usage = u
	return out, nil
}

// baseline is the sample to subtract for figures since t: the latest one at or
// before t, or nothing at the router's start, or the oldest one there is. The
// caller holds the lock.
func (s *Server) baseline(t time.Time) sample {
	if x, ok := s.fine.at(t); ok {
		return x
	}
	if x, ok := s.coarse.at(t); ok {
		return x
	}
	if !t.After(s.Started) {
		return sample{at: s.Started}
	}
	for _, r := range []*ring{&s.coarse, &s.fine} {
		if len(r.samples) > 0 {
			return r.samples[0]
		}
	}
	return sample{at: s.Started}
}

// series builds every model's chart data from start to now. The caller holds
// the lock.
func (s *Server) series(start, now time.Time, cur sample) map[string]Series {
	r := &s.fine
	if now.Sub(start) > s.fine.keep {
		r = &s.coarse
	}
	step := max(r.every, now.Sub(start)/maxPoints)
	out := map[string]Series{}
	for _, m := range s.Config.Models {
		out[m.Name] = Series{Step: step.Seconds(), T: []int64{}, Requests: []float64{}, TTFT: []*float64{}, Queued: []int{}}
	}
	prev, ok := r.at(start)
	if !ok {
		if len(r.samples) == 0 {
			return out
		}
		prev = r.samples[0]
	}
	for t := start.Add(step); ; t = t.Add(step) {
		last := !t.Before(now)
		x, ok := r.at(t)
		if last {
			x, ok = cur, true
		}
		if ok && x.at.After(prev.at) {
			minutes := x.at.Sub(prev.at).Minutes()
			for name, ms := range x.models {
				p := prev.models[name]
				if p == nil {
					p = &modelSample{}
				}
				se := out[name]
				se.T = append(se.T, x.at.UnixMilli())
				se.Requests = append(se.Requests, (ms.requests-p.requests)/minutes)
				var ttft *float64
				if v, ok := ms.ttft.minus(p.ttft).quantile(.5); ok {
					ttft = &v
				}
				se.TTFT = append(se.TTFT, ttft)
				se.Queued = append(se.Queued, ms.queued)
				out[name] = se
			}
			prev = x
		}
		if last {
			return out
		}
	}
}

// status puts a worker's state in words.
func status(m fleet.Member, st *sched.WorkerStat) string {
	switch {
	case m.Phase() == "removing":
		return "Being removed"
	case m.Fixed && m.State == "measuring":
		return "Measuring speed"
	case m.Fixed && m.State == "checking":
		return "Checking"
	case m.Fixed && !m.InService:
		return "Not answering"
	case m.InService && st != nil && st.State == sched.Draining.String():
		return "Finishing its requests"
	case m.InService && st != nil && st.State == sched.Quarantined.String():
		return "Failing requests"
	case m.InService:
		return "In service"
	case m.State == "waiting" && m.JobState == "held":
		return "Held"
	case m.Phase() == "idle":
		return "Waiting for a machine"
	case m.State == "ready":
		return "Measuring speed"
	case m.State == "draining":
		return "Finishing its requests"
	case m.State == "failed":
		return "Failed"
	}
	return "Starting"
}

func (s *Server) workers(members []fleet.Member, stats map[string]sched.Stats) []Worker {
	ws := map[string]*sched.WorkerStat{}
	for _, st := range stats {
		for i := range st.Workers {
			ws[st.Workers[i].ID] = &st.Workers[i]
		}
	}
	out := make([]Worker, 0, len(members))
	for _, m := range members {
		st := ws[m.ID]
		v := Worker{ID: m.ID, Job: m.Job, Model: m.Model, Deployment: m.Deployment, Machine: m.Machine, Hardware: m.Hardware,
			Phase: m.Phase(), Status: status(m, st), SubmittedAt: m.SubmittedAt, InServiceSince: m.ReadySince,
			BenchmarkedAt: m.BenchmarkedAt}
		if mod := s.Config.Model(m.Model); mod != nil {
			if d := mod.Deployment(m.Deployment); d != nil {
				v.Slots = d.Slots
			}
		}
		if st != nil {
			v.Slots, v.Running = st.Slots, st.Inflight
			h := st.Health
			v.SpeedRatio = &h
		}
		if m.PrefillTPS > 0 {
			p := m.PrefillTPS
			v.PrefillTPS = &p
		}
		if d, ok := m.DecodeTPS[1]; ok {
			v.DecodeTPS = &d
		}
		if n := slices.Max(append(slices.Collect(maps.Keys(m.DecodeTPS)), 0)); n > 1 {
			t := float64(n) * m.DecodeTPS[n]
			v.DecodeTotalTPS = &t
		}
		out = append(out, v)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Model < out[j].Model })
	return out
}

// usage compares each user's totals now with the ones recorded at start.
func (s *Server) usage(ctx context.Context, start, now time.Time, stats map[string]sched.Stats) (Usage, error) {
	since, err := s.Store.UsageSince(ctx)
	if err != nil {
		return Usage{}, err
	}
	out := Usage{Since: start, Rows: []UsageRow{}}
	if since.IsZero() {
		out.Since = now
	} else if since.After(start) {
		out.Since = since
	}
	base, err := s.Store.UsageAt(ctx, out.Since)
	if err != nil {
		return Usage{}, err
	}
	for _, m := range s.Config.Models {
		total := 0.0
		first := len(out.Rows)
		for _, u := range stats[m.Name].Users {
			row := UsageRow{User: u.User, Model: m.Name, Weight: u.Weight, RecentGPUs: u.GPUs, Queued: u.Queued, Running: u.Running}
			d := used(store.Totals{GPUSeconds: u.Total, Tokens: u.Tokens}, base[store.UsageKey{Model: m.Name, User: u.User}])
			row.GPUSeconds, row.Tokens = d.GPUSeconds, d.Tokens
			for _, c := range u.Classes {
				row.Received += c.Got
				row.Fair += c.Fair
			}
			total += row.GPUSeconds
			out.Rows = append(out.Rows, row)
		}
		if total > 0 {
			for i := first; i < len(out.Rows); i++ {
				out.Rows[i].Share = out.Rows[i].GPUSeconds / total
			}
		}
	}
	return out, nil
}

// used is what was used between the totals b and cur. Totals below b's
// started again from nothing.
func used(cur, b store.Totals) store.Totals {
	if cur.GPUSeconds < b.GPUSeconds || cur.Prompt < b.Prompt || cur.Cached < b.Cached || cur.Output < b.Output {
		return cur
	}
	return store.Totals{GPUSeconds: cur.GPUSeconds - b.GPUSeconds, Tokens: fairshare.Tokens{
		Prompt: cur.Prompt - b.Prompt, Cached: cur.Cached - b.Cached, Output: cur.Output - b.Output}}
}

// fillHardware names the hardware of a deployment that the configuration does
// not name after what its workers report, in order of first appearance.
func fillHardware(deps []Deployment, workers []Worker) {
	for i := range deps {
		d := &deps[i]
		if d.Hardware != "" {
			continue
		}
		var seen []string
		for _, w := range workers {
			if w.Model == d.Model && w.Deployment == d.Name && w.Hardware != "" && !slices.Contains(seen, w.Hardware) {
				seen = append(seen, w.Hardware)
			}
		}
		d.Hardware = strings.Join(seen, ", ")
	}
}

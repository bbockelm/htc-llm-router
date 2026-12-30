package stats

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bbockelm/htc-llm-router/internal/config"
	"github.com/bbockelm/htc-llm-router/internal/fairshare"
	"github.com/bbockelm/htc-llm-router/internal/fleet"
	"github.com/bbockelm/htc-llm-router/internal/metrics"
	"github.com/bbockelm/htc-llm-router/internal/perf"
	"github.com/bbockelm/htc-llm-router/internal/sched"
	"github.com/bbockelm/htc-llm-router/internal/store"
	"github.com/bbockelm/htc-llm-router/internal/webui"
)

// fixture is a router with one model, one worker in service and one job
// waiting for a machine.
func fixture(t *testing.T, now time.Time) (*Server, fairshare.Ledgers) {
	t.Helper()
	return fixtureIn(t, now, filepath.Join(t.TempDir(), "router.db"))
}

// fixtureIn is a fixture with its state in this database file. It restores
// the usage saved there, as the router does when it starts.
func fixtureIn(t *testing.T, now time.Time, file string) (*Server, fairshare.Ledgers) {
	t.Helper()
	ms := []*config.Model{
		{Name: "m", Description: "a model", MinWorkers: 0, MaxWorkers: 3, Deployments: []*config.Deployment{
			{Name: "d", Slots: 4, MaxWorkers: 2, Hardware: "Test GPU",
				Expect: config.Expect{PrefillTPS: 1000, DecodeTPS: 100, Startup: config.Duration(10 * time.Minute)}}}},
	}
	cfg := &config.Config{Models: ms, Fairshare: config.Fairshare{HalfLife: config.Duration(time.Hour), DefaultWeight: 1}}
	q := config.Queue{
		Interactive:        config.ClassLimits{MaxWait: config.Duration(time.Minute), MaxQueued: 10},
		Batch:              config.ClassLimits{MaxWait: config.Duration(time.Hour), MaxQueued: 10},
		InteractiveReserve: new(0), MaxPreemptions: new(1),
	}
	st, err := store.Open(t.Context(), file)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	book := perf.NewBook(ms, nil)
	ledgers := fairshare.Ledgers{"m": fairshare.New(time.Hour, 1, map[string]float64{"b@example.edu": 2})}
	saved, err := st.Usage(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	ledgers.Restore(saved)
	sc := sched.New(ms, q, book, ledgers, func(string) sched.Outlook { return sched.Outlook{Growable: true} }, sched.Events{})
	sc.AddWorker(&sched.Worker{ID: "w1", Key: perf.Key{Hardware: "Test GPU", Model: "m", Deployment: "d"}, Machine: "gpu1", Slots: 4, KVBlocks: 10})
	members := []fleet.Member{
		{ID: "w1", Job: "1.0", Model: "m", Deployment: "d", JobState: "running", State: "ready", Machine: "gpu1", Hardware: "Test GPU",
			InService: true, SubmittedAt: now.Add(-time.Hour), ReadySince: now.Add(-50 * time.Minute),
			PrefillTPS: 5000, DecodeTPS: map[int]float64{1: 80, 2: 70, 4: 50}, BenchmarkedAt: now.Add(-50 * time.Minute)},
		{ID: "w2", Job: "2.0", Model: "m", Deployment: "d", JobState: "idle", State: "waiting", SubmittedAt: now.Add(-time.Minute)},
	}
	return &Server{
		Config: cfg, Sched: sc, Book: book, Ledgers: ledgers, Metrics: metrics.New(), Store: st,
		Members: func() []fleet.Member { return members },
		Outlook: func(string) sched.Outlook { return sched.Outlook{Growable: true} },
		Log:     slog.New(slog.DiscardHandler), Started: now.Add(-2 * time.Hour), Pages: testPages,
	}, ledgers
}

func near(a, b float64) bool { return math.Abs(a-b) < 1e-6 }

// about allows for the request being served a moment after now.
func about(a, b float64) bool { return math.Abs(a-b) < 1e-3*math.Abs(b) }

func TestStats(t *testing.T) {
	now := time.Now()
	s, ledgers := fixture(t, now)
	met := s.Metrics

	// Before the first sample: not in the window.
	met.Requests.WithLabelValues("m", "interactive", "chat", "200").Inc()
	s.add(s.take(now.Add(-30 * time.Minute)))
	for _, code := range []string{"200", "200", "503"} {
		met.Requests.WithLabelValues("m", "interactive", "chat", code).Inc()
	}
	for _, v := range []float64{0.2, 0.3, 0.4} {
		met.TTFT.WithLabelValues("m", "interactive", "Test GPU").Observe(v)
	}
	met.QueueWait.WithLabelValues("m", "batch").Observe(2)
	met.Startup.WithLabelValues("m", "Test GPU", "d").Observe(400)
	met.Tokens.WithLabelValues("m", "interactive", "output").Add(500)

	// a used half an hour of GPU time before the window and an hour in all; b
	// used half an hour, all in the window.
	if err := s.Store.RecordUsage(t.Context(), []fairshare.Entry{{Model: "m", User: "a@example.edu", Total: 1800}}, now.Add(-2*time.Hour), recordKeep); err != nil {
		t.Fatal(err)
	}
	ledgers["m"].Charge("a@example.edu", 3600, now)
	ledgers["m"].Charge("b@example.edu", 1800, now)

	mux := http.NewServeMux()
	s.Register(mux)
	srv := httptest.NewServer(mux)
	defer srv.Close()
	resp, err := http.Get(srv.URL + "/ui/api/stats?window=hour")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "application/json" {
		t.Fatalf("status %d, type %q", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	var got Stats
	if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
		t.Fatal(err)
	}

	if got.Window != "hour" || got.HalfLife != 3600 || len(got.Models) != 1 {
		t.Fatalf("window %q, half-life %g, %d models", got.Window, got.HalfLife, len(got.Models))
	}
	m := got.Models[0]
	if m.Name != "m" || m.Description != "a model" || m.MaxWorkers != 3 || !m.CanGrow {
		t.Errorf("model: %+v", m)
	}
	if m.Workers["in_service"] != 1 || m.Workers["idle"] != 1 || m.Workers["starting"] != 0 || m.Slots != 4 || m.Running != 0 {
		t.Errorf("workers %v, slots %d, running %d", m.Workers, m.Slots, m.Running)
	}
	// The window reaches back before the oldest sample, so it begins there.
	if !m.Since.Equal(now.Add(-30*time.Minute)) || m.Requests != 3 || m.Failed != 1 || m.OutputTokens != 500 {
		t.Errorf("since %v, %g requests, %g failed, %g tokens", now.Sub(m.Since), m.Requests, m.Failed, m.OutputTokens)
	}
	if !about(m.RecentRate, 0.1) {
		t.Errorf("recent rate %g, want 3 in 30 minutes", m.RecentRate)
	}
	// Of 0.2, 0.3 and 0.4 s, one is at or below 0.25 and all at or below 0.5.
	if m.TTFT.Count != 3 || m.TTFT.P50 == nil || !near(*m.TTFT.P50, 0.3125) {
		t.Errorf("time to first token %+v", m.TTFT)
	}
	if m.QueueWait.Count != 1 || m.Startup.Count != 1 || m.Startup.P50 == nil || *m.Startup.P50 <= 300 || *m.Startup.P50 > 600 {
		t.Errorf("queue wait %+v, startup %+v", m.QueueWait, m.Startup)
	}
	if se := m.Series; len(se.T) != 1 || !about(se.Requests[0], 0.1) || se.TTFT[0] == nil || !near(*se.TTFT[0], 0.3125) || se.Queued[0] != 0 {
		t.Errorf("series %+v", se)
	}

	if len(got.Deployments) != 1 {
		t.Fatalf("deployments %+v", got.Deployments)
	}
	if d := got.Deployments[0]; d.Name != "d" || d.Hardware != "Test GPU" || d.Slots != 4 || d.Workers["in_service"] != 1 ||
		d.StartupSeconds != 600 || d.StartupMeasured {
		t.Errorf("deployment %+v", d)
	}

	if len(got.Workers) != 2 {
		t.Fatalf("workers %+v", got.Workers)
	}
	byID := map[string]Worker{}
	for _, w := range got.Workers {
		byID[w.ID] = w
	}
	w1 := byID["w1"]
	if w1.Status != "In service" || w1.Machine != "gpu1" || w1.Slots != 4 || w1.Running != 0 || !w1.InServiceSince.Equal(now.Add(-50*time.Minute)) ||
		w1.PrefillTPS == nil || *w1.PrefillTPS != 5000 || w1.DecodeTPS == nil || *w1.DecodeTPS != 80 ||
		w1.DecodeTotalTPS == nil || *w1.DecodeTotalTPS != 200 || w1.SpeedRatio == nil || *w1.SpeedRatio != 1 {
		t.Errorf("w1 %+v", w1)
	}
	if w2 := byID["w2"]; w2.Status != "Waiting for a machine" || w2.Phase != "idle" || w2.Slots != 4 || w2.PrefillTPS != nil || w2.SpeedRatio != nil {
		t.Errorf("w2 %+v", w2)
	}

	if !got.Usage.Since.Equal(got.WindowStart) || len(got.Usage.Rows) != 2 {
		t.Fatalf("usage %+v", got.Usage)
	}
	for _, u := range got.Usage.Rows {
		want := map[string]float64{"a@example.edu": 1, "b@example.edu": 2}[u.User]
		if !near(u.GPUSeconds, 1800) || !near(u.Share, 0.5) || u.Weight != want || u.Model != "m" || u.RecentGPUs <= 0 {
			t.Errorf("usage row %+v", u)
		}
	}
}

// Tokens per user follow the same window as GPU time, and survive a restart.
func TestUsageTokens(t *testing.T) {
	ctx := t.Context()
	now := time.Now()
	file := filepath.Join(t.TempDir(), "router.db")
	s, ledgers := fixtureIn(t, now, file)

	// Before the window: a had used half an hour and some tokens; z had used
	// more than z's account holds now, which therefore started again.
	before := []fairshare.Entry{
		{Model: "m", User: "a@example.edu", Total: 1800, Tokens: fairshare.Tokens{Prompt: 1000, Cached: 400, Output: 200}},
		{Model: "m", User: "z@example.edu", Total: 500, Tokens: fairshare.Tokens{Prompt: 9000, Output: 900}},
	}
	if err := s.Store.RecordUsage(ctx, before, now.Add(-2*time.Hour), recordKeep); err != nil {
		t.Fatal(err)
	}
	ledgers["m"].Charge("a@example.edu", 3600, now)
	ledgers["m"].Count("a@example.edu", fairshare.Tokens{Prompt: 3000, Cached: 1000, Output: 600}, now)
	ledgers["m"].Charge("z@example.edu", 100, now)
	ledgers["m"].Count("z@example.edu", fairshare.Tokens{Prompt: 50, Output: 10}, now)
	// c sends a request through the scheduler.
	l, err := s.Sched.Acquire(ctx, &sched.Request{User: "c@example.edu", Model: "m", Class: sched.Interactive, PromptTokens: 1200, ExpectedOutput: 300})
	if err != nil {
		t.Fatal(err)
	}
	l.Charge(1200, 200, 300)
	l.Release(sched.Succeeded)

	// The router stops and starts again.
	if err := s.Store.SaveUsage(ctx, ledgers.Snapshot(now)); err != nil {
		t.Fatal(err)
	}
	if err := s.Store.Close(); err != nil {
		t.Fatal(err)
	}
	s, _ = fixtureIn(t, now, file)

	got, err := s.Build(ctx, now, "hour", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	rows := map[string]UsageRow{}
	for _, u := range got.Usage.Rows {
		rows[u.User] = u
	}
	for user, want := range map[string]fairshare.Tokens{
		"a@example.edu": {Prompt: 2000, Cached: 600, Output: 400},
		"c@example.edu": {Prompt: 1200, Cached: 200, Output: 300},
		"z@example.edu": {Prompt: 50, Output: 10},
	} {
		if u, ok := rows[user]; !ok || u.Tokens != want {
			t.Errorf("%s: tokens %+v, want %+v", user, u.Tokens, want)
		}
	}
	if a, c, z := rows["a@example.edu"], rows["c@example.edu"], rows["z@example.edu"]; !near(a.GPUSeconds, 1800) || c.GPUSeconds <= 0 || !near(z.GPUSeconds, 100) {
		t.Errorf("GPU-seconds: a %g, c %g, z %g", a.GPUSeconds, c.GPUSeconds, z.GPUSeconds)
	}

	// The page's JSON names them.
	b, err := json.Marshal(rows["a@example.edu"])
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{`"prompt_tokens":2000`, `"cached_tokens":600`, `"output_tokens":400`} {
		if !strings.Contains(string(b), k) {
			t.Errorf("row %s lacks %s", b, k)
		}
	}
}

func TestUsed(t *testing.T) {
	tot := func(gpu float64, p, c, o int64) store.Totals {
		return store.Totals{GPUSeconds: gpu, Tokens: fairshare.Tokens{Prompt: p, Cached: c, Output: o}}
	}
	for _, c := range []struct{ cur, base, want store.Totals }{
		{tot(10, 100, 50, 20), tot(0, 0, 0, 0), tot(10, 100, 50, 20)},
		{tot(10, 100, 50, 20), tot(4, 40, 10, 5), tot(6, 60, 40, 15)},
		// Cached prompts cost nothing: tokens grow, GPU time does not.
		{tot(4, 100, 70, 5), tot(4, 40, 10, 5), tot(0, 60, 60, 0)},
		// Anything below the recorded total started again from nothing.
		{tot(3, 100, 50, 20), tot(4, 40, 10, 5), tot(3, 100, 50, 20)},
		{tot(10, 30, 5, 20), tot(4, 40, 10, 5), tot(10, 30, 5, 20)},
	} {
		if got := used(c.cur, c.base); got != c.want {
			t.Errorf("used(%+v, %+v) = %+v, want %+v", c.cur, c.base, got, c.want)
		}
	}
}

func TestPageHeaders(t *testing.T) {
	s, _ := fixture(t, time.Now())
	mux := http.NewServeMux()
	s.Register(mux)
	srv := httptest.NewServer(mux)
	defer srv.Close()
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	for _, c := range []struct {
		path, status, typ, body string
	}{
		{"/", "302", "", ""},
		{"/ui/", "200", "text/html", "ADMIN PAGE"},
		{"/ui/_next/static/chunks/a.js", "200", "text/javascript", "ADMIN CHUNK"},
		{"/ui/_next/static/chunks/a.css", "200", "text/css", "--series"},
		{"/ui/api/stats", "200", "application/json", `"models"`},
		{"/ui/api/stats?window=year", "400", "", ""},
		{"/ui/missing.js", "404", "", ""},
	} {
		resp, err := client.Get(srv.URL + c.path)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		h := resp.Header
		if got := resp.Status[:3]; got != c.status {
			t.Errorf("%s: status %s, want %s", c.path, got, c.status)
		}
		if csp := h.Get("Content-Security-Policy"); !strings.HasPrefix(csp, "default-src 'self';") || strings.Contains(csp, "unsafe") {
			t.Errorf("%s: CSP %q", c.path, csp)
		}
		if h.Get("X-Content-Type-Options") != "nosniff" {
			t.Errorf("%s: no nosniff", c.path)
		}
		if !strings.HasPrefix(h.Get("Content-Type"), c.typ) || !strings.Contains(string(body), c.body) {
			t.Errorf("%s: type %q, body %.60q", c.path, h.Get("Content-Type"), body)
		}
		if c.path == "/" && h.Get("Location") != "/ui/" {
			t.Errorf("/ redirects to %q", h.Get("Location"))
		}
	}
}

// A page's inline scripts, and only those, are allowed by hash.
func TestPagePolicy(t *testing.T) {
	s, _ := fixture(t, time.Now())
	mux := http.NewServeMux()
	s.Register(mux)
	s.RegisterPublic(mux)
	srv := httptest.NewServer(mux)
	defer srv.Close()
	for path, script := range map[string]string{"/ui/": "admin()", "/public/": "pub()"} {
		resp, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		h := sha256.Sum256([]byte(script))
		want := webui.Policy + "; script-src 'self' 'sha256-" + base64.StdEncoding.EncodeToString(h[:]) + "'"
		if got := resp.Header.Get("Content-Security-Policy"); got != want {
			t.Errorf("%s: CSP %q, want %q", path, got, want)
		}
	}
	resp, err := http.Get(srv.URL + "/ui/_next/static/chunks/a.js")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if got := resp.Header.Get("Content-Security-Policy"); got != webui.Policy {
		t.Errorf("script: CSP %q", got)
	}
	if got := resp.Header.Get("Cache-Control"); !strings.Contains(got, "immutable") {
		t.Errorf("script: Cache-Control %q", got)
	}
}

func TestQuantile(t *testing.T) {
	if _, ok := (hist{}).quantile(.5); ok {
		t.Error("empty histogram has a median")
	}
	h := hist{bounds: []float64{1, 2, 4}, counts: []float64{0, 2, 2}, n: 4}
	if v, _ := h.quantile(.25); !near(v, 1.5) {
		t.Errorf("p25 %g, want 1.5", v)
	}
	// Two of four are past the last bound.
	if v, _ := h.quantile(.9); v != 4 {
		t.Errorf("p90 %g, want the last bound", v)
	}
	if d := h.minus(hist{bounds: h.bounds, counts: []float64{0, 1, 1}, n: 1}); d.n != 3 || d.counts[1] != 1 {
		t.Errorf("difference %+v", d)
	}
}

func TestRing(t *testing.T) {
	t0 := time.Unix(1765900000, 0)
	r := ring{every: 30 * time.Second, keep: 2 * time.Minute}
	for i := range 10 {
		r.add(sample{at: t0.Add(time.Duration(i) * 15 * time.Second)})
	}
	// Every other one is too close to the last.
	if len(r.samples) != 5 || !r.samples[0].at.Equal(t0) {
		t.Fatalf("%d samples from %v", len(r.samples), r.samples[0].at.Sub(t0))
	}
	// The first one is now too old.
	r.add(sample{at: t0.Add(150 * time.Second)})
	if len(r.samples) != 5 || !r.samples[0].at.Equal(t0.Add(30*time.Second)) {
		t.Fatalf("%d samples from %v", len(r.samples), r.samples[0].at.Sub(t0))
	}
	if x, ok := r.at(t0.Add(100 * time.Second)); !ok || !x.at.Equal(t0.Add(90*time.Second)) {
		t.Errorf("at 100s: %v %v", x.at.Sub(t0), ok)
	}
	if _, ok := r.at(t0); ok {
		t.Error("a sample from before the first")
	}
}

func TestFillHardware(t *testing.T) {
	deps := []Deployment{
		{Model: "m", Name: "set", Hardware: "Configured GPU"},
		{Model: "m", Name: "lab"},
		{Model: "m", Name: "none"},
		{Model: "other", Name: "lab"},
	}
	workers := []Worker{
		{Model: "m", Deployment: "set", Hardware: "Reported GPU"},
		{Model: "m", Deployment: "lab", Hardware: "A100"},
		{Model: "m", Deployment: "lab", Hardware: "H100"},
		{Model: "m", Deployment: "lab", Hardware: "A100"},
		{Model: "m", Deployment: "lab"},
		{Model: "other", Deployment: "lab", Hardware: "L40S"},
	}
	fillHardware(deps, workers)
	for i, want := range []string{"Configured GPU", "A100, H100", "", "L40S"} {
		if deps[i].Hardware != want {
			t.Errorf("%s/%s: hardware %q, want %q", deps[i].Model, deps[i].Name, deps[i].Hardware, want)
		}
	}
}

func TestStatusFixed(t *testing.T) {
	ready, quarantined := &sched.WorkerStat{State: "ready"}, &sched.WorkerStat{State: "quarantined"}
	for _, x := range []struct {
		m     fleet.Member
		st    *sched.WorkerStat
		phase string
		want  string
	}{
		{fleet.Member{Fixed: true, State: "checking"}, nil, "unavailable", "Checking"},
		{fleet.Member{Fixed: true, State: "unreachable"}, &sched.WorkerStat{State: "draining"}, "unavailable", "Not answering"},
		{fleet.Member{Fixed: true, State: "measuring"}, nil, "unavailable", "Measuring speed"},
		{fleet.Member{Fixed: true, State: "ready", InService: true}, ready, "in_service", "In service"},
		{fleet.Member{Fixed: true, State: "ready", InService: true}, quarantined, "in_service", "Failing requests"},
	} {
		if got := status(x.m, x.st); got != x.want || x.m.Phase() != x.phase || x.m.Pending() {
			t.Errorf("%+v: %q, phase %s, pending %v", x.m, got, x.m.Phase(), x.m.Pending())
		}
	}
}

package stats

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/bbockelm/htc-llm-router/internal/config"
	"github.com/bbockelm/htc-llm-router/internal/fairshare"
	"github.com/bbockelm/htc-llm-router/internal/fleet"
	"github.com/bbockelm/htc-llm-router/internal/metrics"
	"github.com/bbockelm/htc-llm-router/internal/perf"
	"github.com/bbockelm/htc-llm-router/internal/sched"
	"github.com/bbockelm/htc-llm-router/internal/store"
)

// publicServer is a router with these models and worker jobs, and nothing in
// service.
func publicServer(t *testing.T, now time.Time, ms []*config.Model, members []fleet.Member, weights map[string]float64) *Server {
	t.Helper()
	cfg := &config.Config{Models: ms, Fairshare: config.Fairshare{HalfLife: config.Duration(time.Hour), DefaultWeight: 1, Weights: weights}}
	q := config.Queue{
		Interactive:        config.ClassLimits{MaxWait: config.Duration(time.Minute), MaxQueued: 10},
		Batch:              config.ClassLimits{MaxWait: config.Duration(time.Hour), MaxQueued: 10},
		InteractiveReserve: new(0), MaxPreemptions: new(1),
	}
	st, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "router.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	book := perf.NewBook(ms, nil)
	ledgers := fairshare.Ledgers{}
	for _, m := range ms {
		ledgers[m.Name] = fairshare.New(time.Hour, 1, weights)
	}
	sc := sched.New(ms, q, book, ledgers, func(string) sched.Outlook { return sched.Outlook{Growable: true} }, sched.Events{})
	return &Server{
		Config: cfg, Sched: sc, Book: book, Ledgers: ledgers, Metrics: metrics.New(), Store: st,
		Members: func() []fleet.Member { return members },
		Outlook: func(string) sched.Outlook { t.Error("the public page asked the scaler"); return sched.Outlook{} },
		Log:     slog.New(slog.DiscardHandler), Started: now.Add(-10 * 24 * time.Hour), Pages: testPages,
	}
}

func deployment(name string, maxWorkers int, hardware string, startup time.Duration) *config.Deployment {
	return &config.Deployment{Name: name, Slots: 4, MaxWorkers: maxWorkers, Hardware: hardware,
		Expect: config.Expect{PrefillTPS: 1000, DecodeTPS: 100, Startup: config.Duration(startup)}}
}

func TestClassify(t *testing.T) {
	now := time.Unix(1765900000, 0)
	usual := func(w fleet.Member) float64 {
		if w.Hardware == "fast" {
			return 120
		}
		return 600
	}
	running := func(ago time.Duration, hw string) fleet.Member {
		return fleet.Member{JobState: "running", State: "waiting", Hardware: hw, JobStartedAt: now.Add(-ago)}
	}
	waiting := fleet.Member{JobState: "idle", State: "waiting"}
	for _, c := range []struct {
		name     string
		ready    int
		starting []fleet.Member
		state    string
		left     float64 // -1 for none
		wait     bool
	}{
		{"ready", 1, nil, "ready", -1, false},
		{"ready with more starting", 2, []fleet.Member{running(time.Minute, "")}, "ready", -1, false},
		{"asleep", 0, nil, "asleep", -1, false},
		{"loading", 0, []fleet.Member{running(3*time.Minute, "")}, "starting", 420, false},
		{"on known hardware", 0, []fleet.Member{running(time.Minute, "fast")}, "starting", 60, false},
		{"overdue", 0, []fleet.Member{running(time.Hour, "")}, "starting", 0, false},
		{"waiting for a GPU", 0, []fleet.Member{waiting}, "starting", 600, true},
		{"held", 0, []fleet.Member{{JobState: "held", State: "waiting", JobStartedAt: now.Add(-9 * time.Minute)}}, "starting", 600, true},
		{"running, start unknown", 0, []fleet.Member{{JobState: "running", State: "waiting"}}, "starting", 600, true},
		{"soonest wins", 0, []fleet.Member{waiting, running(2*time.Minute, ""), running(time.Minute, "")}, "starting", 480, false},
		{"a tie goes to the copy with a GPU", 0, []fleet.Member{waiting, running(0, "")}, "starting", 600, false},
	} {
		state, left, wait := classify(now, c.ready, c.starting, usual)
		got := -1.0
		if left != nil {
			got = *left
		}
		if state != c.state || !near(got, c.left) || wait != c.wait {
			t.Errorf("%s: %s, %g s left, waiting %v; want %s, %g, %v", c.name, state, got, wait, c.state, c.left, c.wait)
		}
	}
}

// Each model's state, copies, startup, hardware and requests now.
func TestPublicModels(t *testing.T) {
	ctx := t.Context()
	now := time.Now()
	ms := []*config.Model{
		{Name: "up", Description: "always on", ContextLength: 32768, MaxWorkers: 2,
			Deployments: []*config.Deployment{deployment("a", 2, "", 5*time.Minute)}},
		{Name: "loading", MaxWorkers: 1, Deployments: []*config.Deployment{deployment("b", 1, "", 5*time.Minute)}},
		{Name: "sleepy", MaxWorkers: 1, Deployments: []*config.Deployment{
			deployment("never", 0, "Old GPU", time.Hour), deployment("c", 1, "NVIDIA GB10", 8*time.Minute)}},
		{Name: "history", MaxWorkers: 1, Deployments: []*config.Deployment{deployment("e", 1, "", time.Minute)}},
	}
	members := []fleet.Member{
		{ID: "u1", Model: "up", Deployment: "a", JobState: "running", State: "ready", Hardware: "NVIDIA H100", InService: true},
		{ID: "u2", Model: "up", Deployment: "a", JobState: "idle", State: "waiting"},
		{ID: "u3", Model: "up", Deployment: "a", JobState: "running", State: "removing", Hardware: "NVIDIA A100"},
		{ID: "l1", Model: "loading", Deployment: "b", JobState: "running", State: "waiting", Hardware: "NVIDIA L40S",
			JobStartedAt: now.Add(-4 * time.Minute)},
	}
	s := publicServer(t, now, ms, members, nil)
	// The loading copy's hardware has started before, in 5 minutes 20 s.
	k := perf.Key{Hardware: "NVIDIA L40S", Model: "loading", Deployment: "b"}
	s.Book.SetBenchmark(k, 4, 1000, map[int]float64{1: 50}, now)
	s.Book.ObserveStartup(k, 320*time.Second)
	// Its deployment's most used hardware is slower to start.
	a10 := perf.Key{Hardware: "NVIDIA A10", Model: "loading", Deployment: "b"}
	s.Book.SetBenchmark(a10, 4, 1000, map[int]float64{1: 50}, now)
	s.Book.ObserveStartup(a10, 900*time.Second)
	s.Book.ObserveDecode(a10, 1, 50)
	// Configured hardware wins over what was detected.
	s.Book.SetBenchmark(perf.Key{Hardware: "Detected GPU", Model: "sleepy", Deployment: "never"}, 4, 1000, map[int]float64{1: 50}, now)
	// The model with no copies has run on this hardware before.
	s.Book.SetBenchmark(perf.Key{Hardware: "NVIDIA A40", Model: "history", Deployment: "e"}, 4, 1000, map[int]float64{1: 50}, now)
	s.Sched.AddWorker(&sched.Worker{ID: "u1", Key: perf.Key{Hardware: "NVIDIA H100", Model: "up", Deployment: "a"}, Slots: 4, KVBlocks: 10})
	l, err := s.Sched.Acquire(ctx, &sched.Request{User: "x", Model: "up", Class: sched.Interactive, PromptTokens: 10, ExpectedOutput: 10})
	if err != nil {
		t.Fatal(err)
	}
	defer l.Release(sched.Succeeded)

	got, err := s.BuildPublic(ctx, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Models) != 4 {
		t.Fatalf("%d models", len(got.Models))
	}
	up, loading, sleepy, history := got.Models[0], got.Models[1], got.Models[2], got.Models[3]
	if up.Name != "up" || up.Description != "always on" || up.ContextLength == nil || *up.ContextLength != 32768 {
		t.Errorf("up: %+v", up)
	}
	// The copy being removed counts for nothing but its hardware.
	if up.State != "ready" || up.CopiesReady != 1 || up.CopiesStarting != 1 || up.StartsIn != nil || up.Running != 1 ||
		up.Waiting != (PublicWaiting{}) || strings.Join(up.GPUs, ",") != "NVIDIA H100,NVIDIA A100" {
		t.Errorf("up: %+v", up)
	}
	if loading.State != "starting" || loading.CopiesReady != 0 || loading.CopiesStarting != 1 || loading.StartsIn == nil ||
		!about(*loading.StartsIn, 80) || loading.WaitingForGPU || loading.ContextLength != nil {
		t.Errorf("loading: %+v, %v s left", loading, loading.StartsIn)
	}
	if loading.Startup == nil || *loading.Startup != 900 || strings.Join(loading.GPUs, ",") != "NVIDIA L40S,NVIDIA A10" {
		t.Errorf("loading: usual startup %v, GPUs %v", loading.Startup, loading.GPUs)
	}
	// It would start on the deployment that may run, which has not measured
	// a startup yet.
	if sleepy.State != "asleep" || sleepy.CopiesStarting != 0 || sleepy.StartsIn != nil || sleepy.Startup == nil ||
		*sleepy.Startup != 480 || strings.Join(sleepy.GPUs, ",") != "Old GPU,NVIDIA GB10" {
		t.Errorf("sleepy: %+v, startup %v", sleepy, sleepy.Startup)
	}
	if history.State != "asleep" || strings.Join(history.GPUs, ",") != "NVIDIA A40" {
		t.Errorf("history: %+v", history)
	}
}

// A model at a fixed address is ready while it answers, and otherwise
// unavailable, since nothing can start; with a deployment in jobs it is asleep.
func TestPublicFixed(t *testing.T) {
	now := time.Now()
	fixed := func(name string) *config.Deployment {
		return &config.Deployment{Name: name, Slots: 8, Hardware: "NVIDIA A100", URL: "http://h/v1", UpstreamModel: "x"}
	}
	ms := []*config.Model{
		{Name: "on", MaxWorkers: 1, Deployments: []*config.Deployment{fixed("k")}},
		{Name: "off", MaxWorkers: 1, Deployments: []*config.Deployment{fixed("k")}},
		{Name: "mixed", MaxWorkers: 1, Deployments: []*config.Deployment{fixed("k"), deployment("j", 1, "NVIDIA GB10", 8*time.Minute)}},
	}
	var members []fleet.Member
	for _, m := range ms {
		members = append(members, fleet.Member{ID: m.Name + "/k", Model: m.Name, Deployment: "k", State: "unreachable", Hardware: "NVIDIA A100", Fixed: true})
	}
	members[0].State, members[0].InService = "ready", true
	s := publicServer(t, now, ms, members, nil)
	for _, m := range ms {
		s.Sched.AddWorker(&sched.Worker{ID: m.Name + "/k", Key: perf.Key{Hardware: "NVIDIA A100", Model: m.Name, Deployment: "k"}, Slots: 8, KVBlocks: 10})
		if m.Name != "on" {
			s.Sched.Drain(m.Name + "/k")
		}
	}
	got, err := s.BuildPublic(t.Context(), now)
	if err != nil {
		t.Fatal(err)
	}
	on, off, mixed := got.Models[0], got.Models[1], got.Models[2]
	if on.State != "ready" || on.CopiesReady != 1 || on.CopiesStarting != 0 || on.Startup != nil || strings.Join(on.GPUs, ",") != "NVIDIA A100" {
		t.Errorf("on: %+v", on)
	}
	if off.State != "unavailable" || off.CopiesReady != 0 || off.CopiesStarting != 0 || off.StartsIn != nil || off.Startup != nil {
		t.Errorf("off: %+v", off)
	}
	if mixed.State != "asleep" || mixed.Startup == nil || *mixed.Startup != 480 || strings.Join(mixed.GPUs, ",") != "NVIDIA A100,NVIDIA GB10" {
		t.Errorf("mixed: %+v", mixed)
	}
}

func TestWaiting(t *testing.T) {
	st := sched.Stats{Queued: map[sched.Class]int{sched.Interactive: 2, sched.Batch: 5}}
	if w := waiting(st); w != (PublicWaiting{Interactive: 2, Batch: 5}) {
		t.Errorf("waiting %+v", w)
	}
	// Requests for a model with no copy wait.
	ms := []*config.Model{{Name: "m", MaxWorkers: 1, Deployments: []*config.Deployment{deployment("d", 1, "G", time.Minute)}}}
	s := publicServer(t, time.Now(), ms, nil, nil)
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		for range 2 {
			go func() {
				_, _ = s.Sched.Acquire(ctx, &sched.Request{User: "u", Model: "m", Class: sched.Batch, PromptTokens: 10, ExpectedOutput: 10})
			}()
		}
		synctest.Wait()
		got, err := s.BuildPublic(context.Background(), time.Now())
		cancel()
		if err != nil {
			t.Fatal(err)
		}
		if w := got.Models[0].Waiting; w != (PublicWaiting{Batch: 2}) {
			t.Errorf("waiting %+v", w)
		}
	})
}

// The day's and the week's figures each subtract what was counted before.
func TestPublicTotals(t *testing.T) {
	ctx := t.Context()
	now := time.Now()
	ms := []*config.Model{{Name: "m", MaxWorkers: 1, Deployments: []*config.Deployment{deployment("d", 1, "G", time.Minute)}}}
	s := publicServer(t, now, ms, nil, nil)
	met := s.Metrics
	reqs := func(n int) {
		for range n {
			met.Requests.WithLabelValues("m", "interactive", "chat", "200").Inc()
		}
	}
	observe := func(ttft, speed float64) {
		for range 3 {
			met.TTFT.WithLabelValues("m", "interactive", "G").Observe(ttft)
			met.OutputSpeed.WithLabelValues("m", "G").Observe(speed)
		}
	}
	reqs(1)
	s.add(s.take(now.Add(-week - time.Hour)))
	reqs(2)
	observe(0.2, 10)
	s.add(s.take(now.Add(-30 * time.Hour)))
	reqs(4)
	s.add(s.take(now.Add(-23 * time.Hour)))
	reqs(8)
	observe(3, 100)

	for _, r := range []struct {
		at    time.Duration
		total float64
		tok   fairshare.Tokens
	}{
		{3 * day, 1000, fairshare.Tokens{Prompt: 100, Output: 10}},
		{30 * time.Hour, 4600, fairshare.Tokens{Prompt: 1100, Output: 60}},
	} {
		e := []fairshare.Entry{{Model: "m", User: "a", Total: r.total, Tokens: r.tok}}
		if err := s.Store.RecordUsage(ctx, e, now.Add(-r.at), recordKeep); err != nil {
			t.Fatal(err)
		}
	}
	s.Ledgers["m"].Charge("a", 8200, now)
	s.Ledgers["m"].Count("a", fairshare.Tokens{Prompt: 2100, Cached: 999, Output: 110}, now)
	// b has no history: all of b's use is recent.
	s.Ledgers["m"].Charge("b", 1800, now)
	s.Ledgers["m"].Count("b", fairshare.Tokens{Prompt: 500, Output: 5}, now)

	got, err := s.BuildPublic(ctx, now)
	if err != nil {
		t.Fatal(err)
	}
	d, w := got.Models[0].Day, got.Models[0].Week
	if !d.MeasuredSince.Equal(now.Add(-30*time.Hour)) || d.Requests != 12 || !w.MeasuredSince.Equal(now.Add(-week-time.Hour)) || w.Requests != 14 {
		t.Errorf("requests: day %d since %v, week %d since %v", d.Requests, now.Sub(d.MeasuredSince), w.Requests, now.Sub(w.MeasuredSince))
	}
	// The day saw three of 3 s and three of 100 tokens/s; the week as many
	// again of 0.2 s and 10 tokens/s.
	if d.TTFT == nil || !near(*d.TTFT, 3.75) || w.TTFT == nil || !near(*w.TTFT, 0.25) {
		t.Errorf("first token: day %v, week %v", d.TTFT, w.TTFT)
	}
	if d.OutputSpeed == nil || !near(*d.OutputSpeed, 90) || w.OutputSpeed == nil || !near(*w.OutputSpeed, 10) {
		t.Errorf("output speed: day %v, week %v", d.OutputSpeed, w.OutputSpeed)
	}
	// The usage history begins 3 days ago, recorded to the millisecond.
	if !d.UsageSince.Equal(now.Add(-day)) || !near(d.GPUHours, 1.5) || d.PromptTokens != 1500 || d.OutputTokens != 55 {
		t.Errorf("day usage %+v", d)
	}
	if w.UsageSince.UnixMilli() != now.Add(-3*day).UnixMilli() || !near(w.GPUHours, 2.5) || w.PromptTokens != 2500 || w.OutputTokens != 105 {
		t.Errorf("week usage %+v", w)
	}
}

// Before anything is recorded, every figure is zero or unknown.
func TestPublicTotalsEmpty(t *testing.T) {
	now := time.Now()
	ms := []*config.Model{{Name: "m", MaxWorkers: 1, Deployments: []*config.Deployment{deployment("d", 1, "G", time.Minute)}}}
	s := publicServer(t, now, ms, nil, nil)
	got, err := s.BuildPublic(t.Context(), now)
	if err != nil {
		t.Fatal(err)
	}
	if d := got.Models[0].Day; d.Requests != 0 || d.TTFT != nil || d.OutputSpeed != nil || d.GPUHours != 0 || !d.UsageSince.Equal(now) {
		t.Errorf("day %+v", d)
	}
}

func TestPublicCache(t *testing.T) {
	now := time.Now()
	s, _ := fixture(t, now)
	clock := now
	s.clock = func() time.Time { return clock }
	requests := func(b []byte) int64 {
		var st PublicStatus
		if err := json.Unmarshal(b, &st); err != nil {
			t.Fatal(err)
		}
		return st.Models[0].Day.Requests
	}
	inc := func() { s.Metrics.Requests.WithLabelValues("m", "interactive", "chat", "200").Inc() }
	get := func() []byte {
		t.Helper()
		b, err := s.publicBody(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		return b
	}

	first := get()
	inc()
	clock = now.Add(publicEvery - time.Millisecond)
	if b := get(); !bytes.Equal(b, first) {
		t.Errorf("rebuilt within %v", publicEvery)
	}
	clock = now.Add(publicEvery)
	second := get()
	if requests(first) != 0 || requests(second) != 1 {
		t.Errorf("requests %d then %d, want 0 then 1", requests(first), requests(second))
	}
	// A clock that steps back does not keep the old status forever.
	inc()
	clock = now
	if requests(get()) != 2 {
		t.Error("kept a status from the future")
	}

	// When the build fails, the last good status stays.
	good := get()
	if err := s.Store.Close(); err != nil {
		t.Fatal(err)
	}
	clock = clock.Add(publicEvery)
	if b := get(); !bytes.Equal(b, good) {
		t.Error("lost the last good status")
	}

	// With none to fall back on, the page says only that it is unavailable,
	// and does not try again at once.
	s.pub = publicCache{}
	mux := http.NewServeMux()
	s.RegisterPublic(mux)
	for range 2 {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest("GET", "/public/api/status", nil))
		if rec.Code != http.StatusServiceUnavailable || strings.TrimSpace(rec.Body.String()) != "status unavailable" {
			t.Errorf("status %d, body %q", rec.Code, rec.Body)
		}
	}
	if s.pub.err == nil || !s.pub.at.Equal(clock) {
		t.Errorf("failure not kept: %+v", s.pub)
	}
}

// Nothing that identifies a person, a machine, a job or an error reaches the
// public page.
func TestPublicDoesNotLeak(t *testing.T) {
	ctx := t.Context()
	now := time.Now()
	secrets := []string{
		"zebra-leak-user@leak.example", "yak-leak-user@leak.example",
		"gpu-leak-host-77.leak.example", "gpu-leak-host-78.leak.example", "leak.example",
		"987654.3", "987655.0", "worker-leak-id-31", "worker-leak-id-32",
		"dep-secret-7f3a", "secret-bucket-path", "ccb-leak-via-9",
		"CUDA error: leaked-error-string-xyz", "leaked-error-string-xyz",
		"fixed-leak-host", "upstream-leak-name", "fixed-dep-secret-4c",
	}
	d := deployment("dep-secret-7f3a", 2, "", 5*time.Minute)
	d.ModelURL = "osdf:///secret-bucket-path/weights"
	d.Requirements = `Machine == "gpu-leak-host-77.leak.example"`
	ms := []*config.Model{
		{Name: "visible-model", Description: "A model anyone may see", ContextLength: 8192, MaxWorkers: 2, Deployments: []*config.Deployment{d}},
		{Name: "other-model", MaxWorkers: 1, Deployments: []*config.Deployment{deployment("dep-secret-7f3a", 1, "", time.Minute)}},
		{Name: "fixed-model", ContextLength: 4096, MaxWorkers: 1, Deployments: []*config.Deployment{{Name: "fixed-dep-secret-4c", Slots: 8,
			Hardware: "NVIDIA A100", URL: "http://fixed-leak-host.leak.example:80/v1", UpstreamModel: "upstream-leak-name/x"}}},
	}
	members := []fleet.Member{
		{ID: "worker-leak-id-31", Job: "987654.3", Model: "visible-model", Deployment: "dep-secret-7f3a", JobState: "running", State: "ready",
			Machine: "gpu-leak-host-77.leak.example", Hardware: "NVIDIA H100", Via: "ccb-leak-via-9", InService: true,
			SubmittedAt: now.Add(-time.Hour), JobStartedAt: now.Add(-50 * time.Minute), ReadySince: now.Add(-45 * time.Minute)},
		{ID: "worker-leak-id-32", Job: "987655.0", Model: "other-model", Deployment: "dep-secret-7f3a", JobState: "running",
			State: "CUDA error: leaked-error-string-xyz", Machine: "gpu-leak-host-78.leak.example", Via: "CUDA error: leaked-error-string-xyz",
			SubmittedAt: now.Add(-time.Minute), JobStartedAt: now.Add(-30 * time.Second)},
		{ID: "fixed-model/fixed-dep-secret-4c", Model: "fixed-model", Deployment: "fixed-dep-secret-4c", State: "ready", Hardware: "NVIDIA A100",
			InService: true, Fixed: true, SubmittedAt: now.Add(-time.Hour), ReadySince: now.Add(-time.Hour)},
	}
	weights := map[string]float64{"zebra-leak-user@leak.example": 3}
	s := publicServer(t, now, ms, members, weights)
	s.Sched.AddWorker(&sched.Worker{ID: "worker-leak-id-31", Machine: "gpu-leak-host-77.leak.example", Slots: 4, KVBlocks: 10,
		Key: perf.Key{Hardware: "NVIDIA H100", Model: "visible-model", Deployment: "dep-secret-7f3a"}})
	s.Sched.AddWorker(&sched.Worker{ID: "fixed-model/fixed-dep-secret-4c", Slots: 8, KVBlocks: 10, Reliable: true,
		Key: perf.Key{Hardware: "NVIDIA A100", Model: "fixed-model", Deployment: "fixed-dep-secret-4c"}})
	l, err := s.Sched.Acquire(ctx, &sched.Request{ID: "987654.3", User: "zebra-leak-user@leak.example", Model: "visible-model",
		Class: sched.Interactive, PromptTokens: 100, ExpectedOutput: 10})
	if err != nil {
		t.Fatal(err)
	}
	defer l.Release(sched.Succeeded)
	for _, u := range []string{"zebra-leak-user@leak.example", "yak-leak-user@leak.example"} {
		s.Ledgers["visible-model"].Charge(u, 3600, now)
		s.Ledgers["visible-model"].Count(u, fairshare.Tokens{Prompt: 1000, Output: 100}, now)
	}
	if err := s.Store.RecordUsage(ctx, []fairshare.Entry{{Model: "visible-model", User: "yak-leak-user@leak.example"}}, now.Add(-time.Hour), recordKeep); err != nil {
		t.Fatal(err)
	}
	s.Metrics.Requests.WithLabelValues("visible-model", "interactive", "chat", "503").Inc()
	s.Metrics.TTFT.WithLabelValues("visible-model", "interactive", "NVIDIA H100").Observe(0.4)
	s.add(s.take(now.Add(-time.Hour)))

	mux := http.NewServeMux()
	s.Register(mux)
	s.RegisterPublic(mux)
	srv := httptest.NewServer(mux)
	defer srv.Close()
	// The admin page asks the scaler; the public one must not.
	var public bool
	s.Outlook = func(string) sched.Outlook {
		if public {
			t.Error("the public page asked the scaler")
		}
		return sched.Outlook{Growable: true}
	}
	public = true
	page := map[string]string{}
	for _, path := range []string{"", "_next/static/chunks/p.js", "_next/static/chunks/p.css"} {
		page["/public/"+path] = ""
	}
	page["/public/api/status"] = ""
	for path := range page {
		resp, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s: status %d", path, resp.StatusCode)
		}
		page[path] = string(b)
	}

	// The fixture does reach the page.
	js := page["/public/api/status"]
	for _, want := range []string{`"visible-model"`, `"NVIDIA H100"`, `"copies_ready":1`, `"requests_running":1`, `"gpu_hours":2`, `"context_length":8192`,
		`"fixed-model"`, `"NVIDIA A100"`} {
		if !strings.Contains(js, want) {
			t.Errorf("status lacks %s: %s", want, js)
		}
	}
	// And the admin page, from the same router, names them.
	public = false
	resp, err := http.Get(srv.URL + "/ui/api/stats?window=day")
	if err != nil {
		t.Fatal(err)
	}
	admin, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	for _, want := range []string{"zebra-leak-user@leak.example", "gpu-leak-host-77.leak.example", "987654.3", "worker-leak-id-31", "fixed-dep-secret-4c"} {
		if !strings.Contains(string(admin), want) {
			t.Errorf("the admin page lacks %s, so the fixture proves nothing", want)
		}
	}

	for path, body := range page {
		for _, bad := range secrets {
			if strings.Contains(body, bad) {
				t.Errorf("%s contains %q", path, bad)
			}
		}
	}
	// No field even names such a thing.
	var v any
	if err := json.Unmarshal([]byte(js), &v); err != nil {
		t.Fatal(err)
	}
	var keys func(any)
	keys = func(v any) {
		switch x := v.(type) {
		case map[string]any:
			for k, e := range x {
				for _, bad := range []string{"user", "host", "machine", "job", "worker", "weight", "share", "fair", "priority", "error", "id"} {
					if strings.Contains(strings.ToLower(k), bad) {
						t.Errorf("status has a field %q", k)
					}
				}
				keys(e)
			}
		case []any:
			for _, e := range x {
				keys(e)
			}
		}
	}
	keys(v)
}

// Under /public/ the admin listener serves the public page and nothing else.
func TestPublicPaths(t *testing.T) {
	s, _ := fixture(t, time.Now())
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", promhttp.HandlerFor(s.Metrics.Registry, promhttp.HandlerOpts{}))
	mux.HandleFunc("GET /status", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ADMIN STATUS") })
	s.Register(mux)
	s.RegisterPublic(mux)
	srv := httptest.NewServer(mux)
	defer srv.Close()
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	get := func(path string) (*http.Response, string) {
		t.Helper()
		req, err := http.NewRequest("GET", srv.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		return resp, string(b)
	}

	for _, c := range []struct{ path, typ, body string }{
		{"/public/", "text/html", "PUBLIC PAGE"},
		{"/public/_next/static/chunks/p.js", "text/javascript", "PUBLIC CHUNK"},
		{"/public/_next/static/chunks/p.css", "text/css", "--series"},
		{"/public/api/status", "application/json", `"models"`},
	} {
		resp, body := get(c.path)
		h := resp.Header
		if resp.StatusCode != http.StatusOK || !strings.HasPrefix(h.Get("Content-Type"), c.typ) || !strings.Contains(body, c.body) {
			t.Errorf("%s: status %d, type %q, body %.60q", c.path, resp.StatusCode, h.Get("Content-Type"), body)
		}
		if csp := h.Get("Content-Security-Policy"); !strings.HasPrefix(csp, "default-src 'self';") || h.Get("X-Content-Type-Options") != "nosniff" {
			t.Errorf("%s: CSP %q", c.path, csp)
		}
	}
	if resp, _ := get("/public"); resp.StatusCode/100 != 3 || resp.Header.Get("Location") != "/public/" {
		t.Errorf("/public: status %d to %q", resp.StatusCode, resp.Header.Get("Location"))
	}

	// What the admin listener serves elsewhere, under the public prefix.
	for _, path := range []string{
		"/public/index.html", "/public/index.txt", "/public/404.html", "/public/app.js", "/public/public.html", "/public/static/app.js",
		"/public/_next/static/chunks/a.js", "/public/_next/static/chunks/",
		"/public/_next/", "/public/_next/static/chunks/a.css",
		"/public/api/stats", "/public/api/stats?window=hour", "/public/api/", "/public/api/status/more",
		"/public/ui/", "/public/ui/api/stats", "/public/metrics", "/public/status",
	} {
		if resp, body := get(path); resp.StatusCode != http.StatusNotFound {
			t.Errorf("%s: status %d, body %.60q", path, resp.StatusCode, body)
		}
	}
	// Paths that leave the prefix are redirected, never answered: the
	// ingress refuses where they go.
	for _, path := range []string{"/public/../metrics", "/public/%2e%2e/metrics", "/public/..%2fmetrics", "/public//status", "/public/./../ui/api/stats",
		"/public/_next/static/chunks/../../../index.txt", "/public/_next/static/../../../ui/_next/static/chunks/a.js"} {
		resp, body := get(path)
		if resp.StatusCode == http.StatusOK || strings.Contains(body, "htc_llm_") || strings.Contains(body, "ADMIN STATUS") || strings.Contains(body, `"workers"`) || strings.Contains(body, "PAYLOAD") || strings.Contains(body, "ADMIN") {
			t.Errorf("%s: status %d, body %.60q", path, resp.StatusCode, body)
		}
	}
}

func TestPublicHardware(t *testing.T) {
	for in, want := range map[string]string{
		"linux/amd64":         "CPU only",
		"linux/arm64":         "CPU only",
		"NVIDIA GB10":         "NVIDIA GB10",
		"2x NVIDIA H100 80GB": "2x NVIDIA H100 80GB",
		"Apple M2 Max 64GB":   "Apple M2 Max 64GB",
		"":                    "",
	} {
		if got := publicHardware(in); got != want {
			t.Errorf("publicHardware(%q) = %q, want %q", in, got, want)
		}
	}
	m := &config.Model{Name: "m", Deployments: []*config.Deployment{{Name: "cpu"}, {Name: "gpu", Hardware: "NVIDIA L40S"}}}
	members := []fleet.Member{{Model: "m", Deployment: "cpu", Hardware: "linux/amd64"}, {Model: "m", Deployment: "cpu", Hardware: "linux/arm64"}}
	if got, want := gpus(m, members, nil), []string{"CPU only", "NVIDIA L40S"}; !slices.Equal(got, want) {
		t.Errorf("gpus = %q, want %q", got, want)
	}
}

// The page counts a model's open deployments if it has any, and never names
// who a restricted one allows.
func TestPublicRestricted(t *testing.T) {
	now := time.Now()
	lab := func() *config.Deployment {
		d := deployment("lab", 1, "Lab GPU", time.Minute)
		d.AllowedUsers = []string{"alice"}
		return d
	}
	ms := []*config.Model{
		{Name: "mixed", MaxWorkers: 2, Deployments: []*config.Deployment{lab(), deployment("shared", 1, "Shared GPU", 8*time.Minute)}},
		{Name: "private", MaxWorkers: 1, Deployments: []*config.Deployment{lab()}},
	}
	var members []fleet.Member
	s := publicServer(t, now, ms, members, nil)
	for _, m := range ms {
		s.Sched.AddWorker(&sched.Worker{ID: m.Name + "-lab", Key: perf.Key{Hardware: "Lab GPU", Model: m.Name, Deployment: "lab"}, Slots: 4, KVBlocks: 10})
	}
	got, err := s.BuildPublic(t.Context(), now)
	if err != nil {
		t.Fatal(err)
	}
	mixed, private := got.Models[0], got.Models[1]
	if mixed.State != "asleep" || mixed.CopiesReady != 0 || strings.Join(mixed.GPUs, ",") != "Shared GPU" || mixed.Startup == nil || *mixed.Startup != 480 {
		t.Errorf("mixed: %+v", mixed)
	}
	if private.State != "ready" || private.CopiesReady != 1 || strings.Join(private.GPUs, ",") != "Lab GPU" {
		t.Errorf("private: %+v", private)
	}
	if b, _ := json.Marshal(got); bytes.Contains(b, []byte("alice")) {
		t.Errorf("the page names alice: %s", b)
	}
}

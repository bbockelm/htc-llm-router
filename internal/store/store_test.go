package store

import (
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/bbockelm/htc-llm-router/internal/fairshare"
	"github.com/bbockelm/htc-llm-router/internal/perf"
)

func TestRoundTrip(t *testing.T) {
	file := filepath.Join(t.TempDir(), "odd name?.db")
	ctx := t.Context()
	s, err := Open(ctx, file)
	if err != nil {
		t.Fatal(err)
	}
	at := time.UnixMilli(1765900000123)
	p := perf.Profile{Key: perf.Key{Hardware: "h", Model: "m", Deployment: "d"}, PrefillTPS: 1.5, Decode: map[int]float64{1: 2, 4: 1},
		StartupSeconds: 9, Slots: 4, BenchmarkedAt: at, FirstAt: at.Add(-time.Hour), Samples: 3}
	u := fairshare.Entry{Model: "m", User: "a", Usage: 2, At: at, Total: 5, Tokens: fairshare.Tokens{Prompt: 7, Cached: 3, Output: 11}}
	w := Worker{ID: "w", Model: "m", Deployment: "d", SecretHash: []byte{1}, JobID: "1.0", Endpoints: "{}", SubmittedAt: at}
	for range 2 { // saving again replaces
		if err := s.SaveProfiles(ctx, []perf.Profile{p}); err != nil {
			t.Fatal(err)
		}
		if err := s.SaveUsage(ctx, []fairshare.Entry{u}); err != nil {
			t.Fatal(err)
		}
		if err := s.PutWorker(ctx, w); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.AddBenchmark(ctx, Benchmark{At: at, Worker: "w", Key: p.Key, Decode: p.Decode}); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	if s, err = Open(ctx, file); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	ps, err := s.Profiles(ctx)
	if err != nil || !reflect.DeepEqual(ps, []perf.Profile{p}) {
		t.Errorf("%+v %v", ps, err)
	}
	us, err := s.Usage(ctx)
	if err != nil || !reflect.DeepEqual(us, []fairshare.Entry{u}) {
		t.Errorf("%+v %v", us, err)
	}
	ws, err := s.Workers(ctx)
	if err != nil || !reflect.DeepEqual(ws, []Worker{w}) {
		t.Errorf("%+v %v", ws, err)
	}
	if err := s.DeleteWorker(ctx, "w"); err != nil {
		t.Fatal(err)
	}
	if ws, _ = s.Workers(ctx); len(ws) != 0 {
		t.Error("worker not deleted")
	}
}

func TestUpgrade(t *testing.T) {
	file := filepath.Join(t.TempDir(), "x.db")
	all := migrations
	migrations = all[:1]
	s, err := Open(t.Context(), file)
	migrations = all
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(t.Context(), `INSERT INTO usage VALUES ('a', 1, 2, 3)`); err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
	if s, err = Open(t.Context(), file); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	// Old usage belongs to no model and is dropped.
	if us, err := s.Usage(t.Context()); err != nil || len(us) != 0 {
		t.Errorf("%v %v", us, err)
	}
}

// Usage saved before tokens were counted has none.
func TestUpgradeToTokens(t *testing.T) {
	ctx := t.Context()
	file := filepath.Join(t.TempDir(), "x.db")
	all := migrations
	migrations = all[:3]
	s, err := Open(ctx, file)
	migrations = all
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO usage VALUES ('m', 'a', 1, 2, 3); INSERT INTO usage_history VALUES ('m', 'a', 2, 3)`); err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
	if s, err = Open(ctx, file); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	if us, err := s.Usage(ctx); err != nil || !reflect.DeepEqual(us, []fairshare.Entry{{Model: "m", User: "a", Usage: 1, At: time.UnixMilli(2), Total: 3}}) {
		t.Errorf("%+v %v", us, err)
	}
	if h, err := s.UsageAt(ctx, time.UnixMilli(2)); err != nil || !reflect.DeepEqual(h, map[UsageKey]Totals{{"m", "a"}: {GPUSeconds: 3}}) {
		t.Errorf("%+v %v", h, err)
	}
}

func TestUsageHistory(t *testing.T) {
	ctx := t.Context()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "router.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	if at, err := s.UsageSince(ctx); err != nil || !at.IsZero() {
		t.Fatalf("empty history begins at %v, %v", at, err)
	}
	t0 := time.UnixMilli(1765900000000)
	day := 24 * time.Hour
	// Nobody had used anything then.
	if err := s.RecordUsage(ctx, nil, t0.Add(-time.Hour), 7*day); err != nil {
		t.Fatal(err)
	}
	// a's output tokens are a hundred times its GPU-seconds.
	record := func(at time.Time, a, b float64) {
		t.Helper()
		es := []fairshare.Entry{{Model: "m", User: "a", Total: a, Tokens: fairshare.Tokens{Output: int64(a * 100)}}, {Model: "m", User: "b", Total: b}}
		if err := s.RecordUsage(ctx, es, at, 7*day); err != nil {
			t.Fatal(err)
		}
	}
	record(t0, 1, 10)
	record(t0.Add(time.Hour), 2, 10) // b unchanged
	record(t0.Add(8*day), 3, 10)     // a's first record is no longer needed

	a := func(gpu float64) Totals { return Totals{gpu, fairshare.Tokens{Output: int64(gpu * 100)}} }
	b := Totals{GPUSeconds: 10}
	for _, c := range []struct {
		at   time.Time
		want map[UsageKey]Totals
	}{
		{t0.Add(30 * time.Minute), map[UsageKey]Totals{{"m", "b"}: b}},
		{t0.Add(time.Hour), map[UsageKey]Totals{{"m", "a"}: a(2), {"m", "b"}: b}},
		{t0.Add(day), map[UsageKey]Totals{{"m", "a"}: a(2), {"m", "b"}: b}},
		{t0.Add(8 * day), map[UsageKey]Totals{{"m", "a"}: a(3), {"m", "b"}: b}},
	} {
		got, err := s.UsageAt(ctx, c.at)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("at %v: %v, want %v", c.at.Sub(t0), got, c.want)
		}
	}
	// Tokens that cost no GPU time are recorded too.
	later := t0.Add(8*day + time.Hour)
	cached := fairshare.Entry{Model: "m", User: "a", Total: 3, Tokens: fairshare.Tokens{Prompt: 50, Cached: 50, Output: 300}}
	if err := s.RecordUsage(ctx, []fairshare.Entry{cached}, later, 7*day); err != nil {
		t.Fatal(err)
	}
	if got, err := s.UsageAt(ctx, later); err != nil || got[UsageKey{"m", "a"}] != (Totals{3, cached.Tokens}) {
		t.Errorf("after cached tokens: %v %v", got, err)
	}
	if at, err := s.UsageSince(ctx); err != nil || !at.Equal(t0.Add(-time.Hour)) {
		t.Errorf("history begins at %v, want %v (%v)", at, t0, err)
	}
}

// Startup times saved before they were flagged are taken as not measured.
func TestUpgradeToStartupMeasured(t *testing.T) {
	ctx := t.Context()
	file := filepath.Join(t.TempDir(), "x.db")
	all := migrations
	migrations = all[:4]
	s, err := Open(ctx, file)
	migrations = all
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO profiles VALUES ('h', 'm', 'd', 500, 26000, 2, 1, 1, 9)`); err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
	if s, err = Open(ctx, file); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	ps, err := s.Profiles(ctx)
	if err != nil || len(ps) != 1 || ps[0].StartupMeasured || ps[0].StartupSeconds != 26000 {
		t.Fatalf("%+v %v", ps, err)
	}
	ps[0].StartupMeasured, ps[0].StartupSeconds = true, 300
	if err := s.SaveProfiles(ctx, ps); err != nil {
		t.Fatal(err)
	}
	if ps, err = s.Profiles(ctx); err != nil || len(ps) != 1 || !ps[0].StartupMeasured || ps[0].StartupSeconds != 300 {
		t.Errorf("after saving: %+v %v", ps, err)
	}
}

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
	u := fairshare.Entry{Model: "m", User: "a", Usage: 2, At: at, Total: 5}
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

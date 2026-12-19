package fairshare

import (
	"math"
	"testing"
	"time"
)

func near(a, b float64) bool { return math.Abs(a-b) < 1e-6*max(1, math.Abs(b)) }

func TestDecayAndWeights(t *testing.T) {
	t0 := time.Unix(1e9, 0)
	l := New(time.Hour, 1, map[string]float64{"b": 2})
	l.Charge("a", 100, t0)
	l.Charge("b", 100, t0)
	if a, b := l.Priority("a", 0, t0), l.Priority("b", 0, t0); !near(a, 100) || !near(b, 50) {
		t.Errorf("at once: a %v, b %v", a, b)
	}
	if p := l.Priority("a", 10, t0.Add(time.Hour)); !near(p, 60) {
		t.Errorf("after a half-life, with 10 pending: %v", p)
	}
}

func TestAverageGPUs(t *testing.T) {
	// Somebody who keeps two GPUs busy for long averages two.
	l := New(time.Hour, 1, nil)
	now := time.Unix(1e9, 0)
	for range 24 * 3600 {
		now = now.Add(time.Second)
		l.Charge("a", 2, now)
	}
	if g := l.Snapshot(now)[0].GPUs; math.Abs(g-2) > 0.01 {
		t.Errorf("average is %v", g)
	}
}

func TestRestore(t *testing.T) {
	now := time.Unix(1e9, 0)
	l := New(time.Hour, 1, nil)
	l.Charge("a", 100, now)
	l.Count("a", Tokens{Prompt: 30, Cached: 10, Output: 5}, now)
	m := New(time.Hour, 1, nil)
	m.Restore(l.Snapshot(now))
	if p := m.Priority("a", 0, now.Add(time.Hour)); !near(p, 50) {
		t.Errorf("after a restart an hour later: %v", p)
	}
	if e := m.Snapshot(now.Add(time.Hour))[0]; e.Tokens != (Tokens{Prompt: 30, Cached: 10, Output: 5}) || e.Total != 100 {
		t.Errorf("after a restart: %+v", e)
	}
}

// Tokens are totals for display; only GPU time orders users.
func TestCountLeavesPriority(t *testing.T) {
	now := time.Unix(1e9, 0)
	l := New(time.Hour, 1, nil)
	l.Count("a", Tokens{Prompt: 1000, Output: 1000}, now)
	l.Count("a", Tokens{Output: 1}, now)
	l.Count("b", Tokens{}, now)
	if p := l.Priority("a", 0, now); p != 0 {
		t.Errorf("priority %v after counting tokens", p)
	}
	es := l.Snapshot(now)
	if len(es) != 1 || es[0].User != "a" || es[0].Tokens != (Tokens{Prompt: 1000, Output: 1001}) || es[0].Total != 0 {
		t.Errorf("snapshot %+v", es)
	}
}

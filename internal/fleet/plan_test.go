package fleet

import (
	"slices"
	"testing"
	"time"

	"github.com/bbockelm/htc-llm-router/internal/config"
)

var scaling = config.Scaling{
	TargetUtilization: 0.5, InteractiveDrain: config.Duration(30 * time.Second),
	BatchDrain: config.Duration(15 * time.Minute), MaxIdleJobs: 2,
}

func TestGrow(t *testing.T) {
	spark := supply{name: "spark", max: 4, speed: 1}
	mini := supply{name: "mini", max: 4, speed: 0.25}
	with := func(s supply, f func(*supply)) supply { f(&s); return s }
	const start = 10 * time.Minute

	for _, x := range []struct {
		name     string
		min, max int
		d        demand
		deps     []supply
		want     []string
	}{
		{"nothing to do", 0, 4, demand{}, []supply{spark}, nil},
		{"negligible rate", 0, 4, demand{interactiveRate: 1e-4}, []supply{spark}, nil},
		{"minimum", 2, 4, demand{}, []supply{spark}, []string{"spark", "spark"}},
		{"first request", 0, 4, demand{batchCount: 1, batchQueue: 0.001, startup: start}, []supply{spark}, []string{"spark"}},
		{"a request went to another model", 0, 4, demand{wanted: true}, []supply{spark}, []string{"spark"}},
		{"a warm lease", 0, 4, demand{leases: []WarmLease{{Model: "m", User: "u"}}}, []supply{spark}, []string{"spark"}},
		{"a warm lease with a worker", 0, 4, demand{leases: []WarmLease{{Model: "m", User: "u"}}}, []supply{with(spark, func(s *supply) { s.ready = 1 })}, nil},
		{"interactive rate", 0, 8, demand{interactiveRate: 1}, []supply{with(spark, func(s *supply) { s.ready = 1 })}, []string{"spark"}},
		{"idle jobs are capped", 0, 8, demand{interactiveRate: 9}, []supply{spark}, []string{"spark", "spark"}},
		{"capped, then the next deployment", 0, 8, demand{interactiveRate: 1.2}, []supply{spark, mini}, []string{"spark", "spark", "mini", "mini"}},
		{"maximum", 0, 1, demand{interactiveRate: 9}, []supply{with(spark, func(s *supply) { s.ready = 1 })}, nil},
		{"batch that would finish before a worker starts", 0, 4, demand{batchCount: 9, batchQueue: 500, startup: start},
			[]supply{with(spark, func(s *supply) { s.ready = 1 })}, nil},
		{"batch that would not", 0, 4, demand{batchCount: 9, batchQueue: 2700, startup: start},
			[]supply{with(spark, func(s *supply) { s.ready = 1 })}, []string{"spark", "spark"}},
		{"pending workers count", 0, 4, demand{interactiveCount: 1, interactiveQueue: 10, startup: start},
			[]supply{with(spark, func(s *supply) { s.pending, s.idle = 1, 1 })}, nil},
		{"a stuck job does not use up the maximum", 0, 1, demand{interactiveCount: 1, interactiveQueue: 1},
			[]supply{with(spark, func(s *supply) { s.pending, s.idle, s.stuck, s.blocked = 1, 1, 1, true }), mini}, []string{"mini"}},
		{"everything blocked", 1, 4, demand{interactiveCount: 1}, []supply{with(spark, func(s *supply) { s.blocked = true })}, nil},
	} {
		if got := grow(scaling, x.min, x.max, x.d, x.deps); !slices.Equal(got, x.want) {
			t.Errorf("%s: got %v, want %v", x.name, got, x.want)
		}
	}
}

func TestSurplus(t *testing.T) {
	for _, x := range []struct {
		name            string
		d               demand
		capacity, speed float64
		want            bool
	}{
		{"idle", demand{}, 1, 1, true},
		{"last worker, busy", demand{inflight: 1}, 1, 1, false},
		{"needed", demand{interactiveRate: 0.6}, 2, 1, false},
		{"not needed", demand{interactiveRate: 0.4}, 2, 1, true},
		{"batch in progress counts", demand{batchRate: 0.6}, 2, 1, false},
	} {
		if got := surplus(scaling, x.d, x.capacity, x.speed); got != x.want {
			t.Errorf("%s: %v", x.name, got)
		}
	}
}

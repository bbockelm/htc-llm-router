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
		{"a warm lease", 0, 4, demand{leased: true}, []supply{spark}, []string{"spark"}},
		{"a warm lease with a worker", 0, 4, demand{leased: true}, []supply{with(spark, func(s *supply) { s.ready = 1 })}, nil},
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
		if got := grow(scaling, x.min, x.max, []demand{x.d}, x.deps); !slices.Equal(got, x.want) {
			t.Errorf("%s: got %v, want %v", x.name, got, x.want)
		}
	}
}

func TestSpare(t *testing.T) {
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
		{"a warm lease keeps the last worker", demand{leased: true}, 1, 1, false},
		{"but not two", demand{leased: true}, 2, 1, true},
	} {
		deps := []supply{{name: "d", ready: int(x.capacity / x.speed), speed: x.speed}}
		if got := spare(scaling, []demand{x.d}, deps, []float64{x.capacity}, []float64{x.capacity - x.speed}, 0); got != x.want {
			t.Errorf("%s: %v", x.name, got)
		}
	}
}

// lab allows some callers, whose demands have access 1; spare and shared are
// open, and others' demands have access 0.
func TestGrowRestricted(t *testing.T) {
	lab := supply{name: "lab", only: 1, max: 4, speed: 1}
	lab2 := supply{name: "lab2", only: 2, max: 4, speed: 1}
	shared := supply{name: "shared", max: 4, speed: 1}
	spare := supply{name: "spare", max: 4, speed: 1}
	with := func(s supply, f func(*supply)) supply { f(&s); return s }
	others := demand{access: 0, interactiveCount: 1, interactiveQueue: 0.001}
	labs := demand{access: 1, interactiveCount: 1, interactiveQueue: 0.001}

	for _, x := range []struct {
		name     string
		min, max int
		ds       []demand
		deps     []supply
		want     []string
	}{
		{"others start the open deployment, not the lab listed first", 0, 4, []demand{others}, []supply{lab, shared}, []string{"shared"}},
		{"the lab's callers start the lab", 0, 4, []demand{labs}, []supply{lab, shared}, []string{"lab"}},
		{"the lab's callers take the order as it is", 0, 4, []demand{labs}, []supply{shared, lab}, []string{"shared"}},
		{"others' load does not grow the lab", 0, 8, []demand{{interactiveRate: 9}},
			[]supply{lab, with(shared, func(s *supply) { s.max, s.ready = 1, 1 })}, nil},
		{"only the lab can start", 0, 4, []demand{others}, []supply{lab, with(shared, func(s *supply) { s.blocked = true })}, nil},
		{"a stuck job gives way to the next deployment the callers may use", 0, 1, []demand{others},
			[]supply{with(shared, func(s *supply) { s.pending, s.idle, s.stuck, s.blocked = 1, 1, 1, true }), lab, spare}, []string{"spare"}},
		{"the minimum goes to an open deployment", 1, 4, nil, []supply{lab, shared}, []string{"shared"}},
		{"the minimum of a model with only restricted deployments", 1, 4, nil, []supply{lab}, []string{"lab"}},
		{"the lab's room does not serve others", 0, 8, []demand{{interactiveRate: 0.4}},
			[]supply{with(lab, func(s *supply) { s.ready = 2 }), shared}, []string{"shared"}},
		{"open capacity others need is not the lab's callers'", 0, 8,
			[]demand{{access: 1, interactiveRate: 0.5}, {interactiveRate: 0.5}},
			[]supply{lab, with(shared, func(s *supply) { s.ready = 1 })}, []string{"lab"}},
		{"a request that went elsewhere starts what its callers may use", 0, 4, []demand{{wanted: true}}, []supply{lab, shared}, []string{"shared"}},
		{"each lab grows for its own callers", 0, 4, []demand{{access: 2, interactiveCount: 1}}, []supply{lab, lab2, shared}, []string{"lab2"}},
		{"a restricted fixed address does not serve others", 0, 4, []demand{{interactiveRate: 0.4}},
			[]supply{shared, {name: "k", only: 1, fixed: true, ready: 1, speed: 1}}, []string{"shared"}},
		{"it serves the lab's callers", 0, 4, []demand{{access: 1, interactiveRate: 0.4}},
			[]supply{shared, {name: "k", only: 1, fixed: true, ready: 1, speed: 1}}, nil},
		{"a warm lease starts what its holder may use", 0, 4, []demand{{access: 1, leased: true}}, []supply{lab, shared}, []string{"lab"}},
		{"others' warm lease does not start the lab", 0, 4, []demand{{leased: true}}, []supply{lab, shared}, []string{"shared"}},
		{"nor does the lab's worker keep it", 0, 4, []demand{{leased: true}}, []supply{with(lab, func(s *supply) { s.ready = 1 }), shared}, []string{"shared"}},
		{"a warm lease on what its holder may not use starts nothing", 0, 4, []demand{{leased: true}}, []supply{lab}, nil},
		{"lab workers do not count toward the model's maximum", 0, 3, []demand{{interactiveRate: 9}, {access: 1, interactiveRate: 9}},
			[]supply{with(lab, func(s *supply) { s.max = 2 }), with(shared, func(s *supply) { s.ready = 3 })}, []string{"lab", "lab"}},
		{"nor does the maximum leave open room for them", 0, 4, []demand{{interactiveRate: 9}},
			[]supply{with(lab, func(s *supply) { s.ready = 2 }), with(shared, func(s *supply) { s.ready = 3 })}, []string{"shared"}},
		{"a model with only restricted deployments keeps its maximum", 0, 1, []demand{{access: 1, interactiveRate: 9}},
			[]supply{with(lab, func(s *supply) { s.ready = 1 })}, nil},
	} {
		if got := grow(scaling, x.min, x.max, x.ds, x.deps); !slices.Equal(got, x.want) {
			t.Errorf("%s: got %v, want %v", x.name, got, x.want)
		}
	}
}

// lab allows the callers whose demands have access 1; shared is open. Each
// case gives up one worker of victim.
func TestSpareRestricted(t *testing.T) {
	const lab, shared = 0, 1
	for _, x := range []struct {
		name   string
		ds     []demand
		ready  [2]int
		victim int
		want   bool
	}{
		{"the lab's worker, with only others' load", []demand{{interactiveRate: 0.4}}, [2]int{1, 1}, lab, true},
		{"the last open worker, though the lab has room", []demand{{inflight: 1}}, [2]int{2, 1}, shared, false},
		{"the lab's worker, with the open one busy with others", []demand{{interactiveRate: 0.5}, {access: 1, interactiveRate: 0.3}},
			[2]int{1, 1}, lab, false},
		{"the lab's worker, with room on the open one", []demand{{interactiveRate: 0.2}, {access: 1, interactiveRate: 0.2}},
			[2]int{1, 1}, lab, true},
		{"the last worker a lease's holder may use", []demand{{access: 1, leased: true}}, [2]int{1, 0}, lab, false},
		{"the lab's worker, with others' lease on the open one", []demand{{leased: true}}, [2]int{1, 1}, lab, true},
		{"the open worker, with others' lease, though the lab has room", []demand{{leased: true}}, [2]int{1, 1}, shared, false},
		// Callers who may not use a worker do not keep it, even if nothing
		// else serves them.
		{"the lab's worker, with others' lease and no open worker", []demand{{leased: true}}, [2]int{1, 0}, lab, true},
		{"the lab's worker, with others waiting and no open worker", []demand{{interactiveCount: 2, interactiveQueue: 1}}, [2]int{1, 0}, lab, true},
		{"the lab's last worker, with the lab's callers waiting", []demand{{access: 1, interactiveCount: 2, interactiveQueue: 1}},
			[2]int{1, 0}, lab, false},
	} {
		deps := []supply{{name: "lab", only: 1, ready: x.ready[lab], speed: 1}, {name: "shared", ready: x.ready[shared], speed: 1}}
		before := []float64{float64(x.ready[lab]), float64(x.ready[shared])}
		after := slices.Clone(before)
		after[x.victim]--
		if got := spare(scaling, x.ds, deps, before, after, x.victim); got != x.want {
			t.Errorf("%s: %v", x.name, got)
		}
	}
}

// Outsiders fill the open deployment to the model's maximum, and no further;
// the lab's callers then start the lab, up to its own maximum.
func TestGrowFillsOpenThenLab(t *testing.T) {
	c := scaling
	c.MaxIdleJobs = 10
	lab := supply{name: "lab", only: 1, max: 2, speed: 1}
	shared := supply{name: "shared", max: 10, speed: 1}
	ds := []demand{{interactiveRate: 9}, {access: 1, interactiveRate: 9}}
	if got, want := grow(c, 0, 3, ds, []supply{lab, shared}), []string{"shared", "shared", "shared", "lab", "lab"}; !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

// A model is triggered when a job is on its way or the scaler would start
// one for anyone, a deployment in backoff included, on a deployment counted.
func TestTriggered(t *testing.T) {
	spark := supply{name: "spark", max: 2, speed: 1}
	lab := supply{name: "lab", only: 1, max: 2, speed: 1}
	with := func(s supply, f func(*supply)) supply { f(&s); return s }
	one := func(d demand) []demand { return []demand{d} }
	openOnly := func(name string) bool { return name != "lab" }
	for _, x := range []struct {
		name     string
		min, max int
		ds       []demand
		deps     []supply
		counts   func(string) bool
		want     bool
	}{
		{"cold", 0, 2, nil, []supply{spark}, nil, false},
		{"queued request", 0, 2, one(demand{interactiveCount: 1, interactiveQueue: 1}), []supply{spark}, nil, true},
		{"queued batch request", 0, 2, one(demand{batchCount: 1, batchQueue: 1}), []supply{spark}, nil, true},
		{"recent requests", 0, 2, one(demand{interactiveRate: 0.1}), []supply{spark}, nil, true},
		{"request given to a fallback", 0, 2, one(demand{wanted: true}), []supply{spark}, nil, true},
		{"warm lease", 0, 2, one(demand{leased: true}), []supply{spark}, nil, true},
		{"warm lease on a ready worker", 0, 2, one(demand{leased: true}), []supply{with(spark, func(s *supply) { s.ready = 1 })}, nil, false},
		{"MIN_WORKERS", 1, 2, nil, []supply{spark}, nil, true},
		{"job waiting for a GPU", 0, 2, nil, []supply{with(spark, func(s *supply) { s.pending, s.idle = 1, 1 })}, nil, true},
		{"job loading", 0, 2, nil, []supply{with(spark, func(s *supply) { s.pending = 1 })}, nil, true},
		{"deployment in backoff", 0, 2, one(demand{interactiveCount: 1}), []supply{with(spark, func(s *supply) { s.blocked, s.backoff = true, true })}, nil, true},
		{"backoff with nothing to do", 0, 2, nil, []supply{with(spark, func(s *supply) { s.blocked, s.backoff = true, true })}, nil, false},
		{"ready and enough", 1, 2, nil, []supply{with(spark, func(s *supply) { s.ready = 1 })}, nil, false},
		{"no deployment may run", 0, 2, one(demand{interactiveCount: 1}), []supply{{name: "off", speed: 1}}, nil, false},
		{"fixed addresses only", 0, 2, one(demand{interactiveCount: 1}), nil, nil, false},
		{"MAX_WORKERS 0", 1, 0, one(demand{interactiveCount: 1}), []supply{spark}, nil, false},
		{"allowed callers queued for a restricted deployment", 0, 2, []demand{{}, {access: 1, interactiveCount: 1}}, []supply{lab}, nil, true},
		{"allowed callers' lease on a restricted deployment", 0, 2, one(demand{access: 1, leased: true}), []supply{lab}, nil, true},
		{"callers the restricted deployment refuses", 0, 2, one(demand{access: 2, interactiveCount: 1}), []supply{lab}, nil, false},
		{"restricted deployment not counted", 0, 2, one(demand{access: 1, interactiveCount: 1}), []supply{lab, spark}, openOnly, false},
		{"job on a deployment not counted", 0, 2, nil, []supply{with(lab, func(s *supply) { s.pending = 1 }), spark}, openOnly, false},
		{"open deployment counted", 0, 2, one(demand{interactiveCount: 1}), []supply{lab, spark}, openOnly, true},
		{"restricted deployment in backoff, open one counted", 0, 2, one(demand{access: 1, interactiveCount: 1}), []supply{with(lab, func(s *supply) { s.blocked, s.backoff = true, true }), spark}, openOnly, true},
		{"restricted deployment stuck, open one counted", 0, 2, one(demand{access: 1, interactiveCount: 1}), []supply{with(lab, func(s *supply) { s.pending, s.idle, s.stuck, s.blocked = 1, 1, 1, true }), spark}, openOnly, true},
		{"open deployment in backoff, restricted one counted", 0, 2, one(demand{access: 1, interactiveCount: 1}), []supply{with(spark, func(s *supply) { s.blocked, s.backoff = true, true }), lab}, func(d string) bool { return d == "lab" }, true},
	} {
		if got := triggered(scaling, x.min, x.max, x.ds, x.deps, x.counts); got != x.want {
			t.Errorf("%s: got %v, want %v", x.name, got, x.want)
		}
	}
}

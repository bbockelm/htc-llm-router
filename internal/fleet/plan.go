package fleet

import (
	"cmp"
	"slices"
	"time"

	"github.com/bbockelm/htc-llm-router/internal/config"
)

// demand is the load of the callers with one access to a model's restricted
// deployments, in normalized GPU-seconds. A model without restricted
// deployments has one.
type demand struct {
	access                       config.Access
	interactiveRate, batchRate   float64 // arriving per second
	interactiveQueue, batchQueue float64 // waiting
	interactiveCount, batchCount int
	inflight                     int
	startup                      time.Duration // for a new worker
	// wanted says these callers asked for the model within the idle timeout
	// with nothing left in its queue: a request of theirs went to another
	// model, last at wantedAt.
	wanted   bool
	wantedAt time.Time
	// leased says one of these callers holds a warm lease on the model,
	// which keeps a worker they may use.
	leased bool
}

// supply is one deployment's workers.
type supply struct {
	name string
	// only is the deployment's bit if it is restricted.
	only config.Access
	// fixed is a deployment at a fixed address: one worker, ready or not,
	// which is never added to and does not count toward the model's maximum.
	fixed   bool
	max     int
	ready   int
	pending int // submitted, not ready
	idle    int // of those, waiting for a machine
	// stuck of the idle have waited so long that they no longer count on.
	stuck int
	speed float64
	// blocked deployments get no new jobs: their last ones failed, or have
	// been waiting for a machine for a long time.
	blocked bool
	// backoff says the deployment is blocked because its last jobs failed,
	// until a backoff ends.
	backoff bool
}

// workers counts the workers that can be counted on.
func (s supply) workers() int { return s.ready + s.pending - s.stuck }

// may reports whether the demand's callers may use the deployment.
func (d demand) may(s supply) bool { return d.access.May(s.only) }

// negligible is a load, in GPUs, too small to act on; averages never reach zero.
const negligible = 0.01

// required is the capacity, in normalized GPUs, that the load calls for.
//
// Interactive load is sized so that arriving work fits with room to spare and
// any backlog is gone in seconds. A batch backlog is given longer, and is
// ignored when the present workers would finish it before a new one could start.
func required(c config.Scaling, d demand, capacity float64) float64 {
	r := d.interactiveRate/c.TargetUtilization + d.interactiveQueue/c.InteractiveDrain.D().Seconds()
	if d.batchQueue > 0 && (capacity <= 0 || d.batchQueue/capacity > d.startup.Seconds()) {
		r += d.batchQueue / c.BatchDrain.D().Seconds()
	}
	return r
}

// grow lists the deployments to add a worker to, in order of preference.
//
// The minimum and the maximum count the workers of open deployments if the
// model has any, so a restricted deployment is bounded only by its own
// maximum; it is kept on open deployments. Then each
// demand is met from the capacity its callers may use, the callers who may use
// the fewest deployments first; a demand that is short gets workers of the
// first deployment its callers may use that can take one. So a restricted
// deployment grows only for the callers it allows.
func grow(c config.Scaling, minWorkers, maxWorkers int, ds []demand, deps []supply) []string {
	deps = slices.Clone(deps)
	counted := minimum(deps)
	total := 0
	free := make([]float64, len(deps))
	for i, s := range deps {
		free[i] = float64(s.workers()) * s.speed
		if counted(s) {
			total += s.workers()
		}
	}
	ds = byChoice(ds, deps)
	need := make([]float64, len(ds))
	for j, d := range ds {
		need[j] = required(c, d, usable(d, deps, free))
	}
	var add []string
	more := func(ok func(supply) bool) int {
		i := pick(c, deps, func(s supply) bool { return ok(s) && (!counted(s) || total < maxWorkers) })
		if i < 0 {
			return -1
		}
		s := &deps[i]
		add = append(add, s.name)
		s.pending++
		s.idle++
		if counted(*s) {
			total++
		}
		return i
	}

	for total < minWorkers {
		i := more(counted)
		if i < 0 {
			break
		}
		free[i] += deps[i].speed
	}

	for j, d := range ds {
		short := need[j] - take(free, deps, d, need[j])
		wanted := d.interactiveCount+d.batchCount > 0 || d.wanted || d.leased
		for short > negligible || (wanted && countOn(d, deps) == 0) {
			i := more(d.may)
			if i < 0 {
				break
			}
			got := min(deps[i].speed, max(short, 0))
			free[i] += deps[i].speed - got
			short -= got
		}
	}
	return add
}

// pick is the first deployment that ok accepts and that can take a new job.
func pick(c config.Scaling, deps []supply, ok func(supply) bool) int {
	for i, s := range deps {
		if !s.fixed && ok(s) && !s.blocked && s.ready+s.pending < s.max && s.idle < c.MaxIdleJobs {
			return i
		}
	}
	return -1
}

// byChoice orders demands by how many deployments their callers may use, the
// fewest first, so that capacity only some may use goes to them.
func byChoice(ds []demand, deps []supply) []demand {
	n := func(d demand) int {
		k := 0
		for _, s := range deps {
			if d.may(s) {
				k++
			}
		}
		return k
	}
	ds = slices.Clone(ds)
	slices.SortStableFunc(ds, func(a, b demand) int {
		return cmp.Or(cmp.Compare(n(a), n(b)), cmp.Compare(a.access, b.access))
	})
	return ds
}

// usable is the free capacity the demand's callers may use.
func usable(d demand, deps []supply, free []float64) float64 {
	t := 0.0
	for i, s := range deps {
		if d.may(s) {
			t += free[i]
		}
	}
	return t
}

// countOn counts the workers in jobs the demand's callers may use.
func countOn(d demand, deps []supply) int {
	n := 0
	for _, s := range deps {
		if !s.fixed && d.may(s) {
			n += s.workers()
		}
	}
	return n
}

// take uses up to need of the free capacity the demand's callers may use,
// restricted deployments first, and returns how much it found.
func take(free []float64, deps []supply, d demand, need float64) float64 {
	got := 0.0
	for _, restricted := range []bool{true, false} {
		for i, s := range deps {
			if (s.only != 0) != restricted || !d.may(s) || got >= need {
				continue
			}
			x := min(max(free[i], 0), need-got)
			free[i] -= x
			got += x
		}
	}
	return got
}

// minimum reports whether a deployment's workers count toward the model's
// MIN_WORKERS and MAX_WORKERS: those of the open deployments with jobs, or of
// every deployment with jobs if the model has no open one.
func minimum(deps []supply) func(supply) bool {
	open := func(s supply) bool { return !s.fixed && s.only == 0 }
	if !slices.ContainsFunc(deps, open) {
		return func(s supply) bool { return !s.fixed }
	}
	return open
}

// fits reports, for each demand, whether it fits in free, the capacity in
// service, given out as grow does. The demands are in byChoice order.
func fits(c config.Scaling, ds []demand, deps []supply, free []float64) []bool {
	free = slices.Clone(free)
	out := make([]bool, len(ds))
	for j, d := range ds {
		rest := usable(d, deps, free)
		if d.interactiveCount+d.batchCount+d.inflight > 0 && rest <= 0 {
			continue
		}
		// What is being worked on shows up as arrivals, batch included.
		need := required(c, d, rest) + d.batchRate/c.TargetUtilization
		out[j] = take(free, deps, d, need)+negligible >= need
	}
	return out
}

// spare reports whether a worker of deps[at] may go. before is the capacity
// in service, and after the same without the worker. Every demand whose
// callers may use the worker must fit in after, and no other demand that fits
// in before may stop fitting; a demand whose callers may not use the worker,
// and that does not fit anyway, has no say. A demand with a warm lease keeps
// one worker, ready or not, in a job its callers may use. A worker of a
// deployment not in deps, at < 0, may go if every demand fits.
func spare(c config.Scaling, ds []demand, deps []supply, before, after []float64, at int) bool {
	ds = byChoice(ds, deps)
	now := fits(c, ds, deps, after)
	if at < 0 {
		return !slices.Contains(now, false)
	}
	was := fits(c, ds, deps, before)
	for j, d := range ds {
		mine := d.may(deps[at])
		if !now[j] && (mine || was[j]) {
			return false
		}
		if mine && d.leased && jobs(d, deps) <= 1 {
			return false
		}
	}
	return true
}

// jobs counts the workers, ready or not, in jobs the demand's callers may use.
func jobs(d demand, deps []supply) int {
	n := 0
	for _, s := range deps {
		if !s.fixed && d.may(s) {
			n += s.ready + s.pending
		}
	}
	return n
}

// triggered reports whether the scaler is bringing up a worker on a deployment
// that counts says to count: a job is on its way there, or grow would add one
// there for any of the demands, now or once the deployments in backoff may
// have jobs again. A nil counts counts every deployment.
func triggered(c config.Scaling, minWorkers, maxWorkers int, ds []demand, deps []supply, counts func(deployment string) bool) bool {
	if counts == nil {
		counts = func(string) bool { return true }
	}
	cleared := make([]supply, len(deps))
	for i, s := range deps {
		if !s.fixed && s.pending > 0 && counts(s.name) {
			return true
		}
		s.backoff = false
		s.blocked = s.stuck > 0
		cleared[i] = s
	}
	return slices.ContainsFunc(grow(c, minWorkers, maxWorkers, ds, deps), counts) ||
		slices.ContainsFunc(grow(c, minWorkers, maxWorkers, ds, cleared), counts)
}

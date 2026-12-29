package fleet

import (
	"time"

	"github.com/bbockelm/htc-llm-router/internal/config"
)

// demand is one model's load, in normalized GPU-seconds.
type demand struct {
	interactiveRate, batchRate   float64 // arriving per second
	interactiveQueue, batchQueue float64 // waiting
	interactiveCount, batchCount int
	inflight                     int
	startup                      time.Duration // for a new worker
	// fellBack is when a request for the model was last given to another
	// model, and wanted says that was within the idle timeout.
	fellBack time.Time
	wanted   bool
	// leases are the warm leases in force; any keeps a worker.
	leases []WarmLease
	// fixed is the speed of the deployments at fixed addresses in service,
	// which are not in the supply.
	fixed float64
}

// supply is one deployment's workers.
type supply struct {
	name    string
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
}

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
func grow(c config.Scaling, minWorkers, maxWorkers int, d demand, deps []supply) []string {
	total, capacity := 0, d.fixed
	for _, s := range deps {
		total += s.ready + s.pending - s.stuck
		capacity += float64(s.ready+s.pending-s.stuck) * s.speed
	}
	need := required(c, d, capacity)
	wanted := d.interactiveCount+d.batchCount > 0 || d.wanted || len(d.leases) > 0
	deps = append([]supply(nil), deps...)
	var add []string
	for total < maxWorkers && (total < minWorkers || capacity+negligible < need || (total == 0 && wanted)) {
		i := pick(c, deps)
		if i < 0 {
			break
		}
		s := &deps[i]
		add = append(add, s.name)
		s.pending++
		s.idle++
		total++
		capacity += s.speed
	}
	return add
}

func pick(c config.Scaling, deps []supply) int {
	for i, s := range deps {
		if !s.blocked && s.ready+s.pending < s.max && s.idle < c.MaxIdleJobs {
			return i
		}
	}
	return -1
}

// surplus reports whether the load would fit without a worker of this speed.
func surplus(c config.Scaling, d demand, capacity, speed float64) bool {
	rest := capacity - speed
	if d.interactiveCount+d.batchCount+d.inflight > 0 && rest <= 0 {
		return false
	}
	// What is being worked on shows up as arrivals, batch included.
	return rest+negligible >= required(c, d, rest)+d.batchRate/c.TargetUtilization
}

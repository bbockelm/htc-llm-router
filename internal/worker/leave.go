package worker

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// A worker learns that its machine wants the slot back from the slot's ad,
// which the startd rewrites in the job's directory, as .update.ad, each time it
// sends the ad to the collector: on every change of state or activity, within
// about a second, and every UPDATE_INTERVAL (default 300 s) otherwise. The
// worker reads it every slotPoll, so it notices within slotPoll plus a second.
//
// $_CONDOR_MACHINE_AD is no use for this: HTCondor writes it once, when the job
// starts.
const (
	slotPoll = 5 * time.Second
	// defaultDrainLimit bounds a drain the bootstrap sets no limit for.
	defaultDrainLimit = 10 * time.Minute
	// stopMargin is kept from HTCondor's deadlines to stop the engine.
	stopMargin = 15 * time.Second
)

// SlotAdFile is where the startd keeps the slot's current ad for a job whose
// scratch directory is scratch: in the htcondor directory beside it when
// STARTER_NESTED_SCRATCH is true (the default since HTCondor 25.4), in it
// otherwise.
func SlotAdFile(scratch string) string {
	if scratch == "" {
		return ""
	}
	nested := filepath.Join(scratch, "..", "htcondor")
	if fi, err := os.Stat(nested); err == nil && fi.IsDir() {
		return filepath.Join(nested, ".update.ad")
	}
	return filepath.Join(scratch, ".update.ad")
}

// reclaiming reports whether the slot is being taken back: `Activity ==
// "Retiring"`, which condor_drain, condor_defrag, condor_vacate, a PREEMPT
// expression and preemption by another claim all lead to, or `Draining`. A
// retiring job is evicted when its retirement time is over; one that ends
// before is done. remaining is the slot's RetirementTimeRemaining, or -1.
func (ad machineAd) reclaiming() (reason string, remaining time.Duration, ok bool) {
	draining := strings.EqualFold(ad["draining"], "true")
	if !draining && !strings.EqualFold(ad["activity"], "retiring") {
		return "", 0, false
	}
	reason = "the slot is retiring"
	if draining {
		reason = "the machine is draining"
		if r := ad["drainreason"]; r != "" {
			reason += ": " + r
		}
	}
	remaining = -1
	if s, ok := ad.seconds("retirementtimeremaining"); ok {
		remaining = s
	}
	return reason, remaining, true
}

// seconds reads an attribute that is a whole number of seconds. An expression
// is not evaluated.
func (ad machineAd) seconds(attr string) (time.Duration, bool) {
	n, err := strconv.ParseInt(strings.TrimSpace(ad[attr]), 10, 64)
	if err != nil || n < 0 {
		return 0, false
	}
	return time.Duration(n) * time.Second, true
}

// vacateTime is how long HTCondor waits after SIGTERM before it kills the job:
// the smaller of the slot's MachineMaxVacateTime and the job's
// JobMaxVacateTime, of those that are plain numbers.
func vacateTime(slot, job machineAd) (time.Duration, bool) {
	m, okm := slot.seconds("machinemaxvacatetime")
	j, okj := job.seconds("jobmaxvacatetime")
	switch {
	case okm && okj:
		return min(m, j), true
	case okm:
		return m, true
	default:
		return j, okj
	}
}

// watchSlot reads file every interval until ctx ends, and calls leave once,
// when the slot is being reclaimed.
func watchSlot(ctx context.Context, file string, every time.Duration, leave func(reason string, remaining time.Duration)) {
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		if reason, remaining, ok := readMachineAd(file).reclaiming(); ok {
			leave(reason, remaining)
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// departure is why and by when the worker leaves. The first call to leave
// decides why; every call may bring the deadline closer.
type departure struct {
	mu       sync.Mutex
	gone     chan struct{} // closed by the first leave
	reason   string
	exiting  bool
	deadline time.Time
}

func newDeparture() *departure { return &departure{gone: make(chan struct{})} }

// leave asks the worker to be gone by deadline. exiting means the worker ends
// its job itself, so HTCondor does not run it again.
func (d *departure) leave(reason string, exiting bool, deadline time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	select {
	case <-d.gone:
		if deadline.Before(d.deadline) {
			d.deadline = deadline
		}
		return
	default:
	}
	d.reason, d.exiting, d.deadline = reason, exiting, deadline
	close(d.gone)
}

func (d *departure) by() time.Time {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.deadline
}

func (d *departure) why() (reason string, exiting bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.reason, d.exiting
}

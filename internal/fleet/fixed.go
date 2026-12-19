package fleet

import (
	"context"
	"errors"
	"maps"
	"time"

	"github.com/bbockelm/htc-llm-router/internal/config"
	"github.com/bbockelm/htc-llm-router/internal/perf"
	"github.com/bbockelm/htc-llm-router/internal/sched"
)

const (
	// fixedEvery is how often a deployment at a fixed address is checked, and
	// fixedTimeout how long a check may take.
	fixedEvery   = 15 * time.Second
	fixedTimeout = 10 * time.Second
	// fixedDownAfter checks failed in a row take it out of service.
	fixedDownAfter = 2
)

// States of a deployment at a fixed address, as Member.State.
const (
	fixedChecking    = "checking" // not checked yet
	fixedUnreachable = "unreachable"
	fixedMeasuring   = "measuring"
	fixedReady       = "ready" // in service
)

// fixedDep is a deployment at a fixed address: one worker, always there, that
// is in service while its checks pass.
type fixedDep struct {
	id string
	m  *config.Model
	d  *config.Deployment
	up *upstream

	// The rest is guarded by the fleet's lock.
	state    string
	failures int // checks failed in a row
	readyAt  time.Time
	bench    result
	benchAt  time.Time
}

func (x *fixedDep) key() perf.Key {
	return perf.Key{Hardware: x.d.Hardware, Model: x.m.Name, Deployment: x.d.Name}
}

func (x *fixedDep) worker() *sched.Worker {
	return &sched.Worker{ID: x.id, Key: x.key(), Reliable: true, Slots: x.d.Slots,
		KVBlocks: x.d.Engine.KVCacheTokens / 256, Transport: x.up}
}

// member describes it for display. The caller holds the fleet's lock.
func (x *fixedDep) member(started time.Time) Member {
	v := Member{ID: x.id, Model: x.m.Name, Deployment: x.d.Name, State: x.state, Hardware: x.d.Hardware, Fixed: true,
		InService: x.state == fixedReady, SubmittedAt: started,
		PrefillTPS: x.bench.prefill, DecodeTPS: maps.Clone(x.bench.decode), BenchmarkedAt: x.benchAt}
	if v.InService {
		v.ReadySince = x.readyAt
	}
	return v
}

// watchFixed checks a deployment at a fixed address every fixedEvery until ctx
// ends.
func (f *Fleet) watchFixed(ctx context.Context, x *fixedDep) {
	t := time.NewTicker(fixedEvery)
	defer t.Stop()
	for {
		f.checkFixed(ctx, x)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// checkFixed puts a deployment at a fixed address into service when it
// answers, after a benchmark, and takes it out when it has not answered
// fixedDownAfter times in a row. Requests it has in hand are let finish.
func (f *Fleet) checkFixed(ctx context.Context, x *fixedDep) {
	log := f.log.With("model", x.m.Name, "deployment", x.d.Name)
	cctx, cancel := context.WithTimeout(ctx, fixedTimeout)
	err := x.up.check(cctx)
	cancel()
	if ctx.Err() != nil {
		return
	}

	f.mu.Lock()
	was := x.state
	if err != nil {
		x.failures++
		if was == fixedReady && x.failures < fixedDownAfter {
			f.mu.Unlock()
			log.Warn("fixed-address deployment failed a check", "err", err)
			return
		}
		x.state = fixedUnreachable
		f.mu.Unlock()
		f.sched.Drain(x.id)
		if was != fixedUnreachable {
			log.Error("fixed-address deployment out of service", "err", err)
		}
		return
	}
	x.failures = 0
	if was == fixedReady {
		f.mu.Unlock()
		// Back from quarantine, if it was there.
		f.sched.Resume(x.id)
		return
	}
	x.state = fixedMeasuring
	f.mu.Unlock()

	res, ratio, err := f.measure(ctx, log, x.id, "", x.up, x.m, x.d, x.key())
	if ctx.Err() != nil {
		return
	}
	if err != nil && !errors.Is(err, errNoBenchmark) {
		log.Warn("benchmark failed; in service with the profile it has", "err", err)
	}
	f.mu.Lock()
	if err == nil {
		x.bench, x.benchAt = res, time.Now()
	}
	x.state, x.readyAt = fixedReady, time.Now()
	f.mu.Unlock()
	f.sched.ObserveSpeed(x.id, ratio)
	f.sched.Resume(x.id)
	log.Info("fixed-address deployment in service")
}

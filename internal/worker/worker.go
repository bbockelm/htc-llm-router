// Package worker is the program that runs inside an HTCondor job: it starts an
// inference engine and connects it to the router.
package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bbockelm/htc-llm-router/internal/tunnel"
)

// Options configure Run.
type Options struct {
	Bootstrap *tunnel.Bootstrap
	// MachineAd is the path in $_CONDOR_MACHINE_AD.
	MachineAd string
	// JobAd is the path in $_CONDOR_JOB_AD.
	JobAd string
	// SlotAd is where the startd keeps the slot's current ad, from
	// SlotAdFile. The worker leaves when it says the slot is being reclaimed.
	SlotAd  string
	Version string
	Log     *slog.Logger
	// EngineOutput receives what the engine prints.
	EngineOutput io.Writer
}

// LoadBootstrap reads the job's bootstrap file.
func LoadBootstrap(file string) (*tunnel.Bootstrap, error) {
	raw, err := os.ReadFile(file) //nolint:gosec // named on the command line
	if err != nil {
		return nil, err
	}
	b := &tunnel.Bootstrap{}
	if err := json.Unmarshal(raw, b); err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	if len(b.Command) == 0 || b.WorkerID == "" {
		return nil, fmt.Errorf("%s: incomplete", file)
	}
	return b, nil
}

type agent struct {
	Options
	hello    tunnel.Hello
	inflight atomic.Int64
	proxy    atomic.Pointer[http.Handler]

	mu      sync.Mutex
	status  tunnel.Status
	gen     uint64        // counts changes of status
	changed chan struct{} // closed and replaced when status changes
	sent    uint64        // the last gen written to the router
}

// Run serves one engine until ctx ends, the slot is being reclaimed, the engine
// fails, or the router has been gone for too long.
//
// When ctx ends, which is how HTCondor's SIGTERM arrives, the worker drains: it
// lets running requests finish for the bootstrap's grace period, at most until
// HTCondor's vacate time is over, and HTCondor runs the job again elsewhere.
// When the slot is being reclaimed it drains for up to the bootstrap's drain
// limit, at most until the slot's retirement is over, and then ends its job.
func Run(ctx context.Context, o Options) error {
	b := o.Bootstrap
	ad := readMachineAd(o.MachineAd)
	hw := b.Hardware
	if hw == "" {
		hw = ad.hardware()
	}
	a := &agent{
		Options: o,
		hello: tunnel.Hello{WorkerID: b.WorkerID, Secret: b.Secret, Machine: ad.machine(),
			Hardware: hw, Reliable: ad.reliable(b.ReliableAttr), Version: o.Version},
		status:  tunnel.Status{State: tunnel.Starting},
		changed: make(chan struct{}),
	}
	o.Log.Info("worker starting", "worker", b.WorkerID, "machine", a.hello.Machine, "hardware", hw, "model", b.Model, "slot_ad", o.SlotAd)

	dep := newDeparture()
	vacate, hasVacate := vacateTime(ad, readMachineAd(o.JobAd))
	grace := b.Grace
	if hasVacate {
		grace = max(0, min(grace, vacate-stopMargin))
	}
	stopTerm := context.AfterFunc(ctx, func() { dep.leave("evicted", false, time.Now().Add(grace)) })
	defer stopTerm()
	if o.SlotAd != "" {
		limit := b.DrainLimit
		if limit <= 0 {
			limit = defaultDrainLimit
		}
		watchCtx, stopWatch := context.WithCancel(context.Background())
		defer stopWatch()
		go watchSlot(watchCtx, o.SlotAd, slotPoll, func(reason string, remaining time.Duration) {
			if remaining >= 0 {
				// HTCondor sends SIGTERM when the retirement left is the
				// vacate time.
				limit = max(0, min(limit, remaining-vacate-stopMargin))
			}
			dep.leave(reason, true, time.Now().Add(limit))
		})
	}

	// The connection outlives ctx, so that requests can finish.
	connCtx, hangUp := context.WithCancelCause(context.Background())
	defer hangUp(nil)
	connDone := make(chan struct{})
	go func() {
		defer close(connDone)
		hangUp(a.stayConnected(connCtx))
	}()
	defer func() { hangUp(nil); <-connDone }()

	e, err := startEngine(b, o.EngineOutput, o.Log)
	if err != nil {
		return a.fail(fmt.Errorf("cannot start engine: %w", err), "")
	}
	defer e.stop(10 * time.Second)

	startCtx, cancel := context.WithTimeoutCause(ctx, b.StartupTimeout, errors.New("startup timeout"))
	defer cancel()
	stop := context.AfterFunc(connCtx, cancel)
	stopLeaving := afterClose(dep.gone, cancel)
	err = e.waitReady(startCtx)
	stop()
	stopLeaving()
	if err != nil {
		if ctx.Err() != nil {
			return nil
		}
		if _, exiting := dep.why(); !exiting {
			return a.fail(err, e.log.String())
		}
	} else {
		h := e.proxy()
		a.proxy.Store(&h)
		a.set(tunnel.Status{State: tunnel.Ready})
		o.Log.Info("engine ready")
	}

	select {
	case <-e.done:
		return a.fail(e.exit(), e.log.String())
	case <-connCtx.Done():
		return context.Cause(connCtx)
	case <-dep.gone:
	}
	reason, exiting := dep.why()
	gen := a.set(tunnel.Status{State: tunnel.Draining, Detail: reason, Exiting: exiting})
	o.Log.Info("leaving", "reason", reason, "inflight", a.inflight.Load(), "by", dep.by().Format(time.RFC3339))
	a.drain(dep, exiting, gen)
	return nil
}

// afterClose calls f when ch is closed, unless the returned stop is called
// first.
func afterClose(ch <-chan struct{}, f func()) (stop func()) {
	done := make(chan struct{})
	go func() {
		select {
		case <-ch:
			f()
		case <-done:
		}
	}()
	return func() { close(done) }
}

// drain waits until no request is running, and, for a worker that ends its
// job, until the router has been told, or until the departure's deadline.
func (a *agent) drain(dep *departure, exiting bool, gen uint64) {
	// The router may have sent a request just before it heard; give that time
	// to arrive.
	const settle = 500 * time.Millisecond
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	quiet := time.Now()
	for now := quiet; now.Before(dep.by()); now = time.Now() {
		if a.inflight.Load() > 0 || (exiting && !a.told(gen)) {
			quiet = now
		} else if now.Sub(quiet) > settle {
			return
		}
		<-tick.C
	}
}

// fail tells the router why this worker is of no use.
func (a *agent) fail(err error, log string) error {
	a.set(tunnel.Status{State: tunnel.Failed, Detail: err.Error() + "\n" + log})
	time.Sleep(2 * time.Second) // long enough to be sent
	return err
}

// set changes the status and returns its generation.
func (a *agent) set(s tunnel.Status) uint64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.status = s
	a.gen++
	close(a.changed)
	a.changed = make(chan struct{})
	return a.gen
}

func (a *agent) get() (tunnel.Status, uint64, <-chan struct{}) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.status, a.gen, a.changed
}

// wrote records that the status of generation gen has been sent.
func (a *agent) wrote(gen uint64) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.sent = max(a.sent, gen)
}

// told reports whether the status of generation gen, or a later one, has been
// sent to the router.
func (a *agent) told(gen uint64) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.sent >= gen
}

// ErrUnreachable means the worker never connected to the router.
var ErrUnreachable = errors.New("never reached the router")

// stayConnected keeps a connection to the router and returns when that is
// hopeless.
func (a *agent) stayConnected(ctx context.Context) error {
	lastSeen := time.Now()
	backoff := time.Second
	reached := false
	for ctx.Err() == nil {
		c, err := tunnel.Dial(ctx, a.Bootstrap, a.hello)
		if err == nil {
			reached = true
			a.Log.Info("connected to the router", "remote", c.RemoteAddr())
			tunnel.ServeRouter(ctx, c, a)
			lastSeen, backoff = time.Now(), time.Second
			if ctx.Err() == nil {
				a.Log.Warn("connection to the router lost")
			}
		} else if ctx.Err() == nil {
			a.Log.Warn("cannot reach the router", "err", err)
			if errors.Is(err, tunnel.ErrRefused) {
				return err
			}
		}
		if gone := time.Since(lastSeen); gone > a.Bootstrap.OrphanTimeout {
			if !reached {
				return fmt.Errorf("%w in %s: %w", ErrUnreachable, gone.Round(time.Second), err)
			}
			return fmt.Errorf("no router for %s", gone.Round(time.Second))
		}
		select {
		case <-ctx.Done():
		case <-time.After(backoff):
		}
		backoff = min(2*backoff, 30*time.Second)
	}
	return nil
}

// ServeHTTP answers the router.
func (a *agent) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == tunnel.WatchPath {
		a.watch(w, r)
		return
	}
	p := a.proxy.Load()
	if p == nil {
		http.Error(w, "engine not ready", http.StatusServiceUnavailable)
		return
	}
	a.inflight.Add(1)
	defer a.inflight.Add(-1)
	(*p).ServeHTTP(w, r)
}

func (a *agent) watch(w http.ResponseWriter, r *http.Request) {
	enc := json.NewEncoder(w)
	rc := http.NewResponseController(w)
	for {
		s, gen, changed := a.get()
		if enc.Encode(s) != nil || rc.Flush() != nil {
			return
		}
		a.wrote(gen)
		select {
		case <-r.Context().Done():
			return
		case <-changed:
		case <-time.After(tunnel.WatchInterval):
		}
	}
}

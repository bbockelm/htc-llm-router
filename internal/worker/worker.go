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
	Version   string
	Log       *slog.Logger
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
	changed chan struct{} // closed and replaced when status changes
}

// Run serves one engine until ctx ends, the engine fails, or the router has been
// gone for too long. When ctx ends it lets running requests finish for the
// bootstrap's grace period.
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
	o.Log.Info("worker starting", "worker", b.WorkerID, "machine", a.hello.Machine, "hardware", hw, "model", b.Model)

	// The connection outlives ctx, so that requests can finish.
	connCtx, hangUp := context.WithCancelCause(context.Background())
	defer hangUp(nil)
	connDone := make(chan struct{})
	go func() {
		defer close(connDone)
		hangUp(a.stayConnected(connCtx))
	}()
	defer func() { hangUp(nil); <-connDone }()

	e, err := startEngine(b, o.EngineOutput)
	if err != nil {
		return a.fail(fmt.Errorf("cannot start engine: %w", err), "")
	}
	defer e.stop(10 * time.Second)

	startCtx, cancel := context.WithTimeoutCause(ctx, b.StartupTimeout, errors.New("startup timeout"))
	defer cancel()
	stop := context.AfterFunc(connCtx, cancel)
	err = e.waitReady(startCtx)
	stop()
	if err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return a.fail(err, e.log.String())
	}
	h := e.proxy()
	a.proxy.Store(&h)
	a.set(tunnel.Status{State: tunnel.Ready})
	o.Log.Info("engine ready")

	select {
	case <-e.done:
		return a.fail(e.exit(), e.log.String())
	case <-connCtx.Done():
		return context.Cause(connCtx)
	case <-ctx.Done():
	}
	a.set(tunnel.Status{State: tunnel.Draining})
	o.Log.Info("told to leave", "inflight", a.inflight.Load())
	a.drain(b.Grace)
	return nil
}

// drain waits until no request is running.
func (a *agent) drain(grace time.Duration) {
	// The router may have sent one just before it heard; give that time to
	// arrive.
	const settle = 500 * time.Millisecond
	deadline := time.Now().Add(grace)
	quiet := time.Now()
	for now := quiet; now.Before(deadline); now = time.Now() {
		if a.inflight.Load() > 0 {
			quiet = now
		} else if now.Sub(quiet) > settle {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// fail tells the router why this worker is of no use.
func (a *agent) fail(err error, log string) error {
	a.set(tunnel.Status{State: tunnel.Failed, Detail: err.Error() + "\n" + log})
	time.Sleep(2 * time.Second) // long enough to be sent
	return err
}

func (a *agent) set(s tunnel.Status) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.status = s
	close(a.changed)
	a.changed = make(chan struct{})
}

func (a *agent) get() (tunnel.Status, <-chan struct{}) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.status, a.changed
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
		s, changed := a.get()
		if enc.Encode(s) != nil || rc.Flush() != nil {
			return
		}
		select {
		case <-r.Context().Done():
			return
		case <-changed:
		case <-time.After(tunnel.WatchInterval):
		}
	}
}

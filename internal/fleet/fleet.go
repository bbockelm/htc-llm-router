// Package fleet owns the worker jobs: it submits them, accepts their
// connections, benchmarks them, puts them into service and removes them.
package fleet

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"net/http"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/bbockelm/htc-llm-router/internal/config"
	"github.com/bbockelm/htc-llm-router/internal/metrics"
	"github.com/bbockelm/htc-llm-router/internal/perf"
	"github.com/bbockelm/htc-llm-router/internal/pool"
	"github.com/bbockelm/htc-llm-router/internal/sched"
	"github.com/bbockelm/htc-llm-router/internal/store"
	"github.com/bbockelm/htc-llm-router/internal/tunnel"
)

const (
	// drainLimit is how long a worker being removed may take to finish.
	drainLimit = 10 * time.Minute
	// A machine where this many workers failed within strikeWindow is avoided.
	strikes      = 2
	strikeWindow = 2 * time.Hour
	minBackoff   = 30 * time.Second
	maxBackoff   = 30 * time.Minute
)

// Fleet is safe for concurrent use.
type Fleet struct {
	cfg   *config.Config
	pool  pool.Pool
	store *store.Store
	book  *perf.Book
	met   *metrics.Metrics
	log   *slog.Logger
	sched *sched.Scheduler
	pin   string
	// endpoints is where workers find the router now; it changes when a broker
	// assigns a new contact.
	endpoints func() tunnel.Endpoints

	kick        chan struct{}
	quarantined chan string

	// wanted is when callers with each access last wanted each model with
	// nothing in its queue: a request of theirs was given to another model.
	// Its lock is taken under the scheduler's.
	fbMu   sync.Mutex
	wanted map[string]map[config.Access]time.Time

	leaseMu sync.Mutex
	leases  map[leaseKey]WarmLease
	// endedTokens are the API tokens revoked while the router runs.
	endedTokens map[string]bool

	// fixed are the deployments at fixed addresses, each one worker.
	fixed   []*fixedDep
	started time.Time

	mu      sync.Mutex
	workers map[string]*member
	deps    map[string]*depState // "model/deployment"
	surplus map[string]time.Time // model: since when there has been too much
	strikes map[string][]time.Time
}

// member is one worker, from submission until its job is gone.
type member struct {
	store.Worker
	job     pool.Job
	seen    bool // the job has been in the queue
	idle    time.Time
	conn    *tunnel.Conn
	done    chan struct{} // closed when conn has been dealt with
	status  tunnel.State
	ready   bool // in service
	readyAt time.Time
	drainBy time.Time
	// connected is whether it has ever reached the router.
	connected bool
	// measured is the start of the run whose startup time has been recorded.
	measured time.Time
	// sawStart is whether the worker, on this connection, reported that its
	// engine was starting. One that was already ready when it connected, as
	// after the router restarts, started at a time the router did not see.
	sawStart bool
	removing bool
	// expiring workers are near their job's runtime limit and no longer count
	// toward capacity, so that a replacement starts in time.
	expiring bool
	// bench is this worker's own benchmark, if it had one.
	bench   result
	benchAt time.Time
}

type depState struct {
	failures int
	until    time.Time // no submissions before this
}

// New loads the workers a previous run left behind. Call SetScheduler before
// anything else.
func New(ctx context.Context, cfg *config.Config, p pool.Pool, st *store.Store, book *perf.Book, met *metrics.Metrics, log *slog.Logger, endpoints func() tunnel.Endpoints) (*Fleet, error) {
	f := &Fleet{
		cfg: cfg, pool: p, store: st, book: book, met: met, log: log, endpoints: endpoints,
		kick: make(chan struct{}, 1), quarantined: make(chan string, 64),
		workers: map[string]*member{}, deps: map[string]*depState{},
		surplus: map[string]time.Time{}, strikes: map[string][]time.Time{},
		wanted: map[string]map[config.Access]time.Time{}, leases: map[leaseKey]WarmLease{}, endedTokens: map[string]bool{}, started: time.Now(),
	}
	for _, m := range cfg.Models {
		for _, d := range m.Deployments {
			if !d.Fixed() {
				continue
			}
			up, err := newUpstream(m, d)
			if err != nil {
				return nil, fmt.Errorf("LLM_DEPLOYMENT_%s_%s: %w", m.Tag, d.Name, err)
			}
			f.fixed = append(f.fixed, &fixedDep{id: m.Name + "/" + d.Name, m: m, d: d, up: up, state: fixedChecking})
		}
	}
	ws, err := st.Workers(ctx)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	for _, w := range ws {
		f.workers[w.ID] = &member{Worker: w, idle: now, connected: true, job: pool.Job{ID: w.JobID, WorkerID: w.ID, State: pool.Idle}}
	}
	return f, nil
}

// SetScheduler breaks the cycle between the two. The deployments at fixed
// addresses join it out of service until their first check.
func (f *Fleet) SetScheduler(s *sched.Scheduler, pin string) {
	f.sched, f.pin = s, pin
	for _, x := range f.fixed {
		s.AddWorker(x.worker())
		s.Drain(x.id)
	}
}

// Quarantine is called by the scheduler, which holds its lock.
func (f *Fleet) Quarantine(worker string) {
	select {
	case f.quarantined <- worker:
	default:
	}
}

// FellBack is called by the scheduler, which holds its lock, when a request
// for one model was given to another. The model asked for counts as wanted by
// the request's callers, and as used, as if it had served the request.
func (f *Fleet) FellBack(from, _ string, a config.Access) {
	f.want(from, a, time.Now())
}

// want records that callers with this access want the model, though none of
// their requests waits for it.
func (f *Fleet) want(model string, a config.Access, at time.Time) {
	f.fbMu.Lock()
	if f.wanted[model] == nil {
		f.wanted[model] = map[config.Access]time.Time{}
	}
	if at.After(f.wanted[model][a]) {
		f.wanted[model][a] = at
	}
	f.fbMu.Unlock()
	f.Kick()
}

// Kick runs the scaler now instead of at its next interval.
func (f *Fleet) Kick() {
	select {
	case f.kick <- struct{}{}:
	default:
	}
}

// Outlook tells the scheduler what capacity may still come, for each
// deployment of a model that has restricted ones.
func (f *Fleet) Outlook(model string) sched.Outlook {
	m := f.cfg.Model(model)
	if m == nil {
		return sched.Outlook{}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	var o sched.Outlook
	if m.Restricted() {
		o.Deployments = map[string]sched.Outlook{}
	}
	deps := f.supply(m, time.Now())
	counted := minimum(deps)
	total, all := 0, 0
	for _, s := range deps {
		if counted(s) {
			total += s.ready + s.pending - s.stuck
		}
		all += s.ready + s.pending
	}
	for _, s := range deps {
		x := sched.Outlook{Pending: s.pending, Growable: !s.blocked && s.ready+s.pending < s.max && (!counted(s) || total < m.MaxWorkers)}
		o.Pending += x.Pending
		o.Growable = o.Growable || x.Growable
		if o.Deployments != nil {
			o.Deployments[s.name] = x
		}
	}
	if all == 0 && m.RunsJobs() {
		f.Kick() // nothing has been submitted; do not wait for the next interval
	}
	// A deployment at a fixed address that is out of service is expected back.
	for _, x := range f.fixed {
		if x.m.Name == m.Name && x.state != fixedReady {
			o.Growable = true
			if o.Deployments != nil {
				o.Deployments[x.d.Name] = sched.Outlook{Growable: true}
			}
		}
	}
	return o
}

// supply describes a model's deployments that run jobs. The caller holds the
// lock.
func (f *Fleet) supply(m *config.Model, now time.Time) []supply {
	out := make([]supply, 0, len(m.Deployments))
	for i, d := range m.Deployments {
		if d.Fixed() {
			continue
		}
		s := supply{name: d.Name, only: m.Only(i), max: d.MaxWorkers, speed: f.book.DeploymentSpeed(m.Name, d.Name)}
		for _, w := range f.workers {
			if w.Model != m.Name || w.Deployment != d.Name || w.removing || w.expiring {
				continue
			}
			if w.ready {
				s.ready++
				continue
			}
			s.pending++
			if w.conn == nil && w.job.State == pool.Idle {
				s.idle++
				if now.Sub(w.idle) > f.cfg.Scaling.StarvedAfter.D() {
					s.stuck++
				}
			}
		}
		ds := f.deps[m.Name+"/"+d.Name]
		s.backoff = ds != nil && now.Before(ds.until)
		s.blocked = s.stuck > 0 || s.backoff
		out = append(out, s)
	}
	return out
}

// Authorize checks a connecting worker's secret.
func (f *Fleet) Authorize(h tunnel.Hello) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	w := f.workers[h.WorkerID]
	if w == nil || subtle.ConstantTimeCompare(w.SecretHash, tunnel.HashSecret(h.Secret)) != 1 {
		return errors.New("unknown worker")
	}
	if w.removing {
		return errors.New("no longer needed")
	}
	return nil
}

// Handle runs a worker's connection.
func (f *Fleet) Handle(ctx context.Context, c *tunnel.Conn) {
	id := c.Hello.WorkerID
	done := make(chan struct{})
	defer close(done)

	// A worker that reconnects replaces its old connection, which may not have
	// noticed yet that it is dead. Once that has been cleaned up, this one is
	// the only one.
	f.mu.Lock()
	for {
		w := f.workers[id]
		if w == nil || w.removing {
			f.mu.Unlock()
			return
		}
		if w.conn == nil {
			w.conn, w.done, w.status, w.connected, w.sawStart = c, done, tunnel.Starting, true, false
			break
		}
		old, oldDone := w.conn, w.done
		f.mu.Unlock()
		_ = old.Close()
		<-oldDone
		f.mu.Lock()
	}
	w := f.workers[id]
	job := w.JobID
	f.mu.Unlock()
	log := f.log.With("worker", id, "job", job, "machine", c.Hello.Machine, "model", w.Model, "deployment", w.Deployment)
	log.Info("worker connected", "via", c.Via, "hardware", c.Hello.Hardware)

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var starting sync.WaitGroup
	err := f.watch(ctx, c, func(s tunnel.Status) { f.observe(ctx, log, w, c, &starting, s) })
	cancel()
	_ = c.Close()
	starting.Wait()
	f.sched.RemoveWorker(id)

	f.mu.Lock()
	defer f.mu.Unlock()
	if w.ready {
		f.met.WorkerLifetime.WithLabelValues(w.Model, c.Hello.Hardware).Observe(time.Since(w.readyAt).Seconds())
		if !w.removing && w.status != tunnel.Draining {
			f.met.WorkersLost.WithLabelValues(w.Model, c.Hello.Hardware).Inc()
		}
	}
	// HTCondor puts an evicted job back in the queue, so until the queue says
	// otherwise this worker is expected back.
	w.conn, w.done, w.ready, w.idle = nil, nil, false, time.Now()
	w.job.State, w.job.StartedAt = pool.Idle, time.Time{}
	log.Info("worker disconnected", "err", err)
	f.Kick()
}

// watch reads the worker's status until the connection breaks or goes silent.
func (f *Fleet) watch(ctx context.Context, c *tunnel.Conn, on func(tunnel.Status)) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	silence := time.AfterFunc(4*tunnel.WatchInterval, func() { cancel(errors.New("worker went silent")) })
	defer silence.Stop()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://worker"+tunnel.WatchPath, nil)
	if err != nil {
		return err
	}
	resp, err := c.RoundTrip(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	dec := json.NewDecoder(resp.Body)
	for {
		var s tunnel.Status
		if err := dec.Decode(&s); err != nil {
			if cause := context.Cause(ctx); cause != nil {
				return cause
			}
			return err
		}
		silence.Reset(4 * tunnel.WatchInterval)
		on(s)
	}
}

// observe acts on a worker's status.
func (f *Fleet) observe(ctx context.Context, log *slog.Logger, w *member, c *tunnel.Conn, starting *sync.WaitGroup, s tunnel.Status) {
	f.mu.Lock()
	old := w.status
	w.status = s.State
	if s.State == tunnel.Starting {
		w.sawStart = true
	}
	f.mu.Unlock()
	if old == s.State {
		return
	}
	log.Info("worker state", "state", s.State)
	switch s.State {
	case tunnel.Ready:
		starting.Go(func() { f.commission(ctx, log, w, c) })
	case tunnel.Draining:
		f.sched.Drain(w.ID)
		if s.Exiting {
			f.leaving(log, w, s.Detail)
		}
	case tunnel.Failed:
		log.Error("worker failed", "detail", s.Detail)
		f.failed(w, c.Hello.Machine, "startup")
	}
}

// leaving handles a worker that ends its job once its requests are done,
// because its machine is taking the slot back: like a worker near its runtime
// limit, it stops counting toward capacity, so that a replacement may start,
// and its job is removed once it is idle, if it has not ended by then.
func (f *Fleet) leaving(log *slog.Logger, w *member, reason string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if w.removing {
		return
	}
	log.Info("worker is leaving its machine; a replacement may start", "reason", reason)
	w.expiring = true
	if w.drainBy.IsZero() {
		f.retire(w, time.Now(), drainLimit)
	}
	f.Kick()
}

// commission benchmarks a ready worker and puts it into service.
func (f *Fleet) commission(ctx context.Context, log *slog.Logger, w *member, c *tunnel.Conn) {
	m := f.cfg.Model(w.Model)
	if m == nil || m.Deployment(w.Deployment) == nil || m.Deployment(w.Deployment).Fixed() {
		return // reconcile will remove it
	}
	d := m.Deployment(w.Deployment)
	k := perf.Key{Hardware: c.Hello.Hardware, Model: w.Model, Deployment: w.Deployment}
	res, ratio, err := f.measure(ctx, log, w.ID, c.Hello.Machine, c, m, d, k)
	if err != nil && !errors.Is(err, errNoBenchmark) {
		if ctx.Err() == nil {
			log.Error("benchmark failed", "err", err)
			f.failed(w, c.Hello.Machine, "benchmark")
		}
		return
	}

	f.mu.Lock()
	if err == nil {
		w.bench, w.benchAt = res, time.Now()
	}
	if w.status != tunnel.Ready || w.removing || ctx.Err() != nil {
		f.mu.Unlock()
		return
	}
	w.ready, w.readyAt = true, time.Now()
	delete(f.deps, w.Model+"/"+w.Deployment)
	f.mu.Unlock()
	f.sched.AddWorker(&sched.Worker{
		ID: w.ID, Key: k, Machine: c.Hello.Machine, Reliable: c.Hello.Reliable, Slots: d.Slots,
		KVBlocks: d.Engine.KVCacheTokens / 256, Transport: c,
	})
	f.sched.ObserveSpeed(w.ID, ratio)
	// The worker may have begun to leave meanwhile.
	f.mu.Lock()
	gone := w.status != tunnel.Ready || w.removing
	f.mu.Unlock()
	if gone {
		f.sched.Drain(w.ID)
	}
	log.Info("worker in service")
}

// measure benchmarks an engine that is not in service yet and records the
// result: as the profile if there is none, or it is out of date, and otherwise
// as ratio, the engine's speed over its profile's.
func (f *Fleet) measure(ctx context.Context, log *slog.Logger, worker, machine string, rt http.RoundTripper, m *config.Model, d *config.Deployment, k perf.Key) (res result, ratio float64, err error) {
	old, known := f.book.Measured(k)
	full := !known || old.Slots != d.Slots || time.Since(old.BenchmarkedAt) > f.cfg.Scaling.ProfileMaxAge.D()
	ratio = 1
	if res, err = benchmark(ctx, rt, m, d.Slots, full); err != nil {
		return res, ratio, err
	}
	log.Info("benchmark", "full", full, "prefill_tps", math.Round(res.prefill), "decode_tps_per_request", res.decode)
	if full {
		f.book.SetBenchmark(k, d.Slots, res.prefill, res.decode, time.Now())
	} else {
		ratio = res.prefill / old.PrefillTPS
		if r, ok := res.decode[1]; ok {
			ratio = r / old.DecodeAt(1)
		}
	}
	if err := f.store.AddBenchmark(ctx, store.Benchmark{At: time.Now(), Worker: worker, Machine: machine, Key: k, PrefillTPS: res.prefill, Decode: res.decode}); err != nil {
		log.Warn("saving benchmark", "err", err)
	}
	return res, ratio, nil
}

// failed records a worker that cannot be used and has its job removed. A
// failure before the worker was in service holds back its deployment; one
// after counts only against the machine.
func (f *Fleet) failed(w *member, machine, stage string) {
	now := time.Now()
	f.sched.Drain(w.ID)
	f.mu.Lock()
	defer f.mu.Unlock()
	if w.removing {
		return
	}
	w.removing = true
	if w.ready {
		stage = "serving"
	}
	f.met.WorkerFailures.WithLabelValues(w.Model, w.Deployment, stage).Inc()
	if machine != "" {
		f.strikes[machine] = append(f.strikes[machine], now)
	}
	if w.ready {
		f.Kick()
		return
	}
	k := w.Model + "/" + w.Deployment
	ds := f.deps[k]
	if ds == nil {
		ds = &depState{}
		f.deps[k] = ds
	}
	ds.failures++
	ds.until = now.Add(min(minBackoff<<min(ds.failures-1, 10), maxBackoff))
	f.Kick()
}

// avoid lists the machines that keep failing. The caller holds the lock.
func (f *Fleet) avoid(now time.Time) []string {
	var out []string
	for m, ts := range f.strikes {
		ts = slices.DeleteFunc(ts, func(t time.Time) bool { return now.Sub(t) > strikeWindow })
		if len(ts) == 0 {
			delete(f.strikes, m)
			continue
		}
		f.strikes[m] = ts
		if len(ts) >= strikes {
			out = append(out, m)
		}
	}
	sort.Strings(out)
	return out
}

// Run reconciles and scales until ctx ends.
func (f *Fleet) Run(ctx context.Context) {
	var watching sync.WaitGroup
	defer watching.Wait()
	for _, x := range f.fixed {
		watching.Go(func() { f.watchFixed(ctx, x) })
	}
	tick := time.NewTicker(f.cfg.Scaling.Interval.D())
	defer tick.Stop()
	for {
		f.step(ctx)
		last := time.Now()
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		case <-f.kick:
			// Let whatever caused this finish arriving, and spare the schedd.
			select {
			case <-ctx.Done():
				return
			case <-time.After(max(250*time.Millisecond, time.Second-time.Since(last))):
			}
		case id := <-f.quarantined:
			f.mu.Lock()
			w := f.workers[id]
			machine := ""
			if w != nil && w.conn != nil {
				machine = w.conn.Hello.Machine
			}
			f.mu.Unlock()
			if w != nil {
				f.log.Error("worker keeps failing requests; replacing it", "worker", id, "machine", machine)
				f.failed(w, machine, "serving")
			}
			for _, x := range f.fixed {
				if x.id == id {
					f.log.Error("fixed-address deployment keeps failing requests; out of service until its next check",
						"model", x.m.Name, "deployment", x.d.Name)
				}
			}
		}
	}
}

func (f *Fleet) step(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	jobs, err := f.pool.List(ctx)
	if err != nil {
		if ctx.Err() == nil {
			f.met.PoolErrors.WithLabelValues("list").Inc()
			f.log.Error("cannot list jobs", "err", err)
		}
		return
	}
	f.reconcile(ctx, jobs)
	for _, m := range f.cfg.Models {
		f.scale(ctx, m)
	}
}

// reconcile compares what the queue has with what it should have.
func (f *Fleet) reconcile(ctx context.Context, jobs []pool.Job) {
	now := time.Now()
	endpoints := encode(f.endpoints())
	remove := map[string][]string{} // reason: job IDs
	var forget []string
	type failure struct {
		w              *member
		machine, stage string
		// ended is whether a finished job is waiting to be read and removed.
		ended bool
	}
	var failures []failure

	byWorker := map[string]pool.Job{}
	for _, j := range jobs {
		byWorker[j.WorkerID] = j
	}
	f.mu.Lock()
	for _, j := range jobs {
		switch {
		case f.workers[j.WorkerID] != nil:
		case j.State != pool.Done:
			remove["not known to the router"] = append(remove["not known to the router"], j.ID)
		case !j.Removed:
			remove["finished"] = append(remove["finished"], j.ID)
		}
	}
	for id, w := range f.workers {
		j, ok := byWorker[id]
		if !ok || j.State == pool.Done {
			// A worker that is still connected is on its way out; its
			// connection ends first.
			if w.conn == nil || w.removing {
				forget = append(forget, id)
			}
			if ok && w.connected && !j.Removed {
				remove["finished"] = append(remove["finished"], j.ID)
			}
			if !w.connected && !w.removing {
				if ok && j.Machine != "" {
					w.job.Machine = j.Machine
				}
				if ok {
					w.job.ExitCode = j.ExitCode
				}
				failures = append(failures, failure{w, w.job.Machine, "connect", ok})
			}
			continue
		}
		if j.State == pool.Idle && (w.job.State != pool.Idle || !w.seen) {
			w.idle = now
		}
		w.job, w.seen, w.JobID = j, true, j.ID
		if w.ready && !j.StartedAt.IsZero() && !j.StartedAt.Equal(w.measured) {
			w.measured = j.StartedAt
			if w.sawStart {
				k := perf.Key{Hardware: w.conn.Hello.Hardware, Model: w.Model, Deployment: w.Deployment}
				d := w.readyAt.Sub(j.StartedAt)
				f.book.ObserveStartup(k, d)
				f.met.Startup.WithLabelValues(w.Model, k.Hardware, w.Deployment).Observe(d.Seconds())
			}
		}
		m := f.cfg.Model(w.Model)
		switch {
		case w.removing:
			remove["replaced by the router"] = append(remove["replaced by the router"], j.ID)
		case m == nil || m.Name != w.Model || m.Deployment(w.Deployment) == nil || m.Deployment(w.Deployment).Fixed():
			w.removing = true
			remove["no longer configured"] = append(remove["no longer configured"], j.ID)
		case j.State == pool.Held:
			f.log.Error("worker job held", "worker", id, "job", j.ID, "machine", j.Machine, "reason", j.Reason)
			failures = append(failures, failure{w, j.Machine, "held", false})
		case w.conn == nil && w.Endpoints != endpoints:
			w.removing = true
			remove["the router's address changed"] = append(remove["the router's address changed"], j.ID)
		case w.conn == nil && j.State == pool.Running && now.Sub(j.StartedAt) > f.cfg.Scaling.StartupTimeout.D() && now.Sub(w.idle) > f.cfg.Workers.OrphanTimeout.D():
			failures = append(failures, failure{w, j.Machine, "connect", false})
		case !w.drainBy.IsZero() && (now.After(w.drainBy) || f.idleNow(w)):
			w.removing = true
			remove["no longer needed"] = append(remove["no longer needed"], j.ID)
		}
		if m != nil && !w.removing {
			f.expire(w, m.Deployment(w.Deployment), j, now)
		}
	}
	for _, id := range forget {
		delete(f.workers, id)
	}
	f.mu.Unlock()

	for _, x := range failures {
		if x.stage == "connect" {
			f.postMortem(ctx, x.w, x.machine, x.ended)
		}
		f.failed(x.w, x.machine, x.stage)
	}
	for _, id := range forget {
		if err := f.store.DeleteWorker(ctx, id); err != nil {
			f.log.Warn("forgetting worker", "worker", id, "err", err)
		}
	}
	for reason, ids := range remove {
		f.log.Info("removing jobs", "jobs", ids, "reason", reason)
		if err := f.pool.Remove(ctx, ids, "htc-llm-router: "+reason); err != nil {
			f.met.PoolErrors.WithLabelValues("remove").Inc()
			f.log.Error("cannot remove jobs", "jobs", ids, "err", err)
		}
	}
}

// expire replaces a worker before its job reaches the deployment's runtime
// limit: first a replacement may start, then the worker drains. The caller
// holds the lock.
func (f *Fleet) expire(w *member, d *config.Deployment, j pool.Job, now time.Time) {
	if d == nil || d.MaxRuntime == 0 || !w.ready || !w.drainBy.IsZero() || j.StartedAt.IsZero() {
		return
	}
	end := j.StartedAt.Add(d.MaxRuntime.D())
	startup := time.Duration(f.book.ForDeployment(w.Model, w.Deployment).StartupSeconds * float64(time.Second))
	log := f.log.With("worker", w.ID, "job", j.ID, "model", w.Model, "limit", end.Format(time.RFC3339))
	if !w.expiring && now.After(end.Add(-startup-drainLimit)) {
		w.expiring = true
		log.Info("worker is near its runtime limit; a replacement may start")
		f.Kick()
	}
	if now.After(end.Add(-drainLimit)) {
		log.Info("retiring a worker before its runtime limit")
		f.retire(w, now, max(0, end.Sub(now)-time.Minute))
	}
}

// postMortem logs why a worker never connected. Only the job knows.
func (f *Fleet) postMortem(ctx context.Context, w *member, machine string, ended bool) {
	log := f.log.With("worker", w.ID, "job", w.JobID, "machine", machine)
	if !ended {
		log.Error("worker never connected")
		return
	}
	log = log.With("exit_code", w.job.ExitCode)
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	text, err := f.pool.Log(ctx, w.JobID)
	if err != nil {
		f.met.PoolErrors.WithLabelValues("log").Inc()
		log.Error("worker never connected, and its output cannot be read", "err", err)
	} else {
		log.Error("worker never connected", "stderr", text)
	}
	if err := f.pool.Remove(ctx, []string{w.JobID}, "htc-llm-router: finished"); err != nil {
		log.Warn("cannot remove a finished job", "err", err)
	}
}

// idleNow reports whether a draining worker has nothing left to do.
func (f *Fleet) idleNow(w *member) bool {
	for _, s := range f.sched.Stats(w.Model).Workers {
		if s.ID == w.ID {
			return s.Inflight == 0
		}
	}
	return true
}

func encode(e tunnel.Endpoints) string {
	e.CCBToken = ""
	b, _ := json.Marshal(e) // strings only; cannot fail
	return string(b)
}

func (f *Fleet) scale(ctx context.Context, m *config.Model) {
	now := time.Now()
	p := f.plan(m, now)
	priority := 0
	if slices.ContainsFunc(p.ds, func(d demand) bool { return d.interactiveCount > 0 || d.wanted || d.leased }) {
		priority = 10
	}
	for _, name := range p.add {
		if err := f.submit(ctx, m, m.Deployment(name), p.avoid, priority); err != nil {
			f.met.PoolErrors.WithLabelValues("submit").Inc()
			f.log.Error("cannot submit worker", "model", m.Name, "deployment", name, "err", err)
			break
		}
	}
	if len(p.add) == 0 {
		f.shrink(m, p.ds, p.deps, p.inService, p.ready, now)
	}
}

// planned is what the scaler makes of a model's load.
type planned struct {
	ds   []demand
	deps []supply
	// inService is the speed in service of each deployment in deps.
	inService []float64
	ready     []sched.WorkerStat
	// add lists the deployments to submit a worker to.
	add   []string
	avoid []string
}

func (f *Fleet) plan(m *config.Model, now time.Time) planned {
	st := f.sched.Stats(m.Name)
	ds := f.demands(m, st, now)

	f.mu.Lock()
	deps, inService, ready := withFixed(m, f.supply(m, now), st.Workers)
	for i := range ds {
		if j := slices.IndexFunc(deps, func(s supply) bool { return !s.fixed && ds[i].may(s) }); j >= 0 {
			ds[i].startup = time.Duration(f.book.ForDeployment(m.Name, deps[j].name).StartupSeconds * float64(time.Second))
		}
	}
	add := grow(f.cfg.Scaling, m.MinWorkers, m.MaxWorkers, ds, deps)
	avoid := f.avoid(now)
	f.mu.Unlock()
	return planned{ds: ds, deps: deps, inService: inService, ready: ready, add: add, avoid: avoid}
}

// WillStart reports whether the scaler is about to submit a worker for the
// model that a caller with this access may use.
func (f *Fleet) WillStart(model string, access config.Access) bool {
	m := f.cfg.Model(model)
	if m == nil {
		return false
	}
	return slices.ContainsFunc(f.plan(m, time.Now()).add, func(name string) bool { return access.May(m.OnlyFor(name)) })
}

// Triggered reports whether the scaler is bringing up a worker of the model on
// a deployment that counts says to count: one is on its way, or the load of
// any callers, warm leases included, calls for one. It does not say whether
// one is ready, and it does not run the scaler.
func (f *Fleet) Triggered(model string, counts func(deployment string) bool) bool {
	m := f.cfg.Model(model)
	if m == nil {
		return false
	}
	p := f.plan(m, time.Now())
	return triggered(f.cfg.Scaling, m.MinWorkers, m.MaxWorkers, p.ds, p.deps, counts)
}

// demands splits a model's load and warm leases by the callers' access to its
// restricted deployments. Callers who may not use the model at all want
// nothing of it.
func (f *Fleet) demands(m *config.Model, st sched.Stats, now time.Time) []demand {
	by := map[config.Access]*demand{}
	get := func(a config.Access) *demand {
		if by[a] == nil {
			by[a] = &demand{access: a}
		}
		return by[a]
	}
	for a, x := range st.Demand {
		d := get(a)
		d.interactiveRate, d.batchRate = x.Rate[sched.Interactive], x.Rate[sched.Batch]
		d.interactiveQueue, d.batchQueue = x.QueuedWork[sched.Interactive], x.QueuedWork[sched.Batch]
		d.interactiveCount, d.batchCount = x.Queued[sched.Interactive], x.Queued[sched.Batch]
		d.inflight = x.Running
	}
	f.fbMu.Lock()
	for a, t := range f.wanted[m.Name] {
		if now.Sub(t) >= f.cfg.Scaling.IdleTimeout.D() {
			delete(f.wanted[m.Name], a)
			continue
		}
		if !m.Serves(a) {
			continue
		}
		d := get(a)
		d.wanted = true
		if t.After(d.wantedAt) {
			d.wantedAt = t
		}
	}
	f.fbMu.Unlock()
	for _, l := range f.leasesOn(m.Name, now) {
		if a := m.Access(l.User, l.Gateway, l.Vouched); m.Serves(a) {
			get(a).leased = true
		}
	}
	out := make([]demand, 0, len(by))
	for _, d := range by {
		out = append(out, *d)
	}
	slices.SortFunc(out, func(a, b demand) int { return cmp.Compare(a.access, b.access) })
	return out
}

// withFixed adds a model's deployments at fixed addresses to its supply. It
// returns as well the speed in service of each deployment, and the workers in
// service.
func withFixed(m *config.Model, deps []supply, workers []sched.WorkerStat) ([]supply, []float64, []sched.WorkerStat) {
	for i, d := range m.Deployments {
		if d.Fixed() {
			deps = append(deps, supply{name: d.Name, only: m.Only(i), fixed: true})
		}
	}
	speed := make([]float64, len(deps))
	var ready []sched.WorkerStat
	for _, w := range workers {
		if w.State != sched.Ready.String() {
			continue
		}
		ready = append(ready, w)
		i := slices.IndexFunc(deps, func(s supply) bool { return s.name == w.Key.Deployment })
		if i < 0 {
			continue
		}
		speed[i] += w.Speed
		if deps[i].fixed {
			deps[i].ready, deps[i].speed = 1, w.Speed
		}
	}
	return deps, speed, ready
}

func (f *Fleet) submit(ctx context.Context, m *config.Model, d *config.Deployment, avoid []string, priority int) error {
	ep := f.endpoints()
	if len(ep.Direct) == 0 && len(ep.CCB) == 0 {
		return errors.New("no connection broker has accepted this router yet")
	}
	id := strings.ToLower(rand.Text()[:12])
	secret := rand.Text()
	boot, err := json.Marshal(tunnel.Bootstrap{ //nolint:gosec // the job needs its secret; HTCondor keeps the file private
		Instance: f.cfg.Instance, WorkerID: id, Secret: secret, RouterPin: f.pin, Endpoints: ep,
		Model: m.Name, Deployment: d.Name, ModelPath: d.ModelPath, ContextLength: m.ContextLength, Slots: d.Slots,
		Command: d.Engine.Command, Env: d.Engine.Env, HealthPath: d.Engine.Health,
		StartupTimeout: f.cfg.Scaling.StartupTimeout.D(), OrphanTimeout: f.cfg.Workers.OrphanTimeout.D(),
		Grace: f.cfg.Workers.Grace.D(), DrainLimit: drainLimit, Hardware: d.Hardware, ReliableAttr: f.cfg.Workers.ReliableAttr,
	})
	if err != nil {
		return err
	}
	now := time.Now()
	w := &member{
		Worker: store.Worker{ID: id, Model: m.Name, Deployment: d.Name, SecretHash: tunnel.HashSecret(secret), Endpoints: encode(ep), SubmittedAt: now},
		idle:   now, job: pool.Job{WorkerID: id, State: pool.Idle},
	}
	// Known before it is submitted, so that it cannot connect as a stranger.
	if err := f.store.PutWorker(ctx, w.Worker); err != nil {
		return err
	}
	f.mu.Lock()
	f.workers[id] = w
	f.mu.Unlock()

	job, err := f.pool.Submit(ctx, pool.Spec{
		Instance: f.cfg.Instance, WorkerID: id, Model: m.Name, Deployment: d.Name, Bootstrap: boot,
		Binary: f.cfg.Workers.Binaries[d.Platform], ModelURL: d.ModelURL, Requirements: d.Requirements,
		Submit: d.Submit, Avoid: avoid, Priority: priority,
	})
	if err != nil {
		f.mu.Lock()
		delete(f.workers, id)
		f.mu.Unlock()
		return errors.Join(err, f.store.DeleteWorker(ctx, id))
	}
	f.met.Submitted.WithLabelValues(m.Name, d.Name).Inc()
	f.log.Info("submitted worker", "worker", id, "job", job, "model", m.Name, "deployment", d.Name, "avoiding", avoid)
	f.mu.Lock()
	w.JobID, w.job.ID = job, job
	rec := w.Worker
	f.mu.Unlock()
	return f.store.PutWorker(ctx, rec)
}

// shrink gives up one worker when the load has fit without it for a while.
// inService is the speed of each deployment's workers in service, and ready
// are those workers.
func (f *Fleet) shrink(m *config.Model, ds []demand, deps []supply, inService []float64, ready []sched.WorkerStat, now time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	index := func(dep string) int {
		return slices.IndexFunc(deps, func(x supply) bool { return !x.fixed && x.name == dep })
	}
	// The model's maximum counts the workers of deployments counted, as in
	// grow.
	counted := minimum(deps)
	total, over, idle := 0, 0, 0
	for _, s := range deps {
		if !s.fixed {
			total += s.ready + s.pending
		}
		if counted(s) {
			over += s.ready + s.pending
			idle += s.idle
		}
	}
	if over > m.MaxWorkers && over-idle >= m.MaxWorkers {
		// A deployment that could not get a machine was passed over for another
		// one, which did.
		for _, w := range f.workers {
			if w.Model == m.Name && !w.removing && w.conn == nil && w.job.State == pool.Idle {
				if at := index(w.Deployment); at < 0 || counted(deps[at]) {
					f.retire(w, now, 0)
				}
			}
		}
		return
	}
	// Give up what helps least: an idle job, then a worker of the deployment
	// listed last. Among a deployment's workers, give up the one with the least
	// to do, then the least reliable one, then the slowest one. A worker goes
	// only if the load of the callers who may use it fits without it, and if
	// MIN_WORKERS stays met.
	aboveMin := func(at int) bool {
		if at < 0 {
			return total > m.MinWorkers
		}
		return !counted(deps[at]) || over > m.MinWorkers
	}
	// A worker is held while callers who may use it want the model: holdAt
	// is when they last did.
	holdAt := func(at int) time.Time {
		var t time.Time
		for _, d := range ds {
			if d.wanted && (at < 0 || d.may(deps[at])) && d.wantedAt.After(t) {
				t = d.wantedAt
			}
		}
		return t
	}
	// queuedFor counts the requests waiting that may use a worker of deps[at].
	queuedFor := func(at int) int {
		n := 0
		for _, d := range ds {
			if at < 0 || d.may(deps[at]) {
				n += d.interactiveCount + d.batchCount
			}
		}
		return n
	}
	// ok reports whether a worker of deps[at] may go now, with after the
	// capacity in service without it. A worker that may go but for being
	// held is noted, so that the surplus keeps counting.
	held := false
	ok := func(at int, after []float64) bool {
		if !aboveMin(at) || !spare(f.cfg.Scaling, ds, deps, inService, after, at) {
			return false
		}
		if now.Sub(holdAt(at)) < f.cfg.Scaling.IdleTimeout.D() {
			held = true
			return false
		}
		return true
	}
	var victim *member
	for _, w := range f.workers {
		if w.Model == m.Name && !w.removing && w.conn == nil && w.job.State == pool.Idle &&
			(victim == nil || rank(m, w) > rank(m, victim)) {
			if at := index(w.Deployment); (len(ready) > 0 || queuedFor(at) == 0) && ok(at, inService) {
				victim = w
			}
		}
	}
	if victim == nil {
		sort.Slice(ready, func(i, j int) bool {
			a, b := ready[i], ready[j]
			if ra, rb := rank(m, f.workers[a.ID]), rank(m, f.workers[b.ID]); ra != rb {
				return ra > rb
			}
			if a.Inflight != b.Inflight {
				return a.Inflight < b.Inflight
			}
			if a.Reliable != b.Reliable {
				return b.Reliable
			}
			return a.Speed < b.Speed
		})
		for _, s := range ready {
			w := f.workers[s.ID]
			if w == nil {
				continue
			}
			at := index(s.Key.Deployment)
			after := slices.Clone(inService)
			if at >= 0 {
				after[at] -= s.Speed
			}
			if ok(at, after) {
				victim = w
				break
			}
		}
	}
	if victim == nil && !held {
		delete(f.surplus, m.Name)
		return
	}
	since, found := f.surplus[m.Name]
	if !found {
		f.surplus[m.Name] = now
		return
	}
	if victim == nil {
		return
	}
	if t := holdAt(index(victim.Deployment)); t.After(since) {
		since = t
	}
	if now.Sub(since) < f.cfg.Scaling.IdleTimeout.D() {
		return
	}
	delete(f.surplus, m.Name)
	f.log.Info("giving up a worker", "worker", victim.ID, "model", m.Name)
	f.retire(victim, now, drainLimit)
}

// rank is the place of a worker's deployment in the model's list, the first
// being preferred. A worker of a deployment no longer listed ranks last.
func rank(m *config.Model, w *member) int {
	if w != nil {
		for i, d := range m.Deployments {
			if d.Name == w.Deployment {
				return i
			}
		}
	}
	return len(m.Deployments)
}

// retire removes a worker once its requests are done. The caller holds the lock.
func (f *Fleet) retire(w *member, now time.Time, limit time.Duration) {
	if w.conn != nil {
		f.sched.Drain(w.ID)
		w.drainBy = now.Add(limit)
	} else {
		w.drainBy = now
	}
	f.Kick()
}

// Member describes a worker job for display.
type Member struct {
	ID          string    `json:"id"`
	Job         string    `json:"job"`
	Model       string    `json:"model"`
	Deployment  string    `json:"deployment"`
	JobState    string    `json:"job_state"`
	State       string    `json:"state"`
	Machine     string    `json:"machine,omitempty"`
	Hardware    string    `json:"hardware,omitempty"`
	Via         string    `json:"via,omitempty"`
	InService   bool      `json:"in_service"`
	SubmittedAt time.Time `json:"submitted_at"`
	// Fixed marks a deployment at a fixed address, which has no job. Its
	// SubmittedAt is when the router started.
	Fixed bool `json:"fixed,omitempty"`
	// JobStartedAt is the start of the job's current run.
	JobStartedAt time.Time `json:"job_started_at,omitzero"`
	// ReadySince is when the worker went into service.
	ReadySince time.Time `json:"in_service_since,omitzero"`
	// The worker's own benchmark: prompt tokens per second, and output tokens
	// per second of one request at each concurrency measured.
	PrefillTPS    float64         `json:"benchmark_prefill_tps,omitempty"`
	DecodeTPS     map[int]float64 `json:"benchmark_decode_tps_per_request,omitempty"`
	BenchmarkedAt time.Time       `json:"benchmarked_at,omitzero"`
}

// Phase groups a worker by where it is in its life: idle (the job waits for a
// machine), starting, in_service or removing; or, at a fixed address,
// in_service or unavailable.
func (m Member) Phase() string {
	switch {
	case m.State == "removing":
		return "removing"
	case m.Fixed && !m.InService:
		return "unavailable"
	case m.InService:
		return "in_service"
	case m.JobState == string(pool.Idle) && m.State == "waiting":
		return "idle"
	}
	return "starting"
}

// Pending reports whether the worker is on its way into service.
func (m Member) Pending() bool {
	p := m.Phase()
	return p == "idle" || p == "starting"
}

// Members lists every worker job, and every deployment at a fixed address.
func (f *Fleet) Members() []Member {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]Member, 0, len(f.workers)+len(f.fixed))
	for _, x := range f.fixed {
		out = append(out, x.member(f.started))
	}
	for _, w := range f.workers {
		v := Member{ID: w.ID, Job: w.JobID, Model: w.Model, Deployment: w.Deployment, JobState: string(w.job.State),
			State: "waiting", Machine: w.job.Machine, InService: w.ready, SubmittedAt: w.SubmittedAt, JobStartedAt: w.job.StartedAt,
			PrefillTPS: w.bench.prefill, DecodeTPS: maps.Clone(w.bench.decode), BenchmarkedAt: w.benchAt}
		if w.ready {
			v.ReadySince = w.readyAt
		}
		if w.conn != nil {
			v.State, v.Machine, v.Hardware, v.Via = string(w.status), w.conn.Hello.Machine, w.conn.Hello.Hardware, w.conn.Via
		}
		if w.removing {
			v.State = "removing"
		}
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].SubmittedAt.Before(out[j].SubmittedAt) })
	return out
}

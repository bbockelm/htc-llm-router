// Package sched decides which request runs next and on which worker.
//
// Interactive requests always go before batch ones. Within a class the user
// with the least recent GPU time goes first, and each user's own requests go in
// order. Requests wait here and not in the engines, so that the order can still
// change until a slot is free.
package sched

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/bbockelm/htc-llm-router/internal/config"
	"github.com/bbockelm/htc-llm-router/internal/fairshare"
	"github.com/bbockelm/htc-llm-router/internal/kvhash"
	"github.com/bbockelm/htc-llm-router/internal/perf"
)

// Class is a request's priority class.
type Class int

// The classes, most urgent first.
const (
	Interactive Class = iota
	Batch
)

// Classes lists every class, most urgent first.
var Classes = []Class{Interactive, Batch}

// MarshalText names the class in JSON.
func (c Class) MarshalText() ([]byte, error) { return []byte(c.String()), nil }

func (c Class) String() string {
	if c == Interactive {
		return "interactive"
	}
	return "batch"
}

// ParseClass is the inverse of String.
func ParseClass(s string) (Class, error) {
	switch s {
	case "interactive":
		return Interactive, nil
	case "batch":
		return Batch, nil
	}
	return 0, fmt.Errorf("unknown priority %q: want interactive or batch", s)
}

// Causes for a lease's context to end.
var (
	ErrPreempted  = errors.New("preempted by an interactive request")
	ErrWorkerLost = errors.New("worker lost")
)

// Errors from Acquire.
var (
	// ErrUnavailable means no worker runs the model and none can be started.
	ErrUnavailable = errors.New("no capacity for this model")
	// ErrTimeout means the request waited as long as it is allowed to.
	ErrTimeout = errors.New("timed out waiting for a worker")
	// ErrForbidden means every deployment of the model is restricted to
	// other callers.
	ErrForbidden = errors.New("this model is not available to you")
)

// ThrottledError refuses a request because the model is saturated.
type ThrottledError struct {
	RetryAfter time.Duration
	Reason     string
}

func (e *ThrottledError) Error() string { return e.Reason }

// Request is one client request. The caller fills in the exported fields and
// keeps the same Request across attempts.
type Request struct {
	ID   string
	User string
	// Gateway names the front end that vouched for User, if any.
	Gateway string
	// Vouched says a token or key vouched for User; an anonymous caller
	// names itself, and matches no deployment's allowed users.
	Vouched bool
	Model   string
	Class   Class
	// Prefix is the prompt's kvhash chain.
	Prefix []uint64
	// PromptTokens is an estimate. ExpectedOutput is the usual for the class.
	PromptTokens   int
	ExpectedOutput int
	// Fallbacks may answer an interactive request instead of Model once it
	// has waited FallbackAfter while Model has no ready worker, or with
	// FallbackWhenBusy while it is still waiting: the first that has a free
	// slot. With FallbackAfter 0 it may fall back at once, even from a model
	// that cannot get a worker. A request falls back at most once, and only
	// before its first attempt.
	Fallbacks        []Alternative
	FallbackAfter    time.Duration
	FallbackWhenBusy bool

	enqueued    time.Time
	cost        float64 // normalized GPU-seconds, estimated
	charged     float64
	counted     fairshare.Tokens
	preemptions int
	failures    int
	exclude     map[string]exclusion // by worker
	grant       chan *Lease
	resubmitted bool
	started     bool
	// due says the request has waited FallbackAfter.
	due          bool
	fellBackFrom string
	// access is what the request may use of Model's restricted deployments.
	access config.Access
	// closed says that no deployment of Model takes the request, which waits
	// for a fallback.
	closed bool
}

// Alternative is a model that may answer a request, with the request's
// figures for that model.
type Alternative struct {
	Model          string
	Prefix         []uint64
	PromptTokens   int
	ExpectedOutput int
}

// FellBackFrom is the model the request asked for, if another one took it.
func (r *Request) FellBackFrom() string { return r.fellBackFrom }

// exclusion is when a request failed on a worker, and how many requests the
// worker had answered by then.
type exclusion struct {
	at        time.Time
	successes int
}

// Preemptions is how often the request has been pushed off a worker.
func (r *Request) Preemptions() int { return r.preemptions }

// WorkerState says whether a worker takes requests.
type WorkerState int

// Worker states.
const (
	Ready       WorkerState = iota
	Draining                // finishing what it has
	Quarantined             // failing; to be replaced
)

func (s WorkerState) String() string {
	return [...]string{"ready", "draining", "quarantined"}[s]
}

// Worker is an engine that takes requests. The exported fields do not change
// after AddWorker.
type Worker struct {
	ID       string
	Key      perf.Key
	Machine  string
	Reliable bool
	Slots    int
	// KVBlocks is the size of the prefix cache in kvhash blocks.
	KVBlocks int
	// Transport reaches the engine.
	Transport http.RoundTripper

	// only is the bit of the worker's deployment if it is restricted.
	only      config.Access
	state     WorkerState
	inflight  map[*Lease]struct{}
	blocks    *kvhash.Set
	health    float64 // observed speed over expected, averaged
	samples   int
	failures  int // in a row
	successes int
	idleSince time.Time
	// area is the integral of len(inflight) over time, up to areaAt.
	area   float64
	areaAt time.Time
}

func (w *Worker) touch(now time.Time) {
	w.area += float64(len(w.inflight)) * now.Sub(w.areaAt).Seconds()
	w.areaAt = now
}

// Outlook is what the scaler expects of a model's capacity.
type Outlook struct {
	// Growable is whether more workers may still be added.
	Growable bool
	// Pending is how many workers have been submitted and are not ready.
	Pending int
	// Deployments has the outlook of each deployment, by name, for a model
	// with restricted ones. Growable and Pending are of them all.
	Deployments map[string]Outlook
}

// narrow is the outlook of the deployments a caller with this access may use.
func (o Outlook) narrow(m *config.Model, a config.Access) Outlook {
	if o.Deployments == nil {
		return o
	}
	var out Outlook
	for i, d := range m.Deployments {
		if x, ok := o.Deployments[d.Name]; ok && a.May(m.Only(i)) {
			out.Growable = out.Growable || x.Growable
			out.Pending += x.Pending
		}
	}
	return out
}

// Events are called with the scheduler's lock held; they must be quick and must
// not call back.
type Events struct {
	Preempted   func(model string)
	Quarantined func(worker string)
	Throttled   func(model string, c Class)
	// FellBack is a request for one model given to another. access is what
	// the request may use of from's deployments.
	FellBack func(from, to string, access config.Access)
}

// Lease is a request's right to use a worker.
type Lease struct {
	Worker *Worker
	// CachedTokens is how much of the prompt the worker's KV cache was
	// believed to hold.
	CachedTokens int
	// Waited is the time this request has spent queued.
	Waited time.Duration
	// Concurrency is the number of requests on the worker, this one included,
	// when the lease was granted.
	Concurrency int

	s          *Scheduler
	q          *queue
	req        *Request
	ctx        context.Context
	cancel     context.CancelCauseFunc
	start      time.Time
	committed  bool
	preempting bool
	released   bool
	reserved   float64 // normalized GPU-seconds not charged yet
}

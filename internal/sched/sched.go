package sched

import (
	"context"
	"maps"
	"math"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/bbockelm/htc-llm-router/internal/config"
	"github.com/bbockelm/htc-llm-router/internal/fairshare"
	"github.com/bbockelm/htc-llm-router/internal/kvhash"
	"github.com/bbockelm/htc-llm-router/internal/perf"
)

const (
	// tokensPerBlock converts kvhash blocks to tokens.
	tokensPerBlock = 256
	// rateTau is the averaging time of the arrival rate, in seconds.
	rateTau = 120.0
	// unhealthyAfter failures in a row a worker is taken out of service.
	unhealthyAfter = 3
	// retryDelay is how long a request stays away from a worker it failed
	// on, unless the worker answers something else first.
	retryDelay  = 5 * time.Second
	healthAlpha = 0.2
)

// Scheduler is safe for concurrent use.
type Scheduler struct {
	mu      sync.Mutex
	cfg     config.Queue
	book    *perf.Book
	outlook func(model string) Outlook
	events  Events
	models  map[string]*queue
	workers map[string]*Worker
	// due are the requests that may fall back now.
	due map[*Request]struct{}
}

// queue is one model. Models share nothing, fairshare included.
type queue struct {
	name    string
	model   *config.Model
	waiting map[Class]map[string][]*Request // per user, oldest first
	workers map[string]*Worker
	rate    map[Class]*rate
	// rates split rate by the callers' access.
	rates  map[config.Access]map[Class]*rate
	ledger *fairshare.Ledger
	// meters compare users of one class with a fair division of that class.
	meters map[Class]*fairshare.Meter
	// pending is each user's reserved, uncharged GPU-seconds.
	pending map[string]float64
	// count is the number of queued requests per user, and total of all.
	count map[string]int
	total int
	// waits sums up the time users' requests were queued.
	waits map[string]map[Class]*waits
	// load is integrated up to loadAt.
	load   Load
	loadAt time.Time
}

type waits struct {
	seconds float64
	n       uint64
}

// Load says how busy a model has been since the router started.
type Load struct {
	// SlotSeconds is the integral of the slots in service, and Busy of those
	// taken.
	SlotSeconds float64
	Busy        map[Class]float64
	// Waiting is the time during which a request of the class was queued.
	Waiting map[Class]float64
}

// touch brings the load up to date. It comes before any change to the queue or
// the workers.
func (q *queue) touch(now time.Time) {
	dt := now.Sub(q.loadAt).Seconds()
	if dt <= 0 {
		return
	}
	q.loadAt = now
	for _, w := range q.workers {
		n := len(w.inflight)
		if w.state == Ready {
			n = w.Slots
		}
		q.load.SlotSeconds += dt * float64(n)
		for l := range w.inflight {
			q.load.Busy[l.req.Class] += dt
		}
	}
	for _, c := range Classes {
		if len(q.waiting[c]) > 0 {
			q.load.Waiting[c] += dt
		}
	}
}

// backlog is the cost of each user's unfinished requests of a class.
func (q *queue) backlog(c Class) map[string]float64 {
	out := map[string]float64{}
	for u, rs := range q.waiting[c] {
		out[u] += totalCost(rs)
	}
	for _, w := range q.workers {
		for l := range w.inflight {
			if l.req.Class == c {
				out[l.req.User] += l.reserved
			}
		}
	}
	return out
}

// rate is an exponentially averaged rate.
type rate struct {
	v  float64
	at time.Time
}

func (r *rate) add(x float64, now time.Time) {
	r.v = r.get(now) + x/rateTau
	r.at = now
}

func (r *rate) get(now time.Time) float64 {
	if r.at.IsZero() {
		return 0
	}
	return r.v * math.Exp(-now.Sub(r.at).Seconds()/rateTau)
}

// New returns a scheduler for these models, which needs a ledger for each. outlook reports on capacity that is
// not ready yet; it is called without the scheduler's lock.
func New(models []*config.Model, cfg config.Queue, book *perf.Book, ledgers fairshare.Ledgers, outlook func(string) Outlook, ev Events) *Scheduler {
	s := &Scheduler{
		cfg: cfg, book: book, outlook: outlook, events: ev,
		models:  map[string]*queue{},
		workers: map[string]*Worker{},
		due:     map[*Request]struct{}{},
	}
	for _, m := range models {
		q := &queue{name: m.Name, model: m, waiting: map[Class]map[string][]*Request{}, workers: map[string]*Worker{}, rate: map[Class]*rate{},
			rates:  map[config.Access]map[Class]*rate{},
			ledger: ledgers[m.Name], meters: map[Class]*fairshare.Meter{},
			pending: map[string]float64{}, count: map[string]int{}, waits: map[string]map[Class]*waits{},
			load: Load{Busy: map[Class]float64{}, Waiting: map[Class]float64{}}, loadAt: time.Now()}
		for _, c := range Classes {
			q.waiting[c] = map[string][]*Request{}
			q.rate[c] = &rate{}
			q.meters[c] = fairshare.NewMeter(ledgers[m.Name])
		}
		s.models[m.Name] = q
	}
	return s
}

func (s *Scheduler) limits(c Class) config.ClassLimits {
	if c == Interactive {
		return s.cfg.Interactive
	}
	return s.cfg.Batch
}

// Acquire waits for a worker. A request that comes back after losing one keeps
// its place in line and is not refused for load.
func (s *Scheduler) Acquire(ctx context.Context, r *Request) (*Lease, error) {
	out := s.outlook(r.Model)
	// The outlook of the fallbacks of a request that may fall back at once.
	var fbOut map[string]Outlook
	if r.Class == Interactive && !r.started && r.FallbackAfter <= 0 && len(r.Fallbacks) > 0 {
		fbOut = make(map[string]Outlook, len(r.Fallbacks))
		for _, a := range r.Fallbacks {
			fbOut[a.Model] = s.outlook(a.Model)
		}
	}
	now := time.Now()

	s.mu.Lock()
	q := s.models[r.Model]
	if q == nil {
		s.mu.Unlock()
		return nil, ErrUnavailable
	}
	q.touch(now)
	if !r.resubmitted {
		r.access = q.model.Access(r.User, r.Gateway, r.Vouched)
		r.closed = !q.model.Serves(r.access)
	}
	if r.closed && s.refuge(r) == nil {
		s.mu.Unlock()
		return nil, ErrForbidden
	}
	out = out.narrow(q.model, r.access)
	// A request that may fall back at once to a model that has or can get
	// a worker for it waits for that instead.
	atOnce := fbOut != nil && s.answerable(r, fbOut)
	if !r.closed && !atOnce && q.usable(r) == 0 && out.Pending == 0 && !out.Growable {
		s.mu.Unlock()
		return nil, ErrUnavailable
	}
	if !r.resubmitted {
		r.cost = s.book.Cost(r.Model, s.uncached(q, r), r.ExpectedOutput)
		if err := s.admit(q, r, out, atOnce); err != nil {
			if s.events.Throttled != nil {
				s.events.Throttled(r.Model, r.Class)
			}
			s.mu.Unlock()
			return nil, err
		}
		r.enqueued = now
		r.resubmitted = true
		r.exclude = map[string]exclusion{}
		q.arrive(r, now)
	}
	r.grant = make(chan *Lease, 1)
	q.enqueue(r)
	mayFallBack := r.Class == Interactive && len(r.Fallbacks) > 0 && !r.started
	if r.closed || (mayFallBack && r.FallbackAfter <= 0) {
		// The model can never take it, or the request need not wait: it may
		// fall back at once.
		r.due, mayFallBack = true, false
		s.due[r] = struct{}{}
	}
	s.dispatch(q, now)
	s.mu.Unlock()

	var timeout <-chan time.Time
	if d := s.limits(r.Class).Timeout.D(); d > 0 {
		t := time.NewTimer(time.Until(r.enqueued.Add(d)))
		defer t.Stop()
		timeout = t.C
	}
	// A worker the request failed on may take it again later.
	var retry <-chan time.Time
	if len(r.exclude) > 0 {
		t := time.NewTicker(retryDelay)
		defer t.Stop()
		retry = t.C
	}
	var fallback <-chan time.Time
	if mayFallBack {
		t := time.NewTimer(time.Until(r.enqueued.Add(r.FallbackAfter)))
		defer t.Stop()
		fallback = t.C
	}
	err := ErrTimeout
wait:
	for {
		select {
		case l := <-r.grant:
			return l, nil
		case <-ctx.Done():
			err = context.Cause(ctx)
			break wait
		case <-timeout:
			break wait
		case <-retry:
			s.mu.Lock()
			s.dispatch(q, time.Now())
			s.mu.Unlock()
		case <-fallback:
			fallback = nil
			s.mu.Lock()
			if q.queued(r) {
				r.due = true
				s.due[r] = struct{}{}
				s.fallBack(r, time.Now())
			}
			s.mu.Unlock()
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.due, r)
	q.touch(time.Now())
	select {
	case l := <-r.grant: // granted while giving up
		if ctx.Err() == nil {
			return l, nil
		}
		s.release(l, time.Now())
	default:
		q.dequeue(r)
	}
	return nil, err
}

// mayUse reports whether a request may go to a worker: one of an open
// deployment, or of a restricted one that allows the request's caller.
func (r *Request) mayUse(w *Worker) bool { return r.access.May(w.only) }

// answerable reports whether one of the request's fallbacks serves its
// caller and has a ready worker the caller may use, or can get one. outlooks
// are the fallbacks' outlooks.
func (s *Scheduler) answerable(r *Request, outlooks map[string]Outlook) bool {
	for _, a := range r.Fallbacks {
		to := s.models[a.Model]
		if to == nil {
			continue
		}
		access := to.model.Access(r.User, r.Gateway, r.Vouched)
		if !to.model.Serves(access) {
			continue
		}
		for _, w := range to.workers {
			if w.state == Ready && access.May(w.only) {
				return true
			}
		}
		if o := outlooks[a.Model].narrow(to.model, access); o.Pending > 0 || o.Growable {
			return true
		}
	}
	return false
}

// ready reports whether the model has a ready worker the request may use.
func (q *queue) ready(r *Request) bool {
	for _, w := range q.workers {
		if w.state == Ready && r.mayUse(w) {
			return true
		}
	}
	return false
}

// usable counts the workers a request may use.
func (q *queue) usable(r *Request) int {
	n := 0
	for _, w := range q.workers {
		if r.mayUse(w) {
			n++
		}
	}
	return n
}

// arrive counts a request in the arrival rates. One the model cannot take is
// no demand for it.
func (q *queue) arrive(r *Request, now time.Time) {
	q.rate[r.Class].add(r.cost, now)
	if r.closed {
		return
	}
	rs := q.rates[r.access]
	if rs == nil {
		rs = map[Class]*rate{Interactive: {}, Batch: {}}
		q.rates[r.access] = rs
	}
	rs[r.Class].add(r.cost, now)
}

func (q *queue) enqueue(r *Request) {
	l := q.waiting[r.Class][r.User]
	i := sort.Search(len(l), func(i int) bool { return l[i].enqueued.After(r.enqueued) })
	q.waiting[r.Class][r.User] = slices.Insert(l, i, r)
	q.count[r.User]++
	q.total++
}

func (q *queue) queued(r *Request) bool {
	return slices.Contains(q.waiting[r.Class][r.User], r)
}

func (q *queue) dequeue(r *Request) {
	l := q.waiting[r.Class][r.User]
	i := slices.Index(l, r)
	if i < 0 {
		return
	}
	if l = slices.Delete(l, i, i+1); len(l) == 0 {
		delete(q.waiting[r.Class], r.User)
	} else {
		q.waiting[r.Class][r.User] = l
	}
	q.total--
	if q.count[r.User]--; q.count[r.User] == 0 {
		delete(q.count, r.User)
	}
}

// uncached estimates the prompt tokens no worker has in its KV cache.
func (s *Scheduler) uncached(q *queue, r *Request) int {
	best := 0
	for _, w := range q.workers {
		if r.mayUse(w) {
			best = max(best, w.blocks.Match(r.Prefix))
		}
	}
	return max(r.PromptTokens-best*tokensPerBlock, 1)
}

// admit refuses a request that would wait too long at a model that cannot get
// more workers. The wait is the user's own: under fairshare, others are served
// ahead of this request only up to the amount this user has queued. So the users
// with the most queued are slowed down first. A request that falls back at
// once from a model with no ready worker for it does not wait there.
func (s *Scheduler) admit(q *queue, r *Request, out Outlook, atOnce bool) error {
	lim := s.limits(r.Class)
	mine := len(q.waiting[r.Class][r.User])
	wait := s.predictWait(q, r)
	if mine >= lim.MaxQueued {
		return &ThrottledError{RetryAfter: retryAfter(wait, 0), Reason: "too many requests waiting for this user"}
	}
	if out.Growable || q.usable(r) == 0 || (atOnce && !q.ready(r)) {
		return nil
	}
	if wait > lim.MaxWait.D() {
		return &ThrottledError{RetryAfter: retryAfter(wait, lim.MaxWait.D()), Reason: "the model is at capacity"}
	}
	return nil
}

func retryAfter(wait, allowed time.Duration) time.Duration {
	return min(max(wait-allowed, time.Second), 10*time.Minute).Round(time.Second)
}

func (s *Scheduler) predictWait(q *queue, r *Request) time.Duration {
	capacity := 0.0
	free := false
	for _, w := range q.workers {
		if w.state != Ready || !r.mayUse(w) {
			continue
		}
		capacity += s.speed(w)
		free = free || s.freeSlots(w, r.Class) > 0
	}
	if capacity <= 0 {
		return 10 * time.Minute
	}
	ahead := 0.0
	if r.Class == Batch {
		for _, rs := range q.waiting[Interactive] {
			ahead += totalCost(rs)
		}
	}
	mine := totalCost(q.waiting[r.Class][r.User])
	wr := q.ledger.Weight(r.User)
	for u, rs := range q.waiting[r.Class] {
		if u != r.User {
			ahead += min(totalCost(rs), (mine+r.cost)*q.ledger.Weight(u)/wr)
		}
	}
	ahead += mine
	if ahead == 0 && free {
		return 0
	}
	for _, w := range q.workers {
		if !r.mayUse(w) {
			continue
		}
		for l := range w.inflight {
			// Interactive requests do not wait for batch to finish.
			if l.req.Class <= r.Class {
				ahead += l.reserved / float64(max(w.Slots, 1))
			}
		}
	}
	return time.Duration(ahead / capacity * float64(time.Second))
}

func totalCost(rs []*Request) float64 {
	t := 0.0
	for _, r := range rs {
		t += r.cost
	}
	return t
}

func (s *Scheduler) speed(w *Worker) float64 {
	return s.book.Speed(w.Key) * min(max(w.health, 0.05), 1)
}

// freeSlots is how many more requests of class c the worker may take.
func (s *Scheduler) freeSlots(w *Worker, c Class) int {
	if w.state != Ready {
		return 0
	}
	n := w.Slots - len(w.inflight)
	if c == Batch {
		// A worker with one slot cannot keep one back; preemption covers it.
		n -= min(*s.cfg.InteractiveReserve, w.Slots-1)
	}
	return n
}

func (s *Scheduler) dispatch(q *queue, now time.Time) {
	for _, c := range Classes {
		for s.dispatchOne(q, c, now) {
		}
	}
	s.preempt(q, now)
	s.fallBacks(q, now)
}

// fallBacks looks again at the requests that may fall back, after a change to
// q: the model they asked for, or one they may fall back to. The oldest go
// first.
func (s *Scheduler) fallBacks(q *queue, now time.Time) {
	if len(s.due) == 0 {
		return
	}
	var rs []*Request
	for r := range s.due {
		if r.Model == q.name || slices.ContainsFunc(r.Fallbacks, func(a Alternative) bool { return a.Model == q.name }) {
			rs = append(rs, r)
		}
	}
	sort.Slice(rs, func(i, j int) bool {
		if !rs[i].enqueued.Equal(rs[j].enqueued) {
			return rs[i].enqueued.Before(rs[j].enqueued)
		}
		return rs[i].ID < rs[j].ID
	})
	for _, r := range rs {
		s.fallBack(r, now)
	}
}

// fallBack gives a waiting request to the first of its fallbacks with a free
// slot it may use, if the model it asked for has no ready worker it may use. A
// model whose workers are all busy is only a queue to wait in.
func (s *Scheduler) fallBack(r *Request, now time.Time) {
	from := s.models[r.Model]
	if !r.due || from == nil || !from.queued(r) || (!r.FallbackWhenBusy && from.ready(r)) {
		return
	}
	for _, a := range r.Fallbacks {
		to := s.models[a.Model]
		if to == nil {
			continue
		}
		access := to.model.Access(r.User, r.Gateway, r.Vouched)
		var open []*Worker
		for _, w := range to.workers {
			if s.freeSlots(w, r.Class) > 0 && !r.avoids(w, now) && access.May(w.only) {
				open = append(open, w)
			}
		}
		if len(open) == 0 {
			continue
		}
		from.touch(now)
		from.dequeue(r)
		to.touch(now)
		fromAccess, closed := r.access, r.closed
		r.fellBackFrom, r.Fallbacks = r.Model, nil
		r.Model, r.Prefix, r.PromptTokens, r.ExpectedOutput = a.Model, a.Prefix, a.PromptTokens, a.ExpectedOutput
		r.access, r.closed = access, false
		r.cost = s.book.Cost(r.Model, s.uncached(to, r), r.ExpectedOutput)
		to.arrive(r, now)
		w, cached := s.place(r, open, now)
		s.start(to, r, w, cached, now)
		// Its callers cannot use the model they asked for, so they do not
		// want it.
		if s.events.FellBack != nil && !closed {
			s.events.FellBack(r.fellBackFrom, r.Model, fromAccess)
		}
		return
	}
}

// stranded reports whether a request waits for a fallback because its model
// has no ready worker it may use: it is due and still queued there.
func (s *Scheduler) stranded(r *Request) bool {
	from := s.models[r.Model]
	return r.due && from != nil && from.queued(r) && !from.ready(r)
}

// refuge is the first of a request's fallbacks that may take it, for a
// request whose own model cannot; nil if there is none.
func (s *Scheduler) refuge(r *Request) *Alternative {
	if r.Class != Interactive || r.started {
		return nil
	}
	for i, a := range r.Fallbacks {
		if to := s.models[a.Model]; to != nil && to.model.Serves(to.model.Access(r.User, r.Gateway, r.Vouched)) {
			return &r.Fallbacks[i]
		}
	}
	return nil
}

func (s *Scheduler) dispatchOne(q *queue, c Class, now time.Time) bool {
	if len(q.waiting[c]) == 0 {
		return false
	}
	var open []*Worker
	for _, w := range q.workers {
		if s.freeSlots(w, c) > 0 {
			open = append(open, w)
		}
	}
	if len(open) == 0 {
		return false
	}
	type cand struct {
		user string
		prio float64
		head time.Time
	}
	users := make([]cand, 0, len(q.waiting[c]))
	for u, rs := range q.waiting[c] {
		users = append(users, cand{u, q.ledger.Priority(u, q.pending[u], now), rs[0].enqueued})
	}
	sort.Slice(users, func(i, j int) bool {
		a, b := users[i], users[j]
		if a.prio != b.prio {
			return a.prio < b.prio
		}
		if !a.head.Equal(b.head) {
			return a.head.Before(b.head)
		}
		return a.user < b.user
	})
	for _, u := range users {
		for _, r := range q.waiting[c][u.user] {
			if w, cached := s.place(r, open, now); w != nil {
				q.dequeue(r)
				s.start(q, r, w, cached, now)
				return true
			}
		}
	}
	return false
}

// avoids reports whether the request should stay away from a worker it
// failed on: until the worker has answered something else, or for retryDelay.
func (r *Request) avoids(w *Worker, now time.Time) bool {
	x, ok := r.exclude[w.ID]
	return ok && w.successes == x.successes && now.Sub(x.at) < retryDelay
}

// place picks, of the workers the request may use, the one that should
// finish it soonest.
func (s *Scheduler) place(r *Request, open []*Worker, now time.Time) (best *Worker, cached int) {
	bestScore := math.Inf(1)
	for _, w := range open {
		if r.avoids(w, now) || !r.mayUse(w) {
			continue
		}
		hit := min(w.blocks.Match(r.Prefix)*tokensPerBlock, r.PromptTokens)
		p := s.book.Get(w.Key)
		score := 0.0
		if p.PrefillTPS > 0 {
			score += float64(r.PromptTokens-hit) / p.PrefillTPS
		}
		if d := p.DecodeAt(len(w.inflight) + 1); d > 0 {
			score += float64(r.ExpectedOutput) / d
		}
		score /= min(max(w.health, 0.05), 1)
		if !w.Reliable {
			// A stream that breaks is worse than one that is a little slower,
			// and a request that has failed already should not fail again.
			if r.Class == Interactive {
				score *= 1.25
			}
			score *= 1 + 0.5*float64(r.failures)
		}
		if score < bestScore || (score == bestScore && best != nil && w.ID < best.ID) {
			best, bestScore, cached = w, score, hit
		}
	}
	return best, cached
}

func (s *Scheduler) start(q *queue, r *Request, w *Worker, cached int, now time.Time) {
	delete(s.due, r)
	w.touch(now)
	l := &Lease{
		Worker: w, CachedTokens: cached, Waited: now.Sub(r.enqueued),
		s: s, q: q, req: r, start: now,
		reserved: max(r.cost-r.charged, 0),
	}
	l.ctx, l.cancel = context.WithCancelCause(context.Background())
	w.inflight[l] = struct{}{}
	l.Concurrency = len(w.inflight)
	w.blocks.Add(r.Prefix)
	q.pending[r.User] += l.reserved
	if !r.started {
		r.started = true
		if q.waits[r.User] == nil {
			q.waits[r.User] = map[Class]*waits{}
		}
		ws := q.waits[r.User][r.Class]
		if ws == nil {
			ws = &waits{}
			q.waits[r.User][r.Class] = ws
		}
		ws.seconds += l.Waited.Seconds()
		ws.n++
	}
	r.grant <- l
}

// preempt pushes batch requests off when interactive ones have nowhere to go.
// Each waiting interactive request frees at most one slot, on a worker it may
// use: a request already being made room for counts, then the youngest batch
// requests go. Of the waiting requests that may use a worker, the one that may
// use the fewest is matched first.
func (s *Scheduler) preempt(q *queue, now time.Time) {
	var heads []*Request
	for _, rs := range q.waiting[Interactive] {
		heads = append(heads, rs...)
	}
	if len(heads) == 0 {
		return
	}
	var ready []*Worker
	var victims, preempting []*Lease
	for _, w := range q.workers {
		if w.state != Ready {
			continue
		}
		ready = append(ready, w)
		for l := range w.inflight {
			switch {
			case l.preempting:
				preempting = append(preempting, l)
			case l.req.Class == Batch && !l.committed && l.req.preemptions < *s.cfg.MaxPreemptions:
				victims = append(victims, l)
			}
		}
	}
	if len(victims) == 0 {
		return
	}
	fits := func(r *Request, w *Worker) bool { return r.mayUse(w) && !r.avoids(w, now) }
	choice := make(map[*Request]int, len(heads))
	for _, r := range heads {
		for _, w := range ready {
			if fits(r, w) {
				choice[r]++
			}
		}
	}
	matched := map[*Request]bool{}
	// match takes the unmatched request that may use w and may use the fewest
	// workers, and reports whether there was one.
	match := func(w *Worker) bool {
		var best *Request
		for _, r := range heads {
			if !matched[r] && fits(r, w) && (best == nil || choice[r] < choice[best]) {
				best = r
			}
		}
		if best != nil {
			matched[best] = true
		}
		return best != nil
	}
	for _, l := range preempting {
		match(l.Worker)
	}
	// The youngest has the least to lose.
	sort.Slice(victims, func(i, j int) bool { return victims[i].start.After(victims[j].start) })
	for _, l := range victims {
		if !match(l.Worker) {
			continue
		}
		l.preempting = true
		l.req.preemptions++
		l.cancel(ErrPreempted)
		if s.events.Preempted != nil {
			s.events.Preempted(l.req.Model)
		}
	}
}

// AddWorker puts a worker into service.
func (s *Scheduler) AddWorker(w *Worker) {
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	q := s.models[w.Key.Model]
	if q == nil {
		return
	}
	q.touch(now)
	w.only = q.model.OnlyFor(w.Key.Deployment)
	w.state = Ready
	w.inflight = map[*Lease]struct{}{}
	w.blocks = kvhash.NewSet(w.KVBlocks)
	w.health = 1
	w.idleSince, w.areaAt = now, now
	s.workers[w.ID] = w
	q.workers[w.ID] = w
	s.dispatch(q, now)
}

// Drain stops sending requests to a worker.
func (s *Scheduler) Drain(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if w := s.workers[id]; w != nil && w.state == Ready {
		now := time.Now()
		q := s.models[w.Key.Model]
		q.touch(now)
		w.state = Draining
		s.fallBacks(q, now)
	}
}

// Resume puts a draining or quarantined worker back into service, with its
// failures forgiven.
func (s *Scheduler) Resume(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if w := s.workers[id]; w != nil && w.state != Ready {
		now := time.Now()
		q := s.models[w.Key.Model]
		q.touch(now)
		w.state, w.failures = Ready, 0
		s.dispatch(q, now)
	}
}

// RemoveWorker takes out a worker that is gone. Its requests are told so
// through their leases.
func (s *Scheduler) RemoveWorker(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	w := s.workers[id]
	if w == nil {
		return
	}
	now := time.Now()
	q := s.models[w.Key.Model]
	q.touch(now)
	w.state = Draining
	delete(s.workers, id)
	delete(q.workers, id)
	for l := range w.inflight {
		l.cancel(ErrWorkerLost)
	}
	s.fallBacks(q, now)
}

// Context ends when the lease is taken away; context.Cause says why.
func (l *Lease) Context() context.Context { return l.ctx }

// Commit makes the lease safe from preemption, because output has reached the
// client. It returns false if it has been preempted already.
func (l *Lease) Commit() bool {
	l.s.mu.Lock()
	defer l.s.mu.Unlock()
	if l.preempting {
		return false
	}
	l.committed = true
	return true
}

// Area is the integral of the worker's concurrency over time. The difference
// between two readings over the time between them is the average concurrency.
func (l *Lease) Area() (float64, time.Time) {
	now := time.Now()
	l.s.mu.Lock()
	defer l.s.mu.Unlock()
	l.Worker.touch(now)
	return l.Worker.area, now
}

// Charge brings the request's token counts up to these, and its total charge
// up to their cost; prompt includes cached, which costs nothing. Tokens that
// were counted and charged on an earlier attempt are not again.
func (l *Lease) Charge(prompt, cached, output int) {
	l.s.mu.Lock()
	defer l.s.mu.Unlock()
	now := time.Now()
	q := l.q
	n := &l.req.counted
	more := fairshare.Tokens{Prompt: max(int64(prompt)-n.Prompt, 0), Cached: max(int64(cached)-n.Cached, 0), Output: max(int64(output)-n.Output, 0)}
	n.Prompt, n.Cached, n.Output = n.Prompt+more.Prompt, n.Cached+more.Cached, n.Output+more.Output
	q.ledger.Count(l.req.User, more, now)

	total := l.s.book.Cost(l.req.Model, max(prompt-cached, 0), output)
	d := total - l.req.charged
	if d <= 0 {
		return
	}
	l.req.charged = total
	q.ledger.Charge(l.req.User, d, now)
	if !l.released {
		r := min(d, l.reserved)
		l.reserved -= r
		q.unreserve(l.req.User, r)
	}
	c := l.req.Class
	q.meters[c].Add(l.req.User, d, now, func() map[string]float64 { return q.backlog(c) })
}

func (q *queue) unreserve(user string, d float64) {
	if q.pending[user] -= d; q.pending[user] < 1e-9 {
		delete(q.pending, user)
	}
}

// Outcome is how an attempt ended, as far as the worker is concerned.
type Outcome int

// Outcomes.
const (
	// Neutral says nothing about the worker: the client left, or the request
	// was preempted.
	Neutral Outcome = iota
	Succeeded
	// Failed counts against the worker, and the request avoids it.
	Failed
)

// Release gives the slot back.
func (l *Lease) Release(o Outcome) {
	now := time.Now()
	s := l.s
	s.mu.Lock()
	defer s.mu.Unlock()
	w := l.Worker
	l.q.touch(now)
	switch o {
	case Succeeded:
		w.failures = 0
		w.successes++
	case Failed:
		l.req.failures++
		l.req.exclude[w.ID] = exclusion{now, w.successes}
		if w.failures++; w.failures >= unhealthyAfter && w.state == Ready {
			w.state = Quarantined
			if s.events.Quarantined != nil {
				s.events.Quarantined(w.ID)
			}
		}
	}
	s.release(l, now)
}

func (s *Scheduler) release(l *Lease, now time.Time) {
	if l.released {
		return
	}
	l.released = true
	l.cancel(nil)
	w := l.Worker
	w.touch(now)
	delete(w.inflight, l)
	if len(w.inflight) == 0 {
		w.idleSince = now
	}
	l.q.unreserve(l.req.User, l.reserved)
	l.reserved = 0
	s.dispatch(l.q, now)
}

// ObserveSpeed folds one comparison of a worker with its profile into its
// health: 1 is as fast as expected.
func (s *Scheduler) ObserveSpeed(worker string, ratio float64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	w := s.workers[worker]
	if w == nil || ratio <= 0 {
		return
	}
	w.samples++
	w.health = math.Exp((1-healthAlpha)*math.Log(w.health) + healthAlpha*math.Log(min(max(ratio, 0.01), 4)))
}

// WorkerStat describes a worker.
type WorkerStat struct {
	ID        string    `json:"id"`
	Key       perf.Key  `json:"profile"`
	Machine   string    `json:"machine"`
	Reliable  bool      `json:"reliable"`
	State     string    `json:"state"`
	Slots     int       `json:"slots"`
	Inflight  int       `json:"inflight"`
	Speed     float64   `json:"speed"`
	Health    float64   `json:"health"`
	Samples   int       `json:"health_samples"`
	KVBlocks  int       `json:"kv_blocks"`
	IdleSince time.Time `json:"idle_since,omitzero"`
}

// Stats describes a model's load, in normalized GPU-seconds.
type Stats struct {
	Workers []WorkerStat
	// Queued counts waiting requests, and QueuedWork what they will cost.
	Queued     map[Class]int
	QueuedWork map[Class]float64
	// Rate is the work arriving per second.
	Rate map[Class]float64
	// Oldest is how long the longest-waiting request has waited.
	Oldest map[Class]time.Duration
	// QueuedUsers counts the users with waiting requests.
	QueuedUsers map[Class]int
	Load        Load
	Users       []UserStat
	// Demand splits the queue, the arrivals and the running requests by the
	// callers' access to the model's restricted deployments.
	Demand map[config.Access]*Demand
}

// Demand is the part of a model's load that comes from callers with the same
// access.
type Demand struct {
	Queued     map[Class]int
	QueuedWork map[Class]float64
	Rate       map[Class]float64
	Running    int
}

// UserStat is one user's part in a model.
type UserStat struct {
	fairshare.Entry
	Queued  int `json:"queued"`
	Running int `json:"running"`
	// Classes has an entry for each class the user has used.
	Classes map[Class]ClassStat `json:"classes"`
}

// ClassStat is one user's part in one class of a model.
type ClassStat struct {
	// The comparison is with other users of the same class: interactive
	// requests going first is not counted as unfair.
	fairshare.MeterReading
	// Waited is the time the requests that have started spent queued, and
	// Started their number.
	Waited  float64 `json:"queued_seconds"`
	Started uint64  `json:"started"`
}

// Stats returns a model's load.
func (s *Scheduler) Stats(model string) Stats {
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	st := Stats{Queued: map[Class]int{}, QueuedWork: map[Class]float64{}, Rate: map[Class]float64{}, Oldest: map[Class]time.Duration{}, QueuedUsers: map[Class]int{},
		Demand: map[config.Access]*Demand{}}
	q := s.models[model]
	if q == nil {
		return st
	}
	demand := func(a config.Access) *Demand {
		d := st.Demand[a]
		if d == nil {
			d = &Demand{Queued: map[Class]int{}, QueuedWork: map[Class]float64{}, Rate: map[Class]float64{}}
			st.Demand[a] = d
		}
		return d
	}
	for a, rs := range q.rates {
		for c, r := range rs {
			demand(a).Rate[c] = r.get(now)
		}
	}
	for _, c := range Classes {
		st.Queued[c], st.QueuedWork[c], st.Oldest[c] = 0, 0, 0
		st.Rate[c] = q.rate[c].get(now)
		st.QueuedUsers[c] = len(q.waiting[c])
		for _, rs := range q.waiting[c] {
			st.Queued[c] += len(rs)
			st.QueuedWork[c] += totalCost(rs)
			st.Oldest[c] = max(st.Oldest[c], now.Sub(rs[0].enqueued))
			for _, r := range rs {
				if !r.closed {
					// The work of one that waits for a fallback is the
					// fallback's; it still counts as wanting this model.
					d := demand(r.access)
					d.Queued[c]++
					if !s.stranded(r) || s.refuge(r) == nil {
						d.QueuedWork[c] += r.cost
					}
				}
			}
		}
	}
	// A stranded request, whose own model cannot take it or has no ready
	// worker for it, is demand for its first fallback that serves its caller.
	for r := range s.due {
		if a := s.refuge(r); a != nil && a.Model == model && s.stranded(r) {
			d := demand(q.model.Access(r.User, r.Gateway, r.Vouched))
			d.Queued[r.Class]++
			d.QueuedWork[r.Class] += s.book.Cost(model, a.PromptTokens, a.ExpectedOutput)
		}
	}
	for _, w := range q.workers {
		for l := range w.inflight {
			demand(l.req.access).Running++
		}
		ws := WorkerStat{ID: w.ID, Key: w.Key, Machine: w.Machine, Reliable: w.Reliable, State: w.state.String(),
			Slots: w.Slots, Inflight: len(w.inflight), Speed: s.speed(w), Health: w.health, Samples: w.samples, KVBlocks: w.blocks.Len()}
		if len(w.inflight) == 0 {
			ws.IdleSince = w.idleSince
		}
		st.Workers = append(st.Workers, ws)
	}
	sort.Slice(st.Workers, func(i, j int) bool { return st.Workers[i].ID < st.Workers[j].ID })
	q.touch(now)
	st.Load = Load{SlotSeconds: q.load.SlotSeconds, Busy: maps.Clone(q.load.Busy), Waiting: maps.Clone(q.load.Waiting)}
	st.Users = q.users(now)
	return st
}

// users describes everybody who has used the model lately, the heaviest first.
func (q *queue) users(now time.Time) []UserStat {
	for _, c := range Classes {
		q.meters[c].Settle(now, q.backlog(c))
	}
	running := map[string]int{}
	for _, w := range q.workers {
		for l := range w.inflight {
			running[l.req.User]++
		}
	}
	var out []UserStat
	seen := map[string]bool{}
	add := func(e fairshare.Entry) {
		seen[e.User] = true
		u := UserStat{Entry: e, Queued: q.count[e.User], Running: running[e.User], Classes: map[Class]ClassStat{}}
		for _, c := range Classes {
			cs := ClassStat{MeterReading: q.meters[c].Read(e.User)}
			if ws := q.waits[e.User][c]; ws != nil {
				cs.Waited, cs.Started = ws.seconds, ws.n
			}
			if cs != (ClassStat{}) {
				u.Classes[c] = cs
			}
		}
		out = append(out, u)
	}
	for _, e := range q.ledger.Snapshot(now) {
		add(e)
	}
	for _, c := range Classes {
		for _, u := range q.meters[c].Users() {
			if !seen[u] {
				add(fairshare.Entry{User: u, At: now, Weight: q.ledger.Weight(u)})
			}
		}
	}
	for u := range q.waits {
		if !seen[u] {
			delete(q.waits, u)
		}
	}
	return out
}

package stats

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bbockelm/htc-llm-router/internal/fleet"
	"github.com/bbockelm/htc-llm-router/internal/sched"
)

// Anyone may wait for a model under /public/api/models/: as a stream of its
// states, or by a request that returns once it is ready. Both read one shared
// reading of the router, refreshed every publicEvery while anyone waits.

const (
	// triggerGrace is how long a model may stop being triggered before a
	// wait that needs it to be gives up: long enough for the scaler to
	// replace a job that left.
	triggerGrace = 30 * time.Second
	// rebuildGap is the least time between two readings of the router.
	rebuildGap = 250 * time.Millisecond
	// writeLimit bounds one write to a waiter.
	writeLimit = 30 * time.Second
)

// Wait outcomes.
const (
	outcomeReady        = "ready"
	outcomeFallback     = "fallback"
	outcomeNotTriggered = "not_triggered"
	outcomeTriggerEnded = "trigger_ended"
	outcomeTimeout      = "timeout"
)

// Availability is what someone waiting for a model learns of it.
type Availability struct {
	Model string `json:"model"`
	// State is ready, starting, asleep or unavailable, as on the public page.
	State string `json:"state"`
	// Triggered says a model with no copy ready has one on its way, or will
	// have at the scaler's next step, among the copies State counts.
	Triggered      bool `json:"triggered"`
	CopiesReady    int  `json:"copies_ready"`
	CopiesStarting int  `json:"copies_starting"`
	// StartsIn and WaitingForGPU are as on the public page, in whole seconds.
	StartsIn      *float64 `json:"starts_in_seconds"`
	WaitingForGPU bool     `json:"waiting_for_gpu"`
	// Fallback is nil for a model that names no fallbacks.
	Fallback *PublicFallback `json:"fallback"`
}

// PublicFallback is what a model's fallbacks offer an interactive request.
type PublicFallback struct {
	// After is how long a request waits before it may fall back.
	After    float64 `json:"after_seconds"`
	WhenBusy bool    `json:"when_busy"`
	// Ready names the fallbacks with a copy ready on an open deployment, in
	// order of preference.
	Ready []string `json:"ready"`
	// Active says a request sent now would fall back after After: some
	// fallback is ready and the model has no copy ready or, with WhenBusy,
	// no free slot.
	Active bool `json:"active"`
}

// WaitResult answers a wait.
type WaitResult struct {
	// Outcome is ready, fallback, not_triggered, trigger_ended or timeout.
	Outcome string `json:"outcome"`
	// Serving is the model that would answer: the one waited for, or with
	// the outcome fallback the first of its ready fallbacks.
	Serving string `json:"serving,omitempty"`
	Availability
}

// watcher holds the latest availability of every model and wakes waiters
// when it changes.
type watcher struct {
	build sync.Mutex // one reading at a time

	mu      sync.Mutex
	at      time.Time // of the reading in snap
	snap    map[string]*Availability
	changed chan struct{} // closed when snap changes
	open    int           // waiters
}

// availability reads every model's availability from one look at the
// scheduler and the fleet. A model's copies are those the public page counts:
// on its open deployments if it has any, or else on all. Its fallbacks count
// only copies on open deployments, which take a request from anyone.
func (s *Server) availability(now time.Time, stats map[string]sched.Stats, members []fleet.Member) map[string]*Availability {
	out := map[string]*Availability{}
	free := map[string]int{}
	open := map[string]int{}
	for _, m := range s.Config.Models {
		a := &Availability{Model: m.Name}
		shown := publicDeployment(m)
		for _, w := range stats[m.Name].Workers {
			if w.State != sched.Ready.String() {
				continue
			}
			if m.OnlyFor(w.Key.Deployment) == 0 {
				open[m.Name]++
			}
			if shown(w.Key.Deployment) {
				a.CopiesReady++
				free[m.Name] += max(0, w.Slots-w.Inflight)
			}
		}
		var starting []fleet.Member
		for _, w := range members {
			if w.Model == m.Name && w.Pending() && shown(w.Deployment) {
				starting = append(starting, w)
			}
		}
		a.CopiesStarting = len(starting)
		a.State, a.StartsIn, a.WaitingForGPU = classify(now, a.CopiesReady, starting, s.usualStartup)
		if a.State == stateAsleep && !m.RunsJobs() {
			a.State = stateUnavailable
		}
		a.Triggered = a.State != stateReady && s.Triggered != nil && s.Triggered(m.Name, shown)
		out[m.Name] = a
	}
	for _, m := range s.Config.Models {
		if len(m.Fallbacks) == 0 {
			continue
		}
		fb := &PublicFallback{WhenBusy: m.FallbackWhenBusy, Ready: []string{}}
		if m.FallbackAfter != nil {
			fb.After = m.FallbackAfter.D().Seconds()
		}
		for _, f := range m.Fallbacks {
			if open[f.Name] > 0 {
				fb.Ready = append(fb.Ready, f.Name)
			}
		}
		a := out[m.Name]
		fb.Active = len(fb.Ready) > 0 && (a.CopiesReady == 0 || m.FallbackWhenBusy && free[m.Name] == 0)
		a.Fallback = fb
	}
	return out
}

// readAvailability looks at the router now, without the usage history.
func (s *Server) readAvailability(now time.Time) map[string]*Availability {
	stats := map[string]sched.Stats{}
	for _, m := range s.Config.Models {
		stats[m.Name] = s.Sched.Stats(m.Name)
	}
	av := s.availability(now, stats, s.Members())
	for _, a := range av {
		if a.StartsIn != nil {
			v := math.Round(*a.StartsIn)
			a.StartsIn = &v
		}
	}
	return av
}

// current returns a reading taken no earlier than since, and a channel closed
// when a newer one differs. Readings are at least rebuildGap apart; a caller
// that needs a newer one waits for its turn.
func (s *Server) current(ctx context.Context, since time.Time) (map[string]*Availability, <-chan struct{}, error) {
	w := &s.watch
	w.mu.Lock()
	if w.snap != nil && !w.at.Before(since) {
		defer w.mu.Unlock()
		return w.snap, w.changed, nil
	}
	w.mu.Unlock()

	w.build.Lock()
	defer w.build.Unlock()
	w.mu.Lock()
	at := w.at
	if w.snap != nil && !at.Before(since) {
		defer w.mu.Unlock()
		return w.snap, w.changed, nil
	}
	w.mu.Unlock()
	if wait := rebuildGap - s.now().Sub(at); w.snap != nil && wait > 0 {
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return nil, nil, context.Cause(ctx)
		case <-t.C:
		}
	}
	s.refresh()
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.snap, w.changed, nil
}

// refresh takes a new reading and wakes the waiters if it differs. The
// caller holds watch.build.
func (s *Server) refresh() {
	now := s.now()
	av := s.readAvailability(now)
	w := &s.watch
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.changed == nil {
		w.changed = make(chan struct{})
	}
	w.at = now
	if w.snap != nil && reflect.DeepEqual(av, w.snap) {
		return
	}
	w.snap = av
	close(w.changed)
	w.changed = make(chan struct{})
}

// watchLoop keeps the reading fresh while anyone waits.
func (s *Server) watchLoop(ctx context.Context) {
	tick := time.NewTicker(publicEvery)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		s.watch.mu.Lock()
		open := s.watch.open
		s.watch.mu.Unlock()
		if open > 0 {
			s.watch.build.Lock()
			s.refresh()
			s.watch.build.Unlock()
		}
	}
}

// enter admits a waiter, unless too many are open.
func (s *Server) enter() bool {
	limit := s.Config.API.PublicWaiters
	if limit == 0 {
		limit = 1000
	}
	w := &s.watch
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.open >= limit {
		return false
	}
	w.open++
	return true
}

func (s *Server) leave() {
	s.watch.mu.Lock()
	s.watch.open--
	s.watch.mu.Unlock()
}

// serveModel routes /public/api/models/NAME/events and NAME/wait. A model
// name may contain slashes.
func (s *Server) serveModel(w http.ResponseWriter, r *http.Request) {
	name, op, ok := cutLast(r.PathValue("path"), "/")
	if !ok || (op != "events" && op != "wait") {
		http.NotFound(w, r)
		return
	}
	m := s.Config.Model(name)
	if m == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"outcome": "unknown_model"})
		return
	}
	var (
		timeout     = s.waitTimeout()
		needTrigger bool
		fallback    bool
	)
	if op == "wait" {
		q := r.URL.Query()
		switch q.Get("if") {
		case "":
		case "triggered":
			needTrigger = true
		default:
			http.Error(w, "if: want triggered", http.StatusBadRequest)
			return
		}
		switch q.Get("accept") {
		case "", "model":
		case "fallback":
			fallback = true
		default:
			http.Error(w, "accept: want model or fallback", http.StatusBadRequest)
			return
		}
		if v := q.Get("timeout"); v != "" {
			sec, err := strconv.ParseFloat(v, 64)
			if err != nil || sec < 0 || math.IsNaN(sec) || math.IsInf(sec, 0) {
				http.Error(w, "timeout: want seconds", http.StatusBadRequest)
				return
			}
			timeout = min(timeout, time.Duration(sec*float64(time.Second)))
		}
	}
	if !s.enter() {
		w.Header().Set("Retry-After", "30")
		http.Error(w, "too many waiting", http.StatusServiceUnavailable)
		return
	}
	defer s.leave()
	if op == "events" {
		s.serveEvents(w, r, m.Name)
		return
	}
	s.serveWait(w, r, m.Name, timeout, needTrigger, fallback)
}

func cutLast(s, sep string) (before, after string, ok bool) {
	i := strings.LastIndex(s, sep)
	if i <= 0 {
		return "", "", false
	}
	return s[:i], s[i+len(sep):], true
}

func (s *Server) waitTimeout() time.Duration {
	if d := s.Config.API.PublicWaitTimeout.D(); d > 0 {
		return d
	}
	return 50 * time.Second
}

func (s *Server) streamMax() time.Duration {
	if d := s.Config.API.PublicStreamMax.D(); d > 0 {
		return d
	}
	return 30 * time.Minute
}

func (s *Server) keepalive() time.Duration {
	if d := s.Config.API.Keepalive.D(); d > 0 {
		return d
	}
	return 15 * time.Second
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		http.Error(w, "status unavailable", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_, _ = w.Write(append(b, '\n'))
}

// serveWait answers once the model is ready, or with fallback once one of its
// fallbacks is; with triggered, also once it is not being brought up.
func (s *Server) serveWait(w http.ResponseWriter, r *http.Request, model string, timeout time.Duration, triggered, fallback bool) {
	ctx := r.Context()
	// The first answer reflects everything that came before the request,
	// such as the request that triggers the model.
	av, changed, err := s.current(ctx, s.now())
	if err != nil {
		return
	}
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	graceT := time.NewTimer(triggerGrace)
	graceT.Stop()
	defer graceT.Stop()
	var grace <-chan time.Time
	// ended says the grace window has passed, and the reading was taken at
	// its end.
	first, ended := true, false
	for {
		a := *av[model]
		switch {
		case a.State == stateReady:
			writeJSON(w, http.StatusOK, WaitResult{Outcome: outcomeReady, Serving: model, Availability: a})
			return
		case fallback && a.Fallback != nil && len(a.Fallback.Ready) > 0:
			writeJSON(w, http.StatusOK, WaitResult{Outcome: outcomeFallback, Serving: a.Fallback.Ready[0], Availability: a})
			return
		case !triggered || a.Triggered:
			graceT.Stop()
			grace, ended = nil, false
		case first:
			writeJSON(w, http.StatusConflict, WaitResult{Outcome: outcomeNotTriggered, Availability: a})
			return
		case ended:
			writeJSON(w, http.StatusConflict, WaitResult{Outcome: outcomeTriggerEnded, Availability: a})
			return
		case grace == nil:
			graceT.Reset(triggerGrace)
			grace = graceT.C
		}
		first = false
		select {
		case <-ctx.Done():
			return
		case <-deadline.C:
			writeJSON(w, http.StatusRequestTimeout, WaitResult{Outcome: outcomeTimeout, Availability: a})
			return
		case <-grace:
			if av, changed, err = s.current(ctx, s.now()); err != nil {
				return
			}
			ended = true
		case <-changed:
			if av, changed, err = s.current(ctx, time.Time{}); err != nil {
				return
			}
		}
	}
}

// serveEvents streams the model's availability: at once, then on each change,
// with comments in between so that nothing on the way closes the connection.
// The stream ends after streamMax; clients reconnect.
func (s *Server) serveEvents(w http.ResponseWriter, r *http.Request, model string) {
	ctx := r.Context()
	av, changed, err := s.current(ctx, s.now().Add(-publicEvery))
	if err != nil {
		return
	}
	rc := http.NewResponseController(w)
	h := w.Header()
	h.Set("Content-Type", "text/event-stream; charset=utf-8")
	h.Set("Cache-Control", "no-cache")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	send := func(b []byte) bool {
		_ = rc.SetWriteDeadline(time.Now().Add(writeLimit))
		if _, err := w.Write(b); err != nil {
			return false
		}
		return rc.Flush() == nil
	}
	var last *Availability
	event := func() bool {
		a := av[model]
		if last != nil && reflect.DeepEqual(a, last) {
			return true
		}
		last = a
		b, err := json.Marshal(a)
		if err != nil {
			return false
		}
		return send(fmt.Appendf(nil, "event: state\ndata: %s\n\n", b))
	}
	if !event() {
		return
	}
	keep := time.NewTicker(s.keepalive())
	defer keep.Stop()
	end := time.NewTimer(s.streamMax())
	defer end.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-end.C:
			return
		case <-keep.C:
			if !send([]byte(": keepalive\n\n")) {
				return
			}
		case <-changed:
			if av, changed, err = s.current(ctx, time.Time{}); err != nil || !event() {
				return
			}
		}
	}
}

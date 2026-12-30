package stats

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bbockelm/htc-llm-router/internal/auth"
	"github.com/bbockelm/htc-llm-router/internal/config"
	"github.com/bbockelm/htc-llm-router/internal/fleet"
	"github.com/bbockelm/htc-llm-router/internal/sched"
)

// Anyone may wait for a model under /public/api/models/: as a stream of its
// states, or by a request that returns once it is ready. Both read one shared
// reading of the router per view, refreshed every publicEvery while anyone
// waits. A caller with an API token sees, besides what the public page counts,
// the restricted deployments it may use.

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

// watcher holds the latest availability of every model in each view and
// wakes waiters when it changes.
type watcher struct {
	build sync.Mutex // one reading at a time

	mu    sync.Mutex
	views map[string]*viewState // by view.key
	open  int                   // waiters, in all views
}

// view is what a caller may use of each model's restricted deployments, on
// top of what the public page counts, and which models its token may not
// use. The zero view is anonymous.
type view struct {
	access map[string]config.Access
	barred map[string]bool
}

// key names the view among those of the models.
func (v view) key(models []*config.Model) string {
	var b strings.Builder
	for _, m := range models {
		if a := v.access[m.Name]; a != 0 {
			fmt.Fprintf(&b, "%s=%x;", m.Name, uint64(a))
		}
	}
	b.WriteString("!")
	for _, m := range models {
		if v.barred[m.Name] {
			fmt.Fprintf(&b, "%s;", m.Name)
		}
	}
	return b.String()
}

// fallsBack reports whether the view's requests for m may fall back to f: the
// token may use f, or m is one the token may not use, which the view shows as
// everyone sees it.
func (v view) fallsBack(m, f *config.Model) bool {
	return v.barred[m.Name] || !v.barred[f.Name]
}

// counts reports whether the view counts the copies of a deployment of m:
// those the public page counts, and those of the restricted deployments the
// view may use.
func (v view) counts(m *config.Model) func(deployment string) bool {
	shown := publicDeployment(m)
	a := v.access[m.Name]
	return func(d string) bool {
		only := m.OnlyFor(d)
		return shown(d) || (only != 0 && a&only != 0)
	}
}

// mayFallBack reports whether the view counts a copy of a deployment of the
// fallback f: an open deployment, which takes a request from anyone, or a
// restricted one the view may use.
func (v view) mayFallBack(f *config.Model, d string) bool {
	only := f.OnlyFor(d)
	return only == 0 || v.access[f.Name]&only != 0
}

// viewState is one view's readings and waiters.
type viewState struct {
	view    view
	snap    *reading
	changed chan struct{} // closed when snap.av changes
	open    int
}

// reading is one look at the router. It is not changed once made.
type reading struct {
	av map[string]*Availability
	at time.Time
	// ended is, for each model that stopped being triggered without
	// becoming ready, the time of the first reading that found it so. It
	// is gone once the model is triggered or ready again.
	ended map[string]time.Time
}

// graceEnd is when the model's grace window ends, if it is in one or has
// been: zero if it was never seen triggered.
func (r *reading) graceEnd(model string) time.Time {
	t, ok := r.ended[model]
	if !ok {
		return time.Time{}
	}
	return t.Add(triggerGrace)
}

// availability reads every model's availability in a view from one look at
// the scheduler and the fleet. A model's copies are those the public page
// counts, on its open deployments if it has any or else on all, and those the
// view may use. Its fallbacks count copies on open deployments, which take a
// request from anyone, and those the view may use.
func (s *Server) availability(now time.Time, stats map[string]sched.Stats, members []fleet.Member, v view) map[string]*Availability {
	out := map[string]*Availability{}
	free := map[string]int{}
	usable := map[string]int{} // copies a fallback request may use
	for _, m := range s.Config.Models {
		a := &Availability{Model: m.Name}
		shown := v.counts(m)
		for _, w := range stats[m.Name].Workers {
			if w.State != sched.Ready.String() {
				continue
			}
			if v.mayFallBack(m, w.Key.Deployment) {
				usable[m.Name]++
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
			if usable[f.Name] > 0 && v.fallsBack(m, f) {
				fb.Ready = append(fb.Ready, f.Name)
			}
		}
		a := out[m.Name]
		fb.Active = len(fb.Ready) > 0 && (a.CopiesReady == 0 || m.FallbackWhenBusy && free[m.Name] == 0)
		a.Fallback = fb
	}
	return out
}

// look reads the scheduler and the fleet now, without the usage history.
func (s *Server) look() (map[string]sched.Stats, []fleet.Member) {
	stats := map[string]sched.Stats{}
	for _, m := range s.Config.Models {
		stats[m.Name] = s.Sched.Stats(m.Name)
	}
	return stats, s.Members()
}

// readAvailability is availability in a view, in whole seconds.
func (s *Server) readAvailability(now time.Time, stats map[string]sched.Stats, members []fleet.Member, v view) map[string]*Availability {
	av := s.availability(now, stats, members, v)
	for _, a := range av {
		if a.StartsIn != nil {
			v := math.Round(*a.StartsIn)
			a.StartsIn = &v
		}
	}
	return av
}

// current returns a reading of the view taken no earlier than since, and a
// channel closed when a newer one differs. Readings are at least rebuildGap
// apart; a caller that needs a newer one waits for its turn.
func (s *Server) current(ctx context.Context, vs *viewState, since time.Time) (*reading, <-chan struct{}, error) {
	w := &s.watch
	fresh := func() (*reading, <-chan struct{}, bool) {
		w.mu.Lock()
		defer w.mu.Unlock()
		if vs.snap != nil && !vs.snap.at.Before(since) {
			return vs.snap, vs.changed, true
		}
		return vs.snap, nil, false
	}
	for {
		if rd, ch, ok := fresh(); ok {
			return rd, ch, nil
		}
		w.build.Lock()
		rd, ch, ok := fresh()
		if ok {
			w.build.Unlock()
			return rd, ch, nil
		}
		// Too soon after the view's last reading: wait without holding up
		// the other views, then look again.
		if rd != nil {
			if wait := rebuildGap - s.now().Sub(rd.at); wait > 0 {
				w.build.Unlock()
				t := time.NewTimer(wait)
				select {
				case <-ctx.Done():
					t.Stop()
					return nil, nil, context.Cause(ctx)
				case <-t.C:
				}
				continue
			}
		}
		stats, members := s.look()
		s.refresh(vs, s.now(), stats, members)
		w.build.Unlock()
	}
}

// refresh takes a new reading of the view and wakes its waiters if the
// availability differs. The caller holds watch.build.
func (s *Server) refresh(vs *viewState, now time.Time, stats map[string]sched.Stats, members []fleet.Member) {
	av := s.readAvailability(now, stats, members, vs.view)
	w := &s.watch
	w.mu.Lock()
	defer w.mu.Unlock()
	if vs.changed == nil {
		vs.changed = make(chan struct{})
	}
	prev := vs.snap
	next := &reading{av: av, at: now, ended: map[string]time.Time{}}
	if prev != nil {
		maps.Copy(next.ended, prev.ended)
	}
	for name, a := range av {
		switch {
		case a.Triggered || a.State == stateReady:
			delete(next.ended, name)
		case prev != nil && prev.av[name] != nil && prev.av[name].Triggered:
			// Readings are taken only while someone waits. If the last one
			// is old, the trigger ended unseen, some time after it: its window
			// starts then, and has likely passed.
			next.ended[name] = now
			if now.Sub(prev.at) > 2*publicEvery {
				next.ended[name] = prev.at
			}
		}
	}
	vs.snap = next
	if prev != nil && reflect.DeepEqual(av, prev.av) {
		return
	}
	close(vs.changed)
	vs.changed = make(chan struct{})
}

// watchLoop keeps the readings of the views with waiters fresh, and forgets
// views no one has waited in for longer than the grace window.
func (s *Server) watchLoop(ctx context.Context) {
	tick := time.NewTicker(publicEvery)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		now := s.now()
		var open []*viewState
		s.watch.mu.Lock()
		for k, vs := range s.watch.views {
			switch {
			case vs.open > 0:
				open = append(open, vs)
			case vs.snap == nil || now.Sub(vs.snap.at) > triggerGrace+publicEvery:
				delete(s.watch.views, k)
			}
		}
		s.watch.mu.Unlock()
		if len(open) > 0 {
			s.watch.build.Lock()
			stats, members := s.look()
			for _, vs := range open {
				s.refresh(vs, s.now(), stats, members)
			}
			s.watch.build.Unlock()
		}
	}
}

// waiters is LLM_ROUTER_PUBLIC_WAITERS: how many may wait at once, with 0
// turning waiting off.
func (s *Server) waiters() int {
	if p := s.Config.API.PublicWaiters; p != nil {
		return *p
	}
	return 1000
}

// enter admits a waiter to a view, unless too many are open in all views.
func (s *Server) enter(v view) (*viewState, bool) {
	limit := s.waiters()
	w := &s.watch
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.open >= limit {
		return nil, false
	}
	k := v.key(s.Config.Models)
	vs := w.views[k]
	if vs == nil {
		if w.views == nil {
			w.views = map[string]*viewState{}
		}
		vs = &viewState{view: v}
		w.views[k] = vs
	}
	w.open++
	vs.open++
	return vs, true
}

func (s *Server) leave(vs *viewState) {
	s.watch.mu.Lock()
	s.watch.open--
	vs.open--
	s.watch.mu.Unlock()
}

// presentsSecret reports whether r carries an API token or key, as a bearer
// token or in X-Api-Key.
func presentsSecret(r *http.Request) bool {
	if scheme, b, ok := strings.Cut(r.Header.Get("Authorization"), " "); ok && strings.EqualFold(scheme, "Bearer") && strings.TrimSpace(b) != "" {
		return true
	}
	return r.Header.Get("X-Api-Key") != ""
}

// caller finds the view of whoever sent r, and when its token expires, if
// ever. A request that presents no API token or key is anonymous, whatever
// its headers say; one that presents a token or key is identified as the API
// identifies it, and refused as the API would refuse it.
func (s *Server) caller(r *http.Request) (view, time.Time, *auth.Error) {
	if s.Auth == nil || !presentsSecret(r) {
		return view{}, time.Time{}, nil
	}
	c, err := s.Auth.Identify(r)
	if err != nil {
		var ae *auth.Error
		if !errors.As(err, &ae) {
			ae = &auth.Error{Status: http.StatusInternalServerError, Type: "api_error", Msg: "cannot identify the caller"}
		}
		if ae.Status >= 500 && s.Log != nil {
			s.Log.Error("cannot identify a public waiter", "err", err)
		}
		return view{}, time.Time{}, ae
	}
	var v view
	for _, m := range s.Config.Models {
		if !c.MayUse(m) {
			if v.barred == nil {
				v.barred = map[string]bool{}
			}
			v.barred[m.Name] = true
			continue
		}
		if a := c.Access(m); a != 0 {
			if v.access == nil {
				v.access = map[string]config.Access{}
			}
			v.access[m.Name] = a
		}
	}
	return v, c.Expires, nil
}

// serveModel routes /public/api/models/NAME/events and NAME/wait. A model
// name may contain slashes.
func (s *Server) serveModel(w http.ResponseWriter, r *http.Request) {
	name, op, ok := cutLast(r.PathValue("path"), "/")
	if !ok || (op != "events" && op != "wait") || s.waiters() == 0 {
		http.NotFound(w, r)
		return
	}
	// What a caller with a token sees is its own.
	w.Header().Set("Vary", "Authorization, X-Api-Key")
	if presentsSecret(r) {
		w.Header().Set("Cache-Control", "private, no-store")
	}
	v, expires, ae := s.caller(r)
	if ae != nil {
		writeJSON(w, ae.Status, map[string]any{"error": map[string]string{"message": ae.Msg, "type": ae.Type}})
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
		// param is a parameter given at most once, and whether it was.
		param := func(key string) (string, bool, error) {
			switch v := q[key]; len(v) {
			case 0:
				return "", false, nil
			case 1:
				return v[0], true, nil
			default:
				return "", true, fmt.Errorf("%s: give it once", key)
			}
		}
		bad := func(err error) {
			http.Error(w, err.Error(), http.StatusBadRequest)
		}
		v, given, err := param("if")
		switch {
		case err != nil:
			bad(err)
			return
		case !given:
		case v == "triggered":
			needTrigger = true
		default:
			bad(errors.New("if: want triggered"))
			return
		}
		v, given, err = param("accept")
		switch {
		case err != nil:
			bad(err)
			return
		case !given, v == "model":
		case v == "fallback":
			fallback = true
		default:
			bad(errors.New("accept: want model or fallback"))
			return
		}
		v, given, err = param("timeout")
		if err != nil {
			bad(err)
			return
		}
		if given {
			sec, err := strconv.ParseFloat(v, 64)
			if err != nil || sec < 0 || math.IsNaN(sec) || math.IsInf(sec, 0) {
				bad(errors.New("timeout: want seconds"))
				return
			}
			// Compared in seconds: a huge value would overflow a Duration.
			if sec < timeout.Seconds() {
				timeout = time.Duration(sec * float64(time.Second))
			}
		}
	}
	vs, ok := s.enter(v)
	if !ok {
		w.Header().Set("Retry-After", "30")
		http.Error(w, "too many waiting", http.StatusServiceUnavailable)
		return
	}
	defer s.leave(vs)
	// Nothing outlasts the caller's token: a stream ends, and a wait times
	// out, when it expires.
	if op == "events" {
		if !expires.IsZero() {
			ctx, cancel := context.WithDeadline(r.Context(), expires)
			defer cancel()
			r = r.WithContext(ctx)
		}
		s.serveEvents(w, r, vs, m.Name)
		return
	}
	if !expires.IsZero() {
		timeout = max(0, min(timeout, expires.Sub(s.now())))
	}
	s.serveWait(w, r, vs, m.Name, timeout, needTrigger, fallback)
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
func (s *Server) serveWait(w http.ResponseWriter, r *http.Request, vs *viewState, model string, timeout time.Duration, triggered, fallback bool) {
	ctx := r.Context()
	// The first answer reflects everything that came before the request,
	// such as the request that triggers the model.
	rd, changed, err := s.current(ctx, vs, s.now())
	if err != nil {
		return
	}
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	// The grace window is the model's, kept with the readings, so a wait
	// asked again during it carries on in it.
	graceT := time.NewTimer(triggerGrace)
	graceT.Stop()
	defer graceT.Stop()
	var grace <-chan time.Time
	first := true
	for {
		a := *rd.av[model]
		switch end := rd.graceEnd(model); {
		case a.State == stateReady:
			writeJSON(w, http.StatusOK, WaitResult{Outcome: outcomeReady, Serving: model, Availability: a})
			return
		case fallback && a.Fallback != nil && len(a.Fallback.Ready) > 0:
			writeJSON(w, http.StatusOK, WaitResult{Outcome: outcomeFallback, Serving: a.Fallback.Ready[0], Availability: a})
			return
		case !triggered || a.Triggered:
			graceT.Stop()
			grace = nil
		case end.IsZero() || !rd.at.Before(end):
			outcome := outcomeTriggerEnded
			if first {
				outcome = outcomeNotTriggered
			}
			writeJSON(w, http.StatusConflict, WaitResult{Outcome: outcome, Availability: a})
			return
		case grace == nil:
			graceT.Reset(end.Sub(s.now()))
			grace = graceT.C
		}
		first = false
		select {
		case <-ctx.Done():
			return
		case <-deadline.C:
			writeJSON(w, http.StatusOK, WaitResult{Outcome: outcomeTimeout, Availability: a})
			return
		case <-grace:
			grace = nil
			if rd, changed, err = s.current(ctx, vs, s.now()); err != nil {
				return
			}
		case <-changed:
			if rd, changed, err = s.current(ctx, vs, time.Time{}); err != nil {
				return
			}
		}
	}
}

// serveEvents streams the model's availability: at once, then on each change,
// with comments in between so that nothing on the way closes the connection.
// The stream ends after streamMax; clients reconnect.
func (s *Server) serveEvents(w http.ResponseWriter, r *http.Request, vs *viewState, model string) {
	ctx := r.Context()
	rd, changed, err := s.current(ctx, vs, s.now().Add(-publicEvery))
	if err != nil {
		return
	}
	rc := http.NewResponseController(w)
	h := w.Header()
	h.Set("Content-Type", "text/event-stream; charset=utf-8")
	h.Set("X-Accel-Buffering", "no") // secure and serveModel set Cache-Control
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
		a := rd.av[model]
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
			if rd, changed, err = s.current(ctx, vs, time.Time{}); err != nil || !event() {
				return
			}
		}
	}
}

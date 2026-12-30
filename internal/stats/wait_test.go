package stats

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bbockelm/htc-llm-router/internal/config"
	"github.com/bbockelm/htc-llm-router/internal/fairshare"
	"github.com/bbockelm/htc-llm-router/internal/fleet"
	"github.com/bbockelm/htc-llm-router/internal/perf"
	"github.com/bbockelm/htc-llm-router/internal/sched"
)

// waitFixture is a router with a big model that falls back to a small one,
// whose workers and triggers the test sets.
type waitFixture struct {
	t   *testing.T
	s   *Server
	mux *http.ServeMux

	mu        sync.Mutex
	members   []fleet.Member
	triggered map[string]bool
	// via is the deployment a triggered model is coming up on, if not
	// any.
	via map[string]string
}

func newWaitFixture(t *testing.T, api config.API) *waitFixture {
	t.Helper()
	small := &config.Model{Name: "small", MaxWorkers: 1, Deployments: []*config.Deployment{deployment("s", 1, "", time.Minute)}}
	big := &config.Model{Name: "org/big", Aliases: []string{"big"}, MaxWorkers: 1, Fallback: []string{"small"},
		FallbackAfter: new(config.Duration(20 * time.Second)), Fallbacks: []*config.Model{small},
		Deployments: []*config.Deployment{deployment("b", 1, "", 10*time.Minute)}}
	return newWaitFixtureWith(t, api, []*config.Model{big, small})
}

// newWaitFixtureWith is a router with these models.
func newWaitFixtureWith(t *testing.T, api config.API, ms []*config.Model) *waitFixture {
	t.Helper()
	q := config.Queue{
		Interactive:        config.ClassLimits{MaxWait: config.Duration(time.Minute), MaxQueued: 10},
		Batch:              config.ClassLimits{MaxWait: config.Duration(time.Hour), MaxQueued: 10},
		InteractiveReserve: new(0), MaxPreemptions: new(1),
	}
	book := perf.NewBook(ms, nil)
	ledgers := fairshare.Ledgers{}
	for _, m := range ms {
		ledgers[m.Name] = fairshare.New(time.Hour, 1, nil)
	}
	f := &waitFixture{t: t, triggered: map[string]bool{}, via: map[string]string{}}
	f.s = &Server{
		Config: &config.Config{Models: ms, API: api},
		Sched:  sched.New(ms, q, book, ledgers, func(string) sched.Outlook { return sched.Outlook{Growable: true} }, sched.Events{}),
		Book:   book,
		Members: func() []fleet.Member {
			f.mu.Lock()
			defer f.mu.Unlock()
			return append([]fleet.Member(nil), f.members...)
		},
		Triggered: func(m string, counts func(string) bool) bool {
			f.mu.Lock()
			defer f.mu.Unlock()
			if d, ok := f.via[m]; ok && !counts(d) {
				return false
			}
			return f.triggered[m]
		},
		Outlook: func(string) sched.Outlook { t.Error("a waiter asked the scaler"); return sched.Outlook{} },
		Log:     slog.New(slog.DiscardHandler),
	}
	f.mux = http.NewServeMux()
	f.s.RegisterPublic(f.mux)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); f.s.watchLoop(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	return f
}

// ready puts a copy of the model in service.
func (f *waitFixture) ready(model string) { f.readyOn(model, "b") }

// readyOn puts a copy of the model in service on a deployment.
func (f *waitFixture) readyOn(model, deployment string) {
	f.s.Sched.AddWorker(&sched.Worker{ID: model + "-" + deployment + "-w", Machine: "gpu-leak-host.leak.example", Slots: 4, KVBlocks: 10,
		Key: perf.Key{Hardware: "NVIDIA H100", Model: model, Deployment: deployment}})
}

// starting has a job for the big model waiting for a GPU, which triggers it.
func (f *waitFixture) starting() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.members = append(f.members, fleet.Member{ID: "worker-leak-id", Job: "987654.3", Model: "org/big", Deployment: "b",
		JobState: "idle", State: "waiting"})
	f.triggered["org/big"] = true
}

// cold takes away every job and trigger.
func (f *waitFixture) cold() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.members = nil
	f.triggered = map[string]bool{}
}

func (f *waitFixture) setTriggered(model string, v bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.triggered[model] = v
}

// triggerVia triggers the model with a worker coming up on a deployment.
func (f *waitFixture) triggerVia(model, deployment string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.triggered[model], f.via[model] = true, deployment
}

// wait starts a wait; its answer arrives on the channel.
func (f *waitFixture) wait(ctx context.Context, path string) <-chan *httptest.ResponseRecorder {
	out := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		rec := httptest.NewRecorder()
		f.mux.ServeHTTP(rec, httptest.NewRequestWithContext(ctx, "GET", path, nil))
		out <- rec
	}()
	return out
}

func result(t *testing.T, rec *httptest.ResponseRecorder) WaitResult {
	t.Helper()
	var r WaitResult
	if err := json.Unmarshal(rec.Body.Bytes(), &r); err != nil {
		t.Fatalf("status %d, body %q: %v", rec.Code, rec.Body, err)
	}
	return r
}

// answered returns the wait's answer, which must have come.
func answered(t *testing.T, c <-chan *httptest.ResponseRecorder) *httptest.ResponseRecorder {
	t.Helper()
	synctest.Wait()
	select {
	case rec := <-c:
		return rec
	default:
		t.Fatal("no answer yet")
		return nil
	}
}

func pending(t *testing.T, c <-chan *httptest.ResponseRecorder) {
	t.Helper()
	synctest.Wait()
	select {
	case rec := <-c:
		t.Fatalf("answered %d %s", rec.Code, rec.Body)
	default:
	}
}

func check(t *testing.T, rec *httptest.ResponseRecorder, code int, outcome, serving string) WaitResult {
	t.Helper()
	r := result(t, rec)
	if rec.Code != code || r.Outcome != outcome || r.Serving != serving {
		t.Errorf("status %d, outcome %q, serving %q; want %d %q %q: %s", rec.Code, r.Outcome, r.Serving, code, outcome, serving, rec.Body)
	}
	return r
}

const bigWait = "/public/api/models/org/big/wait"

func TestWaitReadyAtOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newWaitFixture(t, config.API{})
		f.ready("org/big")
		r := check(t, answered(t, f.wait(t.Context(), bigWait+"?if=triggered")), 200, "ready", "org/big")
		if r.Model != "org/big" || r.State != "ready" || r.CopiesReady != 1 || r.Triggered {
			t.Errorf("%+v", r)
		}
		// By alias, too.
		check(t, answered(t, f.wait(t.Context(), "/public/api/models/big/wait")), 200, "ready", "org/big")
	})
}

func TestWaitBecomesReady(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newWaitFixture(t, config.API{})
		f.starting()
		c := f.wait(t.Context(), bigWait+"?if=triggered")
		pending(t, c)
		f.ready("org/big")
		time.Sleep(publicEvery)
		check(t, answered(t, c), 200, "ready", "org/big")
	})
}

// A model that nothing brings up answers at once with if=triggered, and is
// waited for without it.
func TestWaitNotTriggered(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newWaitFixture(t, config.API{})
		r := check(t, answered(t, f.wait(t.Context(), bigWait+"?if=triggered")), http.StatusConflict, "not_triggered", "")
		if r.State != "asleep" || r.Triggered {
			t.Errorf("%+v", r)
		}
		c := f.wait(t.Context(), bigWait+"?timeout=5")
		pending(t, c)
		time.Sleep(5 * time.Second)
		check(t, answered(t, c), http.StatusOK, "timeout", "")
	})
}

// A trigger that comes just before the wait counts, though the shared reading
// is older.
func TestWaitSeesTheTriggerBeforeIt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newWaitFixture(t, config.API{})
		check(t, answered(t, f.wait(t.Context(), bigWait+"?if=triggered")), http.StatusConflict, "not_triggered", "")
		time.Sleep(time.Second)
		f.setTriggered("org/big", true)
		c := f.wait(t.Context(), bigWait+"?if=triggered&timeout=1")
		time.Sleep(time.Second)
		check(t, answered(t, c), http.StatusOK, "timeout", "")
	})
}

// A trigger that goes away ends the wait after the grace window; one that
// comes back within it does not.
func TestWaitTriggerEnded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newWaitFixture(t, config.API{PublicWaitTimeout: config.Duration(10 * time.Minute)})
		f.starting()
		c := f.wait(t.Context(), bigWait+"?if=triggered")
		pending(t, c)

		// A gap shorter than the grace window.
		f.cold()
		time.Sleep(publicEvery)
		pending(t, c)
		f.starting()
		time.Sleep(triggerGrace)
		pending(t, c)

		f.cold()
		time.Sleep(publicEvery)
		pending(t, c)
		time.Sleep(triggerGrace - time.Second)
		pending(t, c)
		time.Sleep(time.Second)
		r := check(t, answered(t, c), http.StatusConflict, "trigger_ended", "")
		if r.State != "asleep" || r.Triggered || r.CopiesStarting != 0 {
			t.Errorf("%+v", r)
		}
	})
}

func TestWaitTimeoutIsCapped(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newWaitFixture(t, config.API{PublicWaitTimeout: config.Duration(20 * time.Second)})
		f.starting()
		c := f.wait(t.Context(), bigWait+"?timeout=3600")
		time.Sleep(20*time.Second - time.Millisecond)
		pending(t, c)
		time.Sleep(time.Millisecond)
		r := check(t, answered(t, c), http.StatusOK, "timeout", "")
		if r.State != "starting" || !r.Triggered || !r.WaitingForGPU || r.StartsIn == nil || *r.StartsIn != 600 {
			t.Errorf("%+v", r)
		}
	})
}

// A timeout too large to count in nanoseconds is the longest wait.
func TestWaitHugeTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newWaitFixture(t, config.API{PublicWaitTimeout: config.Duration(20 * time.Second)})
		f.starting()
		c := f.wait(t.Context(), bigWait+"?timeout=1e10")
		time.Sleep(20*time.Second - time.Millisecond)
		pending(t, c)
		time.Sleep(time.Millisecond)
		check(t, answered(t, c), http.StatusOK, "timeout", "")
	})
}

// The grace window belongs to the model, not to one wait: a wait that times
// out during it, asked again, carries on in it, and the window ends as it
// would have.
func TestWaitGraceSurvivesARewait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newWaitFixture(t, config.API{})
		f.starting()
		c := f.wait(t.Context(), bigWait+"?if=triggered&timeout=20")
		pending(t, c)
		time.Sleep(5 * time.Second)
		f.cold() // seen untriggered at the reading at 10 s
		time.Sleep(15 * time.Second)
		check(t, answered(t, c), http.StatusOK, "timeout", "")

		c = f.wait(t.Context(), bigWait+"?if=triggered&timeout=40")
		pending(t, c)
		time.Sleep(20*time.Second - time.Millisecond)
		pending(t, c)
		time.Sleep(time.Millisecond)
		check(t, answered(t, c), http.StatusConflict, "trigger_ended", "")

		// After the window, at once.
		check(t, answered(t, f.wait(t.Context(), bigWait+"?if=triggered")), http.StatusConflict, "not_triggered", "")
	})
}

// A trigger that ended while nobody watched gives no grace an hour later.
func TestWaitNoGraceForAnUnseenEnd(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newWaitFixture(t, config.API{})
		f.starting()
		c := f.wait(t.Context(), bigWait+"?if=triggered&timeout=1")
		time.Sleep(time.Second)
		check(t, answered(t, c), http.StatusOK, "timeout", "")
		f.cold()
		time.Sleep(time.Hour) // no waiters, so no readings
		c = f.wait(t.Context(), bigWait+"?if=triggered")
		synctest.Wait()
		select {
		case rec := <-c:
			check(t, rec, http.StatusConflict, "not_triggered", "")
		default:
			t.Fatal("an hour-old trigger put the wait in grace")
		}
	})
}

// LLM_ROUTER_PUBLIC_WAITERS = 0 turns both endpoints off.
func TestWaitTurnedOff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newWaitFixture(t, config.API{PublicWaiters: new(0)})
		f.ready("org/big")
		for _, path := range []string{bigWait, "/public/api/models/org/big/events"} {
			if rec := answered(t, f.wait(t.Context(), path)); rec.Code != http.StatusNotFound {
				t.Errorf("%s: status %d: %s", path, rec.Code, rec.Body)
			}
		}
	})
}

func TestWaitBadRequests(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newWaitFixture(t, config.API{})
		for path, code := range map[string]int{
			"/public/api/models/nonesuch/wait":        404,
			"/public/api/models/nonesuch/events":      404,
			"/public/api/models/org/big/other":        404,
			"/public/api/models/org/big":              404,
			"/public/api/models/wait":                 404,
			bigWait + "?if=ready":                     400,
			bigWait + "?accept=any":                   400,
			bigWait + "?timeout=soon":                 400,
			bigWait + "?timeout=-1":                   400,
			bigWait + "?timeout=NaN":                  400,
			"/public/api/models/org/big/wait/":        404,
			"/public/api/models/org/big/events/more":  404,
			"/public/api/models/org/big/../big/wait":  307,
			"/public/api/models/org%2Fbig/wait?if=no": 400,
			bigWait + "?if=triggered&if=triggered":    400,
			bigWait + "?accept=model&accept=fallback": 400,
			bigWait + "?timeout=1&timeout=2":          400,
			bigWait + "?if=":                          400,
		} {
			rec := answered(t, f.wait(t.Context(), path))
			if rec.Code != code {
				t.Errorf("%s: status %d, want %d: %s", path, rec.Code, code, rec.Body)
			}
		}
	})
}

// With the model asleep and its fallback ready, a request would fall back:
// the default wait still waits for the model, and accept=fallback answers at
// once, naming the fallback.
func TestWaitFallback(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newWaitFixture(t, config.API{})
		f.ready("small")
		r := check(t, answered(t, f.wait(t.Context(), bigWait+"?if=triggered")), http.StatusConflict, "not_triggered", "")
		if fb := r.Fallback; fb == nil || !fb.Active || strings.Join(fb.Ready, ",") != "small" || fb.After != 20 || fb.WhenBusy {
			t.Errorf("fallback %+v", fb)
		}
		c := f.wait(t.Context(), bigWait+"?timeout=5")
		time.Sleep(5 * time.Second)
		check(t, answered(t, c), http.StatusOK, "timeout", "")

		r = check(t, answered(t, f.wait(t.Context(), bigWait+"?accept=fallback&if=triggered")), 200, "fallback", "small")
		if r.Model != "org/big" || r.State != "asleep" {
			t.Errorf("%+v", r)
		}
	})
}

// A wait for a fallback ends when the fallback comes up.
func TestWaitFallbackComesUp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newWaitFixture(t, config.API{})
		f.starting()
		c := f.wait(t.Context(), bigWait+"?accept=fallback&if=triggered")
		pending(t, c)
		f.ready("small")
		time.Sleep(publicEvery)
		check(t, answered(t, c), 200, "fallback", "small")
	})
}

// With a fallback ready, the model coming up answers a wait for the model, and
// is named before the fallback.
func TestWaitModelReadyWithFallback(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newWaitFixture(t, config.API{})
		f.ready("small")
		f.starting()
		c := f.wait(t.Context(), bigWait+"?if=triggered")
		pending(t, c)
		f.ready("org/big")
		time.Sleep(publicEvery)
		r := check(t, answered(t, c), 200, "ready", "org/big")
		if r.Fallback == nil || r.Fallback.Active || strings.Join(r.Fallback.Ready, ",") != "small" {
			t.Errorf("fallback %+v", r.Fallback)
		}
		check(t, answered(t, f.wait(t.Context(), bigWait+"?accept=fallback")), 200, "ready", "org/big")
	})
}

// A ready fallback answers accept=fallback&if=triggered whether or not the
// model is triggered.
func TestWaitFallbackIgnoresTrigger(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newWaitFixture(t, config.API{})
		f.ready("small")
		f.setTriggered("org/big", true)
		check(t, answered(t, f.wait(t.Context(), bigWait+"?accept=fallback&if=triggered")), 200, "fallback", "small")
		f.setTriggered("org/big", false)
		time.Sleep(time.Second)
		check(t, answered(t, f.wait(t.Context(), bigWait+"?accept=fallback&if=triggered")), 200, "fallback", "small")
	})
}

// pipeWriter hands what a handler writes to the test as it is written.
type pipeWriter struct {
	h    http.Header
	code int
	w    *io.PipeWriter
}

func (p *pipeWriter) Header() http.Header         { return p.h }
func (p *pipeWriter) WriteHeader(c int)           { p.code = c }
func (p *pipeWriter) Write(b []byte) (int, error) { return p.w.Write(b) }
func (p *pipeWriter) Flush()                      {}

// stream is an open event stream.
type stream struct {
	w      *pipeWriter
	events chan string // each event or comment, without its blank line
	done   chan struct{}
	cancel context.CancelFunc
}

func (f *waitFixture) stream(path string) *stream {
	pr, pw := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	s := &stream{w: &pipeWriter{h: http.Header{}, w: pw}, events: make(chan string, 100), done: make(chan struct{}), cancel: cancel}
	go func() {
		defer close(s.done)
		f.mux.ServeHTTP(s.w, httptest.NewRequestWithContext(ctx, "GET", path, nil))
		_ = pw.Close()
	}()
	go func() {
		defer close(s.events)
		sc := bufio.NewScanner(pr)
		var ev []string
		for sc.Scan() {
			if sc.Text() == "" {
				s.events <- strings.Join(ev, "\n")
				ev = nil
				continue
			}
			ev = append(ev, sc.Text())
		}
	}()
	return s
}

// next returns what the stream has sent since last asked.
func (s *stream) next() []string {
	synctest.Wait()
	var out []string
	for {
		select {
		case e, ok := <-s.events:
			if !ok {
				return out
			}
			out = append(out, e)
		default:
			return out
		}
	}
}

func (s *stream) close() {
	s.cancel()
	synctest.Wait()
}

// states decodes the state events among evs, and counts the comments.
func states(t *testing.T, evs []string) (out []Availability, comments int) {
	t.Helper()
	for _, e := range evs {
		if strings.HasPrefix(e, ":") {
			comments++
			continue
		}
		data, ok := strings.CutPrefix(e, "event: state\ndata: ")
		if !ok {
			t.Fatalf("event %q", e)
		}
		var a Availability
		if err := json.Unmarshal([]byte(data), &a); err != nil {
			t.Fatal(err)
		}
		out = append(out, a)
	}
	return out, comments
}

func TestEvents(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newWaitFixture(t, config.API{Keepalive: config.Duration(15 * time.Second)})
		s := f.stream("/public/api/models/big/events")
		got, _ := states(t, s.next())
		if len(got) != 1 || got[0].Model != "org/big" || got[0].State != "asleep" || got[0].Triggered {
			t.Fatalf("first events %+v", got)
		}
		h := s.w.h
		if s.w.code != 200 || h.Get("Content-Type") != "text/event-stream; charset=utf-8" || h.Get("Cache-Control") != "no-cache" ||
			h.Get("X-Accel-Buffering") != "no" || h.Get("X-Content-Type-Options") != "nosniff" {
			t.Errorf("status %d, headers %v", s.w.code, h)
		}

		// Nothing changes: comments only.
		time.Sleep(15 * time.Second)
		if got, comments := states(t, s.next()); len(got) != 0 || comments != 1 {
			t.Errorf("unchanged: %+v and %d comments", got, comments)
		}

		// The model is triggered, then a fallback comes up, then the model.
		f.starting()
		time.Sleep(publicEvery)
		got, _ = states(t, s.next())
		if len(got) != 1 || got[0].State != "starting" || !got[0].Triggered || !got[0].WaitingForGPU || got[0].CopiesStarting != 1 {
			t.Fatalf("triggered: %+v", got)
		}
		if fb := got[0].Fallback; fb == nil || len(fb.Ready) != 0 || fb.Active {
			t.Errorf("no fallback yet: %+v", fb)
		}
		f.ready("small")
		time.Sleep(publicEvery)
		got, _ = states(t, s.next())
		if len(got) != 1 || got[0].Fallback == nil || !got[0].Fallback.Active || strings.Join(got[0].Fallback.Ready, ",") != "small" {
			t.Fatalf("fallback up: %+v", got)
		}
		f.ready("org/big")
		time.Sleep(publicEvery)
		got, _ = states(t, s.next())
		if len(got) != 1 || got[0].State != "ready" || got[0].Triggered || got[0].Fallback.Active {
			t.Fatalf("ready: %+v", got)
		}
		s.close()
		select {
		case <-s.done:
		default:
			t.Error("the stream outlived its request")
		}
	})
}

// A stream ends after PUBLIC_STREAM_MAX, and waiters beyond PUBLIC_WAITERS
// are turned away.
func TestEventsLimits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newWaitFixture(t, config.API{PublicWaiters: new(2), PublicStreamMax: config.Duration(time.Hour), Keepalive: config.Duration(10 * time.Minute)})
		a := f.stream("/public/api/models/org/big/events")
		b := f.wait(t.Context(), bigWait+"?timeout=30")
		synctest.Wait()
		for _, path := range []string{"/public/api/models/big/events", bigWait} {
			rec := answered(t, f.wait(t.Context(), path))
			if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") == "" {
				t.Errorf("%s: status %d, headers %v", path, rec.Code, rec.Header())
			}
		}
		time.Sleep(30 * time.Second)
		check(t, answered(t, b), http.StatusOK, "timeout", "")
		check(t, answered(t, f.wait(t.Context(), bigWait+"?timeout=0")), http.StatusOK, "timeout", "")

		time.Sleep(time.Hour - 30*time.Second - time.Millisecond)
		synctest.Wait()
		select {
		case <-a.done:
			t.Fatal("ended early")
		default:
		}
		time.Sleep(time.Millisecond)
		synctest.Wait()
		select {
		case <-a.done:
		default:
			t.Fatal("the stream did not end")
		}
		a.next()
	})
}

// Many waiters share one reading of the router.
func TestWaitersShareReadings(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newWaitFixture(t, config.API{})
		var mu sync.Mutex
		reads := 0
		members := f.s.Members
		f.s.Members = func() []fleet.Member {
			mu.Lock()
			reads++
			mu.Unlock()
			return members()
		}
		f.starting()
		var ss []*stream
		for range 50 {
			ss = append(ss, f.stream("/public/api/models/big/events"))
		}
		synctest.Wait()
		time.Sleep(10 * publicEvery)
		synctest.Wait()
		mu.Lock()
		n := reads
		mu.Unlock()
		if n > 12 {
			t.Errorf("%d readings for 50 streams over %v", n, 10*publicEvery)
		}
		for _, s := range ss {
			if got, _ := states(t, s.next()); len(got) != 1 {
				t.Errorf("%d states", len(got))
			}
			s.close()
		}
	})
}

// Waiters learn nothing that identifies a person, machine, job or worker.
func TestWaitDoesNotLeak(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newWaitFixture(t, config.API{})
		f.starting()
		f.ready("small")
		l, err := f.s.Sched.Acquire(t.Context(), &sched.Request{ID: "987655.1", User: "zebra-leak-user@leak.example", Model: "small",
			Class: sched.Interactive, PromptTokens: 10, ExpectedOutput: 10})
		if err != nil {
			t.Fatal(err)
		}
		defer l.Release(sched.Succeeded)
		s := f.stream("/public/api/models/big/events")
		var bodies []string
		for _, e := range s.next() {
			bodies = append(bodies, strings.TrimPrefix(e, "event: state\ndata: "))
		}
		s.close()
		for _, q := range []string{"?accept=fallback", "?timeout=0", "?if=triggered&timeout=0"} {
			bodies = append(bodies, answered(t, f.wait(t.Context(), bigWait+q)).Body.String())
		}
		for _, body := range bodies {
			for _, bad := range []string{"leak", "987654", "987655", "worker", "H100"} {
				if strings.Contains(body, bad) {
					t.Errorf("%q in %s", bad, body)
				}
			}
			var v map[string]any
			if err := json.Unmarshal([]byte(body), &v); err != nil {
				t.Fatalf("%q: %v", body, err)
			}
			var keys func(any)
			keys = func(v any) {
				switch x := v.(type) {
				case map[string]any:
					for k, e := range x {
						for _, bad := range []string{"user", "host", "machine", "job", "worker", "weight", "share", "fair", "priority", "error", "id", "deployment"} {
							if strings.Contains(strings.ToLower(k), bad) {
								t.Errorf("field %q", k)
							}
						}
						keys(e)
					}
				case []any:
					for _, e := range x {
						keys(e)
					}
				}
			}
			keys(v)
		}
	})
}

// Restricted deployments count as on the public page: a model with an open
// deployment is ready, or triggered, only on its open deployments, and one
// with none on its restricted ones. Fallbacks count only open deployments,
// which take a request from anyone.
func TestWaitRestricted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		lab := func() *config.Deployment {
			d := deployment("lab", 1, "", time.Minute)
			d.AllowedUsers = []string{"alice"}
			return d
		}
		private := &config.Model{Name: "private", MaxWorkers: 1, Deployments: []*config.Deployment{lab()}}
		mixed := &config.Model{Name: "mixed", MaxWorkers: 2, Deployments: []*config.Deployment{lab(), deployment("shared", 1, "", time.Minute)}}
		big := &config.Model{Name: "big", MaxWorkers: 1, Fallback: []string{"private", "mixed"},
			FallbackAfter: new(config.Duration(20 * time.Second)), Fallbacks: []*config.Model{private, mixed},
			Deployments: []*config.Deployment{deployment("b", 1, "", 10*time.Minute)}}
		f := newWaitFixtureWith(t, config.API{}, []*config.Model{big, private, mixed})
		const (
			privateWait = "/public/api/models/private/wait"
			mixedWait   = "/public/api/models/mixed/wait"
			bigWait     = "/public/api/models/big/wait"
		)
		noAlice := func(rec *httptest.ResponseRecorder) {
			t.Helper()
			if strings.Contains(rec.Body.String(), "alice") {
				t.Errorf("the answer names alice: %s", rec.Body)
			}
		}

		// Alice's demand brings up the lab: that triggers the model with
		// only a lab, but not the one with an open deployment.
		f.triggerVia("private", "lab")
		f.triggerVia("mixed", "lab")
		c := f.wait(t.Context(), privateWait+"?if=triggered&timeout=1")
		time.Sleep(time.Second)
		check(t, answered(t, c), http.StatusOK, "timeout", "")
		rec := answered(t, f.wait(t.Context(), mixedWait+"?if=triggered"))
		noAlice(rec)
		check(t, rec, http.StatusConflict, "not_triggered", "")
		f.triggerVia("mixed", "shared")
		time.Sleep(publicEvery)
		c = f.wait(t.Context(), mixedWait+"?if=triggered&timeout=1")
		time.Sleep(time.Second)
		check(t, answered(t, c), http.StatusOK, "timeout", "")

		// A lab copy readies the model with only a lab, and nothing else.
		f.readyOn("private", "lab")
		f.readyOn("mixed", "lab")
		time.Sleep(publicEvery)
		rec = answered(t, f.wait(t.Context(), privateWait))
		noAlice(rec)
		check(t, rec, 200, "ready", "private")
		r := check(t, answered(t, f.wait(t.Context(), mixedWait+"?timeout=0")), http.StatusOK, "timeout", "")
		if r.State == "ready" || r.CopiesReady != 0 {
			t.Errorf("mixed with a lab copy: %+v", r)
		}
		c = f.wait(t.Context(), bigWait+"?accept=fallback&timeout=1")
		time.Sleep(time.Second)
		r = check(t, answered(t, c), http.StatusOK, "timeout", "")
		if fb := r.Fallback; fb == nil || len(fb.Ready) != 0 || fb.Active {
			t.Errorf("fallbacks with lab copies only: %+v", fb)
		}

		// An open copy of a fallback is one anyone may fall back to.
		f.readyOn("mixed", "shared")
		time.Sleep(publicEvery)
		r = check(t, answered(t, f.wait(t.Context(), bigWait+"?accept=fallback")), 200, "fallback", "mixed")
		if fb := r.Fallback; fb == nil || strings.Join(fb.Ready, ",") != "mixed" || !fb.Active {
			t.Errorf("fallback %+v", fb)
		}
		check(t, answered(t, f.wait(t.Context(), mixedWait)), 200, "ready", "mixed")
	})
}

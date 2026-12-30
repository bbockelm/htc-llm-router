package fleet

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bbockelm/htc-llm-router/internal/fairshare"
	"github.com/bbockelm/htc-llm-router/internal/perf"
	"github.com/bbockelm/htc-llm-router/internal/pool"
	"github.com/bbockelm/htc-llm-router/internal/sched"
	"github.com/bbockelm/htc-llm-router/internal/store"
)

// The model fx has one deployment, k, at a fixed address.
const fixedKnobs = `
LLM_ROUTER_MODELS = m fx
LLM_MODEL_fx_DEPLOYMENTS = k
LLM_DEPLOYMENT_fx_k_URL = http://upstream.invalid/v1
LLM_DEPLOYMENT_fx_k_UPSTREAM_MODEL = served/fx
LLM_DEPLOYMENT_fx_k_HARDWARE = Big GPU
LLM_DEPLOYMENT_fx_k_SLOTS = 2
`

// fakeServer answers /v1/models as up says, and chat completions as an
// engine does.
type fakeServer struct {
	mu     sync.Mutex
	up     bool
	listed string
	checks int
	chats  int
}

func (s *fakeServer) set(up bool) {
	s.mu.Lock()
	s.up = up
	s.mu.Unlock()
}

func (s *fakeServer) counts() (checks, chats int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.checks, s.chats
}

func (s *fakeServer) RoundTrip(r *http.Request) (*http.Response, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	reply := func(code int, body string) (*http.Response, error) {
		return &http.Response{StatusCode: code, Status: http.StatusText(code), Header: http.Header{},
			Body: io.NopCloser(strings.NewReader(body))}, nil
	}
	if r.URL.Host != "upstream.invalid" {
		return nil, fmt.Errorf("sent to %s", r.URL)
	}
	switch r.URL.Path {
	case "/v1/models":
		s.checks++
		if !s.up {
			return nil, &netError{}
		}
		return reply(http.StatusOK, `{"data":[{"id":"`+s.listed+`"}]}`)
	case "/v1/chat/completions":
		s.chats++
		var body struct {
			Model     string
			MaxTokens int `json:"max_tokens"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			return nil, err
		}
		if body.Model != "served/fx" {
			return reply(http.StatusNotFound, "no such model "+body.Model)
		}
		var sse strings.Builder
		for range body.MaxTokens {
			sse.WriteString(`data: {"model":"served/fx","choices":[{"delta":{"content":"x"}}]}` + "\n\n")
		}
		fmt.Fprintf(&sse, `data: {"choices":[],"usage":{"prompt_tokens":100,"completion_tokens":%d}}`+"\n\ndata: [DONE]\n\n", body.MaxTokens)
		return reply(http.StatusOK, sse.String())
	}
	return reply(http.StatusNotFound, "")
}

type netError struct{}

func (*netError) Error() string { return "connection refused" }

func newFixedFleet(t *testing.T) (*Fleet, *fixedDep, *fakeServer, *removals) {
	t.Helper()
	f, p := newTestFleet(t, fixedKnobs)
	ledgers := fairshare.Ledgers{}
	for _, m := range f.cfg.Models {
		ledgers[m.Name] = fairshare.New(time.Hour, 1, nil)
	}
	f.SetScheduler(sched.New(f.cfg.Models, f.cfg.Queue, f.book, ledgers, f.Outlook, sched.Events{Quarantined: f.Quarantine}), "pin")
	if len(f.fixed) != 1 {
		t.Fatalf("%d fixed deployments", len(f.fixed))
	}
	srv := &fakeServer{listed: "served/fx"}
	x := f.fixed[0]
	x.up.rt = srv
	return f, x, srv, p
}

// state is the scheduler's view of the deployment, and the fleet's.
func state(f *Fleet, x *fixedDep) (string, Member) {
	ws := f.sched.Stats("fx").Workers
	if len(ws) != 1 {
		panic(fmt.Sprintf("workers %+v", ws))
	}
	for _, m := range f.Members() {
		if m.ID == x.id {
			return ws[0].State, m
		}
	}
	panic("not a member")
}

func TestFixedComesAndGoes(t *testing.T) {
	f, x, srv, _ := newFixedFleet(t)
	ctx := t.Context()
	k := perf.Key{Hardware: "Big GPU", Model: "fx", Deployment: "k"}

	s, m := state(f, x)
	if s != "draining" || m.Phase() != "unavailable" || m.Pending() || m.InService || !m.Fixed || m.Hardware != "Big GPU" ||
		m.Machine != "" || m.Job != "" || !f.Outlook("fx").Growable {
		t.Fatalf("before a check: %s %+v", s, m)
	}

	srv.set(true)
	f.checkFixed(ctx, x)
	s, m = state(f, x)
	if s != "ready" || m.Phase() != "in_service" || m.ReadySince.IsZero() || m.PrefillTPS <= 0 || f.Outlook("fx").Growable {
		t.Fatalf("answering: %s %+v", s, m)
	}
	// It does not go away as jobs do.
	if w := f.sched.Stats("fx").Workers[0]; !w.Reliable || w.Slots != 2 || w.Key.Hardware != "Big GPU" {
		t.Errorf("worker %+v", w)
	}
	if p, ok := f.book.Measured(k); !ok || p.Slots != 2 {
		t.Errorf("not benchmarked: %+v", p)
	}
	_, chats := srv.counts()

	// One failed check is tolerated; two are not.
	srv.set(false)
	f.checkFixed(ctx, x)
	if s, _ := state(f, x); s != "ready" {
		t.Fatalf("out of service after one failed check: %s", s)
	}
	f.checkFixed(ctx, x)
	s, m = state(f, x)
	if s != "draining" || m.Phase() != "unavailable" || m.State != "unreachable" || !f.Outlook("fx").Growable {
		t.Fatalf("not answering: %s %+v", s, m)
	}

	// Back, after another benchmark.
	srv.set(true)
	f.checkFixed(ctx, x)
	if s, _ := state(f, x); s != "ready" {
		t.Fatalf("back: %s", s)
	}
	if _, n := srv.counts(); n == chats {
		t.Error("not benchmarked again")
	}

	// A server that answers without the model is not healthy.
	srv.mu.Lock()
	srv.listed = "something/else"
	srv.mu.Unlock()
	f.checkFixed(ctx, x)
	f.checkFixed(ctx, x)
	if s, _ := state(f, x); s != "draining" {
		t.Fatalf("without the model: %s", s)
	}
}

// Requests that keep failing take it out of service until the next good check.
func TestFixedQuarantine(t *testing.T) {
	f, x, srv, _ := newFixedFleet(t)
	srv.set(true)
	f.checkFixed(t.Context(), x)
	for i := range 3 {
		l, err := f.sched.Acquire(t.Context(), &sched.Request{ID: fmt.Sprint(i), User: "u", Model: "fx", PromptTokens: 1, ExpectedOutput: 1})
		if err != nil {
			t.Fatal(err)
		}
		l.Release(sched.Failed)
	}
	if s, _ := state(f, x); s != "quarantined" {
		t.Fatalf("after three failures: %s", s)
	}
	select {
	case id := <-f.quarantined:
		if id != x.id {
			t.Errorf("quarantined %s", id)
		}
	default:
		t.Error("the fleet was not told")
	}
	f.checkFixed(t.Context(), x)
	if s, _ := state(f, x); s != "ready" {
		t.Fatalf("after a good check: %s", s)
	}
}

// The scaler submits nothing for a model at a fixed address and removes
// nothing, however busy it is or however long it has been idle.
func TestFixedIsNotScaled(t *testing.T) {
	f, x, srv, p := newFixedFleet(t)
	ctx := t.Context()
	fx := f.cfg.Model("fx")
	f.scale(ctx, fx) // out of service
	srv.set(true)
	f.checkFixed(ctx, x)
	select {
	case <-f.kick:
	default:
	}
	if f.Outlook("fx"); len(f.kick) != 0 {
		t.Error("asking about the model woke the scaler")
	}
	// Busy, with more waiting, and a request that fell back from it.
	var leases []*sched.Lease
	for i := range 2 {
		l, err := f.sched.Acquire(ctx, &sched.Request{ID: fmt.Sprint(i), User: "u", Model: "fx", PromptTokens: 1, ExpectedOutput: 1})
		if err != nil {
			t.Fatal(err)
		}
		leases = append(leases, l)
	}
	wctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		_, _ = f.sched.Acquire(wctx, &sched.Request{ID: "w", User: "u", Model: "fx", PromptTokens: 1, ExpectedOutput: 1})
	}()
	f.FellBack("fx", "m", 0)
	for range 3 {
		f.step(ctx)
	}
	for _, l := range leases {
		l.Release(sched.Succeeded)
	}
	// Idle for a long time.
	f.cfg.Scaling.IdleTimeout = 0
	for range 3 {
		f.step(ctx)
	}
	if len(p.submitted) != 0 || len(p.removed) != 0 {
		t.Errorf("submitted %v, removed %v", p.submitted, p.removed)
	}
	if s, m := state(f, x); s != "ready" || !m.InService {
		t.Errorf("after scaling: %s %+v", s, m)
	}
}

// A fixed deployment's capacity counts toward its model's; a model that has
// enough does not grow.
func TestFixedCapacityCounts(t *testing.T) {
	deps := []supply{{name: "d", max: 4, speed: 1}}
	ds := []demand{{interactiveRate: 0.5}}
	if add := grow(scaling, 0, 4, ds, deps); len(add) != 1 {
		t.Fatalf("without the fixed deployment: %v", add)
	}
	deps = append(deps, supply{name: "k", fixed: true, ready: 1, speed: 1})
	if add := grow(scaling, 0, 4, ds, deps); len(add) != 0 {
		t.Errorf("with it: %v", add)
	}
}

// Checks repeat every fixedEvery.
func TestFixedChecksRepeat(t *testing.T) {
	f, x, srv, _ := newFixedFleet(t)
	srv.set(true)
	f.checkFixed(t.Context(), x)
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			f.watchFixed(ctx, x)
			close(done)
		}()
		synctest.Wait()
		n0, _ := srv.counts()
		time.Sleep(fixedEvery - time.Millisecond)
		synctest.Wait()
		if n, _ := srv.counts(); n != n0 {
			t.Errorf("checked again before %v", fixedEvery)
		}
		srv.set(false)
		time.Sleep(2 * fixedEvery)
		synctest.Wait()
		if s, _ := state(f, x); s != "draining" {
			t.Errorf("after two failed checks: %s", s)
		}
		if n, _ := srv.counts(); n != n0+2 {
			t.Errorf("%d checks in %v", n-n0, 2*fixedEvery)
		}
		cancel()
		<-done
	})
}

// A job left from when a deployment ran jobs is removed once it is at a fixed
// address.
func TestJobOfAFixedDeploymentIsRemoved(t *testing.T) {
	f, _, _, p := newFixedFleet(t)
	f.workers["old"] = &member{Worker: store.Worker{ID: "old", Model: "fx", Deployment: "k", Endpoints: encode(f.endpoints())}, connected: true}
	f.reconcile(t.Context(), []pool.Job{{ID: "5.0", WorkerID: "old", State: pool.Running}})
	if !slices.Equal(p.removed, []string{"5.0"}) {
		t.Errorf("removed %v", p.removed)
	}
}

// m runs on k, at a fixed address, and on d, in jobs.
const mixedKnobs = `
LLM_MODEL_m_DEPLOYMENTS = k d
LLM_MODEL_m_MAX_WORKERS = 4
LLM_DEPLOYMENT_m_k_URL = http://upstream.invalid/v1
LLM_DEPLOYMENT_m_k_UPSTREAM_MODEL = served/fx
LLM_DEPLOYMENT_m_k_HARDWARE = Big GPU
LLM_DEPLOYMENT_m_k_SLOTS = 2
`

func newMixedFleet(t *testing.T) (*Fleet, *fixedDep, *fakeServer, *removals) {
	t.Helper()
	f, p := newTestFleet(t, mixedKnobs)
	ledgers := fairshare.Ledgers{"m": fairshare.New(time.Hour, 1, nil)}
	f.SetScheduler(sched.New(f.cfg.Models, f.cfg.Queue, f.book, ledgers, f.Outlook, sched.Events{}), "pin")
	srv := &fakeServer{listed: "served/fx"}
	x := f.fixed[0]
	x.up.rt = srv
	return f, x, srv, p
}

// The scaler's supply is the deployments that run jobs.
func TestMixedSupply(t *testing.T) {
	f, _, _, _ := newMixedFleet(t)
	f.mu.Lock()
	deps := f.supply(f.cfg.Model("m"), time.Now())
	f.mu.Unlock()
	if len(deps) != 1 || deps[0].name != "d" {
		t.Errorf("supply %+v", deps)
	}
}

// Jobs go to the deployment that runs them, though the fixed one is listed
// first and is out of service.
func TestMixedSubmitsJobsOnly(t *testing.T) {
	f, _, _, p := newMixedFleet(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		_, _ = f.sched.Acquire(ctx, &sched.Request{ID: "r", User: "u", Model: "m", PromptTokens: 1, ExpectedOutput: 1})
	}()
	for f.sched.Stats("m").Queued[sched.Interactive] == 0 {
		runtime.Gosched()
	}
	f.scale(t.Context(), f.cfg.Model("m"))
	if len(p.deployments) == 0 || slices.ContainsFunc(p.deployments, func(d string) bool { return d != "d" }) {
		t.Errorf("submitted to %v", p.deployments)
	}
}

// The fixed deployment's capacity counts toward its model's: load it can take
// starts no job.
func TestMixedCountsFixedCapacity(t *testing.T) {
	f, x, srv, p := newMixedFleet(t)
	ctx := t.Context()
	srv.set(true)
	f.checkFixed(ctx, x)
	f.book.SetBenchmark(x.key(), 2, 1000, map[int]float64{1: 50, 2: 50}, time.Now())
	l, err := f.sched.Acquire(ctx, &sched.Request{ID: "r", User: "u", Model: "m", PromptTokens: 1000, ExpectedOutput: 1000})
	if err != nil {
		t.Fatal(err)
	}
	defer l.Release(sched.Succeeded)
	st := f.sched.Stats("m")
	need := required(f.cfg.Scaling, demand{interactiveRate: st.Rate[sched.Interactive]}, 0)
	if need <= negligible || need >= st.Workers[0].Speed {
		t.Fatalf("the test needs a load the fixed deployment can take: %v of %v", need, st.Workers[0].Speed)
	}
	f.scale(ctx, f.cfg.Model("m"))
	if len(p.submitted) != 0 {
		t.Errorf("submitted %v", p.deployments)
	}
}

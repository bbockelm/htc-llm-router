package sched

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bbockelm/htc-llm-router/internal/config"
	"github.com/bbockelm/htc-llm-router/internal/fairshare"
	"github.com/bbockelm/htc-llm-router/internal/perf"
)

// m runs on lab, which allows alice and the gateway gw, and on shared, which
// is open. closed runs only on lab. small, a fallback, runs on lab and shared.
type rsFixture struct {
	*Scheduler
	out    map[string]Outlook
	fellBy []config.Access
	t      *testing.T
}

func setupRestricted(t *testing.T) *rsFixture {
	q := config.Queue{
		Interactive:        config.ClassLimits{MaxWait: config.Duration(30 * time.Second), MaxQueued: 100},
		Batch:              config.ClassLimits{MaxWait: config.Duration(10 * time.Minute), MaxQueued: 1000},
		InteractiveReserve: new(0), MaxPreemptions: new(3),
	}
	expect := config.Expect{PrefillTPS: 1e9, DecodeTPS: 100}
	lab := func() *config.Deployment {
		return &config.Deployment{Name: "lab", Slots: 1, Expect: expect, AllowedUsers: []string{"alice"}, AllowedGateways: []string{"gw"}}
	}
	shared := func() *config.Deployment { return &config.Deployment{Name: "shared", Slots: 1, Expect: expect} }
	ms := []*config.Model{
		{Name: "m", Deployments: []*config.Deployment{lab(), shared()}},
		{Name: "closed", Deployments: []*config.Deployment{lab()}},
		{Name: "small", Deployments: []*config.Deployment{lab(), shared()}},
	}
	f := &rsFixture{t: t, out: map[string]Outlook{}}
	ledgers := fairshare.Ledgers{}
	for _, m := range ms {
		ledgers[m.Name] = fairshare.New(time.Hour, 1, nil)
	}
	f.Scheduler = New(ms, q, perf.NewBook(ms, nil), ledgers, func(model string) Outlook {
		if o, ok := f.out[model]; ok {
			return o
		}
		return Outlook{Growable: true}
	}, Events{FellBack: func(_, _ string, a config.Access) { f.fellBy = append(f.fellBy, a) }})
	return f
}

func (f *rsFixture) worker(model, dep, id string) {
	f.AddWorker(&Worker{ID: id, Key: perf.Key{Hardware: "h", Model: model, Deployment: dep}, Slots: 1, KVBlocks: 100})
}

func rsReq(user, gateway, model string, c Class) *Request {
	return &Request{ID: user, User: user, Gateway: gateway, Vouched: true, Model: model, Class: c, PromptTokens: 1, ExpectedOutput: 100}
}

func (f *rsFixture) wait(ctx context.Context, r *Request) <-chan *Lease {
	ch := make(chan *Lease, 1)
	go func() {
		l, err := f.Acquire(ctx, r)
		if err != nil {
			if ctx.Err() == nil {
				f.t.Errorf("%s: %v", r.User, err)
			}
			return
		}
		ch <- l
	}()
	synctest.Wait()
	return ch
}

// A request the lab does not allow waits for the busy shared worker, though
// the lab's is idle; one it allows takes the lab's.
func TestIneligibleNeverOnRestrictedWorker(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupRestricted(t)
		f.worker("m", "shared", "s")
		hold, err := f.Acquire(t.Context(), rsReq("carol", "", "m", Interactive))
		if err != nil || hold.Worker.ID != "s" {
			t.Fatalf("%v %v", hold, err)
		}
		f.worker("m", "lab", "l")
		bob := f.wait(t.Context(), rsReq("bob", "", "m", Interactive))
		if l := granted(bob); l != nil {
			t.Fatalf("bob was given %s", l.Worker.ID)
		}
		alice := f.wait(t.Context(), rsReq("alice", "", "m", Interactive))
		if l := granted(alice); l == nil || l.Worker.ID != "l" {
			t.Fatalf("alice got %v", l)
		}
		if l := granted(bob); l != nil {
			t.Fatalf("bob was given %s", l.Worker.ID)
		}
		hold.Release(Succeeded)
		synctest.Wait()
		if l := granted(bob); l == nil || l.Worker.ID != "s" {
			t.Fatalf("bob got %v", l)
		}
	})
}

// A request the lab allows, by user or by gateway, goes to the open worker
// when the lab's is busy.
func TestEligibleUsesBoth(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupRestricted(t)
		f.worker("m", "lab", "l")
		via, err := f.Acquire(t.Context(), rsReq("dave", "gw", "m", Interactive))
		if err != nil || via.Worker.ID != "l" {
			t.Fatalf("through gw: %v %v", via, err)
		}
		f.worker("m", "shared", "s")
		alice := f.wait(t.Context(), rsReq("alice", "", "m", Interactive))
		if l := granted(alice); l == nil || l.Worker.ID != "s" {
			t.Fatalf("alice got %v", l)
		}
	})
}

// A model with only restricted deployments refuses others at once.
func TestAllRestrictedIsForbidden(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupRestricted(t)
		if _, err := f.Acquire(t.Context(), rsReq("bob", "other", "closed", Interactive)); !errors.Is(err, ErrForbidden) {
			t.Fatalf("bob: %v", err)
		}
		f.worker("closed", "lab", "l")
		l, err := f.Acquire(t.Context(), rsReq("alice", "", "closed", Interactive))
		if err != nil || l.Worker.ID != "l" {
			t.Fatalf("alice: %v %v", l, err)
		}
	})
}

// Capacity that may still come counts only for the requests that may use it:
// with only the lab able to grow, a request it does not allow is refused, and
// one it allows waits.
func TestOutlookIsNarrowed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupRestricted(t)
		f.out["m"] = Outlook{Growable: true, Pending: 1, Deployments: map[string]Outlook{
			"lab": {Growable: true, Pending: 1}, "shared": {},
		}}
		if _, err := f.Acquire(t.Context(), rsReq("bob", "", "m", Interactive)); !errors.Is(err, ErrUnavailable) {
			t.Fatalf("bob: %v", err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		alice := f.wait(ctx, rsReq("alice", "", "m", Interactive))
		if f.Stats("m").Queued[Interactive] != 1 {
			t.Fatal("alice is not waiting")
		}
		cancel()
		synctest.Wait()
		if granted(alice) != nil {
			t.Fatal("alice was given a worker")
		}
	})
}

// A request falls back only to a worker it may use.
func TestFallbackRespectsRestriction(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupRestricted(t)
		f.worker("small", "lab", "sl")
		r := rsReq("bob", "", "m", Interactive)
		r.FallbackAfter = time.Minute
		r.Fallbacks = []Alternative{{Model: "small", PromptTokens: 1, ExpectedOutput: 100}}
		got := f.wait(t.Context(), r)
		time.Sleep(2 * time.Minute)
		synctest.Wait()
		if l := granted(got); l != nil {
			t.Fatalf("bob fell back to %s", l.Worker.ID)
		}
		f.worker("small", "shared", "ss")
		synctest.Wait()
		if l := granted(got); l == nil || l.Worker.ID != "ss" || r.FellBackFrom() != "m" {
			t.Fatalf("bob got %v from %q", l, r.FellBackFrom())
		}

		a := rsReq("alice", "", "m", Interactive)
		a.FallbackAfter = time.Minute
		a.Fallbacks = []Alternative{{Model: "small", PromptTokens: 1, ExpectedOutput: 100}}
		got = f.wait(t.Context(), a)
		time.Sleep(2 * time.Minute)
		synctest.Wait()
		if l := granted(got); l == nil || l.Worker.ID != "sl" {
			t.Fatalf("alice got %v", l)
		}
		m := config.Model{Deployments: []*config.Deployment{{Name: "lab", AllowedUsers: []string{"alice"}}}}
		if len(f.fellBy) != 2 || f.fellBy[0] != 0 || f.fellBy[1] != m.Access("alice", "", true) {
			t.Errorf("fell back with access %v", f.fellBy)
		}
	})
}

// A request the lab does not allow does not push batch work off it.
func TestNoPreemptionOnRestrictedWorker(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupRestricted(t)
		f.worker("m", "lab", "l")
		batch, err := f.Acquire(t.Context(), rsReq("alice", "", "m", Batch))
		if err != nil {
			t.Fatal(err)
		}
		bob := f.wait(t.Context(), rsReq("bob", "", "m", Interactive))
		if batch.Context().Err() != nil || granted(bob) != nil {
			t.Fatal("bob preempted alice's batch request on the lab's worker")
		}
		alice := f.wait(t.Context(), rsReq("alice2", "gw", "m", Interactive))
		if !errors.Is(context.Cause(batch.Context()), ErrPreempted) {
			t.Fatal("an allowed interactive request did not preempt")
		}
		batch.Release(Neutral)
		synctest.Wait()
		if l := granted(alice); l == nil || l.Worker.ID != "l" {
			t.Fatalf("alice2 got %v", l)
		}
	})
}

// The load is split by access.
func TestDemandIsSplit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupRestricted(t)
		f.wait(t.Context(), rsReq("bob", "", "m", Interactive))
		f.wait(t.Context(), rsReq("alice", "", "m", Batch))
		f.wait(t.Context(), rsReq("carol", "gw", "m", Batch))
		st := f.Stats("m")
		lab := config.Access(1)
		if len(st.Demand) != 2 || st.Demand[0].Queued[Interactive] != 1 || st.Demand[0].Queued[Batch] != 0 ||
			st.Demand[lab].Queued[Batch] != 2 || st.Demand[lab].Rate[Batch] <= 0 || st.Demand[0].Rate[Batch] != 0 {
			t.Errorf("%+v %+v", st.Demand[0], st.Demand[lab])
		}
	})
}

// A model whose only ready worker is one the request may not use counts as
// having none: the request falls back.
func TestFallbackPastARestrictedWorker(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupRestricted(t)
		f.worker("m", "lab", "l")
		f.worker("small", "shared", "ss")
		r := rsReq("bob", "", "m", Interactive)
		r.FallbackAfter = time.Minute
		r.Fallbacks = []Alternative{{Model: "small", PromptTokens: 1, ExpectedOutput: 100}}
		got := f.wait(t.Context(), r)
		time.Sleep(2 * time.Minute)
		synctest.Wait()
		if l := granted(got); l == nil || l.Worker.ID != "ss" {
			t.Fatalf("bob got %v", l)
		}
	})
}

// A user the caller names itself, unvouched, is not one of the lab's.
func TestUnvouchedUserIsNoOnes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupRestricted(t)
		f.worker("m", "lab", "l")
		r := rsReq("alice", "", "m", Interactive)
		r.Vouched = false
		got := f.wait(t.Context(), r)
		if l := granted(got); l != nil {
			t.Fatalf("unvouched alice was given %s", l.Worker.ID)
		}
		if d := f.Stats("m").Demand[0]; d == nil || d.Queued[Interactive] != 1 {
			t.Errorf("unvouched alice's demand is not others': %+v", f.Stats("m").Demand)
		}
		c := rsReq("alice", "", "closed", Interactive)
		c.Vouched = false
		if _, err := f.Acquire(t.Context(), c); !errors.Is(err, ErrForbidden) {
			t.Fatalf("closed: %v", err)
		}
	})
}

// A request for a model closed to its caller falls back without waiting, to a
// worker it may use; until one is free, it is demand for that fallback and not
// for the model. Without a fallback it may use, it is refused.
func TestClosedModelFallsBack(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupRestricted(t)
		f.worker("small", "lab", "sl")
		r := rsReq("bob", "", "closed", Interactive)
		r.FallbackAfter = time.Hour
		r.Fallbacks = []Alternative{{Model: "small", PromptTokens: 1, ExpectedOutput: 100}}
		got := f.wait(t.Context(), r)
		if l := granted(got); l != nil {
			t.Fatalf("bob was given %s", l.Worker.ID)
		}
		if d := f.Stats("small").Demand[0]; d == nil || d.Queued[Interactive] != 1 || d.QueuedWork[Interactive] <= 0 {
			t.Errorf("small's demand: %+v", f.Stats("small").Demand)
		}
		if len(f.Stats("closed").Demand) != 0 {
			t.Errorf("closed's demand: %+v", f.Stats("closed").Demand)
		}
		f.worker("small", "shared", "ss")
		synctest.Wait()
		if l := granted(got); l == nil || l.Worker.ID != "ss" || r.FellBackFrom() != "closed" {
			t.Fatalf("bob got %v from %q", l, r.FellBackFrom())
		}
		// Bob cannot use closed, so he does not want it.
		if len(f.fellBy) != 0 {
			t.Errorf("closed counts as wanted by %v", f.fellBy)
		}

		b := rsReq("bob", "", "closed", Batch)
		b.Fallbacks = r.Fallbacks
		if _, err := f.Acquire(t.Context(), b); !errors.Is(err, ErrForbidden) {
			t.Errorf("batch: %v", err)
		}
		n := rsReq("bob", "", "closed", Interactive)
		n.Fallbacks = []Alternative{{Model: "closed"}}
		if _, err := f.Acquire(t.Context(), n); !errors.Is(err, ErrForbidden) {
			t.Errorf("with no fallback bob may use: %v", err)
		}
	})
}

// Each waiting interactive request frees one slot, on a worker it may use.
// Outsiders waiting for the busy shared worker preempt nothing on the lab, and
// one request the lab allows preempts one of its batch requests, not three.
func TestPreemptOnlyForWhoMayUse(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupRestricted(t)
		f.worker("m", "shared", "s")
		hold, err := f.Acquire(t.Context(), rsReq("carol", "", "m", Interactive))
		if err != nil || hold.Worker.ID != "s" {
			t.Fatal(hold, err)
		}
		var batches []*Lease
		for i := range 3 {
			id := fmt.Sprintf("l%d", i)
			f.worker("m", "lab", id)
			r := rsReq("alice", "", "m", Batch)
			r.ID = id
			b, err := f.Acquire(t.Context(), r)
			if err != nil {
				t.Fatal(err)
			}
			batches = append(batches, b)
		}
		preempted := func() int {
			n := 0
			for _, b := range batches {
				if errors.Is(context.Cause(b.Context()), ErrPreempted) {
					n++
				}
			}
			return n
		}
		for i := range 2 {
			f.wait(t.Context(), rsReq(fmt.Sprintf("bob%d", i), "", "m", Interactive))
		}
		if n := preempted(); n != 0 {
			t.Errorf("outsiders preempted %d lab batch requests", n)
		}
		f.wait(t.Context(), rsReq("alice2", "gw", "m", Interactive))
		if n := preempted(); n != 1 {
			t.Errorf("one lab interactive request preempted %d lab batch requests", n)
		}
		for _, b := range batches {
			b.Release(Neutral)
		}
		hold.Release(Succeeded)
		synctest.Wait()
	})
}

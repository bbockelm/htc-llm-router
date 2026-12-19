package sched

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bbockelm/htc-llm-router/internal/config"
	"github.com/bbockelm/htc-llm-router/internal/fairshare"
	"github.com/bbockelm/htc-llm-router/internal/kvhash"
	"github.com/bbockelm/htc-llm-router/internal/perf"
)

// The test model decodes 100 tokens/s in all and reads prompts in no time, so a
// request for 100 tokens costs one GPU-second.
type fixture struct {
	*Scheduler
	ledger *fairshare.Ledger
	out    Outlook
	t      *testing.T
}

func setup(t *testing.T, mod func(*config.Queue)) *fixture {
	q := config.Queue{
		Interactive:        config.ClassLimits{MaxWait: config.Duration(30 * time.Second), MaxQueued: 100},
		Batch:              config.ClassLimits{MaxWait: config.Duration(10 * time.Minute), MaxQueued: 1000},
		InteractiveReserve: new(0), MaxPreemptions: new(3),
	}
	if mod != nil {
		mod(&q)
	}
	var ms []*config.Model
	for _, name := range []string{"m", "other"} {
		ms = append(ms, &config.Model{Name: name, Deployments: []*config.Deployment{{Name: "d", Slots: 1,
			Expect: config.Expect{PrefillTPS: 1e9, DecodeTPS: 100}}}})
	}
	f := &fixture{t: t, ledger: fairshare.New(time.Hour, 1, map[string]float64{"vip": 3}), out: Outlook{Growable: true}}
	f.Scheduler = New(ms, q, perf.NewBook(ms, nil), fairshare.Ledgers{"m": f.ledger, "other": fairshare.New(time.Hour, 1, nil)},
		func(string) Outlook { return f.out }, Events{})
	return f
}

func (f *fixture) worker(id string, slots int) {
	w := &Worker{ID: id, Key: perf.Key{Hardware: "h", Model: "m", Deployment: "d"}, Slots: slots, KVBlocks: 100}
	f.AddWorker(w)
}

func req(user string, c Class) *Request {
	return &Request{User: user, Model: "m", Class: c, PromptTokens: 1, ExpectedOutput: 100}
}

// submit queues a request and calls run when it has a worker.
func (f *fixture) submit(r *Request, run func(*Lease)) {
	f.t.Helper()
	go func() {
		l, err := f.Acquire(f.t.Context(), r)
		if err != nil {
			if f.t.Context().Err() == nil {
				f.t.Errorf("%s: %v", r.User, err)
			}
			return
		}
		run(l)
	}()
	synctest.Wait()
}

func TestInteractiveGoesFirst(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setup(t, func(q *config.Queue) { q.MaxPreemptions = new(0) })
		f.worker("w", 1)
		hold, err := f.Acquire(t.Context(), req("x", Batch))
		if err != nil {
			t.Fatal(err)
		}
		var order []string
		for i, r := range []*Request{req("a", Batch), req("b", Interactive), req("a", Batch), req("c", Interactive)} {
			f.submit(r, func(l *Lease) {
				order = append(order, fmt.Sprintf("%d%s", i, r.Class))
				l.Release(Succeeded)
			})
			time.Sleep(time.Second)
		}
		hold.Release(Succeeded)
		synctest.Wait()
		if want := []string{"1interactive", "3interactive", "0batch", "2batch"}; !slices.Equal(order, want) {
			t.Errorf("got %v, want %v", order, want)
		}
	})
}

// Two users with the same demand get the same GPU time, and one with three
// shares gets three times as much, however many requests each has queued.
func TestFairshare(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setup(t, nil)
		f.worker("w", 1)
		served := map[string]int{}
		run := func(r *Request) func(*Lease) {
			return func(l *Lease) {
				select {
				case <-time.After(time.Second):
				case <-t.Context().Done():
					return
				}
				l.Charge(0, 0, 100)
				served[r.User]++
				l.Release(Succeeded)
			}
		}
		for _, u := range []struct {
			name string
			n    int
		}{{"hog", 400}, {"small", 100}, {"vip", 300}} {
			for range u.n {
				r := req(u.name, Batch)
				f.submit(r, run(r))
			}
		}
		time.Sleep(250 * time.Second)
		synctest.Wait()
		if d := served["hog"] - served["small"]; d < -2 || d > 2 {
			t.Errorf("equal shares were served unequally: %v", served)
		}
		if r := float64(served["vip"]) / float64(served["small"]); r < 2.7 || r > 3.3 {
			t.Errorf("a triple share got %.1f times as much: %v", r, served)
		}
		for _, u := range f.Stats("m").Users {
			if b := u.Classes[Batch]; math.Abs(b.Got-float64(served[u.User])) > 1e-6 || math.Abs(b.Owed) > 3 || math.Abs(b.Got/b.Fair-1) > 0.06 {
				t.Errorf("the meter does not call this fair: %+v", u)
			}
		}
	})
}

// What a user does with one model has no bearing on another.
func TestModelsAreSeparate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setup(t, nil)
		f.worker("w", 1)
		f.AddWorker(&Worker{ID: "o", Key: perf.Key{Hardware: "h", Model: "other", Deployment: "d"}, Slots: 1})
		on := func(model, user string, c Class) *Request {
			r := req(user, c)
			r.Model = model
			return r
		}
		// a uses "other" while b waits for it.
		l, _ := f.Acquire(t.Context(), on("other", "a", Interactive))
		f.submit(on("other", "b", Interactive), func(*Lease) {})
		batch, _ := f.Acquire(t.Context(), on("m", "c", Batch))
		if batch.Context().Err() != nil {
			t.Error("batch was pushed off by an interactive request for another model")
		}
		l.Charge(0, 0, 1000)
		batch.Charge(0, 0, 100) // charged although nobody waits for m
		for model, want := range map[string]map[string]float64{"m": {"c": 1}, "other": {"a": 10}} {
			for _, u := range f.Stats(model).Users {
				if w, ok := want[u.User]; ok && math.Abs(u.Usage-w) > 0.01 {
					t.Errorf("usage of %s by %s is %v, want %v", model, u.User, u.Usage, w)
				} else if !ok && u.Queued == 0 {
					t.Errorf("%s is not a user of %s", u.User, model)
				}
			}
		}
		// On m, a counts as new in spite of the usage above.
		if p := f.ledger.Priority("a", 0, time.Now()); p != 0 {
			t.Errorf("priority of a on m is %v", p)
		}
	})
}

func TestLoad(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setup(t, nil)
		time.Sleep(time.Hour) // no workers, no load
		f.worker("w", 2)
		time.Sleep(10 * time.Second)
		a, _ := f.Acquire(t.Context(), req("a", Interactive))
		time.Sleep(5 * time.Second)
		b, _ := f.Acquire(t.Context(), req("b", Batch))
		b.Commit()
		f.submit(req("c", Batch), func(l *Lease) { l.Release(Succeeded) })
		time.Sleep(3 * time.Second)
		st := f.Stats("m")
		if st.QueuedUsers[Batch] != 1 || st.QueuedUsers[Interactive] != 0 {
			t.Errorf("queued users: %v", st.QueuedUsers)
		}
		f.Drain("w") // its free slots no longer count
		a.Release(Succeeded)
		time.Sleep(4 * time.Second)
		b.Release(Succeeded)
		time.Sleep(time.Hour)
		l := f.Stats("m").Load
		if l.SlotSeconds != 2*18+4 || l.Busy[Interactive] != 8 || l.Busy[Batch] != 7 || l.Waiting[Interactive] != 0 {
			t.Errorf("%+v", l)
		}
		if l.Waiting[Batch] != 3+4+3600 {
			t.Errorf("batch waited %v s", l.Waiting[Batch])
		}
	})
}

// Interactive requests going first is not unfair to batch users; batch users
// are compared with each other.
func TestMeterIsPerClass(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setup(t, func(q *config.Queue) { q.MaxPreemptions = new(0) })
		f.worker("w", 1)
		run := func(l *Lease) {
			select {
			case <-time.After(time.Second):
			case <-t.Context().Done():
				return
			}
			l.Charge(0, 0, 100)
			l.Release(Succeeded)
		}
		for range 20 {
			f.submit(req("chat", Interactive), run)
		}
		for range 50 {
			f.submit(req("a", Batch), run)
			f.submit(req("b", Batch), run)
		}
		time.Sleep(60*time.Second + time.Millisecond)
		users := map[string]UserStat{}
		for _, u := range f.Stats("m").Users {
			users[u.User] = u
		}
		if c := users["chat"].Classes[Interactive]; c.Got != 20 || c.Fair != 20 || c.Started != 20 {
			t.Errorf("chat: %+v", c)
		}
		for _, u := range []string{"a", "b"} {
			if c := users[u].Classes[Batch]; math.Abs(c.Got-20) > 1 || math.Abs(c.Owed) > 1 || c.Started < 20 {
				t.Errorf("%s: %+v", u, c)
			}
			if _, ok := users[u].Classes[Interactive]; ok {
				t.Errorf("%s has an interactive entry", u)
			}
		}
	})
}

func TestReserveKeepsASlotForInteractive(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setup(t, func(q *config.Queue) { q.InteractiveReserve = new(1) })
		f.worker("w", 3)
		running := 0
		for range 3 {
			f.submit(req("a", Batch), func(*Lease) { running++ })
		}
		if running != 2 {
			t.Errorf("%d batch requests on 3 slots with one reserved", running)
		}
		got := false
		f.submit(req("b", Interactive), func(*Lease) { got = true })
		if !got {
			t.Error("interactive request waits although a slot is reserved for it")
		}
	})
}

func TestPreemption(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setup(t, func(q *config.Queue) { q.MaxPreemptions = new(1) })
		f.worker("w", 2)
		old, young := req("a", Batch), req("a", Batch)
		l1, _ := f.Acquire(t.Context(), old)
		time.Sleep(time.Second)
		l2, _ := f.Acquire(t.Context(), young)

		got := false
		f.submit(req("b", Interactive), func(*Lease) { got = true })
		if l1.Context().Err() != nil || !errors.Is(context.Cause(l2.Context()), ErrPreempted) {
			t.Fatalf("want the younger one preempted: %v, %v", context.Cause(l1.Context()), context.Cause(l2.Context()))
		}
		if l2.Commit() {
			t.Error("a preempted lease can still commit")
		}
		l2.Release(Neutral)
		synctest.Wait()
		if !got {
			t.Fatal("interactive request did not get the slot")
		}

		// The preempted request is next in line, and is not pushed off again.
		var l3 *Lease
		f.submit(young, func(l *Lease) { l3 = l })
		l1.Release(Succeeded)
		synctest.Wait()
		if l3 == nil {
			t.Fatal("preempted request was not served next")
		}
		f.submit(req("b", Interactive), func(*Lease) {})
		if l3.Context().Err() != nil {
			t.Error("preempted more often than allowed")
		}
	})
}

func TestCommittedIsNotPreempted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setup(t, nil)
		f.worker("w", 1)
		l, _ := f.Acquire(t.Context(), req("a", Batch))
		if !l.Commit() {
			t.Fatal("cannot commit")
		}
		f.submit(req("b", Interactive), func(*Lease) {})
		if l.Context().Err() != nil {
			t.Error("preempted after output reached the client")
		}
	})
}

func TestLostWorker(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setup(t, nil)
		f.worker("w1", 1)
		r := req("a", Interactive)
		l, _ := f.Acquire(t.Context(), r)
		f.worker("w2", 1)
		f.RemoveWorker("w1")
		if !errors.Is(context.Cause(l.Context()), ErrWorkerLost) {
			t.Fatal(context.Cause(l.Context()))
		}
		l.Release(Failed)
		l, err := f.Acquire(t.Context(), r)
		if err != nil || l.Worker.ID != "w2" {
			t.Fatalf("%v %v", l, err)
		}
		if p := f.ledger.Priority("a", 0, time.Now()); p != 0 {
			t.Errorf("charged for lost work: %v", p)
		}
	})
}

func TestFailedWorkerIsAvoidedThenQuarantined(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setup(t, nil)
		var bad []string
		f.events.Quarantined = func(w string) { bad = append(bad, w) }
		f.worker("w1", 4)
		for range 3 {
			l, _ := f.Acquire(t.Context(), req("a", Interactive))
			l.Release(Failed)
		}
		if !slices.Equal(bad, []string{"w1"}) {
			t.Fatalf("quarantined %v", bad)
		}
		f.worker("w2", 4)
		f.worker("w3", 4)
		r := req("a", Interactive)
		l, _ := f.Acquire(t.Context(), r)
		first := l.Worker.ID
		l.Release(Failed)
		if l, _ = f.Acquire(t.Context(), r); l.Worker.ID == first || l.Worker.ID == "w1" {
			t.Errorf("retried on %s after it failed on %s", l.Worker.ID, first)
		}
	})
}

// A worker resumed after quarantine starts with its failures forgiven: one more
// does not quarantine it again.
func TestResumeForgivesFailures(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setup(t, nil)
		var bad []string
		f.events.Quarantined = func(w string) { bad = append(bad, w) }
		f.worker("w1", 4)
		for range 3 {
			l, _ := f.Acquire(t.Context(), req("a", Interactive))
			l.Release(Failed)
		}
		f.Resume("w1")
		time.Sleep(retryDelay)
		l, _ := f.Acquire(t.Context(), req("b", Interactive))
		l.Release(Failed)
		if !slices.Equal(bad, []string{"w1"}) {
			t.Fatalf("quarantined %v", bad)
		}
	})
}

// With one worker, a request that failed there waits for the worker to answer
// something else, or for retryDelay, before it goes back.
func TestFailedRequestWaitsBeforeTheSameWorker(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setup(t, nil)
		f.worker("w", 2)
		for _, wake := range []string{"a success", "time"} {
			r := req("a", Interactive)
			l, _ := f.Acquire(t.Context(), r)
			l.Release(Failed)
			failed := time.Now()
			got := make(chan *Lease)
			go func() {
				l, _ := f.Acquire(t.Context(), r)
				got <- l
			}()
			synctest.Wait()
			select {
			case <-got:
				t.Fatalf("waking by %s: back on the worker at once", wake)
			default:
			}
			if wake == "a success" {
				l, _ := f.Acquire(t.Context(), req("b", Interactive))
				l.Release(Succeeded)
			}
			l = <-got
			if d := time.Since(failed); (wake == "time") != (d >= retryDelay) {
				t.Errorf("waking by %s: waited %v", wake, d)
			}
			l.Release(Succeeded)
		}
	})
}

// The request is charged once, for the longest answer, over all its attempts.
func TestRetriesAreChargedOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setup(t, nil)
		f.worker("w", 1)
		go func() { _, _ = f.Acquire(t.Context(), req("other", Batch)) }()
		synctest.Wait()
		f.worker("w2", 1)
		r := req("a", Interactive)
		l, _ := f.Acquire(t.Context(), r)
		go func() { _, _ = f.Acquire(t.Context(), req("other", Batch)) }() // contention
		synctest.Wait()
		// The prompt is all cached, so it costs nothing, but it counts.
		l.Charge(200, 200, 50)
		l.Release(Neutral)
		// That freed slot went to the other user; take back a worker.
		f.worker("w3", 1)
		l, _ = f.Acquire(t.Context(), r)
		go func() { _, _ = f.Acquire(t.Context(), req("other", Batch)) }()
		synctest.Wait()
		l.Charge(0, 0, 50)
		l.Charge(200, 200, 100)
		if got := f.ledger.Priority("a", 0, time.Now()); math.Abs(got-1) > 0.01 {
			t.Errorf("charged %.2f GPU-seconds for 100 tokens, want 1", got)
		}
		var got fairshare.Tokens
		for _, e := range f.ledger.Snapshot(time.Now()) {
			if e.User == "a" {
				got = e.Tokens
			}
		}
		if want := (fairshare.Tokens{Prompt: 200, Cached: 200, Output: 100}); got != want {
			t.Errorf("counted %+v, want %+v", got, want)
		}
	})
}

// The wait that decides throttling is the user's own: it grows with what the
// user has queued, and not with what somebody else has.
func TestThrottlingSparesLightUsers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setup(t, nil)
		f.out = Outlook{Growable: false}
		f.worker("w", 1)
		refused := 0
		var te *ThrottledError
		for range 100 {
			go func() {
				if _, err := f.Acquire(t.Context(), req("hog", Interactive)); errors.As(err, &te) {
					refused++
				}
			}()
			synctest.Wait()
		}
		if refused < 60 || refused > 75 {
			t.Errorf("%d of 100 refused; about 30 s of work fits in the queue", refused)
		}
		if te == nil || te.RetryAfter < time.Second {
			t.Errorf("retry after: %+v", te)
		}
		ok := true
		go func() {
			_, err := f.Acquire(t.Context(), req("light", Interactive))
			ok = !errors.As(err, &te)
		}()
		synctest.Wait()
		if !ok {
			t.Error("a user with nothing queued was refused because of somebody else's queue")
		}
		// While there is room to grow, nobody is refused.
		f.out = Outlook{Growable: true}
		before := refused
		go func() {
			if _, err := f.Acquire(t.Context(), req("hog", Interactive)); errors.As(err, &te) {
				refused++
			}
		}()
		synctest.Wait()
		if refused != before {
			t.Error("refused although more workers can be added")
		}
	})
}

func TestPrefixAffinity(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setup(t, nil)
		f.book.SetBenchmark(perf.Key{Hardware: "h", Model: "m", Deployment: "d"}, 4, 1000, map[int]float64{1: 50, 4: 25}, time.Now())
		f.worker("w1", 4)
		f.worker("w2", 4)
		long := make([]byte, 20*kvhash.BlockBytes)
		mk := func(user string) *Request {
			r := req(user, Interactive)
			r.Prefix, r.PromptTokens = kvhash.Chain("m", long), 20*256
			return r
		}
		first, _ := f.Acquire(t.Context(), mk("a"))
		again, _ := f.Acquire(t.Context(), mk("a"))
		if again.Worker != first.Worker || again.CachedTokens < 19*256 {
			t.Errorf("same prompt went from %s to %s with %d tokens cached", first.Worker.ID, again.Worker.ID, again.CachedTokens)
		}
		other, _ := f.Acquire(t.Context(), req("b", Interactive))
		if other.Worker == first.Worker {
			t.Error("an unrelated request went to the busier worker")
		}
	})
}

func TestGivingUp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setup(t, func(q *config.Queue) { q.Batch.Timeout = config.Duration(time.Minute) })
		f.worker("w", 1)
		l, _ := f.Acquire(t.Context(), req("a", Interactive))
		ctx, cancel := context.WithCancel(t.Context())
		errs := make(chan error, 2)
		go func() { _, err := f.Acquire(ctx, req("b", Interactive)); errs <- err }()
		synctest.Wait()
		cancel()
		if err := <-errs; !errors.Is(err, context.Canceled) {
			t.Error(err)
		}
		if _, err := f.Acquire(t.Context(), req("c", Batch)); !errors.Is(err, ErrTimeout) {
			t.Error(err)
		}
		if st := f.Stats("m"); st.Queued[Interactive]+st.Queued[Batch] != 0 || f.models["m"].total != 0 || len(f.models["m"].count) != 0 {
			t.Errorf("left behind: %+v", st)
		}
		l.Release(Succeeded)
		if len(f.models["m"].pending) != 0 {
			t.Errorf("reservations left: %v", f.models["m"].pending)
		}
		f.RemoveWorker("w")
		f.out = Outlook{}
		if _, err := f.Acquire(t.Context(), req("a", Batch)); !errors.Is(err, ErrUnavailable) {
			t.Error(err)
		}
	})
}

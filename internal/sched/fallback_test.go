package sched

import (
	"context"
	"errors"
	"math"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bbockelm/htc-llm-router/internal/config"
	"github.com/bbockelm/htc-llm-router/internal/fairshare"
	"github.com/bbockelm/htc-llm-router/internal/perf"
)

// fbFixture has three models, big, mid and small, with the test model's speed.
type fbFixture struct {
	*Scheduler
	ledgers fairshare.Ledgers
	moves   []string
	t       *testing.T
}

func setupFallback(t *testing.T) *fbFixture {
	q := config.Queue{
		Interactive:        config.ClassLimits{MaxWait: config.Duration(30 * time.Second), MaxQueued: 100},
		Batch:              config.ClassLimits{MaxWait: config.Duration(10 * time.Minute), MaxQueued: 1000},
		InteractiveReserve: new(0), MaxPreemptions: new(3),
	}
	f := &fbFixture{t: t, ledgers: fairshare.Ledgers{}}
	var ms []*config.Model
	for _, name := range []string{"big", "mid", "small"} {
		ms = append(ms, &config.Model{Name: name, Deployments: []*config.Deployment{{Name: "d", Slots: 1,
			Expect: config.Expect{PrefillTPS: 1e9, DecodeTPS: 100}}}})
		f.ledgers[name] = fairshare.New(time.Hour, 1, nil)
	}
	f.Scheduler = New(ms, q, perf.NewBook(ms, nil), f.ledgers, func(string) Outlook { return Outlook{Growable: true} },
		Events{FellBack: func(from, to string, _ config.Access) { f.moves = append(f.moves, from+">"+to) }})
	return f
}

func (f *fbFixture) worker(model, id string) {
	f.AddWorker(&Worker{ID: id, Key: perf.Key{Hardware: "h", Model: model, Deployment: "d"}, Slots: 1, KVBlocks: 100})
}

// fbReq asks for big, and may fall back to the models listed after a minute.
func fbReq(user string, c Class, to ...string) *Request {
	r := &Request{ID: user, User: user, Model: "big", Class: c, PromptTokens: 1, ExpectedOutput: 100, FallbackAfter: time.Minute}
	for _, m := range to {
		r.Fallbacks = append(r.Fallbacks, Alternative{Model: m, PromptTokens: 1, ExpectedOutput: 100})
	}
	return r
}

// wait queues a request; the channel gets its lease.
func (f *fbFixture) wait(ctx context.Context, r *Request) <-chan *Lease {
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

func granted(ch <-chan *Lease) *Lease {
	select {
	case l := <-ch:
		return l
	default:
		return nil
	}
}

// busy takes model's only worker with a request that cannot fall back.
func (f *fbFixture) busy(model string) *Lease {
	r := fbReq("busy-"+model, Interactive)
	r.Model = model
	l, err := f.Acquire(f.t.Context(), r)
	if err != nil {
		f.t.Fatal(err)
	}
	return l
}

func TestFallBackAfterTheWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupFallback(t)
		f.worker("small", "s")
		r := fbReq("a", Interactive, "small")
		got := f.wait(t.Context(), r)
		time.Sleep(time.Minute - time.Second)
		synctest.Wait()
		if granted(got) != nil {
			t.Fatal("fell back before FallbackAfter")
		}
		time.Sleep(time.Second)
		synctest.Wait()
		l := granted(got)
		if l == nil {
			t.Fatal("did not fall back")
		}
		if l.Worker.ID != "s" || r.Model != "small" || r.FellBackFrom() != "big" || len(r.Fallbacks) != 0 {
			t.Errorf("on %s as %s from %q, fallbacks %v", l.Worker.ID, r.Model, r.FellBackFrom(), r.Fallbacks)
		}
		if l.Waited != time.Minute {
			t.Errorf("waited %v", l.Waited)
		}
		if !slices.Equal(f.moves, []string{"big>small"}) {
			t.Errorf("events %v", f.moves)
		}
	})
}

// With FallbackWhenBusy, a request waiting for a busy model falls back after
// FallbackAfter, as from a model with no worker.
func TestFallBackFromABusyModelWhenAsked(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupFallback(t)
		f.worker("big", "b")
		f.worker("small", "s")
		busy := f.busy("big")
		r := fbReq("a", Interactive, "small")
		r.FallbackWhenBusy = true
		got := f.wait(t.Context(), r)
		time.Sleep(time.Minute - time.Second)
		synctest.Wait()
		if l := granted(got); l != nil {
			t.Fatalf("fell back to %s before FallbackAfter", l.Worker.ID)
		}
		time.Sleep(time.Second)
		synctest.Wait()
		l := granted(got)
		if l == nil || l.Worker.ID != "s" || r.FellBackFrom() != "big" {
			t.Fatalf("got %v, from %q", l, r.FellBackFrom())
		}
		if !slices.Equal(f.moves, []string{"big>small"}) {
			t.Errorf("events %v", f.moves)
		}
		busy.Release(Succeeded)
		l.Release(Succeeded)
	})
}

// With FallbackWhenBusy, a request whose fallback is full too goes to
// whichever frees first: here, the model it asked for.
func TestBusyFallBackWaitsForEither(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupFallback(t)
		f.worker("big", "b")
		f.worker("small", "s")
		busyBig, busySmall := f.busy("big"), f.busy("small")
		r := fbReq("a", Interactive, "small")
		r.FallbackWhenBusy = true
		got := f.wait(t.Context(), r)
		time.Sleep(5 * time.Minute)
		synctest.Wait()
		if l := granted(got); l != nil {
			t.Fatalf("got %s with both models full", l.Worker.ID)
		}
		busyBig.Release(Succeeded)
		synctest.Wait()
		if l := granted(got); l == nil || l.Worker.ID != "b" || r.FellBackFrom() != "" {
			t.Fatalf("got %v, from %q", l, r.FellBackFrom())
		}
		busySmall.Release(Succeeded)
	})
}

// A model with a ready worker that is busy is waited for.
func TestNoFallBackFromABusyModel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupFallback(t)
		f.worker("big", "b")
		f.worker("small", "s")
		busy := f.busy("big")
		got := f.wait(t.Context(), fbReq("a", Interactive, "small"))
		time.Sleep(5 * time.Minute)
		synctest.Wait()
		if l := granted(got); l != nil {
			t.Fatalf("fell back to %s from a busy model", l.Worker.ID)
		}
		busy.Release(Succeeded)
		synctest.Wait()
		if l := granted(got); l == nil || l.Worker.ID != "b" {
			t.Fatalf("got %v", l)
		}
	})
}

// It falls back once the model's last ready worker stops taking requests.
func TestFallBackWhenTheModelLosesItsWorker(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupFallback(t)
		f.worker("big", "b")
		f.worker("small", "s")
		f.busy("big")
		got := f.wait(t.Context(), fbReq("a", Interactive, "small"))
		time.Sleep(2 * time.Minute)
		synctest.Wait()
		if granted(got) != nil {
			t.Fatal("fell back from a busy model")
		}
		f.Drain("b")
		synctest.Wait()
		if l := granted(got); l == nil || l.Worker.ID != "s" {
			t.Fatalf("got %v", l)
		}
	})
}

func TestBatchDoesNotFallBack(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupFallback(t)
		f.worker("small", "s")
		r := fbReq("a", Batch, "small")
		got := f.wait(t.Context(), r)
		time.Sleep(30 * time.Minute)
		synctest.Wait()
		if granted(got) != nil {
			t.Fatal("batch fell back")
		}
		f.worker("big", "b")
		synctest.Wait()
		if l := granted(got); l == nil || l.Worker.ID != "b" || r.Model != "big" {
			t.Fatalf("got %v", l)
		}
	})
}

func TestFirstWarmFallbackWins(t *testing.T) {
	for _, x := range []struct {
		name  string
		setup func(*fbFixture)
		want  string
	}{
		{"first cold", func(f *fbFixture) { f.worker("small", "s") }, "s"},
		{"first busy", func(f *fbFixture) { f.worker("mid", "m"); f.worker("small", "s"); f.busy("mid") }, "s"},
		{"both warm", func(f *fbFixture) { f.worker("small", "s"); f.worker("mid", "m") }, "m"},
	} {
		t.Run(x.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := setupFallback(t)
				x.setup(f)
				got := f.wait(t.Context(), fbReq("a", Interactive, "mid", "small"))
				time.Sleep(time.Minute)
				synctest.Wait()
				if l := granted(got); l == nil || l.Worker.ID != x.want {
					t.Fatalf("got %v, want %s", l, x.want)
				}
			})
		})
	}
}

// With nothing warm the request waits, and goes to whatever can take it first.
func TestNothingWarmKeepsWaiting(t *testing.T) {
	for _, x := range []struct {
		name   string
		change func(f *fbFixture, busy *Lease)
		worker string
		model  string
	}{
		{"a fallback frees a slot", func(_ *fbFixture, busy *Lease) { busy.Release(Succeeded) }, "s", "small"},
		{"a fallback gets a worker", func(f *fbFixture, _ *Lease) { f.worker("mid", "m") }, "m", "mid"},
		{"the model asked for starts", func(f *fbFixture, _ *Lease) { f.worker("big", "b") }, "b", "big"},
	} {
		t.Run(x.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := setupFallback(t)
				f.worker("small", "s")
				busy := f.busy("small")
				r := fbReq("a", Interactive, "mid", "small")
				got := f.wait(t.Context(), r)
				time.Sleep(5 * time.Minute)
				synctest.Wait()
				if granted(got) != nil {
					t.Fatal("granted with nothing free")
				}
				x.change(f, busy)
				synctest.Wait()
				l := granted(got)
				if l == nil || l.Worker.ID != x.worker || r.Model != x.model {
					t.Fatalf("got %v as %s, want %s", l, r.Model, x.worker)
				}
				if len(f.due) != 0 {
					t.Errorf("still due: %v", f.due)
				}
			})
		})
	}
}

// A request that fell back stays with the model that took it, as does one that
// has started.
func TestFallBackOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupFallback(t)
		f.worker("mid", "m")
		f.worker("small", "s")
		r := fbReq("a", Interactive, "mid", "small")
		got := f.wait(t.Context(), r)
		time.Sleep(time.Minute)
		synctest.Wait()
		l := granted(got)
		if l == nil || l.Worker.ID != "m" {
			t.Fatalf("got %v", l)
		}
		f.RemoveWorker("m")
		l.Release(Failed)
		got = f.wait(t.Context(), r)
		time.Sleep(5 * time.Minute)
		synctest.Wait()
		if l := granted(got); l != nil {
			t.Fatalf("fell back again, to %s", l.Worker.ID)
		}
		f.worker("mid", "m2")
		synctest.Wait()
		if l := granted(got); l == nil || l.Worker.ID != "m2" {
			t.Fatalf("got %v", l)
		}

		f.worker("big", "b")
		r = fbReq("b", Interactive, "small")
		l, _ = f.Acquire(t.Context(), r)
		f.RemoveWorker("b")
		l.Release(Failed)
		got = f.wait(t.Context(), r)
		time.Sleep(5 * time.Minute)
		synctest.Wait()
		if l := granted(got); l != nil {
			t.Fatalf("a started request fell back, to %s", l.Worker.ID)
		}
	})
}

// The model that answers is charged and counts the request; the one asked for
// still shows the demand.
func TestFallBackIsChargedToTheModelThatAnswers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupFallback(t)
		f.worker("small", "s")
		got := f.wait(t.Context(), fbReq("a", Interactive, "small"))
		time.Sleep(time.Minute)
		synctest.Wait()
		l := granted(got)
		if l == nil {
			t.Fatal("did not fall back")
		}
		l.Charge(0, 0, 1000)
		l.Release(Succeeded)
		now := time.Now()
		if p := f.ledgers["big"].Priority("a", 0, now); p != 0 {
			t.Errorf("big charged: %v", p)
		}
		small := f.Stats("small")
		if len(small.Users) != 1 || math.Abs(small.Users[0].Usage-10) > 0.01 || small.Users[0].Classes[Interactive].Started != 1 {
			t.Errorf("small: %+v", small.Users)
		}
		big := f.Stats("big")
		if big.Queued[Interactive] != 0 || big.Rate[Interactive] <= 0 {
			t.Errorf("big: queued %v, rate %v", big.Queued, big.Rate)
		}
		if len(f.models["big"].pending)+len(f.models["small"].pending) != 0 || f.models["big"].total != 0 {
			t.Error("reservations or queue entries left behind")
		}
	})
}

func TestGivingUpWhileDue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupFallback(t)
		f.worker("small", "s")
		busy := f.busy("small")
		ctx, cancel := context.WithCancel(t.Context())
		errs := make(chan error, 1)
		go func() { _, err := f.Acquire(ctx, fbReq("a", Interactive, "small")); errs <- err }()
		time.Sleep(2 * time.Minute)
		synctest.Wait()
		cancel()
		if err := <-errs; !errors.Is(err, context.Canceled) {
			t.Error(err)
		}
		if len(f.due) != 0 || f.models["big"].total != 0 {
			t.Errorf("left behind: due %v, queued %d", f.due, f.models["big"].total)
		}
		busy.Release(Succeeded)
		if len(f.moves) != 0 {
			t.Errorf("events %v", f.moves)
		}
	})
}

// A worker put back into service takes what waits for it, and what may fall
// back to it.
func TestResume(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupFallback(t)
		f.worker("big", "b")
		f.worker("small", "s")
		f.Drain("b")
		f.Drain("s")
		own := f.wait(t.Context(), &Request{ID: "own", User: "own", Model: "big", Class: Batch, PromptTokens: 1, ExpectedOutput: 100})
		fb := f.wait(t.Context(), fbReq("fb", Interactive, "small"))
		time.Sleep(2 * time.Minute)
		synctest.Wait()
		if granted(own) != nil || granted(fb) != nil {
			t.Fatal("granted by a draining worker")
		}
		f.Resume("s")
		synctest.Wait()
		l := granted(fb)
		if l == nil || l.Worker.ID != "s" || !slices.Equal(f.moves, []string{"big>small"}) {
			t.Fatalf("fallback: %v %v", l, f.moves)
		}
		f.Resume("b")
		synctest.Wait()
		if l := granted(own); l == nil || l.Worker.ID != "b" {
			t.Fatalf("own: %v", l)
		}
		f.Resume("b") // already in service
		f.Resume("gone")
	})
}

// autoReq asks for big, and may fall back to small at once, as a request for
// big's AutoName does.
func autoReq(user string) *Request {
	r := fbReq(user, Interactive, "small")
	r.FallbackAfter = 0
	return r
}

// With no worker of big, the request goes to small at once, and counts as
// demand for big.
func TestAutoFallsBackAtOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupFallback(t)
		f.worker("small", "s")
		r := autoReq("a")
		l := granted(f.wait(t.Context(), r))
		if l == nil || l.Worker.ID != "s" || r.Model != "small" || r.FellBackFrom() != "big" || l.Waited != 0 {
			t.Fatalf("got %v as %s from %q", l, r.Model, r.FellBackFrom())
		}
		if !slices.Equal(f.moves, []string{"big>small"}) {
			t.Errorf("events %v", f.moves)
		}
		if st := f.Stats("big"); st.Rate[Interactive] <= 0 || st.Demand[0] == nil || st.Demand[0].Rate[Interactive] <= 0 {
			t.Errorf("big's arrivals %+v, demand %+v", st.Rate, st.Demand)
		}
		l.Release(Succeeded)
	})
}

// With a ready worker of big, busy or not, the request is big's.
func TestAutoGoesToAReadyModel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupFallback(t)
		f.worker("big", "b")
		f.worker("small", "s")
		r := autoReq("a")
		l := granted(f.wait(t.Context(), r))
		if l == nil || l.Worker.ID != "b" || r.FellBackFrom() != "" {
			t.Fatalf("got %v from %q", l, r.FellBackFrom())
		}
		got := f.wait(t.Context(), autoReq("b"))
		time.Sleep(5 * time.Minute)
		synctest.Wait()
		if l := granted(got); l != nil {
			t.Fatalf("fell back to %s from a busy model", l.Worker.ID)
		}
		l.Release(Succeeded)
		synctest.Wait()
		if l := granted(got); l == nil || l.Worker.ID != "b" {
			t.Fatalf("got %v", l)
		}
		if len(f.moves) != 0 {
			t.Errorf("events %v", f.moves)
		}
	})
}

// A request whose fallback is full waits for either: here, big's first
// worker.
func TestAutoWaitsForEither(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupFallback(t)
		f.worker("small", "s")
		busy := f.busy("small")
		r := autoReq("a")
		got := f.wait(t.Context(), r)
		if l := granted(got); l != nil {
			t.Fatalf("got %s with small full", l.Worker.ID)
		}
		f.worker("big", "b")
		synctest.Wait()
		if l := granted(got); l == nil || l.Worker.ID != "b" || r.FellBackFrom() != "" {
			t.Fatalf("got %v, from %q", l, r.FellBackFrom())
		}
		busy.Release(Succeeded)
	})
}

// A model that cannot get a worker does not refuse a request that may fall
// back at once.
func TestAutoFromAModelWithNoCapacity(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupFallback(t)
		f.outlook = func(m string) Outlook { return Outlook{Growable: m != "big"} }
		f.worker("small", "s")
		r := autoReq("a")
		if l := granted(f.wait(t.Context(), r)); l == nil || l.Worker.ID != "s" {
			t.Fatalf("got %v", l)
		}
		r = fbReq("b", Interactive, "small")
		if _, err := f.Acquire(t.Context(), r); !errors.Is(err, ErrUnavailable) {
			t.Errorf("a request that waits to fall back: %v", err)
		}
	})
}

// A model whose only worker is draining and that cannot get another does not
// throttle a request that may fall back at once.
func TestAutoFromADrainingModel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupFallback(t)
		f.outlook = func(m string) Outlook { return Outlook{Growable: m != "big"} }
		f.worker("big", "b")
		f.Drain("b")
		f.worker("small", "s")
		r := autoReq("a")
		l, err := f.Acquire(t.Context(), r)
		if err != nil || l.Worker.ID != "s" {
			t.Fatalf("got %v, %v", l, err)
		}
		l.Release(Succeeded)
	})
}

// With neither model able to get a worker, the request is refused at once.
func TestAutoWithNothingToAnswer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupFallback(t)
		f.outlook = func(string) Outlook { return Outlook{} }
		if _, err := f.Acquire(t.Context(), autoReq("a")); !errors.Is(err, ErrUnavailable) {
			t.Errorf("got %v", err)
		}
	})
}

// A request waiting for a full fallback while its model has no ready worker
// is the fallback's work; its model still counts it as wanted.
func TestStrandedRequestIsDemandForTheFallback(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupFallback(t)
		f.worker("small", "s")
		busy := f.busy("small")
		ctx := t.Context()
		got := f.wait(ctx, autoReq("a"))
		big, small := f.Stats("big").Demand[0], f.Stats("small").Demand[0]
		if big == nil || big.Queued[Interactive] != 1 || big.QueuedWork[Interactive] != 0 {
			t.Errorf("big's demand %+v", big)
		}
		if small == nil || small.Queued[Interactive] != 1 || small.QueuedWork[Interactive] <= 0 {
			t.Errorf("small's demand %+v", small)
		}
		// A request waiting for big's busy worker is big's alone.
		f.worker("big", "b")
		synctest.Wait()
		l := granted(got)
		if l == nil || l.Worker.ID != "b" {
			t.Fatalf("got %v", l)
		}
		got = f.wait(ctx, autoReq("c"))
		big, small = f.Stats("big").Demand[0], f.Stats("small").Demand[0]
		if big == nil || big.Queued[Interactive] != 1 || big.QueuedWork[Interactive] <= 0 {
			t.Errorf("big's demand %+v", big)
		}
		if small != nil && small.Queued[Interactive] != 0 {
			t.Errorf("small's demand %+v", small)
		}
		l.Release(Succeeded)
		synctest.Wait()
		if l := granted(got); l == nil || l.Worker.ID != "b" {
			t.Fatalf("got %v", l)
		}
		busy.Release(Succeeded)
	})
}

// A fallback whose only worker is draining and that cannot get another cannot
// answer: the request is refused at once.
func TestAutoWithOnlyADrainingFallback(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupFallback(t)
		f.outlook = func(string) Outlook { return Outlook{} }
		f.worker("small", "s")
		f.Drain("s")
		if _, err := f.Acquire(t.Context(), autoReq("a")); !errors.Is(err, ErrUnavailable) {
			t.Errorf("got %v", err)
		}
	})
}

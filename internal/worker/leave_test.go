package worker

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bbockelm/htc-llm-router/internal/tunnel"
)

func TestReclaiming(t *testing.T) {
	for _, c := range []struct {
		name, ad  string
		ok        bool
		reason    string
		remaining time.Duration
	}{
		{"busy", `Activity = "Busy"` + "\nState = \"Claimed\"\n", false, "", 0},
		{"no ad", "", false, "", 0},
		{"drain", "Activity = \"Retiring\"\nDraining = true\nDrainReason = \"Defrag\"\nRetirementTimeRemaining = 7200\n",
			true, "the machine is draining: Defrag", 2 * time.Hour},
		{"vacate", "Activity = \"Retiring\"\nRetirementTimeRemaining = 0\n", true, "the slot is retiring", 0},
		{"draining, not yet retiring", "Activity = \"Busy\"\nDraining = TRUE\n", true, "the machine is draining", -1},
		{"expression", "Activity = \"retiring\"\nRetirementTimeRemaining = 2 * 60\n", true, "the slot is retiring", -1},
	} {
		t.Run(c.name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), ".update.ad")
			if err := os.WriteFile(file, []byte(c.ad), 0o600); err != nil {
				t.Fatal(err)
			}
			reason, remaining, ok := readMachineAd(file).reclaiming()
			if ok != c.ok || reason != c.reason || (ok && remaining != c.remaining) {
				t.Errorf("got %q, %v, %v; want %q, %v, %v", reason, remaining, ok, c.reason, c.remaining, c.ok)
			}
		})
	}
}

func TestSlotAdFile(t *testing.T) {
	flat := filepath.Join(t.TempDir(), "dir_42")
	if got, want := SlotAdFile(flat), filepath.Join(flat, ".update.ad"); got != want {
		t.Errorf("without nested scratch: got %s, want %s", got, want)
	}
	slot := t.TempDir()
	if err := os.Mkdir(filepath.Join(slot, "htcondor"), 0o700); err != nil {
		t.Fatal(err)
	}
	if got, want := SlotAdFile(filepath.Join(slot, "scratch")), filepath.Join(slot, "htcondor", ".update.ad"); got != want {
		t.Errorf("with nested scratch: got %s, want %s", got, want)
	}
	if SlotAdFile("") != "" {
		t.Error("a file without a scratch directory")
	}
}

func TestVacateTime(t *testing.T) {
	for _, c := range []struct {
		slot, job machineAd
		want      time.Duration
		ok        bool
	}{
		{machineAd{"machinemaxvacatetime": "600"}, machineAd{"jobmaxvacatetime": "30"}, 30 * time.Second, true},
		{machineAd{"machinemaxvacatetime": "20"}, machineAd{"jobmaxvacatetime": "30"}, 20 * time.Second, true},
		{machineAd{"machinemaxvacatetime": "10 * 60"}, machineAd{}, 0, false},
		{machineAd{"machinemaxvacatetime": "10 * 60"}, machineAd{"jobmaxvacatetime": "45"}, 45 * time.Second, true},
		{machineAd{"machinemaxvacatetime": "90"}, machineAd{}, 90 * time.Second, true},
	} {
		got, ok := vacateTime(c.slot, c.job)
		if got != c.want || ok != c.ok {
			t.Errorf("%v, %v: got %v, %v; want %v, %v", c.slot, c.job, got, ok, c.want, c.ok)
		}
	}
}

// replace writes an ad the way the startd does: to a temporary file, then a
// rename.
func replace(t *testing.T, file, ad string) {
	t.Helper()
	if err := os.WriteFile(file+".tmp", []byte(ad), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(file+".tmp", file); err != nil {
		t.Fatal(err)
	}
}

// TestWatchSlot: with nested scratch the ad is beside the scratch directory, and
// the worker hears of a drain within one poll.
func TestWatchSlot(t *testing.T) {
	slot := t.TempDir()
	scratch := filepath.Join(slot, "scratch")
	for _, d := range []string{scratch, filepath.Join(slot, "htcondor")} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	file := SlotAdFile(scratch)
	// A file of the same name in the job's own directory is not the slot's.
	replace(t, filepath.Join(scratch, ".update.ad"), "Activity = \"Retiring\"\n")
	synctest.Test(t, func(t *testing.T) {
		type call struct {
			reason    string
			remaining time.Duration
			at        time.Time
		}
		var calls []call
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan struct{})
		go func() {
			defer close(done)
			watchSlot(ctx, file, slotPoll, func(reason string, remaining time.Duration) {
				calls = append(calls, call{reason, remaining, time.Now()})
			})
		}()

		// Before the startd has written the ad, and while the job runs.
		time.Sleep(3 * slotPoll)
		replace(t, file, "Activity = \"Busy\"\nRetirementTimeRemaining = 0\n")
		time.Sleep(3 * slotPoll)
		synctest.Wait()
		if len(calls) != 0 {
			t.Fatalf("left a busy slot: %v", calls)
		}

		drained := time.Now()
		replace(t, file, "Activity = \"Retiring\"\nDraining = true\nDrainReason = \"Defrag\"\nRetirementTimeRemaining = 3600\n")
		time.Sleep(slotPoll)
		synctest.Wait()
		if len(calls) != 1 {
			t.Fatalf("%d calls one poll after the drain began, want 1", len(calls))
		}
		if c := calls[0]; c.reason != "the machine is draining: Defrag" || c.remaining != time.Hour || c.at.Sub(drained) > slotPoll {
			t.Errorf("got %+v after %v", c, c.at.Sub(drained))
		}
		// It returns after the call; there is nothing more to say.
		<-done
	})
}

func TestDeparture(t *testing.T) {
	d := newDeparture()
	now := time.Now()
	d.leave("the machine is draining", true, now.Add(10*time.Minute))
	select {
	case <-d.gone:
	default:
		t.Fatal("not gone")
	}
	d.leave("evicted", false, now.Add(time.Minute)) // SIGTERM comes later
	d.leave("later", false, now.Add(time.Hour))
	reason, exiting := d.why()
	if reason != "the machine is draining" || !exiting || !d.by().Equal(now.Add(time.Minute)) {
		t.Errorf("got %q, %v, %v", reason, exiting, d.by().Sub(now))
	}
}

// drained runs a.drain and reports when it returned.
func drained(a *agent, dep *departure, gen uint64) <-chan time.Time {
	ch := make(chan time.Time, 1)
	go func() {
		a.drain(dep, true, gen)
		ch <- time.Now()
	}()
	return ch
}

// ended reports when drain returned, if it has, once every goroutine in the
// bubble is blocked.
func ended(ch <-chan time.Time) (time.Time, bool) {
	synctest.Wait()
	select {
	case t := <-ch:
		return t, true
	default:
		return time.Time{}, false
	}
}

// TestDrainWaitsForRequestsAndTheRouter: a worker that ends its job waits until
// its requests are done and the router has been told.
func TestDrainWaitsForRequestsAndTheRouter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := &agent{changed: make(chan struct{})}
		dep := newDeparture()
		dep.leave("the machine is draining", true, time.Now().Add(10*time.Minute))
		gen := a.set(tunnel.Status{State: tunnel.Draining, Exiting: true})
		a.inflight.Add(1)
		done := drained(a, dep, gen)

		time.Sleep(time.Minute)
		if _, ok := ended(done); ok {
			t.Fatal("drained with a request running")
		}
		a.inflight.Add(-1)
		time.Sleep(time.Minute)
		if _, ok := ended(done); ok {
			t.Fatal("drained before the router was told")
		}
		told := time.Now()
		a.wrote(gen)
		time.Sleep(time.Second)
		at, ok := ended(done)
		if !ok {
			t.Fatal("not drained a second after the router was told")
		}
		if d := at.Sub(told); d < 500*time.Millisecond {
			t.Errorf("drained %v after the router was told, before requests sent meanwhile could arrive", d)
		}
	})
}

// TestSIGTERMBoundsTheDrain: SIGTERM during a drain leaves the vacate time.
func TestSIGTERMBoundsTheDrain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := &agent{changed: make(chan struct{})}
		dep := newDeparture()
		dep.leave("the machine is draining", true, time.Now().Add(10*time.Minute))
		a.inflight.Add(1)
		done := drained(a, dep, a.set(tunnel.Status{State: tunnel.Draining, Exiting: true}))
		time.Sleep(time.Minute)
		term := time.Now()
		dep.leave("evicted", false, term.Add(30*time.Second))
		time.Sleep(time.Minute)
		at, ok := ended(done)
		if !ok || at.Sub(term) > 30*time.Second+100*time.Millisecond {
			t.Fatalf("SIGTERM did not bound the drain: ended %v, %v after it", ok, at.Sub(term))
		}
	})
}

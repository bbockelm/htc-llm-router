package fairshare

import (
	"testing"
	"time"
)

type sim struct {
	*Meter
	t   *testing.T
	now time.Time
	// left is each user's unfinished work.
	left map[string]float64
}

func newSim(t *testing.T) *sim {
	l := New(time.Hour, 1, map[string]float64{"vip": 3})
	return &sim{NewMeter(l), t, time.Unix(1e9, 0), map[string]float64{}}
}

// serve lets a user have a GPU for a number of seconds.
func (s *sim) serve(user string, seconds int) {
	for range seconds {
		s.now = s.now.Add(time.Second)
		s.left[user]--
		s.Add(user, 1, s.now, func() map[string]float64 { return s.left })
	}
}

func (s *sim) want(user string, got, fair, owed float64) {
	s.t.Helper()
	if r := s.Read(user); !near(r.Got, got) || !near(r.Fair, fair) || !near(r.Owed, owed) {
		s.t.Errorf("%s: %+v, want %v %v %v", user, r, got, fair, owed)
	}
}

func TestMeterShowsAnUnfairSchedule(t *testing.T) {
	s := newSim(t)
	s.left = map[string]float64{"a": 100, "b": 100, "vip": 300}
	s.serve("a", 50)
	s.want("a", 50, 10, -40)
	s.want("b", 0, 10, 10)
	s.want("vip", 0, 30, 30)
	// Catching up clears the debt.
	s.serve("vip", 150)
	s.serve("b", 50)
	for u, v := range map[string]float64{"a": 50, "b": 50, "vip": 150} {
		s.want(u, v, v, 0)
	}
}

// Somebody who asks for little is owed that little, however long they wait.
func TestMeterLimitsClaimsToDemand(t *testing.T) {
	s := newSim(t)
	s.left = map[string]float64{"a": 1000, "b": 2}
	s.serve("a", 100)
	s.want("b", 0, 2, 2)
	s.want("a", 100, 98, -2)
	s.serve("b", 2)
	s.want("b", 2, 2, 0)
	s.want("a", 100, 100, 0)
}

func TestMeterForgetsWithdrawnClaims(t *testing.T) {
	s := newSim(t)
	s.left = map[string]float64{"a": 1000, "b": 100}
	s.serve("a", 20)
	s.want("b", 0, 10, 10)
	s.left["b"] = 0 // cancelled
	s.serve("a", 1)
	s.want("b", 0, 10, 0)
	s.want("a", 21, 11, 0)
}

func TestMeterAloneIsFair(t *testing.T) {
	s := newSim(t)
	s.left = map[string]float64{"a": 10}
	s.serve("a", 10)
	s.want("a", 10, 10, 0)
	s.now = s.now.Add(25 * time.Hour)
	s.Settle(s.now, nil)
	if u := s.Users(); len(u) != 0 {
		t.Errorf("still knows %v", u)
	}
}

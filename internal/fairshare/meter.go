package fairshare

import (
	"math"
	"slices"
	"time"
)

// Meter measures how fairly a model is shared, independently of the ledger that
// decides the order. It compares what users got with an ideal that at every
// moment divides the GPU time delivered, by weight, among the users with
// unfinished requests. It is not safe for concurrent use.
type Meter struct {
	weight func(user string) float64
	users  map[string]*share
	at     time.Time
}

type share struct {
	MeterReading
	fresh float64 // received since the last settlement
	seen  time.Time
}

// MeterReading is one user's comparison, in normalized GPU-seconds.
type MeterReading struct {
	// Got and Fair only grow. Their ratio over some hours is 1 for a user who
	// gets their share.
	Got  float64 `json:"gpu_seconds"`
	Fair float64 `json:"fair_gpu_seconds"`
	// Owed is how far the user's unfinished requests are behind the ideal, or
	// ahead of it if negative. Over all users it adds up to 0.
	Owed float64 `json:"owed_gpu_seconds"`
}

// settleEvery is how finely the ideal is approximated.
const settleEvery = time.Second

// NewMeter returns a meter that uses the ledger's weights.
func NewMeter(l *Ledger) *Meter { return &Meter{weight: l.Weight, users: map[string]*share{}} }

func (m *Meter) user(u string, now time.Time) *share {
	s := m.users[u]
	if s == nil {
		s = &share{}
		m.users[u] = s
	}
	s.seen = now
	return s
}

// Add records GPU time a user received. backlog returns the cost of every
// user's unfinished requests, without this time.
func (m *Meter) Add(user string, gpuSeconds float64, now time.Time, backlog func() map[string]float64) {
	m.user(user, now).fresh += gpuSeconds
	if now.Sub(m.at) >= settleEvery {
		m.Settle(now, backlog())
	}
}

// Settle divides the time received since the last call as the ideal would have.
func (m *Meter) Settle(now time.Time, backlog map[string]float64) {
	m.at = now
	for u := range backlog {
		m.user(u, now)
	}
	// Nobody is owed more than they still ask for: requests are cancelled, or
	// turn out smaller than estimated.
	excess, ahead := 0.0, 0.0
	for u, s := range m.users {
		if d := s.Owed - max(backlog[u], 0) - s.fresh; d > 0 && s.Owed > 0 {
			d = min(d, s.Owed)
			s.Owed -= d
			excess += d
		}
		ahead -= min(s.Owed, 0)
	}
	if excess > 0 && ahead > 0 {
		keep := max(1-excess/ahead, 0)
		for _, s := range m.users {
			if s.Owed < 0 {
				s.Owed *= keep
			}
		}
	}

	type claim struct {
		s          *share
		limit, wgt float64
	}
	var claims []claim
	total, weights := 0.0, 0.0
	for u, s := range m.users {
		total += s.fresh
		// What the ideal has not given this user yet.
		if c := (claim{s, s.fresh + backlog[u] - s.Owed, m.weight(u)}); c.limit > 0 && c.wgt > 0 {
			claims = append(claims, c)
			weights += c.wgt
		}
	}
	// The smallest claims for their weight are met in full, and what they leave
	// goes to the others.
	slices.SortFunc(claims, func(a, b claim) int {
		switch x, y := a.limit/a.wgt, b.limit/b.wgt; {
		case x < y:
			return -1
		case x > y:
			return 1
		}
		return 0
	})
	for _, c := range claims {
		f := min(c.limit, total*c.wgt/weights)
		total -= f
		weights -= c.wgt
		c.s.Fair += f
		c.s.Owed += f
	}
	for u, s := range m.users {
		s.Got += s.fresh
		s.Owed -= s.fresh
		s.fresh = 0
		if math.Abs(s.Owed) < 1e-9 {
			s.Owed = 0
		}
		if s.Owed == 0 && now.Sub(s.seen) > 24*time.Hour {
			delete(m.users, u)
		}
	}
}

// Read returns a user's figures as of the last settlement.
func (m *Meter) Read(user string) MeterReading {
	if s := m.users[user]; s != nil {
		return s.MeterReading
	}
	return MeterReading{}
}

// Users lists everybody the meter knows.
func (m *Meter) Users() []string {
	out := make([]string, 0, len(m.users))
	for u := range m.users {
		out = append(out, u)
	}
	slices.Sort(out)
	return out
}

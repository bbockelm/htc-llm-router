// Package fairshare accounts for GPU time per user, separately for each model.
//
// A user's usage is an exponential moving average of the normalized GPUs they
// occupied, as HTCondor's own user priority is. The user with the least usage
// for their weight goes first.
package fairshare

import (
	"math"
	"sort"
	"sync"
	"time"
)

// Ledger holds every user's usage of one model.
type Ledger struct {
	mu            sync.Mutex
	tau           float64 // seconds; half-life / ln 2
	weights       map[string]float64
	defaultWeight float64
	users         map[string]*account
}

type account struct {
	usage  float64 // decayed GPU-seconds, as of at
	at     time.Time
	total  float64 // GPU-seconds, never decayed
	tokens Tokens  // never decayed
}

// Tokens counts tokens. Prompt includes Cached.
type Tokens struct {
	Prompt int64 `json:"prompt_tokens"`
	Cached int64 `json:"cached_tokens"`
	Output int64 `json:"output_tokens"`
}

// Entry is one user's state, for persistence and display. Total and Tokens
// are since the account began.
type Entry struct {
	Model  string    `json:"-"`
	User   string    `json:"user"`
	Usage  float64   `json:"usage_gpu_seconds"`
	At     time.Time `json:"as_of"`
	Total  float64   `json:"total_gpu_seconds"`
	GPUs   float64   `json:"average_gpus"`
	Weight float64   `json:"weight"`
	Tokens
}

// New returns an empty ledger.
func New(halfLife time.Duration, defaultWeight float64, weights map[string]float64) *Ledger {
	return &Ledger{
		tau:           halfLife.Seconds() / math.Ln2,
		weights:       weights,
		defaultWeight: defaultWeight,
		users:         map[string]*account{},
	}
}

func (l *Ledger) weight(user string) float64 {
	if w, ok := l.weights[user]; ok {
		return w
	}
	return l.defaultWeight
}

func (l *Ledger) decayed(a *account, now time.Time) float64 {
	dt := now.Sub(a.at).Seconds()
	if dt <= 0 {
		return a.usage
	}
	return a.usage * math.Exp(-dt/l.tau)
}

// Charge adds normalized GPU-seconds to a user's usage.
func (l *Ledger) Charge(user string, gpuSeconds float64, now time.Time) {
	if gpuSeconds <= 0 {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	a := l.users[user]
	if a == nil {
		a = &account{at: now}
		l.users[user] = a
	}
	a.usage = l.decayed(a, now)
	a.at = now
	a.total += gpuSeconds
	a.usage += gpuSeconds
}

// Count adds to a user's token totals. They do not enter the user's priority.
func (l *Ledger) Count(user string, t Tokens, now time.Time) {
	if t == (Tokens{}) {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	a := l.users[user]
	if a == nil {
		a = &account{at: now}
		l.users[user] = a
	}
	a.tokens.Prompt += t.Prompt
	a.tokens.Cached += t.Cached
	a.tokens.Output += t.Output
}

// Priority is the user's usage over their weight; pending GPU-seconds, already
// committed but not yet charged, count in full. Lower goes first.
func (l *Ledger) Priority(user string, pending float64, now time.Time) float64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	u := pending
	if a := l.users[user]; a != nil {
		u += l.decayed(a, now)
	}
	return u / l.weight(user)
}

// Weight returns the user's share.
func (l *Ledger) Weight(user string) float64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.weight(user)
}

// Snapshot returns every account, heaviest first. Accounts that have decayed
// to nothing are forgotten.
func (l *Ledger) Snapshot(now time.Time) []Entry {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]Entry, 0, len(l.users))
	for u, a := range l.users {
		v := l.decayed(a, now)
		if v < 1e-6 && now.Sub(a.at) > 24*time.Hour {
			delete(l.users, u)
			continue
		}
		out = append(out, Entry{User: u, Usage: v, At: now, Total: a.total, GPUs: v / l.tau, Weight: l.weight(u), Tokens: a.tokens})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Usage != out[j].Usage {
			return out[i].Usage > out[j].Usage
		}
		return out[i].User < out[j].User
	})
	return out
}

// Restore loads saved accounts.
func (l *Ledger) Restore(entries []Entry) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, e := range entries {
		l.users[e.User] = &account{usage: e.Usage, at: e.At, total: e.Total, tokens: e.Tokens}
	}
}

// Ledgers has one ledger per model.
type Ledgers map[string]*Ledger

// Snapshot returns the accounts of every model.
func (ls Ledgers) Snapshot(now time.Time) []Entry {
	var out []Entry
	for m, l := range ls {
		for _, e := range l.Snapshot(now) {
			e.Model = m
			out = append(out, e)
		}
	}
	return out
}

// Restore loads saved accounts. Those of models that are gone are dropped.
func (ls Ledgers) Restore(entries []Entry) {
	by := map[string][]Entry{}
	for _, e := range entries {
		by[e.Model] = append(by[e.Model], e)
	}
	for m, es := range by {
		if l := ls[m]; l != nil {
			l.Restore(es)
		}
	}
}

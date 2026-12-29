package fleet

import (
	"errors"
	"sort"
	"time"
)

// ErrTooManyLeases refuses a new lease past LLM_ROUTER_WARM_MAX_LEASES or
// LLM_ROUTER_WARM_MAX_LEASES_PER_TOKEN.
var ErrTooManyLeases = errors.New("too many warm leases")

// WarmLease asks for a model to be kept running for a caller who expects to
// use it. While it lasts the model is wanted as if a request waited, so at
// least one worker starts, or stays.
type WarmLease struct {
	Model   string `json:"model"`
	User    string `json:"user"`
	Gateway string `json:"gateway,omitempty"`
	// Vouched says a token or key vouched for User. Anonymous callers cannot
	// warm, so it is always true; it is here to match requests.
	Vouched bool `json:"vouched"`
	// Token is the ID of the API token that last asked.
	Token string    `json:"token,omitempty"`
	Since time.Time `json:"since"`
	Until time.Time `json:"until"`
}

type leaseKey struct{ model, user, gateway string }

// Warm starts, renews or, with an Until already past, ends the caller's lease
// on the model, and returns the lease as it now stands. A lease from a token
// ended by EndToken is refused.
func (f *Fleet) Warm(l WarmLease) (WarmLease, error) {
	now := time.Now()
	k := leaseKey{l.Model, l.User, l.Gateway}
	f.leaseMu.Lock()
	f.pruneLeases(now)
	old, ok := f.leases[k]
	renewed := ok && old.Until.After(now)
	if l.Token != "" && f.endedTokens[l.Token] {
		f.leaseMu.Unlock()
		return WarmLease{}, errors.New("the token has been revoked")
	}
	sameHolder := renewed && old.Token == l.Token
	if l.Until.After(now) && !sameHolder {
		mine := 0
		for _, o := range f.leases {
			if o.Token == l.Token {
				mine++
			}
		}
		if (!renewed && len(f.leases) >= f.cfg.API.WarmMaxLeases) || (l.Token != "" && mine >= f.cfg.API.WarmMaxLeasesPerToken) {
			f.leaseMu.Unlock()
			return WarmLease{}, ErrTooManyLeases
		}
	}
	if !l.Until.After(now) {
		delete(f.leases, k)
		l.Since, l.Until = time.Time{}, time.Time{}
	} else {
		l.Since = now
		if renewed {
			l.Since = old.Since
		}
		f.leases[k] = l
	}
	f.leaseMu.Unlock()
	if !l.Until.IsZero() && !renewed {
		f.log.Info("warm lease", "model", l.Model, "user", l.User, "gateway", l.Gateway, "token", l.Token, "until", l.Until)
	}
	f.Kick()
	return l, nil
}

// EndToken ends the leases a token holds and refuses it new ones.
func (f *Fleet) EndToken(token string) {
	f.leaseMu.Lock()
	f.endedTokens[token] = true
	for k, l := range f.leases {
		if l.Token == token {
			delete(f.leases, k)
		}
	}
	f.leaseMu.Unlock()
	f.Kick()
}

// pruneLeases forgets the leases that have ended. The caller holds leaseMu.
func (f *Fleet) pruneLeases(now time.Time) {
	for k, l := range f.leases {
		if !l.Until.After(now) {
			delete(f.leases, k)
		}
	}
}

// Leases lists the leases in force, by model and user.
func (f *Fleet) Leases() []WarmLease {
	return f.leasesOn("", time.Now())
}

// leasesOn lists the leases in force on one model, or on all for "", and
// forgets those that have ended.
func (f *Fleet) leasesOn(model string, now time.Time) []WarmLease {
	f.leaseMu.Lock()
	defer f.leaseMu.Unlock()
	f.pruneLeases(now)
	var out []WarmLease
	for _, l := range f.leases {
		if model == "" || l.Model == model {
			out = append(out, l)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.Model != b.Model {
			return a.Model < b.Model
		}
		if a.User != b.User {
			return a.User < b.User
		}
		return a.Gateway < b.Gateway
	})
	return out
}

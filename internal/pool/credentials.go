package pool

import (
	"context"
	"errors"
	"fmt"
	"time"

	htcondor "github.com/htcondor/golang-htcondor"
)

// Before submitting, the router asks the access point's credd to make sure
// the job owner holds the credentials the access point requires, as
// condor_submit does.
//
// An access point can require OAuth credentials of every job: a schedd
// transform adds services to OAuthServicesNeeded, and the shadow holds a job
// whose owner has none on file with "Job credentials are not available".
// condor_submit never trips over this because it sends CREDD_CHECK_CREDS
// first, and the credd creates whatever its local credmons provide. The credd
// sweeps a user's credentials an hour after their last job leaves the queue,
// so without this a router idle for an hour had its next worker held.

const (
	// credsFresh is how long a check is trusted. A credential swept while
	// jobs are queued is unlikely; one swept after the queue empties is
	// noticed on the first submit after this.
	credsFresh = 5 * time.Minute
	// credsTimeout allows for the credd holding its reply while a credmon
	// writes a token it has just asked for (about 20 seconds at most).
	credsTimeout = 30 * time.Second
)

// errNoLocalCredd is a local schedd with no local credd beside it: there is
// nothing to ask, the same as an access point that advertises no credd.
var errNoLocalCredd = errors.New("no local credd")

// creddChecker is the part of a credd client checkCreds uses.
type creddChecker interface {
	CheckCreds(ctx context.Context, requests []htcondor.CredRequest) (string, error)
}

// checkCreds makes the request condor_submit makes before every submit,
// naming no services so the credd adds its own. It never fails the submit:
// a job submitted without the check is held only if the credentials really
// are missing, which is no worse than not asking.
func (h *HTCondor) checkCreds(ctx context.Context) {
	h.credsMu.Lock()
	defer h.credsMu.Unlock()
	if !h.credsChecked.IsZero() && time.Since(h.credsChecked) < credsFresh {
		return
	}
	c, err := h.credd(ctx)
	if errors.Is(err, errNoLocalCredd) {
		c, err = nil, nil
	}
	if err != nil {
		h.log.Warn("could not find the access point's credd; submitting without checking credentials", "err", err)
		return
	}
	if c == nil {
		// The access point advertises no credd, so it cannot require
		// credentials of jobs either.
		h.credsChecked = time.Now()
		return
	}
	cctx, cancel := context.WithTimeout(ctx, credsTimeout)
	defer cancel()
	url, err := c.CheckCreds(cctx, nil)
	var refusal *htcondor.CheckCredsRefusal
	switch {
	case errors.As(err, &refusal):
		// The same question gets the same answer until the access point's
		// configuration changes; asking on every submit would only repeat it.
		h.log.Info("the credd declined to check credentials", "reason", refusal.Reason)
	case err != nil:
		h.log.Warn("checking credentials with the credd failed; submitting anyway", "err", err)
		return
	case url != "":
		h.log.Warn("the job owner must authorize a credential before jobs can run", "url", url)
	default:
		h.log.Debug("credentials checked with the credd")
	}
	h.credsChecked = time.Now()
}

// credd returns a client for the credd of the schedd jobs go to, or nil when
// there is none to ask.
func (h *HTCondor) credd(ctx context.Context) (creddChecker, error) {
	if h.newCredd != nil {
		return h.newCredd(), nil
	}
	addr, err := h.creddAddress(ctx)
	if err != nil || addr == "" {
		return nil, err
	}
	return htcondor.NewCedarCredd(addr).WithConfig(h.hcfg), nil
}

// creddAddress is the credd the schedd advertises (CreddIpAddr), or the
// local credd when jobs go to the local schedd. A schedd given only by
// address has no ad to read, so there is no credd to ask.
func (h *HTCondor) creddAddress(ctx context.Context) (string, error) {
	switch name := h.cfg.Schedd; {
	case h.cfg.ScheddAddress != "":
		return "", nil
	case name == "":
		resolve, _, err := htcondor.LocalDaemonAddress(h.hcfg, "CREDD")
		if err == nil {
			var addr string
			if addr, err = resolve(); err == nil {
				return addr, nil
			}
		}
		return "", fmt.Errorf("%w: %w", errNoLocalCredd, err)
	default:
		ads, _, err := htcondor.NewCollector(h.cfg.Collector).WithConfig(h.hcfg).
			QueryAdsWithOptions(ctx, "Schedd", fmt.Sprintf("Name == %q", name),
				&htcondor.QueryOptions{Limit: 1, Projection: []string{"Name", "CreddIpAddr"}})
		if err != nil {
			return "", fmt.Errorf("querying the collector for schedd %q: %w", name, err)
		}
		if len(ads) == 0 {
			return "", fmt.Errorf("the collector has no ad for schedd %q", name)
		}
		addr, _ := ads[0].EvaluateAttrString("CreddIpAddr")
		return addr, nil
	}
}

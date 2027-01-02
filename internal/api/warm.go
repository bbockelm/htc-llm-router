package api

import (
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"time"

	"github.com/bbockelm/htc-llm-router/internal/auth"
	"github.com/bbockelm/htc-llm-router/internal/fleet"
)

// warmRequest is the body of a warm request. Seconds is how long to keep the
// model; omitted, it is the most allowed, and 0 ends the caller's lease.
type warmRequest struct {
	Seconds *float64 `json:"seconds"`
}

type warmResponse struct {
	Object  string `json:"object"`
	Model   string `json:"model"`
	User    string `json:"user"`
	Gateway string `json:"gateway,omitempty"`
	// Seconds is how long the lease has left; 0 when it has ended.
	Seconds      int64        `json:"seconds"`
	Since        time.Time    `json:"since,omitzero"`
	ExpiresAt    time.Time    `json:"expires_at,omitzero"`
	Availability availability `json:"availability"`
}

// warm keeps a model running for the caller for a while.
func (s *Server) warm(w http.ResponseWriter, r *http.Request, id string) {
	caller := auth.From(r.Context())
	// Warming a model's AutoName warms the model.
	m := s.Config.Model(id)
	if m == nil {
		m = s.Config.AutoFor(id)
	}
	if m == nil {
		writeError(w, false, http.StatusNotFound, "model_not_found", "no such model")
		return
	}
	// A model whose deployments are all closed to the caller is not found, as
	// in /v1/models.
	access := caller.Access(m)
	if !m.Serves(access) {
		writeError(w, false, http.StatusNotFound, "model_not_found", "no such model")
		return
	}
	if !caller.MayWarm(m) {
		writeError(w, false, http.StatusForbidden, "permission_error", "this API key may not warm model "+m.Name)
		return
	}
	if caller.User == "" {
		writeError(w, false, http.StatusBadRequest, "invalid_request_error", s.authenticator().NoUser().Error())
		return
	}
	if s.Warm == nil {
		writeError(w, false, http.StatusServiceUnavailable, "api_error", "warm leases are not available")
		return
	}
	var req warmRequest
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<16))
	if err == nil && len(raw) > 0 {
		err = json.Unmarshal(raw, &req)
	}
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			writeError(w, false, http.StatusRequestEntityTooLarge, "invalid_request_error", "request is too large")
			return
		}
		writeError(w, false, http.StatusBadRequest, "invalid_request_error", "request is not a JSON object")
		return
	}
	most := s.Config.API.WarmMax.D()
	d := most
	if req.Seconds != nil {
		if v := *req.Seconds; v < 0 || math.IsNaN(v) {
			writeError(w, false, http.StatusBadRequest, "invalid_request_error", "seconds must not be negative")
			return
		} else if v < most.Seconds() {
			d = time.Duration(v * float64(time.Second))
		}
	}
	now := time.Now()
	until := now.Add(d)
	// A lease ends with its token.
	if !caller.Expires.IsZero() && caller.Expires.Before(until) {
		until = caller.Expires
	}
	l, err := s.Warm(fleet.WarmLease{Model: m.Name, User: caller.User, Gateway: caller.Gateway, Vouched: caller.Vouched(), Token: caller.Token, Until: until})
	if errors.Is(err, fleet.ErrTooManyLeases) {
		writeError(w, false, http.StatusTooManyRequests, "rate_limit_error", "too many warm leases; end some, or wait for them to expire")
		return
	}
	if err != nil {
		writeError(w, false, http.StatusUnauthorized, "authentication_error", "API key is invalid, expired or revoked")
		return
	}
	resp := warmResponse{Object: "model.warm_lease", Model: m.Name, User: caller.User, Gateway: caller.Gateway,
		Since: l.Since, ExpiresAt: l.Until, Availability: s.availability(m, s.Members(), &access)}
	// The scaler runs apart from this request; a worker it is about to submit
	// is already on its way.
	if resp.Availability.State == "cold" && !l.Until.IsZero() && s.WillStart != nil && s.WillStart(m.Name, access) {
		resp.Availability.State = "starting"
	}
	if !l.Until.IsZero() {
		resp.Seconds = int64(math.Ceil(l.Until.Sub(now).Seconds()))
	}
	writeJSON(w, resp)
}

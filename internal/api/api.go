// Package api is the HTTP server clients talk to. It speaks the OpenAI and
// Anthropic inference APIs and passes requests to the engines that implement
// them.
package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/bbockelm/htc-llm-router/internal/auth"
	"github.com/bbockelm/htc-llm-router/internal/config"
	"github.com/bbockelm/htc-llm-router/internal/fleet"
	"github.com/bbockelm/htc-llm-router/internal/metrics"
	"github.com/bbockelm/htc-llm-router/internal/perf"
	"github.com/bbockelm/htc-llm-router/internal/sched"
)

// Server handles client requests.
type Server struct {
	Config *config.Config
	Sched  *sched.Scheduler
	Book   *perf.Book
	// Members lists the workers, for /v1/models and /status.
	Members func() []fleet.Member
	Metrics *metrics.Metrics
	Log     *slog.Logger
	// Auth identifies callers; nil lets everyone in, as Auth does with no
	// keys or tokens.
	Auth *auth.Authenticator
	// Warm and Leases start and list warm leases; nil refuses them.
	// EndToken ends a revoked token's leases. WillStart reports whether a
	// worker of a model that a caller with access may use is about to be
	// submitted.
	Warm      func(fleet.WarmLease) (fleet.WarmLease, error)
	Leases    func() []fleet.WarmLease
	EndToken  func(token string)
	WillStart func(model string, access config.Access) bool
	Started   time.Time
}

func (s *Server) authenticator() *auth.Authenticator {
	if s.Auth != nil {
		return s.Auth
	}
	return auth.New(s.Config.API, nil, nil)
}

// Handler serves the inference APIs.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	for path, api := range map[string]string{
		"/v1/chat/completions": config.APIChat,
		"/v1/completions":      config.APICompletions,
		"/v1/responses":        config.APIResponses,
		"/v1/messages":         config.APIMessages,
		"/v1/embeddings":       config.APIEmbeddings,
	} {
		mux.HandleFunc("POST "+path, func(w http.ResponseWriter, r *http.Request) { s.infer(w, r, api) })
	}
	mux.HandleFunc("GET /v1/models", s.models)
	mux.HandleFunc("GET /v1/models/{id...}", s.model)
	// Model names may hold slashes, so the action is the last element.
	mux.HandleFunc("POST /v1/models/{id...}", func(w http.ResponseWriter, r *http.Request) {
		if id, ok := strings.CutSuffix(r.PathValue("id"), "/warm"); ok {
			s.warm(w, r, id)
			return
		}
		writeError(w, false, http.StatusNotFound, "not_found", "no such endpoint")
	})
	a := s.authenticator()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			_, _ = io.WriteString(w, "ok\n")
			return
		}
		c, err := a.Identify(r)
		if err != nil {
			var ae *auth.Error
			if !errors.As(err, &ae) {
				ae = &auth.Error{Status: http.StatusInternalServerError, Type: "api_error", Msg: err.Error()}
			}
			if ae.Status >= 500 {
				s.Log.Error("cannot identify caller", "err", err)
			}
			writeError(w, r.URL.Path == "/v1/messages", ae.Status, ae.Type, ae.Msg)
			return
		}
		mux.ServeHTTP(w, r.WithContext(auth.WithCaller(r.Context(), c)))
	})
}

// errorBody formats an error the way the API's clients expect.
func errorBody(anthropic bool, kind, msg string) []byte {
	e := map[string]any{"message": msg, "type": kind}
	var v any = map[string]any{"error": e}
	if anthropic {
		v = map[string]any{"type": "error", "error": e}
	} else {
		e["code"], e["param"] = kind, nil
	}
	b, _ := json.Marshal(v) // strings only; cannot fail
	return b
}

func writeError(w http.ResponseWriter, anthropic bool, status int, kind, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(append(errorBody(anthropic, kind, msg), '\n'))
}

// class reads the priority header. Of several values the least urgent wins,
// so a client cannot raise what its proxy set.
func (s *Server) class(r *http.Request) (sched.Class, error) {
	var vals []string
	for _, v := range r.Header.Values(s.Config.API.PriorityHeader) {
		for p := range strings.SplitSeq(v, ",") {
			if p = strings.ToLower(strings.TrimSpace(p)); p != "" {
				vals = append(vals, p)
			}
		}
	}
	if len(vals) == 0 {
		vals = []string{s.Config.API.DefaultPriority}
	}
	least := sched.Interactive
	for _, v := range vals {
		c, err := sched.ParseClass(v)
		if err != nil {
			return 0, err
		}
		least = max(least, c)
	}
	return least, nil
}

func (s *Server) infer(w http.ResponseWriter, r *http.Request, api string) {
	anthropic := api == config.APIMessages
	code := 0
	model, class := "", s.Config.API.DefaultPriority
	defer func() {
		s.Metrics.Requests.WithLabelValues(model, class, api, strconv.Itoa(code)).Inc()
	}()
	refuse := func(status int, kind, f string, a ...any) {
		code = status
		writeError(w, anthropic, status, kind, fmt.Sprintf(f, a...))
	}

	caller := auth.From(r.Context())
	if caller.User == "" {
		refuse(http.StatusBadRequest, "invalid_request_error", "%v", s.authenticator().NoUser())
		return
	}
	cl, err := s.class(r)
	if err != nil {
		refuse(http.StatusBadRequest, "invalid_request_error", "%s: %v", s.Config.API.PriorityHeader, err)
		return
	}
	class = cl.String()

	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, s.Config.API.MaxBodyBytes))
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			refuse(http.StatusRequestEntityTooLarge, "invalid_request_error", "request is larger than %d bytes", tooBig.Limit)
			return
		}
		code = statusClientGone
		return
	}
	var b body
	if err := json.Unmarshal(raw, &b); err != nil || b == nil {
		refuse(http.StatusBadRequest, "invalid_request_error", "request is not a JSON object")
		return
	}
	m, auto := s.Config.Model(b.str("model")), false
	if m == nil {
		m = s.Config.AutoFor(b.str("model"))
		auto = m != nil
	}
	if m == nil {
		refuse(http.StatusNotFound, "model_not_found", "model %q does not exist", b.str("model"))
		return
	}
	model = m.Name
	if !caller.MayUse(m) {
		refuse(http.StatusForbidden, "permission_error", "this API key may not use model %s", m.Name)
		return
	}
	if !slices.Contains(m.APIs, api) {
		refuse(http.StatusBadRequest, "invalid_request_error", "model %s does not support the %s API", m.Name, api)
		return
	}
	b.set("model", m.Name)
	c := newCall(s, api, caller, cl, m, auto, b)
	// A model's AutoName is for the callers who may use the model itself.
	if !m.Serves(caller.Access(m)) && (auto || !slices.ContainsFunc(c.req.Fallbacks, func(a sched.Alternative) bool {
		fb := s.Config.Model(a.Model)
		return fb != nil && fb.Serves(caller.Access(fb))
	})) {
		refuse(http.StatusForbidden, "permission_error", "model %s is not available to you", m.Name)
		return
	}
	code = s.run(w, r, c)
	model = c.model.Name
}

// availability is the state of a model, for clients that want to choose one
// that answers at once.
type availability struct {
	// State is ready, starting or cold.
	State   string `json:"state"`
	Workers int    `json:"workers"`
	// Pending is the number of workers on their way.
	Pending int `json:"pending_workers"`
	Slots   int `json:"slots"`
	Running int `json:"running"`
	Queued  int `json:"queued"`
}

type modelEntry struct {
	ID            string       `json:"id"`
	Object        string       `json:"object"`
	Created       int64        `json:"created"`
	OwnedBy       string       `json:"owned_by"`
	Root          string       `json:"root,omitempty"`
	Description   string       `json:"description,omitempty"`
	ContextLength int          `json:"context_length"`
	MaxModelLen   int          `json:"max_model_len"`
	APIs          []string     `json:"apis"`
	Availability  availability `json:"availability"`
}

// entries describes the models the caller may use, and in their availability
// counts the workers it may use; or with no caller, every model and worker.
func (s *Server) entries(caller *auth.Caller) []modelEntry {
	members := s.Members()
	var out []modelEntry
	for _, m := range s.Config.Models {
		var a availability
		if caller == nil {
			a = s.availability(m, members, nil)
		} else if access, ok := callerAccess(*caller, m); ok {
			a = s.availability(m, members, &access)
		} else {
			continue
		}
		e := modelEntry{ID: m.Name, Object: "model", Created: s.Started.Unix(), OwnedBy: "htcondor", Description: m.Description,
			ContextLength: m.ContextLength, MaxModelLen: m.ContextLength, APIs: m.APIs, Availability: a}
		out = append(out, e)
		for _, n := range m.Aliases {
			e.ID, e.Root = n, m.Name
			out = append(out, e)
		}
		if n := m.AutoName(); n != "" {
			e.ID, e.Root = n, m.Name
			out = append(out, e)
		}
	}
	return out
}

// callerAccess is what the caller may use of m's restricted deployments, and
// whether it may use m at all: its API token allows the model, and one of the
// model's deployments allows the caller.
func callerAccess(caller auth.Caller, m *config.Model) (config.Access, bool) {
	a := caller.Access(m)
	return a, caller.MayUse(m) && m.Serves(a)
}

// availability is the state of m. With access, it counts only the workers a
// caller with that access may use.
func (s *Server) availability(m *config.Model, members []fleet.Member, access *config.Access) availability {
	may := func(deployment string) bool { return access == nil || access.May(m.OnlyFor(deployment)) }
	a := availability{State: "cold"}
	st := s.Sched.Stats(m.Name)
	for _, w := range st.Workers {
		if !may(w.Key.Deployment) {
			continue
		}
		if w.State == sched.Ready.String() {
			a.Workers++
			a.Slots += w.Slots
		}
		a.Running += w.Inflight
	}
	for _, n := range st.Queued {
		a.Queued += n
	}
	for _, w := range members {
		if w.Model == m.Name && w.Pending() && may(w.Deployment) {
			a.Pending++
		}
	}
	switch {
	case a.Workers > 0:
		a.State = "ready"
	case a.Pending > 0:
		a.State = "starting"
	}
	return a
}

func writeJSON(w http.ResponseWriter, v any) { writeJSONStatus(w, http.StatusOK, v) }

func writeJSONStatus(w http.ResponseWriter, status int, v any) {
	var b bytes.Buffer
	e := json.NewEncoder(&b)
	e.SetIndent("", "  ")
	if err := e.Encode(v); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(b.Bytes())
}

// models lists the models the caller may use. The others are not shown.
func (s *Server) models(w http.ResponseWriter, r *http.Request) {
	caller := auth.From(r.Context())
	writeJSON(w, map[string]any{"object": "list", "data": s.entries(&caller)})
}

func (s *Server) model(w http.ResponseWriter, r *http.Request) {
	caller := auth.From(r.Context())
	for _, e := range s.entries(&caller) {
		if e.ID == r.PathValue("id") {
			writeJSON(w, e)
			return
		}
	}
	writeError(w, false, http.StatusNotFound, "model_not_found", "no such model")
}

// Status serves everything the router knows, for operators.
func (s *Server) Status(w http.ResponseWriter, _ *http.Request) {
	type load struct {
		modelEntry
		InService []sched.WorkerStat `json:"in_service"`
		Users     []sched.UserStat   `json:"users"`
	}
	var ms []load
	for _, e := range s.entries(nil) {
		if e.Root == "" {
			st := s.Sched.Stats(e.ID)
			ms = append(ms, load{e, st.Workers, st.Users})
		}
	}
	var leases []fleet.WarmLease
	if s.Leases != nil {
		leases = s.Leases()
	}
	writeJSON(w, map[string]any{
		"models": ms, "workers": s.Members(), "profiles": s.Book.All(), "warm_leases": leases,
	})
}

package api

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/bbockelm/htc-llm-router/internal/auth"
	"github.com/bbockelm/htc-llm-router/internal/fleet"
	"github.com/bbockelm/htc-llm-router/internal/store"
)

// tokenView is a token as the admin API shows it.
type tokenView struct {
	store.Token
	State string `json:"state"`
}

// RegisterAdmin adds token management and the warm leases to the admin mux,
// which is trusted: whoever reaches it may create tokens.
func (s *Server) RegisterAdmin(mux *http.ServeMux) {
	// Browsers on other sites may not change anything.
	cop := http.NewCrossOriginProtection()
	h := func(pattern string, f http.HandlerFunc) { mux.Handle(pattern, cop.Handler(noStore(f))) }
	h("GET /admin/tokens", s.listTokens)
	h("POST /admin/tokens", s.createToken)
	h("DELETE /admin/tokens/{id}", s.revokeToken)
	h("GET /admin/leases", func(w http.ResponseWriter, _ *http.Request) {
		leases := []fleet.WarmLease{}
		if s.Leases != nil {
			leases = append(leases, s.Leases()...)
		}
		writeJSON(w, map[string]any{"leases": leases})
	})
}

// noStore keeps caches from answering for the admin API: a list read from one
// would hide a token just created or revoked.
func noStore(f http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		f(w, r)
	}
}

// adminName is who the admin listener's proxy says is asking.
func adminName(r *http.Request) string {
	for _, h := range []string{"X-Forwarded-User", "X-Forwarded-Email", "X-Auth-Request-User", "X-Auth-Request-Email"} {
		if v := strings.TrimSpace(r.Header.Get(h)); v != "" && len(v) <= 256 {
			return v
		}
	}
	return ""
}

func adminError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	b, _ := json.Marshal(map[string]string{"error": msg}) // a string; cannot fail
	_, _ = w.Write(append(b, '\n'))
}

func (s *Server) tokens(w http.ResponseWriter) *auth.Tokens {
	if s.Auth == nil || s.Auth.Tokens == nil {
		adminError(w, http.StatusServiceUnavailable, "tokens are not available")
		return nil
	}
	return s.Auth.Tokens
}

func (s *Server) listTokens(w http.ResponseWriter, r *http.Request) {
	tk := s.tokens(w)
	if tk == nil {
		return
	}
	ts, err := tk.List(r.Context())
	if err != nil {
		s.Log.Error("cannot list API tokens", "err", err)
		adminError(w, http.StatusInternalServerError, "cannot list tokens")
		return
	}
	out := make([]tokenView, 0, len(ts))
	for _, t := range ts {
		out = append(out, tokenView{t, tk.State(t)})
	}
	writeJSON(w, map[string]any{"tokens": out})
}

func (s *Server) createToken(w http.ResponseWriter, r *http.Request) {
	tk := s.tokens(w)
	if tk == nil {
		return
	}
	var spec auth.Spec
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&spec); err != nil {
		adminError(w, http.StatusBadRequest, "bad request: "+err.Error())
		return
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		adminError(w, http.StatusBadRequest, "bad request: data after the JSON object")
		return
	}
	by := adminName(r)
	secret, t, err := tk.Create(r.Context(), s.Config, spec, by)
	if err != nil {
		var ve *auth.SpecError
		if errors.As(err, &ve) {
			adminError(w, http.StatusBadRequest, err.Error())
			return
		}
		s.Log.Error("cannot create API token", "err", err)
		adminError(w, http.StatusInternalServerError, "cannot create the token")
		return
	}
	s.Log.Info("created API token", "token", t.ID, "kind", t.Kind, "user", t.User, "gateway", t.Gateway,
		"models", t.Models, "warm", t.Warm, "expires", t.ExpiresAt, "by", by)
	writeJSONStatus(w, http.StatusCreated, map[string]any{"secret": secret, "token": tokenView{t, tk.State(t)}})
}

func (s *Server) revokeToken(w http.ResponseWriter, r *http.Request) {
	tk := s.tokens(w)
	if tk == nil {
		return
	}
	by := adminName(r)
	t, err := tk.Revoke(r.Context(), r.PathValue("id"), by)
	if errors.Is(err, auth.ErrNotFound) {
		adminError(w, http.StatusNotFound, "no such token")
		return
	}
	if err != nil {
		s.Log.Error("cannot revoke API token", "err", err)
		adminError(w, http.StatusInternalServerError, "cannot revoke the token")
		return
	}
	if s.EndToken != nil {
		s.EndToken(t.ID)
	}
	s.Log.Info("revoked API token", "token", t.ID, "kind", t.Kind, "user", t.User, "gateway", t.Gateway, "by", by)
	writeJSON(w, map[string]any{"token": tokenView{t, tk.State(t)}})
}

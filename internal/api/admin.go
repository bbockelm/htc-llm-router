package api

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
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
// which is trusted: whoever reaches it, with a key from
// LLM_ROUTER_ADMIN_KEY_FILE when that is set, may create tokens.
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

// RequireAdminKey passes to next a request with one of keys as its bearer
// credential, or as the password of HTTP Basic credentials with any user name,
// and answers 401 to the rest. The challenge is Bearer, so that browsers do not
// ask for a password.
func RequireAdminKey(keys []string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		secret := ""
		if scheme, b, ok := strings.Cut(r.Header.Get("Authorization"), " "); ok && strings.EqualFold(scheme, "Bearer") {
			secret = strings.TrimSpace(b)
		} else if ok && strings.EqualFold(scheme, "Basic") {
			secret = basicPassword(b)
		}
		if secret == "" || !auth.MatchKey(keys, secret) {
			w.Header().Set("WWW-Authenticate", "Bearer")
			w.Header().Set("Cache-Control", "no-store")
			adminError(w, http.StatusUnauthorized, "a valid admin key is required")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// basicPassword is the password in HTTP Basic credentials, or empty. The user
// name may contain colons, so the password is what follows the last one.
func basicPassword(credentials string) string {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(credentials))
	if err != nil {
		return ""
	}
	i := bytes.LastIndexByte(raw, ':')
	if i < 0 {
		return ""
	}
	return string(raw[i+1:])
}

// LoadAdminKeys reads LLM_ROUTER_ADMIN_KEY_FILE like LLM_ROUTER_API_KEY_FILE.
// A key may not contain a colon, which ends the user name in HTTP Basic
// credentials.
func LoadAdminKeys(file string) ([]string, error) {
	keys, err := auth.LoadKeys(file)
	if err != nil {
		return nil, err
	}
	for i, k := range keys {
		if strings.Contains(k, ":") {
			return nil, fmt.Errorf("%s: key %d contains a colon", file, i+1)
		}
	}
	return keys, nil
}

// noStore keeps caches from answering for the admin API: a list read from one
// would hide a token just created or revoked.
func noStore(f http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		f(w, r)
	}
}

// adminName is who the admin listener's proxy says is asking. It only records
// who created or revoked a token; it grants nothing.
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

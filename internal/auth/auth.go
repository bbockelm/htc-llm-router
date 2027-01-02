// Package auth decides who is calling the client API.
//
// A caller presents an API token, a key from LLM_ROUTER_API_KEY_FILE, or
// nothing. A user token is its user; a gateway token, a key or nothing leaves
// the front end to name the user in LLM_ROUTER_USER_HEADERS.
package auth

import (
	"bufio"
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/bbockelm/htc-llm-router/internal/config"
)

// Kind is how a caller authenticated.
type Kind string

// The kinds of caller.
const (
	User      Kind = "user"
	Gateway   Kind = "gateway"
	KeyFile   Kind = "keyfile"
	Anonymous Kind = "anonymous"
)

// KeyFileGateway is the gateway name of requests with a key from
// LLM_ROUTER_API_KEY_FILE.
const KeyFileGateway = "key-file"

// Caller is who made a request.
type Caller struct {
	Kind Kind
	// User is the account the request is charged to. It is empty when the
	// front end named nobody and there is no default user.
	User string
	// Gateway names the front end that vouched for User: a gateway token's
	// name, KeyFileGateway, or empty.
	Gateway string
	// Token is the ID of the API token presented, if any, and Expires when
	// it expires, if ever.
	Token   string
	Expires time.Time
	// models and warm are the token's scopes. Callers without a token may use
	// every model and warm none.
	models, warm []string
}

// MayUse reports whether the caller may send requests to m.
func (c Caller) MayUse(m *config.Model) bool {
	if c.Kind != User && c.Kind != Gateway {
		return true
	}
	return matches(c.models, m)
}

// MayUseAuto reports whether the caller may have m's AutoModel answer a
// request for m's AutoName: it may use the AutoModel, or its token names m's
// AutoName.
func (c Caller) MayUseAuto(m *config.Model) bool {
	if m.AutoModel == nil {
		return false
	}
	return c.MayUse(m.AutoModel) || slices.Contains(c.models, m.AutoName())
}

// MayWarm reports whether the caller may keep a worker of m running. Only
// a model it may use.
func (c Caller) MayWarm(m *config.Model) bool {
	if c.Kind != User && c.Kind != Gateway {
		return false
	}
	return matches(c.warm, m) && matches(c.models, m)
}

// Vouched reports whether a token or key vouches for the caller's User, so
// that it may match a deployment's allowed users. An anonymous caller, or one
// of any other kind, names itself.
func (c Caller) Vouched() bool { return c.Kind == User || c.Kind == Gateway || c.Kind == KeyFile }

// Access returns what the caller may use of m's restricted deployments:
// those that allow its gateway, or its User if vouched for.
func (c Caller) Access(m *config.Model) config.Access {
	return m.Access(c.User, c.Gateway, c.Vouched())
}

func matches(patterns []string, m *config.Model) bool {
	for _, p := range patterns {
		if p == "*" || p == m.Name || slices.Contains(m.Aliases, p) || (p != "" && p == m.AutoName()) {
			return true
		}
	}
	return false
}

type ctxKey struct{}

// WithCaller returns a context that carries c.
func WithCaller(ctx context.Context, c Caller) context.Context {
	return context.WithValue(ctx, ctxKey{}, c)
}

// From returns the caller in ctx, or an anonymous one.
func From(ctx context.Context) Caller {
	if c, ok := ctx.Value(ctxKey{}).(Caller); ok {
		return c
	}
	return Caller{Kind: Anonymous}
}

// Error refuses a request.
type Error struct {
	Status int
	// Type is the error type the client sees.
	Type string
	Msg  string
}

func (e *Error) Error() string { return e.Msg }

func unauthorized(msg string) error {
	return &Error{Status: http.StatusUnauthorized, Type: "authentication_error", Msg: msg}
}

// Authenticator identifies callers.
type Authenticator struct {
	// Tokens checks API tokens; nil accepts none.
	Tokens *Tokens
	// Keys are the keys from LLM_ROUTER_API_KEY_FILE.
	Keys []string
	// Require refuses callers who present no token or key.
	Require     bool
	UserHeaders []string
	DefaultUser string
}

// New makes an Authenticator from the configuration and the keys read from
// LLM_ROUTER_API_KEY_FILE.
func New(c config.API, tokens *Tokens, keys []string) *Authenticator {
	return &Authenticator{Tokens: tokens, Keys: keys, Require: c.RequireToken, UserHeaders: c.UserHeaders, DefaultUser: c.DefaultUser}
}

// Open reports whether callers who present nothing are let in.
func (a *Authenticator) Open() bool { return len(a.Keys) == 0 && !a.Require }

// Identify finds out who sent r. A secret that is not a key and has the token
// prefix must be a valid token. Without keys or Require, anything else is
// anonymous, since front ends send placeholder keys.
func (a *Authenticator) Identify(r *http.Request) (Caller, error) {
	secret := r.Header.Get("X-Api-Key")
	if scheme, b, ok := strings.Cut(r.Header.Get("Authorization"), " "); ok && strings.EqualFold(scheme, "Bearer") {
		secret = strings.TrimSpace(b)
	}
	var c Caller
	switch {
	case secret != "" && a.isKey(secret):
		c = Caller{Kind: KeyFile, Gateway: KeyFileGateway}
	case strings.HasPrefix(secret, Prefix):
		if a.Tokens == nil {
			return c, unauthorized("invalid API key")
		}
		t, err := a.Tokens.Verify(r.Context(), secret)
		if errors.Is(err, ErrInvalid) {
			return c, unauthorized("API key is invalid, expired or revoked")
		}
		if err != nil {
			return c, &Error{Status: http.StatusServiceUnavailable, Type: "api_error", Msg: "cannot check the API key"}
		}
		c = Caller{Kind: Kind(t.Kind), User: t.User, Gateway: t.Gateway, Token: t.ID, Expires: t.ExpiresAt, models: t.Models, warm: t.Warm}
	case a.Open():
		c = Caller{Kind: Anonymous}
	case secret == "":
		return c, unauthorized("missing API key")
	default:
		return c, unauthorized("invalid API key")
	}

	named, err := a.headerUser(r)
	if err != nil {
		return c, &Error{Status: http.StatusBadRequest, Type: "invalid_request_error", Msg: err.Error()}
	}
	if c.Kind == User {
		// A user token is its user. A front end may repeat the name, but
		// not name someone else.
		if named != "" && named != c.User {
			return c, &Error{Status: http.StatusForbidden, Type: "permission_error",
				Msg: fmt.Sprintf("this API key belongs to %s; it cannot act for another user", c.User)}
		}
		return c, nil
	}
	c.User = named
	if c.User == "" {
		c.User = a.DefaultUser
	}
	return c, nil
}

func (a *Authenticator) isKey(secret string) bool { return MatchKey(a.Keys, secret) }

// MatchKey reports whether secret is one of keys. It compares with every key,
// each in constant time.
func MatchKey(keys []string, secret string) bool {
	ok := 0
	for _, k := range keys {
		ok |= subtle.ConstantTimeCompare([]byte(k), []byte(secret))
	}
	return ok == 1
}

// NoUser is the error for a request that names no user.
func (a *Authenticator) NoUser() error {
	return fmt.Errorf("no user: the front end must set %s", strings.Join(a.UserHeaders, " or "))
}

// headerUser reads the user headers. A header given twice with different names
// is refused: a proxy that passes on the client's headers may have added its
// own.
func (a *Authenticator) headerUser(r *http.Request) (string, error) {
	for _, h := range a.UserHeaders {
		u := ""
		for _, v := range r.Header.Values(h) {
			v = strings.TrimSpace(v)
			if v == "" || v == u {
				continue
			}
			if u != "" {
				return "", fmt.Errorf("more than one user in %s", h)
			}
			if !validName(v, 256) {
				return "", fmt.Errorf("bad user name in %s", h)
			}
			u = v
		}
		if u != "" {
			return u, nil
		}
	}
	return "", nil
}

func validName(s string, n int) bool {
	return s != "" && len(s) <= n && !strings.ContainsFunc(s, func(c rune) bool { return !unicode.IsPrint(c) })
}

// LoadKeys reads one key per line, ignoring blank lines and # comments.
func LoadKeys(file string) ([]string, error) {
	f, err := os.Open(file) //nolint:gosec // the operator names the file
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	var keys []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if k := strings.TrimSpace(sc.Text()); k != "" && !strings.HasPrefix(k, "#") {
			keys = append(keys, k)
		}
	}
	if len(keys) == 0 && sc.Err() == nil {
		return nil, fmt.Errorf("%s holds no keys", file)
	}
	return keys, sc.Err()
}

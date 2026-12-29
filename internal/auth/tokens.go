package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/bbockelm/htc-llm-router/internal/config"
	"github.com/bbockelm/htc-llm-router/internal/store"
)

// Prefix starts every token's secret, so that a leaked one can be found.
const Prefix = "htcllm_"

// ErrInvalid is a secret that is no token, or one expired or revoked.
var ErrInvalid = errors.New("invalid token")

// ErrNotFound is a token ID that does not exist.
var ErrNotFound = errors.New("no such token")

var gatewayRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._@-]{0,63}$`)

// Tokens are the API tokens, kept in the store. Safe for concurrent use.
type Tokens struct {
	store *store.Store
	// now is the clock; nil is time.Now.
	now func() time.Time

	mu sync.Mutex
	// used holds last uses not saved yet, by token ID.
	used map[string]time.Time
}

// NewTokens keeps tokens in st.
func NewTokens(st *store.Store) *Tokens {
	return &Tokens{store: st, used: map[string]time.Time{}}
}

func (t *Tokens) clock() time.Time {
	if t.now != nil {
		return t.now()
	}
	return time.Now()
}

// Spec describes a token to create.
type Spec struct {
	// Kind is user or gateway.
	Kind    Kind   `json:"kind"`
	User    string `json:"user"`
	Gateway string `json:"gateway"`
	Note    string `json:"note"`
	// Models defaults to every model; Warm to none.
	Models []string `json:"models"`
	Warm   []string `json:"warm"`
	// ExpiresAt or ExpiresIn, a number of seconds, ends the token; neither
	// means never.
	ExpiresAt time.Time `json:"expires_at"`
	ExpiresIn int64     `json:"expires_in"`
}

// SpecError is a spec that cannot be made into a token.
type SpecError struct{ msg string }

func (e *SpecError) Error() string { return e.msg }

// check validates a spec against the configured models.
func (s *Spec) check(cfg *config.Config) error {
	if err := s.validate(cfg); err != nil {
		return &SpecError{err.Error()}
	}
	return nil
}

func (s *Spec) validate(cfg *config.Config) error {
	switch s.Kind {
	case User:
		if !validName(s.User, 256) || s.Gateway != "" {
			return errors.New("a user token needs a user, and no gateway")
		}
	case Gateway:
		if !gatewayRE.MatchString(s.Gateway) || s.User != "" {
			return errors.New("a gateway token needs a gateway name of letters, digits and ._@-, and no user")
		}
	default:
		return errors.New(`kind must be "user" or "gateway"`)
	}
	if len(s.Note) > 256 || strings.ContainsFunc(s.Note, func(c rune) bool { return c < ' ' }) {
		return errors.New("the note must be one line of at most 256 bytes")
	}
	if len(s.Models) == 0 {
		s.Models = []string{"*"}
	}
	if s.Warm == nil {
		s.Warm = []string{}
	}
	for _, list := range [][]string{s.Models, s.Warm} {
		for _, p := range list {
			if p != "*" && cfg.Model(p) == nil {
				return fmt.Errorf("no model %q", p)
			}
		}
	}
	if s.ExpiresIn < 0 || (s.ExpiresIn > 0 && !s.ExpiresAt.IsZero()) {
		return errors.New("give expires_at or a positive expires_in, not both")
	}
	return nil
}

func hash(secret string) []byte {
	h := sha256.Sum256([]byte(secret))
	return h[:]
}

// Create makes a token and returns its secret, which is not kept.
func (t *Tokens) Create(ctx context.Context, cfg *config.Config, s Spec, by string) (string, store.Token, error) {
	if err := s.check(cfg); err != nil {
		return "", store.Token{}, err
	}
	now := t.clock()
	exp := s.ExpiresAt
	if s.ExpiresIn > 0 {
		exp = now.Add(time.Duration(s.ExpiresIn) * time.Second)
	}
	if !exp.IsZero() && !exp.After(now) {
		return "", store.Token{}, &SpecError{"the token would already be expired"}
	}
	secret := Prefix + rand.Text()
	tok := store.Token{
		ID: strings.ToLower(rand.Text()[:10]), Kind: string(s.Kind), User: s.User, Gateway: s.Gateway, Note: s.Note,
		Models: slices.Compact(slices.Sorted(slices.Values(s.Models))), Warm: slices.Compact(slices.Sorted(slices.Values(s.Warm))),
		CreatedBy: by, CreatedAt: now, ExpiresAt: exp, Hash: hash(secret),
	}
	if err := t.store.PutToken(ctx, tok); err != nil {
		return "", store.Token{}, err
	}
	return secret, tok, nil
}

// Verify returns the token whose secret this is, if it may be used now.
func (t *Tokens) Verify(ctx context.Context, secret string) (store.Token, error) {
	tok, ok, err := t.store.TokenByHash(ctx, hash(secret))
	if err != nil {
		return store.Token{}, err
	}
	now := t.clock()
	if !ok || !tok.RevokedAt.IsZero() || (!tok.ExpiresAt.IsZero() && !now.Before(tok.ExpiresAt)) {
		return store.Token{}, ErrInvalid
	}
	t.mu.Lock()
	t.used[tok.ID] = now
	t.mu.Unlock()
	return tok, nil
}

// State is active, expired or revoked.
func (t *Tokens) State(tok store.Token) string {
	switch {
	case !tok.RevokedAt.IsZero():
		return "revoked"
	case !tok.ExpiresAt.IsZero() && !t.clock().Before(tok.ExpiresAt):
		return "expired"
	}
	return "active"
}

// List returns every token, the newest first.
func (t *Tokens) List(ctx context.Context) ([]store.Token, error) {
	ts, err := t.store.Tokens(ctx)
	if err != nil {
		return nil, err
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for i := range ts {
		if at, ok := t.used[ts[i].ID]; ok && at.After(ts[i].LastUsed) {
			ts[i].LastUsed = at
		}
	}
	return ts, nil
}

// Revoke ends a token at once.
func (t *Tokens) Revoke(ctx context.Context, id, by string) (store.Token, error) {
	ok, err := t.store.RevokeToken(ctx, id, by, t.clock())
	if err != nil {
		return store.Token{}, err
	}
	if !ok {
		return store.Token{}, ErrNotFound
	}
	tok, _, err := t.store.Token(ctx, id)
	return tok, err
}

// Save writes the last uses seen since the previous Save.
func (t *Tokens) Save(ctx context.Context) error {
	t.mu.Lock()
	used := t.used
	t.used = map[string]time.Time{}
	t.mu.Unlock()
	if err := t.store.TouchTokens(ctx, used); err != nil {
		t.mu.Lock()
		for id, at := range used {
			if at.After(t.used[id]) {
				t.used[id] = at
			}
		}
		t.mu.Unlock()
		return err
	}
	return nil
}

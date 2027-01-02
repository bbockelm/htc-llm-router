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

// Verified tokens are remembered this long, and at most this many, so that
// requests do not wait on the database. A revoke here forgets them at once.
const (
	cacheFor = 5 * time.Second
	cacheMax = 4096
)

// Secrets that match no token are refused from memory for cacheFor, at most
// missMax of them, so that guessing costs no database lookup.
const missMax = 4096

// maxExpiresIn bounds expires_in.
const maxExpiresIn = 100 * 365 * 24 * 60 * 60

// Tokens are the API tokens, kept in the store. Safe for concurrent use.
type Tokens struct {
	store *store.Store
	// now is the clock; nil is time.Now.
	now func() time.Time

	mu sync.Mutex
	// used holds last uses not saved yet, by token ID.
	used map[string]time.Time
	// cache holds tokens looked up lately, by hash.
	cache map[string]cached
	// missed holds when hashes that matched no token were looked up.
	missed map[string]time.Time
	// revoked are the IDs revoked by this process, refused whatever a
	// lookup under way when they were revoked returns.
	revoked map[string]bool
}

type cached struct {
	tok store.Token
	at  time.Time
}

// NewTokens keeps tokens in st.
func NewTokens(st *store.Store) *Tokens {
	return &Tokens{store: st, used: map[string]time.Time{}, cache: map[string]cached{}, missed: map[string]time.Time{}, revoked: map[string]bool{}}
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
	// Models, if nil, is every model; Warm, if nil, none. An empty Models
	// is refused.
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
		if !validName(s.User, 256) || s.User != strings.TrimSpace(s.User) || s.Gateway != "" {
			return errors.New("a user token needs a user, without leading or trailing spaces, and no gateway")
		}
	case Gateway:
		if !gatewayRE.MatchString(s.Gateway) || s.User != "" {
			return errors.New("a gateway token needs a gateway name of letters, digits and ._@-, and no user")
		}
		if strings.EqualFold(s.Gateway, KeyFileGateway) {
			return fmt.Errorf("the gateway name %s is reserved for LLM_ROUTER_API_KEY_FILE", KeyFileGateway)
		}
	default:
		return errors.New(`kind must be "user" or "gateway"`)
	}
	if len(s.Note) > 256 || strings.ContainsFunc(s.Note, func(c rune) bool { return c < ' ' }) {
		return errors.New("the note must be one line of at most 256 bytes")
	}
	switch {
	case s.Models == nil:
		s.Models = []string{"*"}
	case len(s.Models) == 0:
		return errors.New(`models must name a model, or "*"; omit it for every model`)
	}
	use := map[string]bool{}
	for _, p := range s.Models {
		if p == "*" {
			use["*"] = true
		} else if m := modelOrAuto(cfg, p); m != nil {
			use[m.Name] = true
		} else {
			return fmt.Errorf("no model %q", p)
		}
	}
	for _, p := range s.Warm {
		name := p
		if p != "*" {
			m := modelOrAuto(cfg, p)
			if m == nil {
				return fmt.Errorf("no model %q", p)
			}
			name = m.Name
		}
		if !use["*"] && !use[name] {
			return fmt.Errorf("warm names %q, which models does not allow", p)
		}
	}
	if s.ExpiresIn < 0 || s.ExpiresIn > maxExpiresIn || (s.ExpiresIn > 0 && !s.ExpiresAt.IsZero()) {
		return errors.New("give expires_at, or a positive expires_in of at most 100 years, not both")
	}
	return nil
}

// modelOrAuto returns the model with this name, alias or AutoName.
func modelOrAuto(cfg *config.Config, name string) *config.Model {
	if m := cfg.Model(name); m != nil {
		return m
	}
	return cfg.AutoFor(name)
}

// set sorts a list and drops repeats; it is never nil.
func set(list []string) []string {
	return append([]string{}, slices.Compact(slices.Sorted(slices.Values(list)))...)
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
		Models: set(s.Models), Warm: set(s.Warm),
		CreatedBy: by, CreatedAt: now, ExpiresAt: exp, Hash: hash(secret),
	}
	if err := t.store.PutToken(ctx, tok); err != nil {
		return "", store.Token{}, err
	}
	t.mu.Lock()
	delete(t.missed, string(tok.Hash))
	t.mu.Unlock()
	return secret, tok, nil
}

// Verify returns the token whose secret this is, if it may be used now.
func (t *Tokens) Verify(ctx context.Context, secret string) (store.Token, error) {
	h := hash(secret)
	key := string(h)
	now := t.clock()
	t.mu.Lock()
	c, hit := t.cache[key]
	missedAt, missed := t.missed[key]
	t.mu.Unlock()
	if !hit && missed && now.Sub(missedAt) < cacheFor {
		return store.Token{}, ErrInvalid
	}
	tok, ok := c.tok, true
	if !hit || now.Sub(c.at) >= cacheFor {
		var err error
		if tok, ok, err = t.store.TokenByHash(ctx, h); err != nil {
			return store.Token{}, err
		}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if !ok {
		t.miss(key, now)
	} else {
		delete(t.missed, key)
	}
	if !ok || t.revoked[tok.ID] || !tok.RevokedAt.IsZero() || (!tok.ExpiresAt.IsZero() && !now.Before(tok.ExpiresAt)) {
		delete(t.cache, key)
		return store.Token{}, ErrInvalid
	}
	if !hit || now.Sub(c.at) >= cacheFor {
		if len(t.cache) >= cacheMax {
			for k, c := range t.cache {
				if now.Sub(c.at) >= cacheFor {
					delete(t.cache, k)
				}
			}
			if len(t.cache) >= cacheMax {
				clear(t.cache)
			}
		}
		t.cache[key] = cached{tok, now}
	}
	t.used[tok.ID] = now
	return tok, nil
}

// miss remembers a hash that matched no token. The caller holds mu.
func (t *Tokens) miss(key string, now time.Time) {
	if len(t.missed) >= missMax {
		for k, at := range t.missed {
			if now.Sub(at) >= cacheFor {
				delete(t.missed, k)
			}
		}
		if len(t.missed) >= missMax {
			clear(t.missed)
		}
	}
	t.missed[key] = now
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
	t.mu.Lock()
	t.revoked[id] = true
	for k, c := range t.cache {
		if c.tok.ID == id {
			delete(t.cache, k)
		}
	}
	t.mu.Unlock()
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

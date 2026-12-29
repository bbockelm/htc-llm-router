package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"
)

// Token is an API token. Only the hash of its secret is kept.
type Token struct {
	ID string `json:"id"`
	// Kind is "user" or "gateway".
	Kind string `json:"kind"`
	// User is a user token's user.
	User string `json:"user,omitempty"`
	// Gateway is a gateway token's name.
	Gateway string `json:"gateway,omitempty"`
	Note    string `json:"note,omitempty"`
	// Models are the models the token may use, and Warm those it may warm:
	// names, or "*" for every one.
	Models    []string  `json:"models"`
	Warm      []string  `json:"warm"`
	CreatedBy string    `json:"created_by,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	ExpiresAt time.Time `json:"expires_at,omitzero"`
	LastUsed  time.Time `json:"last_used,omitzero"`
	RevokedBy string    `json:"revoked_by,omitempty"`
	RevokedAt time.Time `json:"revoked_at,omitzero"`
	// Hash is the SHA-256 of the secret.
	Hash []byte `json:"-"`
}

func millis(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixMilli()
}

func unmillis(ms int64) time.Time {
	if ms == 0 {
		return time.Time{}
	}
	return time.UnixMilli(ms)
}

// PutToken records a new token.
func (s *Store) PutToken(ctx context.Context, t Token) error {
	models, err := json.Marshal(list(t.Models))
	if err != nil {
		return err
	}
	warm, err := json.Marshal(list(t.Warm))
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO api_tokens (id, hash, kind, user, gateway, note, models, warm, created_by, created_at,
		expires_at, last_used, revoked_by, revoked_at) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		t.ID, t.Hash, t.Kind, t.User, t.Gateway, t.Note, string(models), string(warm), t.CreatedBy, millis(t.CreatedAt),
		millis(t.ExpiresAt), millis(t.LastUsed), t.RevokedBy, millis(t.RevokedAt))
	return err
}

//nolint:gosec // column names, not a credential
const tokenColumns = `id, hash, kind, user, gateway, note, models, warm, created_by, created_at, expires_at, last_used, revoked_by, revoked_at`

type scanner interface{ Scan(...any) error }

func scanToken(r scanner) (Token, error) {
	var t Token
	var models, warm string
	var created, expires, used, revoked int64
	if err := r.Scan(&t.ID, &t.Hash, &t.Kind, &t.User, &t.Gateway, &t.Note, &models, &warm, &t.CreatedBy, &created,
		&expires, &used, &t.RevokedBy, &revoked); err != nil {
		return t, err
	}
	if err := errors.Join(json.Unmarshal([]byte(models), &t.Models), json.Unmarshal([]byte(warm), &t.Warm)); err != nil {
		return t, err
	}
	t.CreatedAt, t.ExpiresAt, t.LastUsed, t.RevokedAt = unmillis(created), unmillis(expires), unmillis(used), unmillis(revoked)
	t.Models, t.Warm = list(t.Models), list(t.Warm)
	return t, nil
}

// list makes a nil list empty, which JSON writes as [] and not null.
func list(l []string) []string {
	if l == nil {
		return []string{}
	}
	return l
}

// TokenByHash finds a token by the hash of its secret.
func (s *Store) TokenByHash(ctx context.Context, hash []byte) (Token, bool, error) {
	t, err := scanToken(s.db.QueryRowContext(ctx, `SELECT `+tokenColumns+` FROM api_tokens WHERE hash=?`, hash))
	if errors.Is(err, sql.ErrNoRows) {
		return Token{}, false, nil
	}
	return t, err == nil, err
}

// Token finds a token by its ID.
func (s *Store) Token(ctx context.Context, id string) (Token, bool, error) {
	t, err := scanToken(s.db.QueryRowContext(ctx, `SELECT `+tokenColumns+` FROM api_tokens WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return Token{}, false, nil
	}
	return t, err == nil, err
}

// Tokens returns every token, revoked ones included, the newest first.
func (s *Store) Tokens(ctx context.Context) ([]Token, error) {
	var out []Token
	err := s.each(ctx, `SELECT `+tokenColumns+` FROM api_tokens ORDER BY created_at DESC, id`, func(r *sql.Rows) error {
		t, err := scanToken(r)
		out = append(out, t)
		return err
	})
	return out, err
}

// RevokeToken marks a token revoked, if it is not already, and reports whether
// the token exists.
func (s *Store) RevokeToken(ctx context.Context, id, by string, at time.Time) (bool, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE api_tokens SET revoked_by=?, revoked_at=? WHERE id=? AND revoked_at=0`, by, millis(at), id)
	if err != nil {
		return false, err
	}
	if n, err := res.RowsAffected(); err != nil || n > 0 {
		return n > 0, err
	}
	_, ok, err := s.Token(ctx, id)
	return ok, err
}

// TouchTokens records when tokens were last used.
func (s *Store) TouchTokens(ctx context.Context, used map[string]time.Time) error {
	if len(used) == 0 {
		return nil
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		for id, at := range used {
			if _, err := tx.ExecContext(ctx, `UPDATE api_tokens SET last_used=max(last_used, ?) WHERE id=?`, millis(at), id); err != nil {
				return err
			}
		}
		return nil
	})
}

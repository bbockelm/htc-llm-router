package store

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestTokenLists: scopes stored as null, as an older build wrote an empty
// list, read back as empty lists, and are written as [].
func TestTokenLists(t *testing.T) {
	s, err := Open(t.Context(), filepath.Join(t.TempDir(), "router.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	if _, err := s.db.ExecContext(t.Context(), `INSERT INTO api_tokens VALUES ('old', x'01', 'user', 'u', '', '', 'null', 'null', '', 1, 0, 0, '', 0)`); err != nil {
		t.Fatal(err)
	}
	if err := s.PutToken(t.Context(), Token{ID: "new", Kind: "user", User: "v", Hash: []byte{2}, CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	ts, err := s.Tokens(t.Context())
	if err != nil || len(ts) != 2 {
		t.Fatalf("%+v %v", ts, err)
	}
	for _, tok := range ts {
		b, _ := json.Marshal(tok)
		if strings.Contains(string(b), "null") {
			t.Errorf("%s", b)
		}
	}
	var raw string
	if err := s.db.QueryRowContext(t.Context(), `SELECT warm FROM api_tokens WHERE id='new'`).Scan(&raw); err != nil || raw != "[]" {
		t.Errorf("stored %q %v", raw, err)
	}
}

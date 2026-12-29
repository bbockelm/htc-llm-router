// Package store keeps the router's state in SQLite: performance profiles,
// benchmark history, fairshare usage, the workers it has submitted and the
// API tokens it accepts.
package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/url"
	"time"

	_ "github.com/glebarez/go-sqlite" // the "sqlite" driver

	"github.com/bbockelm/htc-llm-router/internal/fairshare"
	"github.com/bbockelm/htc-llm-router/internal/perf"
)

// Store is an open database.
type Store struct{ db *sql.DB }

// migrations are applied in order; user_version counts the ones done.
var migrations = []string{`
CREATE TABLE profiles (
	hardware TEXT NOT NULL, model TEXT NOT NULL, deployment TEXT NOT NULL,
	prefill_tps REAL NOT NULL, startup_seconds REAL NOT NULL, slots INTEGER NOT NULL,
	benchmarked_at INTEGER NOT NULL, first_at INTEGER NOT NULL, samples INTEGER NOT NULL,
	PRIMARY KEY (hardware, model, deployment)
);
CREATE TABLE decode_points (
	hardware TEXT NOT NULL, model TEXT NOT NULL, deployment TEXT NOT NULL,
	concurrency INTEGER NOT NULL, tps_per_request REAL NOT NULL,
	PRIMARY KEY (hardware, model, deployment, concurrency)
);
CREATE TABLE benchmarks (
	id INTEGER PRIMARY KEY, at INTEGER NOT NULL, worker TEXT NOT NULL, machine TEXT NOT NULL,
	hardware TEXT NOT NULL, model TEXT NOT NULL, deployment TEXT NOT NULL,
	prefill_tps REAL NOT NULL, decode TEXT NOT NULL
);
CREATE INDEX benchmarks_key ON benchmarks (hardware, model, deployment, at);
CREATE TABLE usage (
	user TEXT PRIMARY KEY, usage REAL NOT NULL, at INTEGER NOT NULL, total REAL NOT NULL
);
CREATE TABLE workers (
	id TEXT PRIMARY KEY, model TEXT NOT NULL, deployment TEXT NOT NULL,
	secret_hash BLOB NOT NULL, job_id TEXT NOT NULL, endpoints TEXT NOT NULL,
	submitted_at INTEGER NOT NULL
);`, `
DROP TABLE usage;
CREATE TABLE usage (
	model TEXT NOT NULL, user TEXT NOT NULL, usage REAL NOT NULL, at INTEGER NOT NULL, total REAL NOT NULL,
	PRIMARY KEY (model, user)
);`, `
CREATE TABLE usage_history (
	model TEXT NOT NULL, user TEXT NOT NULL, at INTEGER NOT NULL, total REAL NOT NULL,
	PRIMARY KEY (model, user, at)
);`, `
ALTER TABLE usage ADD COLUMN prompt_tokens INTEGER NOT NULL DEFAULT 0;
ALTER TABLE usage ADD COLUMN cached_tokens INTEGER NOT NULL DEFAULT 0;
ALTER TABLE usage ADD COLUMN output_tokens INTEGER NOT NULL DEFAULT 0;
ALTER TABLE usage_history ADD COLUMN prompt_tokens INTEGER NOT NULL DEFAULT 0;
ALTER TABLE usage_history ADD COLUMN cached_tokens INTEGER NOT NULL DEFAULT 0;
ALTER TABLE usage_history ADD COLUMN output_tokens INTEGER NOT NULL DEFAULT 0;`, `
-- Startup times recorded before this counted the whole run of a worker that
-- reconnected after the router restarted; they are measured again.
ALTER TABLE profiles ADD COLUMN startup_measured INTEGER NOT NULL DEFAULT 0;`, `
CREATE TABLE api_tokens (
	id TEXT PRIMARY KEY, hash BLOB NOT NULL UNIQUE, kind TEXT NOT NULL, user TEXT NOT NULL, gateway TEXT NOT NULL,
	note TEXT NOT NULL, models TEXT NOT NULL, warm TEXT NOT NULL, created_by TEXT NOT NULL, created_at INTEGER NOT NULL,
	expires_at INTEGER NOT NULL, last_used INTEGER NOT NULL, revoked_by TEXT NOT NULL, revoked_at INTEGER NOT NULL
);`,
}

// Open opens or creates the database.
func Open(ctx context.Context, file string) (*Store, error) {
	dsn := "file:" + (&url.URL{Path: file}).EscapedPath() +
		"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	s := &Store{db: db}
	if err := s.migrate(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	return s, nil
}

func (s *Store) migrate(ctx context.Context) error {
	var v int
	if err := s.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&v); err != nil {
		return err
	}
	if v > len(migrations) {
		return fmt.Errorf("schema version %d is newer than this program knows (%d)", v, len(migrations))
	}
	for ; v < len(migrations); v++ {
		err := s.tx(ctx, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, migrations[v]); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", v+1))
			return err
		})
		if err != nil {
			return fmt.Errorf("migration %d: %w", v+1, err)
		}
	}
	return nil
}

func (s *Store) tx(ctx context.Context, f func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := f(tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

// SaveProfiles writes profiles and their decode curves.
func (s *Store) SaveProfiles(ctx context.Context, ps []perf.Profile) error {
	if len(ps) == 0 {
		return nil
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		for _, p := range ps {
			_, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO profiles (hardware, model, deployment, prefill_tps, startup_seconds, slots,
				benchmarked_at, first_at, samples, startup_measured) VALUES (?,?,?,?,?,?,?,?,?,?)`,
				p.Hardware, p.Model, p.Deployment, p.PrefillTPS, p.StartupSeconds, p.Slots,
				p.BenchmarkedAt.UnixMilli(), p.FirstAt.UnixMilli(), p.Samples, p.StartupMeasured)
			if err != nil {
				return err
			}
			_, err = tx.ExecContext(ctx, `DELETE FROM decode_points WHERE hardware=? AND model=? AND deployment=?`,
				p.Hardware, p.Model, p.Deployment)
			if err != nil {
				return err
			}
			for n, r := range p.Decode {
				_, err = tx.ExecContext(ctx, `INSERT INTO decode_points VALUES (?,?,?,?,?)`,
					p.Hardware, p.Model, p.Deployment, n, r)
				if err != nil {
					return err
				}
			}
		}
		return nil
	})
}

// Profiles returns every saved profile.
func (s *Store) Profiles(ctx context.Context) ([]perf.Profile, error) {
	byKey := map[perf.Key]*perf.Profile{}
	err := s.each(ctx, `SELECT hardware, model, deployment, prefill_tps, startup_seconds, slots, benchmarked_at, first_at, samples, startup_measured FROM profiles`,
		func(r *sql.Rows) error {
			p := &perf.Profile{Decode: map[int]float64{}}
			var at, first int64
			if err := r.Scan(&p.Hardware, &p.Model, &p.Deployment, &p.PrefillTPS, &p.StartupSeconds, &p.Slots, &at, &first, &p.Samples, &p.StartupMeasured); err != nil {
				return err
			}
			p.BenchmarkedAt, p.FirstAt = time.UnixMilli(at), time.UnixMilli(first)
			byKey[p.Key] = p
			return nil
		})
	if err != nil {
		return nil, err
	}
	err = s.each(ctx, `SELECT hardware, model, deployment, concurrency, tps_per_request FROM decode_points`,
		func(r *sql.Rows) error {
			var k perf.Key
			var n int
			var v float64
			if err := r.Scan(&k.Hardware, &k.Model, &k.Deployment, &n, &v); err != nil {
				return err
			}
			if p := byKey[k]; p != nil {
				p.Decode[n] = v
			}
			return nil
		})
	out := make([]perf.Profile, 0, len(byKey))
	for _, p := range byKey {
		out = append(out, *p)
	}
	return out, err
}

func (s *Store) each(ctx context.Context, q string, f func(*sql.Rows) error) error {
	rows, err := s.db.QueryContext(ctx, q)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		if err := f(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}

// Benchmark is one benchmark of one worker.
type Benchmark struct {
	At      time.Time
	Worker  string
	Machine string
	perf.Key
	PrefillTPS float64
	Decode     map[int]float64
}

// AddBenchmark appends to the benchmark history.
func (s *Store) AddBenchmark(ctx context.Context, b Benchmark) error {
	dec, err := json.Marshal(b.Decode)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO benchmarks (at, worker, machine, hardware, model, deployment, prefill_tps, decode)
		VALUES (?,?,?,?,?,?,?,?)`,
		b.At.UnixMilli(), b.Worker, b.Machine, b.Hardware, b.Model, b.Deployment, b.PrefillTPS, string(dec))
	return err
}

// SaveUsage replaces the saved fairshare accounts.
func (s *Store) SaveUsage(ctx context.Context, es []fairshare.Entry) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM usage`); err != nil {
			return err
		}
		for _, e := range es {
			if _, err := tx.ExecContext(ctx, `INSERT INTO usage (model, user, usage, at, total, prompt_tokens, cached_tokens, output_tokens)
				VALUES (?,?,?,?,?,?,?,?)`, e.Model, e.User, e.Usage, e.At.UnixMilli(), e.Total, e.Prompt, e.Cached, e.Output); err != nil {
				return err
			}
		}
		return nil
	})
}

// Usage returns the saved fairshare accounts.
func (s *Store) Usage(ctx context.Context) ([]fairshare.Entry, error) {
	var out []fairshare.Entry
	err := s.each(ctx, `SELECT model, user, usage, at, total, prompt_tokens, cached_tokens, output_tokens FROM usage`, func(r *sql.Rows) error {
		var e fairshare.Entry
		var at int64
		if err := r.Scan(&e.Model, &e.User, &e.Usage, &at, &e.Total, &e.Prompt, &e.Cached, &e.Output); err != nil {
			return err
		}
		e.At = time.UnixMilli(at)
		out = append(out, e)
		return nil
	})
	return out, err
}

// Worker is a job the router submitted.
type Worker struct {
	ID         string
	Model      string
	Deployment string
	// SecretHash is the SHA-256 of the secret the worker presents.
	SecretHash []byte
	JobID      string
	// Endpoints is where the job was told to find the router.
	Endpoints   string
	SubmittedAt time.Time
}

// PutWorker records a worker.
func (s *Store) PutWorker(ctx context.Context, w Worker) error {
	_, err := s.db.ExecContext(ctx, `INSERT OR REPLACE INTO workers VALUES (?,?,?,?,?,?,?)`,
		w.ID, w.Model, w.Deployment, w.SecretHash, w.JobID, w.Endpoints, w.SubmittedAt.UnixMilli())
	return err
}

// DeleteWorker forgets a worker.
func (s *Store) DeleteWorker(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM workers WHERE id=?`, id)
	return err
}

// Workers returns every recorded worker.
func (s *Store) Workers(ctx context.Context) ([]Worker, error) {
	var out []Worker
	err := s.each(ctx, `SELECT id, model, deployment, secret_hash, job_id, endpoints, submitted_at FROM workers`, func(r *sql.Rows) error {
		var w Worker
		var at int64
		if err := r.Scan(&w.ID, &w.Model, &w.Deployment, &w.SecretHash, &w.JobID, &w.Endpoints, &at); err != nil {
			return err
		}
		w.SubmittedAt = time.UnixMilli(at)
		out = append(out, w)
		return nil
	})
	return out, err
}

// UsageKey names one user of one model.
type UsageKey struct{ Model, User string }

// Totals is what one user has used of one model since the account began.
type Totals struct {
	GPUSeconds float64
	fairshare.Tokens
}

// recording is a record with no user, kept so that the history shows when
// recording began even if nobody had used anything then.
var recording = UsageKey{}

// RecordUsage adds the users' total GPU-seconds and tokens to the usage
// history, for those whose totals differ from the last ones recorded. Records are kept that tell
// the totals at any time in the last keep.
func (s *Store) RecordUsage(ctx context.Context, es []fairshare.Entry, now time.Time, keep time.Duration) error {
	last, err := s.usageAt(ctx, now)
	if err != nil {
		return err
	}
	if _, ok := last[recording]; !ok {
		es = append(es, fairshare.Entry{})
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		for _, e := range es {
			if v, ok := last[UsageKey{e.Model, e.User}]; ok && v == (Totals{e.Total, e.Tokens}) {
				continue
			}
			if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO usage_history (model, user, at, total, prompt_tokens, cached_tokens, output_tokens)
				VALUES (?,?,?,?,?,?,?)`, e.Model, e.User, now.UnixMilli(), e.Total, e.Prompt, e.Cached, e.Output); err != nil {
				return err
			}
		}
		// The latest record before the cutoff is the total at the cutoff.
		_, err := tx.ExecContext(ctx, `DELETE FROM usage_history AS h WHERE at < (
			SELECT max(at) FROM usage_history WHERE model = h.model AND user = h.user AND at <= ?)`, now.Add(-keep).UnixMilli())
		return err
	})
}

// UsageAt returns each user's totals as last recorded at or before t.
func (s *Store) UsageAt(ctx context.Context, t time.Time) (map[UsageKey]Totals, error) {
	out, err := s.usageAt(ctx, t)
	delete(out, recording)
	return out, err
}

func (s *Store) usageAt(ctx context.Context, t time.Time) (map[UsageKey]Totals, error) {
	out := map[UsageKey]Totals{}
	rows, err := s.db.QueryContext(ctx, `SELECT model, user, total, prompt_tokens, cached_tokens, output_tokens FROM usage_history AS h WHERE at = (
		SELECT max(at) FROM usage_history WHERE model = h.model AND user = h.user AND at <= ?)`, t.UnixMilli())
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var k UsageKey
		var v Totals
		if err := rows.Scan(&k.Model, &k.User, &v.GPUSeconds, &v.Prompt, &v.Cached, &v.Output); err != nil {
			return nil, err
		}
		out[k] = v
	}
	return out, rows.Err()
}

// UsageSince returns when the usage history begins, or the zero time if
// nothing has been recorded.
func (s *Store) UsageSince(ctx context.Context) (time.Time, error) {
	var at sql.NullInt64
	if err := s.db.QueryRowContext(ctx, `SELECT min(at) FROM usage_history`).Scan(&at); err != nil || !at.Valid {
		return time.Time{}, err
	}
	return time.UnixMilli(at.Int64), nil
}

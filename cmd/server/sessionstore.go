package main

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"fmt"
)

type sessionRow struct {
	ID         string
	Name       string
	JID        string
	EverPaired bool
}

type sessionStore struct{ db *sql.DB }

func newSessionStore(ctx context.Context, db *sql.DB) (*sessionStore, error) {
	_, err := db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS sessions (
		id   TEXT PRIMARY KEY,
		name TEXT NOT NULL,
		jid  TEXT
	)`)
	if err != nil {
		return nil, err
	}

	// Idempotent migration: add ever_paired column if missing, then backfill
	// from existing jid values.
	hasEverPaired, err := columnExists(ctx, db, "sessions", "ever_paired")
	if err != nil {
		return nil, err
	}
	if !hasEverPaired {
		if _, err := db.ExecContext(ctx, `ALTER TABLE sessions ADD COLUMN ever_paired INTEGER NOT NULL DEFAULT 0`); err != nil {
			return nil, err
		}
	}
	if _, err := db.ExecContext(ctx, `UPDATE sessions SET ever_paired = 1 WHERE jid IS NOT NULL AND jid != '' AND ever_paired = 0`); err != nil {
		return nil, err
	}
	return &sessionStore{db: db}, nil
}

// columnQueryer is satisfied by *sql.DB, *sql.Conn and *sql.Tx. The API-key
// migration reserves a single connection (the pool may be capped at one), so
// its PRAGMA check must run on that very connection, not on the *sql.DB.
type columnQueryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// allowedColumnPRAGMA whitelists (table, column) pairs and maps each to a
// literal PRAGMA statement. Identifiers are never interpolated from caller
// input: an unknown pair is rejected before any SQL reaches SQLite. Unknown
// pairs keep the historical (false, nil) result rather than erroring.
var allowedColumnPRAGMA = map[string]map[string]string{
	"sessions": {
		"ever_paired": `PRAGMA table_info(sessions)`,
	},
	"api_keys": {
		"session_id": `PRAGMA table_info(api_keys)`,
	},
}

func columnExists(ctx context.Context, q columnQueryer, table, column string) (bool, error) {
	pragma, ok := allowedColumnPRAGMA[table][column]
	if !ok {
		return false, nil
	}
	rows, err := q.QueryContext(ctx, pragma)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var cid int
		var name, ctype string
		var notnull, pk int
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			return false, err
		}
		if name == column {
			return true, nil
		}
	}
	return false, rows.Err()
}

// sessionIDRand is the entropy source for newSessionID. It is a variable so
// tests can inject a failing reader; production always uses crypto/rand.
var sessionIDRand = rand.Read

// newSessionID returns 16 random bytes as hex. A failed read must never be
// swallowed: returning the zero-filled buffer would hand out a predictable,
// colliding identifier for sessions, API keys, webhooks and calls.
func newSessionID() (string, error) {
	b := make([]byte, 16)
	if _, err := sessionIDRand(b); err != nil {
		return "", fmt.Errorf("newSessionID: random source: %w", err)
	}
	return hex.EncodeToString(b), nil
}

func (s *sessionStore) list(ctx context.Context) ([]sessionRow, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, name, COALESCE(jid, ''), COALESCE(ever_paired, 0) FROM sessions ORDER BY rowid`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []sessionRow
	for rows.Next() {
		var r sessionRow
		var v int
		if err := rows.Scan(&r.ID, &r.Name, &r.JID, &v); err != nil {
			return nil, err
		}
		r.EverPaired = (v != 0)
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *sessionStore) insert(ctx context.Context, id, name string) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO sessions (id, name, jid) VALUES (?, ?, NULL)`, id, name)
	return err
}

func (s *sessionStore) setJID(ctx context.Context, id, jid string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE sessions SET jid = ?, ever_paired = CASE WHEN ? != '' THEN 1 ELSE ever_paired END WHERE id = ?`, jid, jid, id)
	return err
}

func (s *sessionStore) delete(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE id = ?`, id)
	return err
}

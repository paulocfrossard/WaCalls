package main

import (
	"context"
	"database/sql"
	"io"
	"log/slog"
	"path/filepath"
	"testing"
	"time"
)

func migrationTestLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func migrationTestDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := openDB(filepath.Join(t.TempDir(), "session_migration.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func migrationTestUser(t *testing.T, ctx context.Context, db *sql.DB, id, username string) {
	t.Helper()
	st, err := newAuthStore(ctx, db, migrationTestLogger())
	if err != nil {
		t.Fatalf("new auth store: %v", err)
	}
	created, err := st.insertUserIfAbsent(ctx, id, username, []byte("pw"), "admin", time.Now().UnixMilli())
	if err != nil || !created {
		t.Fatalf("seed user: created=%v err=%v", created, err)
	}
}

func assertSessionColumn(t *testing.T, ctx context.Context, db *sql.DB) {
	t.Helper()
	ok, err := columnExists(ctx, db, "api_keys", "session_id")
	if err != nil || !ok {
		t.Fatalf("columnExists(api_keys, session_id) = %v, %v; want true, nil", ok, err)
	}
	var n int
	if err := db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM pragma_table_info('api_keys') WHERE name = 'session_id'`).Scan(&n); err != nil {
		t.Fatalf("count session_id columns: %v", err)
	}
	if n != 1 {
		t.Fatalf("session_id column count = %d, want 1", n)
	}
	var idx int
	if err := db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name = 'idx_api_keys_session'`).Scan(&idx); err != nil {
		t.Fatalf("count idx_api_keys_session: %v", err)
	}
	if idx != 1 {
		t.Fatalf("idx_api_keys_session count = %d, want 1", idx)
	}
}

// TestSessionMigrationIdempotent opens the same file repeatedly (same handle
// and a second handle) and checks that the column, its index and the migration
// itself do not double-apply.
func TestSessionMigrationIdempotent(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "session_migration_idempotent.db")

	boots := []struct {
		name   string
		reopen bool
		repeat int
	}{
		{name: "same handle twice", repeat: 2},
		{name: "second handle on same file", reopen: true, repeat: 1},
	}
	for _, tc := range boots {
		t.Run(tc.name, func(t *testing.T) {
			db, err := openDB(dbPath)
			if err != nil {
				t.Fatalf("open db: %v", err)
			}
			defer db.Close()
			if !tc.reopen {
				// A single pool may still be asked to boot twice (e.g. tests or
				// a reconfigured server): both passes must be harmless.
				for i := 0; i < tc.repeat; i++ {
					if _, err := newAuthStore(ctx, db, migrationTestLogger()); err != nil {
						t.Fatalf("boot %d: %v", i+1, err)
					}
				}
			} else if _, err := newAuthStore(ctx, db, migrationTestLogger()); err != nil {
				t.Fatalf("reopened boot: %v", err)
			}
			assertSessionColumn(t, ctx, db)
		})
	}
}

// TestSessionMigrationLegacyRows builds a pre-migration api_keys table with
// rows written by the old schema, then checks they stay valid and unscoped.
func TestSessionMigrationLegacyRows(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "session_migration_legacy.db")

	legacy, err := sql.Open("sqlite", "file:"+dbPath)
	if err != nil {
		t.Fatalf("open legacy db: %v", err)
	}
	ddl := []string{
		`CREATE TABLE users (
			id TEXT PRIMARY KEY, username TEXT NOT NULL UNIQUE,
			password_hash TEXT NOT NULL, role TEXT NOT NULL DEFAULT 'operator',
			created_at INTEGER NOT NULL, last_login INTEGER)`,
		// Deliberately the OLD schema: no session_id column.
		`CREATE TABLE api_keys (
			id TEXT PRIMARY KEY,
			user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			name TEXT NOT NULL, key_hash TEXT NOT NULL, key_prefix TEXT NOT NULL,
			created_at INTEGER NOT NULL, last_used INTEGER,
			revoked INTEGER NOT NULL DEFAULT 0)`,
	}
	for _, stmt := range ddl {
		if _, err := legacy.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("legacy ddl: %v", err)
		}
	}
	if _, err := legacy.ExecContext(ctx,
		`INSERT INTO users (id, username, password_hash, role, created_at) VALUES (?, ?, ?, ?, ?)`,
		"u-legacy", "legacy", "hash", "admin", time.Now().UnixMilli()); err != nil {
		t.Fatalf("legacy user: %v", err)
	}

	legacyKeys := []struct {
		id, hash, prefix string
	}{
		{id: "k-1", hash: "hash-1", prefix: "wc_aaaa"},
		{id: "k-2", hash: "hash-2", prefix: "wc_bbbb"},
	}
	for _, k := range legacyKeys {
		if _, err := legacy.ExecContext(ctx,
			`INSERT INTO api_keys (id, user_id, name, key_hash, key_prefix, created_at) VALUES (?, ?, ?, ?, ?, ?)`,
			k.id, "u-legacy", "legacy-key", k.hash, k.prefix, time.Now().UnixMilli()); err != nil {
			t.Fatalf("legacy key %s: %v", k.id, err)
		}
	}
	if err := legacy.Close(); err != nil {
		t.Fatalf("close legacy db: %v", err)
	}

	db, err := openDB(dbPath)
	if err != nil {
		t.Fatalf("reopen db: %v", err)
	}
	defer db.Close()
	st, err := newAuthStore(ctx, db, migrationTestLogger())
	if err != nil {
		t.Fatalf("migrate legacy db: %v", err)
	}
	assertSessionColumn(t, ctx, db)

	for _, k := range legacyKeys {
		t.Run(k.id, func(t *testing.T) {
			var stored sql.NullString
			if err := db.QueryRowContext(ctx, `SELECT session_id FROM api_keys WHERE id = ?`, k.id).Scan(&stored); err != nil {
				t.Fatalf("read session_id: %v", err)
			}
			if stored.Valid {
				t.Fatalf("legacy key session_id = %q, want NULL", stored.String)
			}
			_, _, _, _, _, _, revoked, scope, err := st.getApiKeyAuthByHash(ctx, k.hash)
			if err != nil {
				t.Fatalf("legacy key no longer authenticates: %v", err)
			}
			if revoked || scope.Valid {
				t.Fatalf("legacy key auth: revoked=%v scope=%+v; want false/NULL", revoked, scope)
			}
		})
	}
}

// TestSessionMigrationOldImageCompatibility simulates an older binary that
// knows only the pre-migration column set: its SELECT and INSERT must keep
// working, and an omitted session_id must stay NULL (global key).
func TestSessionMigrationOldImageCompatibility(t *testing.T) {
	ctx := context.Background()
	db := migrationTestDB(t)
	if _, err := newAuthStore(ctx, db, migrationTestLogger()); err != nil {
		t.Fatalf("new auth store: %v", err)
	}
	migrationTestUser(t, ctx, db, "u-old", "old-image")

	const oldColumns = `id, user_id, name, key_hash, key_prefix, created_at, last_used, revoked`
	steps := []struct {
		name string
		run  func(t *testing.T)
	}{
		{"old select", func(t *testing.T) {
			rows, err := db.QueryContext(ctx, `SELECT `+oldColumns+` FROM api_keys`)
			if err != nil {
				t.Fatalf("old-column SELECT failed: %v", err)
			}
			defer rows.Close()
			for rows.Next() {
				var id, userID, name, hash, prefix string
				var createdAt int64
				var lastUsed sql.NullInt64
				var revoked int
				if err := rows.Scan(&id, &userID, &name, &hash, &prefix, &createdAt, &lastUsed, &revoked); err != nil {
					t.Fatalf("scan old columns: %v", err)
				}
			}
			if err := rows.Err(); err != nil {
				t.Fatalf("rows: %v", err)
			}
		}},
		{"old insert", func(t *testing.T) {
			if _, err := db.ExecContext(ctx,
				`INSERT INTO api_keys (`+oldColumns+`)
				 VALUES (?, ?, ?, ?, ?, ?, NULL, 0)`,
				"k-old", "u-old", "old-image-key", "hash-old", "wc_cccc", time.Now().UnixMilli()); err != nil {
				t.Fatalf("old-column INSERT failed: %v", err)
			}
			var stored sql.NullString
			if err := db.QueryRowContext(ctx, `SELECT session_id FROM api_keys WHERE id = ?`, "k-old").Scan(&stored); err != nil {
				t.Fatalf("read session_id: %v", err)
			}
			if stored.Valid {
				t.Fatalf("old insert session_id = %q, want NULL", stored.String)
			}
		}},
	}
	for _, tc := range steps {
		t.Run(tc.name, tc.run)
	}
}

// TestInsertApiKeySessionScope pins insertApiKey's *string contract: nil writes
// NULL (a global legacy key), non-nil writes the given session id.
func TestInsertApiKeySessionScope(t *testing.T) {
	scoped := "sess-scoped-123"
	cases := []struct {
		name      string
		sessionID *string
		want      sql.NullString
	}{
		{name: "nil writes NULL", sessionID: nil, want: sql.NullString{}},
		{name: "non-nil writes value", sessionID: &scoped, want: sql.NullString{String: scoped, Valid: true}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			db := migrationTestDB(t)
			st, err := newAuthStore(ctx, db, migrationTestLogger())
			if err != nil {
				t.Fatalf("new auth store: %v", err)
			}
			migrationTestUser(t, ctx, db, "u-scope", "scope-user")

			id := mustSessionID(t)
			raw, err := newApiKey()
			if err != nil {
				t.Fatalf("new api key: %v", err)
			}
			if err := st.insertApiKey(ctx, id, "u-scope", "key", sha256Hex(raw), raw[:apiKeyPrefixLen], time.Now().UnixMilli(), tc.sessionID); err != nil {
				t.Fatalf("insertApiKey: %v", err)
			}
			var got sql.NullString
			if err := db.QueryRowContext(ctx, `SELECT session_id FROM api_keys WHERE id = ?`, id).Scan(&got); err != nil {
				t.Fatalf("read session_id: %v", err)
			}
			if got != tc.want {
				t.Fatalf("stored session_id = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// TestGetApiKeyAuthByHashSessionScope checks that the key's scope reaches the
// new authInfo.keySessionID, while authInfo.sessionID (SSE revocation) stays
// untouched.
func TestGetApiKeyAuthByHashSessionScope(t *testing.T) {
	scoped := "sess-auth-456"
	cases := []struct {
		name      string
		sessionID *string
		want      sql.NullString
	}{
		{name: "global legacy key", sessionID: nil, want: sql.NullString{}},
		{name: "session-scoped key", sessionID: &scoped, want: sql.NullString{String: scoped, Valid: true}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			db := migrationTestDB(t)
			st, err := newAuthStore(ctx, db, migrationTestLogger())
			if err != nil {
				t.Fatalf("new auth store: %v", err)
			}
			migrationTestUser(t, ctx, db, "u-auth", "auth-user")

			raw, err := newApiKey()
			if err != nil {
				t.Fatalf("new api key: %v", err)
			}
			hash := sha256Hex(raw)
			if err := st.insertApiKey(ctx, mustSessionID(t), "u-auth", "key", hash, raw[:apiKeyPrefixLen], time.Now().UnixMilli(), tc.sessionID); err != nil {
				t.Fatalf("insertApiKey: %v", err)
			}

			_, _, _, _, _, _, revoked, got, err := st.getApiKeyAuthByHash(ctx, hash)
			if err != nil || revoked {
				t.Fatalf("getApiKeyAuthByHash: revoked=%v err=%v", revoked, err)
			}
			if got != tc.want {
				t.Fatalf("getApiKeyAuthByHash keySessionID = %+v, want %+v", got, tc.want)
			}

			s := &server{auth: st, log: migrationTestLogger()}
			info, ok, err := s.apiKeyAuthenticate(ctx, raw)
			if err != nil || !ok {
				t.Fatalf("apiKeyAuthenticate: ok=%v err=%v", ok, err)
			}
			if info.keySessionID != tc.want {
				t.Fatalf("authInfo.keySessionID = %+v, want %+v", info.keySessionID, tc.want)
			}
			if info.sessionID != "" {
				t.Fatalf("authInfo.sessionID = %q, want empty (SSE revocation field must not be reused)", info.sessionID)
			}
			if info.method != "api_key" {
				t.Fatalf("authInfo.method = %q, want api_key", info.method)
			}
		})
	}
}

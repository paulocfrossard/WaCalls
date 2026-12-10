package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"time"
	"unicode/utf8"

	"golang.org/x/crypto/bcrypt"
)

const (
	// auditRetention is exactly 30 days: rows older than this are purged by
	// the startup sweep and the periodic runAuditRetention ticker. Keep this
	// explicit — docs/security.md documents the same 30-day window.
	auditRetention = 30 * 24 * time.Hour // 30 days
	// auditPruneInterval is how often the retention sweep re-runs after the
	// startup pass.
	auditPruneInterval = 6 * time.Hour
	// Column caps applied before insert so a hostile client cannot grow the
	// audit table without bound (audit DoS).
	auditIPMax        = 64
	auditUserAgentMax = 512
	auditDetailMax    = 1024
	auditResourceMax  = 256
	// bcryptCost is the work factor used for password hashes. 12 exceeds
	// bcrypt.DefaultCost (10) at a cost that stays acceptable for interactive
	// logins.
	bcryptCost = 12
)

type authStore struct{ db *sql.DB }

func newAuthStore(ctx context.Context, db *sql.DB, log *slog.Logger) (*authStore, error) {
	if db == nil {
		return nil, errors.New("nil db")
	}
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS users (
			id            TEXT PRIMARY KEY,
			username      TEXT NOT NULL UNIQUE,
			password_hash TEXT NOT NULL,
			role          TEXT NOT NULL DEFAULT 'operator',
			created_at    INTEGER NOT NULL,
			last_login    INTEGER
		)`,
		`CREATE TABLE IF NOT EXISTS api_keys (
			id         TEXT PRIMARY KEY,
			user_id    TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			name       TEXT NOT NULL,
			key_hash   TEXT NOT NULL,
			key_prefix TEXT NOT NULL,
			created_at INTEGER NOT NULL,
			last_used  INTEGER,
			revoked    INTEGER NOT NULL DEFAULT 0
		)`,
		`CREATE TABLE IF NOT EXISTS sessions_auth (
			id         TEXT PRIMARY KEY,
			user_id    TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
			token_hash TEXT NOT NULL,
			created_at INTEGER NOT NULL,
			expires_at INTEGER NOT NULL,
			revoked    INTEGER NOT NULL DEFAULT 0
		)`,
		`CREATE TABLE IF NOT EXISTS audit_log (
			id         INTEGER PRIMARY KEY AUTOINCREMENT,
			ts         INTEGER NOT NULL,
			actor      TEXT NOT NULL,
			action     TEXT NOT NULL,
			resource   TEXT,
			ip         TEXT,
			user_agent TEXT,
			detail     TEXT
		)`,
		`CREATE INDEX IF NOT EXISTS idx_audit_ts ON audit_log(ts)`,
		`CREATE INDEX IF NOT EXISTS idx_audit_actor ON audit_log(actor)`,
		// Supports the session purge predicate (expires_at / revoked sweeps).
		`CREATE INDEX IF NOT EXISTS idx_sessions_expires ON sessions_auth(expires_at)`,
	}
	for _, stmt := range stmts {
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			return nil, fmt.Errorf("authstore: newAuthStore: %w", err)
		}
	}
	// Session-scoped API keys. A failed migration is a hard startup failure:
	// this binary must never serve traffic against a schema it cannot read.
	if err := migrateAPIKeySessionID(ctx, db); err != nil {
		return nil, fmt.Errorf("authstore: newAuthStore: %w", err)
	}
	// Unique indexes can fail on legacy databases that already contain
	// duplicates. That is loud but not fatal: authentication still works
	// without the index, and aborting startup would brick an upgrade.
	uniqueIndexes := []string{
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_sessions_token_hash ON sessions_auth(token_hash)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_api_keys_key_hash ON api_keys(key_hash)`,
	}
	for _, stmt := range uniqueIndexes {
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			if log != nil {
				log.Error("authstore: unique index creation failed; continuing without it", "err", err)
			}
		}
	}
	return &authStore{db: db}, nil
}

// migrateAPIKeySessionID adds api_keys.session_id and its partial index inside
// ONE BEGIN IMMEDIATE transaction. The write lock makes concurrent boots
// serialize: the winner adds the column, the losers then see it via PRAGMA and
// skip the ALTER. Both statements are idempotent, and any failure is returned
// (never logged-and-ignored) so startup fails explicitly.
//
// The PRAGMA check must use the reserved connection: openDB caps the pool at a
// single connection, so calling columnExists with db here would block forever.
func migrateAPIKeySessionID(ctx context.Context, db *sql.DB) error {
	conn, err := db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("authstore: migrate api_keys.session_id: reserve connection: %w", err)
	}
	defer conn.Close()

	if _, err := conn.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
		return fmt.Errorf("authstore: migrate api_keys.session_id: begin immediate: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			// Fresh context: the caller's ctx may already be canceled.
			_, _ = conn.ExecContext(context.Background(), `ROLLBACK`)
		}
	}()

	hasSessionID, err := columnExists(ctx, conn, "api_keys", "session_id")
	if err != nil {
		return fmt.Errorf("authstore: migrate api_keys.session_id: inspect: %w", err)
	}
	if !hasSessionID {
		if _, err := conn.ExecContext(ctx, `ALTER TABLE api_keys ADD COLUMN session_id TEXT`); err != nil {
			return fmt.Errorf("authstore: migrate api_keys.session_id: alter: %w", err)
		}
	}
	if _, err := conn.ExecContext(ctx,
		`CREATE INDEX IF NOT EXISTS idx_api_keys_session ON api_keys(session_id) WHERE session_id IS NOT NULL`); err != nil {
		return fmt.Errorf("authstore: migrate api_keys.session_id: index: %w", err)
	}
	if _, err := conn.ExecContext(ctx, `COMMIT`); err != nil {
		return fmt.Errorf("authstore: migrate api_keys.session_id: commit: %w", err)
	}
	committed = true
	return nil
}

// insertUserIfAbsent hashes password with bcrypt and inserts the user unless
// the username is already taken, reporting whether a row was created.
//
// ON CONFLICT makes concurrent bootstraps converge instead of racing between a
// COUNT check and an INSERT.
func (s *authStore) insertUserIfAbsent(ctx context.Context, id, username string, password []byte, role string, createdAt int64) (bool, error) {
	hash, err := bcrypt.GenerateFromPassword(password, bcryptCost)
	if err != nil {
		return false, fmt.Errorf("authstore: insertUserIfAbsent: hash: %w", err)
	}
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO users (id, username, password_hash, role, created_at) VALUES (?, ?, ?, ?, ?)
		 ON CONFLICT(username) DO NOTHING`,
		id, username, string(hash), role, createdAt)
	if err != nil {
		return false, fmt.Errorf("authstore: insertUserIfAbsent: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("authstore: insertUserIfAbsent: rows: %w", err)
	}
	return n > 0, nil
}

func (s *authStore) getUserByUsername(ctx context.Context, username string) (id, passwordHash, role string, err error) {
	err = s.db.QueryRowContext(ctx,
		`SELECT id, password_hash, role FROM users WHERE username = ?`, username).
		Scan(&id, &passwordHash, &role)
	if err != nil {
		return id, passwordHash, role, fmt.Errorf("authstore: getUserByUsername: %w", err)
	}
	return id, passwordHash, role, nil
}

// apiKeyNameInScope reports whether name is already used by a key in the same
// scope. NULL (global/legacy) and each session id are distinct scopes, so the
// NULL branch must be compared with IS rather than "=".
//
// The check is deliberately explicit at creation time: the schema has no
// UNIQUE(name, session_id) index (legacy databases may already contain
// duplicates), and the caller maps a true result to 409.
func (s *authStore) apiKeyNameInScope(ctx context.Context, name string, scope sql.NullString) (bool, error) {
	var exists bool
	err := s.db.QueryRowContext(ctx,
		`SELECT EXISTS(SELECT 1 FROM api_keys
		  WHERE name = ? AND ((? IS NULL AND session_id IS NULL) OR session_id = ?))`,
		name, scope, scope).Scan(&exists)
	if err != nil {
		return false, fmt.Errorf("authstore: apiKeyNameInScope: %w", err)
	}
	return exists, nil
}

// deleteSessionAndRevokeKeys removes a session row and revokes every key
// scoped to it in ONE transaction. A failure rolls both back, so callers can
// report 500 while the session (and its keys) remain intact.
func (s *authStore) deleteSessionAndRevokeKeys(ctx context.Context, sessionID string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("authstore: deleteSessionAndRevokeKeys: begin: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	if _, err := tx.ExecContext(ctx,
		`UPDATE api_keys SET revoked = 1 WHERE session_id = ? AND revoked = 0`, sessionID); err != nil {
		return fmt.Errorf("authstore: deleteSessionAndRevokeKeys: revoke keys: %w", err)
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM sessions WHERE id = ?`, sessionID)
	if err != nil {
		return fmt.Errorf("authstore: deleteSessionAndRevokeKeys: delete session: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("authstore: deleteSessionAndRevokeKeys: rows: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("authstore: deleteSessionAndRevokeKeys: %w", sql.ErrNoRows)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("authstore: deleteSessionAndRevokeKeys: commit: %w", err)
	}
	committed = true
	return nil
}

// insertApiKey stores a key. A nil sessionID means a global (legacy) key and
// is stored as NULL; a non-nil value scopes the key to that session.
func (s *authStore) insertApiKey(ctx context.Context, id, userID, name, keyHash, keyPrefix string, createdAt int64, sessionID *string) error {
	var scope sql.NullString
	if sessionID != nil {
		scope = sql.NullString{String: *sessionID, Valid: true}
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO api_keys (id, user_id, name, key_hash, key_prefix, created_at, session_id) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		id, userID, name, keyHash, keyPrefix, createdAt, scope)
	if err != nil {
		return fmt.Errorf("authstore: insertApiKey: %w", err)
	}
	return nil
}

// apiKeyRecord is one row of the API-key listing (never includes the hash).
type apiKeyRecord struct {
	id        string
	name      string
	prefix    string
	createdAt int64
	lastUsed  sql.NullInt64
	revoked   bool
}

func (s *authStore) listApiKeys(ctx context.Context) ([]apiKeyRecord, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, name, key_prefix, created_at, last_used, revoked
		 FROM api_keys ORDER BY created_at DESC, id`)
	if err != nil {
		return nil, fmt.Errorf("authstore: listApiKeys: %w", err)
	}
	defer rows.Close()

	out := make([]apiKeyRecord, 0)
	for rows.Next() {
		var r apiKeyRecord
		var revokedInt int
		if err := rows.Scan(&r.id, &r.name, &r.prefix, &r.createdAt, &r.lastUsed, &revokedInt); err != nil {
			return nil, fmt.Errorf("authstore: listApiKeys: scan: %w", err)
		}
		r.revoked = revokedInt != 0
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("authstore: listApiKeys: rows: %w", err)
	}
	return out, nil
}

// revokeApiKey marks a key revoked. It returns sql.ErrNoRows when no such key
// exists.
func (s *authStore) revokeApiKey(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE api_keys SET revoked = 1 WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("authstore: revokeApiKey: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("authstore: revokeApiKey: rows: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("authstore: revokeApiKey: %w", sql.ErrNoRows)
	}
	return nil
}

// revokeApiKeysByUser revokes every live key owned by userID and reports how
// many rows changed.
func (s *authStore) revokeApiKeysByUser(ctx context.Context, userID string) (int64, error) {
	res, err := s.db.ExecContext(ctx,
		`UPDATE api_keys SET revoked = 1 WHERE user_id = ? AND revoked = 0`, userID)
	if err != nil {
		return 0, fmt.Errorf("authstore: revokeApiKeysByUser: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("authstore: revokeApiKeysByUser: rows: %w", err)
	}
	return n, nil
}

// touchApiKeyLastUsed stamps the last successful use of a key (unix millis).
func (s *authStore) touchApiKeyLastUsed(ctx context.Context, id string, ts int64) error {
	if _, err := s.db.ExecContext(ctx, `UPDATE api_keys SET last_used = ? WHERE id = ?`, ts, id); err != nil {
		return fmt.Errorf("authstore: touchApiKeyLastUsed: %w", err)
	}
	return nil
}

func (s *authStore) insertAudit(ctx context.Context, ts int64, actor, action, resource, ip, userAgent, detail string) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO audit_log (ts, actor, action, resource, ip, user_agent, detail) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		ts, truncateActor(actor), action,
		truncateBytes(resource, auditResourceMax), ip,
		truncateBytes(userAgent, auditUserAgentMax), truncateBytes(detail, auditDetailMax))
	if err != nil {
		return fmt.Errorf("authstore: insertAudit: %w", err)
	}
	return nil
}

// pruneAudit deletes audit rows older than the retention window. It is called
// once at startup; the caller treats failures as best-effort.
func (s *authStore) pruneAudit(ctx context.Context, cutoff int64) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM audit_log WHERE ts < ?`, cutoff); err != nil {
		return fmt.Errorf("authstore: pruneAudit: %w", err)
	}
	return nil
}

// truncateActor caps the audit actor at auditActorMax characters without
// splitting a multi-byte rune.
func truncateActor(actor string) string {
	r := []rune(actor)
	if len(r) <= auditActorMax {
		return actor
	}
	return string(r[:auditActorMax])
}

// truncateBytes caps s at max bytes without splitting a multi-byte rune.
func truncateBytes(s string, max int) string {
	if len(s) <= max {
		return s
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

func (s *authStore) getUserByID(ctx context.Context, id string) (username, role string, err error) {
	err = s.db.QueryRowContext(ctx,
		`SELECT username, role FROM users WHERE id = ?`, id).
		Scan(&username, &role)
	if err != nil {
		return username, role, fmt.Errorf("authstore: getUserByID: %w", err)
	}
	return username, role, nil
}

// countUsers counts real accounts, ignoring the synthetic "dev" principal that
// -auth-disabled creates. Otherwise a later boot with auth enabled would skip
// admin bootstrap and lock the operator out.
func (s *authStore) countUsers(ctx context.Context) (int, error) {
	var n int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM users WHERE id <> 'dev'`).Scan(&n); err != nil {
		return 0, fmt.Errorf("authstore: countUsers: %w", err)
	}
	return n, nil
}

// countAdmins counts accounts that can actually administer the server. A
// legacy operator row must not satisfy bootstrap: without an admin there is no
// one who can create one through the API.
func (s *authStore) countAdmins(ctx context.Context) (int, error) {
	var n int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM users WHERE role = 'admin' AND id <> 'dev'`).Scan(&n); err != nil {
		return 0, fmt.Errorf("authstore: countAdmins: %w", err)
	}
	return n, nil
}

// promoteToAdminWithPassword turns an existing non-admin account into an admin
// whose password comes from the bootstrap secret. It is used only when the
// database has zero admins and the configured admin username is already taken
// by a legacy operator; an existing admin's password is never overwritten.
func (s *authStore) promoteToAdminWithPassword(ctx context.Context, username string, password []byte) (bool, error) {
	hash, err := bcrypt.GenerateFromPassword(password, bcryptCost)
	if err != nil {
		return false, fmt.Errorf("authstore: promoteToAdminWithPassword: hash: %w", err)
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE users SET role = 'admin', password_hash = ? WHERE username = ? AND role <> 'admin'`,
		string(hash), username)
	if err != nil {
		return false, fmt.Errorf("authstore: promoteToAdminWithPassword: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("authstore: promoteToAdminWithPassword: rows: %w", err)
	}
	return n > 0, nil
}

func (s *authStore) insertSession(ctx context.Context, id, userID, tokenHash string, createdAt, expiresAt int64) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO sessions_auth (id, user_id, token_hash, created_at, expires_at) VALUES (?, ?, ?, ?, ?)`,
		id, userID, tokenHash, createdAt, expiresAt)
	if err != nil {
		return fmt.Errorf("authstore: insertSession: %w", err)
	}
	return nil
}

// getSessionByHash resolves a session token hash to its session and user role.
func (s *authStore) getSessionByHash(ctx context.Context, tokenHash string) (sessionID, userID, role string, expiresAt int64, revoked bool, err error) {
	var revokedInt int
	err = s.db.QueryRowContext(ctx,
		`SELECT s.id, s.user_id, u.role, s.expires_at, s.revoked
		 FROM sessions_auth s JOIN users u ON u.id = s.user_id
		 WHERE s.token_hash = ?`, tokenHash).
		Scan(&sessionID, &userID, &role, &expiresAt, &revokedInt)
	if err != nil {
		return sessionID, userID, role, expiresAt, false, fmt.Errorf("authstore: getSessionByHash: %w", err)
	}
	return sessionID, userID, role, expiresAt, revokedInt != 0, nil
}

func (s *authStore) revokeSession(ctx context.Context, sessionID string) error {
	if _, err := s.db.ExecContext(ctx,
		`UPDATE sessions_auth SET revoked = 1 WHERE id = ?`, sessionID); err != nil {
		return fmt.Errorf("authstore: revokeSession: %w", err)
	}
	return nil
}

// deleteExpiredSessions purges sessions that can no longer authenticate.
func (s *authStore) deleteExpiredSessions(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx,
		`DELETE FROM sessions_auth WHERE expires_at < ? OR revoked = 1`,
		time.Now().UnixMilli()); err != nil {
		return fmt.Errorf("authstore: deleteExpiredSessions: %w", err)
	}
	return nil
}

// ApiKey is the authentication-facing view of one api_keys row. It never
// carries key_hash: keyPrefix is the only key material safe for audit records.
type ApiKey struct {
	ID        string
	UserID    string
	Username  string
	Role      string
	KeyPrefix string
	LastUsed  sql.NullInt64
	Revoked   bool
	// SessionID is the scope stamped on the key at creation. NULL means a
	// global legacy key. It is NOT authInfo.sessionID, which drives SSE
	// revocation of session tokens.
	SessionID sql.NullString
}

// getApiKeyAuthByHash resolves an API key hash to its owning user, role and
// stored prefix. lastUsed is NULL until the key authenticates for the first
// time; callers use it to throttle the last_used write. keySessionID propagates
// the key's session scope (NULL for a global legacy key) to authInfo.
func (s *authStore) getApiKeyAuthByHash(ctx context.Context, keyHash string) (id, userID, username, role, keyPrefix string, lastUsed sql.NullInt64, revoked bool, keySessionID sql.NullString, err error) {
	var k ApiKey
	var revokedInt int
	err = s.db.QueryRowContext(ctx,
		`SELECT k.id, k.user_id, u.username, u.role, k.key_prefix, k.last_used, k.revoked, k.session_id
		 FROM api_keys k JOIN users u ON u.id = k.user_id
		 WHERE k.key_hash = ?`, keyHash).
		Scan(&k.ID, &k.UserID, &k.Username, &k.Role, &k.KeyPrefix, &k.LastUsed, &revokedInt, &k.SessionID)
	k.Revoked = revokedInt != 0
	if err != nil {
		return k.ID, k.UserID, k.Username, k.Role, k.KeyPrefix, k.LastUsed, false, k.SessionID, fmt.Errorf("authstore: getApiKeyAuthByHash: %w", err)
	}
	return k.ID, k.UserID, k.Username, k.Role, k.KeyPrefix, k.LastUsed, k.Revoked, k.SessionID, nil
}

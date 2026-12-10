package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/store/sqlstore"
	waLog "go.mau.fi/whatsmeow/util/log"
)

// This file covers B02: session-scoped API keys, their limiter and audit
// hygiene, the session scope guard on every session route, transactional key
// revocation on session deletion, and scope propagation through SSE tickets.
//
// Setup deliberately mints session cookies by inserting auth-session rows
// directly instead of logging in. Login performs a cost-12 bcrypt comparison
// per call, which would make the whole -race suite hit the 10m test timeout
// without adding any coverage to these scope tests.

func scopeTestLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func newScopeTestServer(t *testing.T) (*server, http.Handler) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	log := scopeTestLogger()

	// Build the same storage/broker/session wiring as newServer but skip its
	// two cost-12 bcrypt hashes (startup dummy + admin bootstrap): none of
	// these tests authenticate with a password. That keeps the -race suite
	// within Go's default 10m timeout.
	db, err := openDB(filepath.Join(t.TempDir(), "session_key_scope.db"))
	if err != nil {
		t.Fatalf("openDB: %v", err)
	}
	// These tests never connect to WhatsApp. NewDevice only needs the Store
	// handle, so the (slow) full sqlstore schema upgrade is unnecessary here.
	container := sqlstore.NewWithDB(db, "sqlite3", waLog.Noop)
	store, err := newSessionStore(ctx, db)
	if err != nil {
		t.Fatalf("newSessionStore: %v", err)
	}
	auth, err := newAuthStore(ctx, db, log)
	if err != nil {
		t.Fatalf("newAuthStore: %v", err)
	}
	audit := newAuditWriter(ctx, auth, log)
	broker := NewBroker()
	broker.authCheck = func(sessionID, keyID string) authVerdict {
		return revalidatePrincipalVerdict(auth, sessionID, keyID)
	}
	mgr := newSessionManager(ctx, container, broker, store, waLog.Noop, log, 0)
	mgr.deleteSessionTx = auth.deleteSessionAndRevokeKeys
	broker.SnapshotFn = mgr.snapshotEvents

	s := &server{
		broker:     broker,
		sessions:   mgr,
		auth:       auth,
		audit:      audit,
		log:        log,
		sessionTTL: time.Hour,
		adminUser:  "admin",
		sseTickets: make(map[string]*sseTicket),
	}
	// An admin row with an unusable password is enough: cookies are inserted
	// directly by scopeSessionCookie and keys by scopeSeedKey.
	adminID, err := newSessionID()
	if err != nil {
		t.Fatalf("admin id: %v", err)
	}
	if _, err := db.ExecContext(ctx,
		`INSERT INTO users (id, username, password_hash, role, created_at) VALUES (?, ?, ?, ?, ?)`,
		adminID, "admin", "not-a-login-password", "admin", time.Now().UnixMilli()); err != nil {
		t.Fatalf("seed admin: %v", err)
	}
	t.Cleanup(func() {
		audit.Close()
		_ = db.Close()
	})
	return s, s.routes()
}

func scopeTestSessions(t *testing.T, s *server, names ...string) []string {
	t.Helper()
	out := make([]string, 0, len(names))
	for _, name := range names {
		out = append(out, s.sessions.addUnconnected(t, name).id)
	}
	return out
}

// scopeSessionCookie inserts a valid auth session for userID and returns its
// cookie. The users row must already exist because getSessionByHash joins it.
func scopeSessionCookie(t *testing.T, s *server, userID string) *http.Cookie {
	t.Helper()
	token, err := newSessionToken()
	if err != nil {
		t.Fatalf("session token: %v", err)
	}
	id, err := newSessionID()
	if err != nil {
		t.Fatalf("session id: %v", err)
	}
	now := time.Now()
	if err := s.auth.insertSession(context.Background(), id, userID, sha256Hex(token),
		now.UnixMilli(), now.Add(time.Hour).UnixMilli()); err != nil {
		t.Fatalf("insert auth session: %v", err)
	}
	return &http.Cookie{Name: sessionCookieName, Value: token}
}

func scopeAdminCookie(t *testing.T, s *server) *http.Cookie {
	t.Helper()
	var id string
	if err := s.auth.db.QueryRowContext(context.Background(),
		`SELECT id FROM users WHERE username = 'admin'`).Scan(&id); err != nil {
		t.Fatalf("admin user lookup: %v", err)
	}
	return scopeSessionCookie(t, s, id)
}

// scopeSeedOperator inserts a non-admin user with an unusable password hash:
// these tests authenticate with cookies/keys, never with a password.
func scopeSeedOperator(t *testing.T, s *server, id, username string) {
	t.Helper()
	_, err := s.auth.db.ExecContext(context.Background(),
		`INSERT INTO users (id, username, password_hash, role, created_at) VALUES (?, ?, ?, ?, ?)`,
		id, username, "not-a-login-password", "operator", time.Now().UnixMilli())
	if err != nil {
		t.Fatalf("seed operator: %v", err)
	}
}

func scopeSeedKey(t *testing.T, s *server, userID, id, raw string, sid *string) {
	t.Helper()
	if err := s.auth.insertApiKey(context.Background(), id, userID, "seeded",
		sha256Hex(raw), raw[:apiKeyPrefixLen], time.Now().UnixMilli(), sid); err != nil {
		t.Fatalf("seed key: %v", err)
	}
}

func scopeCookieCred(c *http.Cookie) func(*http.Request) {
	return func(r *http.Request) { r.AddCookie(c) }
}

func scopeHeaderCred(header, value string) func(*http.Request) {
	return func(r *http.Request) { r.Header.Set(header, value) }
}

func scopeAPIKey(raw string) func(*http.Request) {
	return scopeHeaderCred("X-API-Key", raw)
}

func scopeBearer(raw string) func(*http.Request) {
	return scopeHeaderCred("Authorization", "Bearer "+raw)
}

func scopeRequest(t *testing.T, h http.Handler, method, path, body string, cred func(*http.Request)) *httptest.ResponseRecorder {
	t.Helper()
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, path, reader)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if cred != nil {
		cred(req)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func scopePostSessionKey(t *testing.T, h http.Handler, cookie *http.Cookie, sid, name string) *httptest.ResponseRecorder {
	t.Helper()
	body, err := json.Marshal(map[string]string{"name": name})
	if err != nil {
		t.Fatalf("marshal key body: %v", err)
	}
	return scopeRequest(t, h, http.MethodPost, "/api/sessions/"+sid+"/keys", string(body), scopeCookieCred(cookie))
}

// scopeAssertErrorBody pins the {"error":"..."} error contract for every
// failure status on the new surface.
func scopeAssertErrorBody(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	var body map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("error body is not JSON: %v (body=%q)", err, rec.Body.String())
	}
	if len(body) != 1 || body["error"] == "" {
		t.Fatalf("error body = %q, want exactly {\"error\":\"...\"}", rec.Body.String())
	}
}

func scopeCreatedKey(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode created key: %v (body=%s)", err, rec.Body.String())
	}
	return out
}

func TestSessionKeyCreateStatusAndContract(t *testing.T) {
	// One server and one credential set for the whole table: the cases are
	// read/write independent except for the single successful issuance.
	s, h := newScopeTestServer(t)
	sid := scopeTestSessions(t, s, "A")[0]
	admin := scopeAdminCookie(t, s)
	scopeSeedOperator(t, s, "op-user", "op-create")
	op := scopeSessionCookie(t, s, "op-user")

	cases := []struct {
		name, cred, body string
		sid              string
		status           int
	}{
		{name: "admin creates a scoped key", cred: "admin", sid: "live", body: `{"name":"ci"}`, status: http.StatusCreated},
		{name: "operator forbidden", cred: "operator", sid: "live", body: `{"name":"ci"}`, status: http.StatusForbidden},
		{name: "anonymous unauthorized", cred: "anon", sid: "live", body: `{"name":"ci"}`, status: http.StatusUnauthorized},
		{name: "unknown session", cred: "admin", sid: "missing", body: `{"name":"ci"}`, status: http.StatusNotFound},
		{name: "empty name", cred: "admin", sid: "live", body: `{"name":"   "}`, status: http.StatusBadRequest},
		{name: "malformed JSON", cred: "admin", sid: "live", body: `{`, status: http.StatusBadRequest},
		{name: "name too long", cred: "admin", sid: "live", body: fmt.Sprintf(`{"name":"%s"}`, strings.Repeat("x", apiKeyNameMax+1)), status: http.StatusBadRequest},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var cred func(*http.Request)
			switch tc.cred {
			case "admin":
				cred = scopeCookieCred(admin)
			case "operator":
				cred = scopeCookieCred(op)
			case "anon":
				// no credential
			}
			target := tc.sid
			if target == "live" {
				target = sid
			}
			rec := scopeRequest(t, h, http.MethodPost, "/api/sessions/"+target+"/keys", tc.body, cred)
			if rec.Code != tc.status {
				t.Fatalf("POST session key: got %d, want %d (body=%s)", rec.Code, tc.status, rec.Body.String())
			}
			if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
				t.Fatalf("Cache-Control = %q, want no-store", cc)
			}
			if tc.status != http.StatusCreated {
				scopeAssertErrorBody(t, rec)
				return
			}
			body := scopeCreatedKey(t, rec)
			for _, field := range []string{"id", "name", "key", "prefix", "createdAt"} {
				if body[field] == nil {
					t.Fatalf("created key response missing %q: %s", field, rec.Body.String())
				}
			}
			raw, _ := body["key"].(string)
			prefix, _ := body["prefix"].(string)
			if !strings.HasPrefix(raw, apiKeyPrefix) || !strings.HasPrefix(raw, prefix) || len(prefix) != apiKeyPrefixLen {
				t.Fatalf("raw/prefix mismatch: raw=%q prefix=%q", raw, prefix)
			}
			if body["name"] != "ci" {
				t.Fatalf("name = %v, want ci", body["name"])
			}
			var stored sql.NullString
			if err := s.auth.db.QueryRowContext(context.Background(),
				`SELECT session_id FROM api_keys WHERE id = ?`, body["id"]).Scan(&stored); err != nil {
				t.Fatalf("read stored scope: %v", err)
			}
			if !stored.Valid || stored.String != sid {
				t.Fatalf("stored scope = %+v, want %q", stored, sid)
			}
			var hash string
			if err := s.auth.db.QueryRowContext(context.Background(),
				`SELECT key_hash FROM api_keys WHERE id = ?`, body["id"]).Scan(&hash); err != nil {
				t.Fatalf("read stored hash: %v", err)
			}
			if hash != sha256Hex(raw) {
				t.Fatal("stored hash does not match the returned raw key")
			}
		})
	}
}

func TestSessionKeyNameDuplicateScopes(t *testing.T) {
	s, h := newScopeTestServer(t)
	ids := scopeTestSessions(t, s, "A", "B")
	cookie := scopeAdminCookie(t, s)

	first := scopePostSessionKey(t, h, cookie, ids[0], "dup")
	if first.Code != http.StatusCreated {
		t.Fatalf("first create: got %d (body=%s)", first.Code, first.Body.String())
	}
	dup := scopePostSessionKey(t, h, cookie, ids[0], "dup")
	if dup.Code != http.StatusConflict {
		t.Fatalf("duplicate in same scope: got %d, want 409 (body=%s)", dup.Code, dup.Body.String())
	}
	scopeAssertErrorBody(t, dup)
	other := scopePostSessionKey(t, h, cookie, ids[1], "dup")
	if other.Code != http.StatusCreated {
		t.Fatalf("same name in another session: got %d, want 201 (body=%s)", other.Code, other.Body.String())
	}
	global := scopeRequest(t, h, http.MethodPost, "/api/auth/keys", `{"name":"dup"}`, scopeCookieCred(cookie))
	if global.Code != http.StatusCreated {
		t.Fatalf("same name in NULL scope: got %d, want 201 (body=%s)", global.Code, global.Body.String())
	}

	rows, err := s.auth.db.QueryContext(context.Background(),
		`SELECT session_id FROM api_keys WHERE name = 'dup'`)
	if err != nil {
		t.Fatalf("query duplicate rows: %v", err)
	}
	defer rows.Close()
	scopes := map[string]int{}
	for rows.Next() {
		var v sql.NullString
		if err := rows.Scan(&v); err != nil {
			t.Fatalf("scan scope: %v", err)
		}
		if v.Valid {
			scopes[v.String]++
		} else {
			scopes["NULL"]++
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows: %v", err)
	}
	for _, key := range []string{ids[0], ids[1], "NULL"} {
		if scopes[key] != 1 {
			t.Fatalf("scope %q count = %d, want 1 (all=%v)", key, scopes[key], scopes)
		}
	}
}

func TestSessionKeyCreationLimiterIndependentOfLogin(t *testing.T) {
	s, h := newScopeTestServer(t)
	sid := scopeTestSessions(t, s, "A")[0]
	cookie := scopeAdminCookie(t, s)

	for i := 0; i < keyCreateMaxAttempts; i++ {
		rec := scopePostSessionKey(t, h, cookie, sid, fmt.Sprintf("key-%d", i))
		if rec.Code != http.StatusCreated {
			t.Fatalf("create %d: got %d, want 201 (body=%s)", i, rec.Code, rec.Body.String())
		}
	}
	over := scopePostSessionKey(t, h, cookie, sid, "overflow")
	if over.Code != http.StatusTooManyRequests {
		t.Fatalf("over budget: got %d, want 429 (body=%s)", over.Code, over.Body.String())
	}
	scopeAssertErrorBody(t, over)
	if cc := over.Header().Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("429 Cache-Control = %q, want no-store", cc)
	}
	// A different scope has its own budget.
	otherSID := scopeTestSessions(t, s, "B")[0]
	fresh := scopePostSessionKey(t, h, cookie, otherSID, "fresh")
	if fresh.Code != http.StatusCreated {
		t.Fatalf("different scope: got %d, want 201 (body=%s)", fresh.Code, fresh.Body.String())
	}
	// Key issuance must not touch the login limiter at all: its bucket map
	// is still empty after saturating the creation budget.
	s.loginMu.Lock()
	loginBuckets := len(s.loginAttempts)
	s.loginMu.Unlock()
	if loginBuckets != 0 {
		t.Fatalf("login limiter buckets after key creation = %d, want 0", loginBuckets)
	}
}

func TestCreateKeyAuditUsesPrefixOnly(t *testing.T) {
	s, h := newScopeTestServer(t)
	sid := scopeTestSessions(t, s, "A")[0]
	cookie := scopeAdminCookie(t, s)
	rec := scopePostSessionKey(t, h, cookie, sid, "audited")
	if rec.Code != http.StatusCreated {
		t.Fatalf("create: got %d (body=%s)", rec.Code, rec.Body.String())
	}
	created := scopeCreatedKey(t, rec)
	raw, _ := created["key"].(string)
	prefix, _ := created["prefix"].(string)

	s.audit.Close() // flush queued rows before inspecting them
	rows, err := s.auth.db.QueryContext(context.Background(),
		`SELECT actor, action, resource, detail FROM audit_log WHERE action = 'create_key'`)
	if err != nil {
		t.Fatalf("query audit: %v", err)
	}
	defer rows.Close()
	found := 0
	for rows.Next() {
		var actor, action, resource, detail string
		if err := rows.Scan(&actor, &action, &resource, &detail); err != nil {
			t.Fatalf("scan audit: %v", err)
		}
		found++
		if !strings.Contains(detail, "prefix="+prefix) {
			t.Fatalf("audit detail %q does not carry the prefix %q", detail, prefix)
		}
		if strings.Contains(detail, raw) || strings.Contains(actor, raw) || strings.Contains(resource, raw) {
			t.Fatalf("audit row contains the raw key: %+v", []string{actor, action, resource, detail})
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows: %v", err)
	}
	if found != 1 {
		t.Fatalf("create_key audit rows = %d, want 1", found)
	}
	var leaks int
	if err := s.auth.db.QueryRowContext(context.Background(),
		`SELECT COUNT(*) FROM audit_log WHERE detail LIKE ? OR actor LIKE ? OR resource LIKE ?`,
		"%"+raw+"%", "%"+raw+"%", "%"+raw+"%").Scan(&leaks); err != nil {
		t.Fatalf("scan raw-key leaks: %v", err)
	}
	if leaks != 0 {
		t.Fatalf("audit rows containing the raw key = %d, want 0", leaks)
	}
}

func TestSessionScopeGuardTable(t *testing.T) {
	// Shared server and credentials: the guard is read-only, so no case can
	// affect another one.
	s, h := newScopeTestServer(t)
	ids := scopeTestSessions(t, s, "A", "B")
	cookie := scopeAdminCookie(t, s)
	scopeSeedOperator(t, s, "op-scope", "opscope")

	const (
		keyA      = "wc_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		keyB      = "wc_bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		keyGlobal = "wc_cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
	)
	scopeSeedKey(t, s, "op-scope", "key-a", keyA, &ids[0])
	scopeSeedKey(t, s, "op-scope", "key-b", keyB, &ids[1])
	scopeSeedKey(t, s, "op-scope", "key-global", keyGlobal, nil)

	cases := []struct {
		name string
		cred func(*http.Request)
		sid  string
		want int
	}{
		{name: "session cookie sees A", cred: scopeCookieCred(cookie), sid: ids[0], want: http.StatusOK},
		{name: "session cookie sees B", cred: scopeCookieCred(cookie), sid: ids[1], want: http.StatusOK},
		{name: "X-API-Key A in A", cred: scopeAPIKey(keyA), sid: ids[0], want: http.StatusOK},
		{name: "X-API-Key A in B", cred: scopeAPIKey(keyA), sid: ids[1], want: http.StatusForbidden},
		{name: "Bearer A in A", cred: scopeBearer(keyA), sid: ids[0], want: http.StatusOK},
		{name: "Bearer A in B", cred: scopeBearer(keyA), sid: ids[1], want: http.StatusForbidden},
		{name: "X-API-Key B in B", cred: scopeAPIKey(keyB), sid: ids[1], want: http.StatusOK},
		{name: "X-API-Key B in A", cred: scopeAPIKey(keyB), sid: ids[0], want: http.StatusForbidden},
		{name: "Bearer B in A", cred: scopeBearer(keyB), sid: ids[0], want: http.StatusForbidden},
		{name: "legacy global X-API-Key sees A", cred: scopeAPIKey(keyGlobal), sid: ids[0], want: http.StatusOK},
		{name: "legacy global X-API-Key sees B", cred: scopeAPIKey(keyGlobal), sid: ids[1], want: http.StatusOK},
		{name: "legacy global Bearer sees B", cred: scopeBearer(keyGlobal), sid: ids[1], want: http.StatusOK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, path := range []string{"/api/sessions/" + tc.sid, "/api/sessions/" + tc.sid + "/history"} {
				rec := scopeRequest(t, h, http.MethodGet, path, "", tc.cred)
				if rec.Code != tc.want {
					t.Fatalf("GET %s: got %d, want %d (body=%s)", path, rec.Code, tc.want, rec.Body.String())
				}
				if tc.want != http.StatusOK {
					scopeAssertErrorBody(t, rec)
				}
			}
		})
	}
}

func TestSessionScopeDeniedAudit(t *testing.T) {
	s, h := newScopeTestServer(t)
	ids := scopeTestSessions(t, s, "A", "B")
	scopeSeedOperator(t, s, "op-deny", "opdeny")
	const keyA = "wc_dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"
	scopeSeedKey(t, s, "op-deny", "key-deny", keyA, &ids[0])

	rec := scopeRequest(t, h, http.MethodGet, "/api/sessions/"+ids[1], "", scopeAPIKey(keyA))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("cross-scope GET: got %d, want 403 (body=%s)", rec.Code, rec.Body.String())
	}
	s.audit.Close()
	rows, err := s.auth.db.QueryContext(context.Background(),
		`SELECT actor, action, resource, detail FROM audit_log WHERE action = 'api_key_scope_denied'`)
	if err != nil {
		t.Fatalf("query audit: %v", err)
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		var actor, action, resource, detail string
		if err := rows.Scan(&actor, &action, &resource, &detail); err != nil {
			t.Fatalf("scan audit: %v", err)
		}
		n++
		if actor != "key:"+keyA[:apiKeyPrefixLen] {
			t.Fatalf("audit actor = %q, want key prefix actor", actor)
		}
		if !strings.Contains(resource, ids[1]) || !strings.Contains(detail, "scope="+ids[0]) {
			t.Fatalf("audit row does not identify both scopes: %+v", []string{actor, action, resource, detail})
		}
		if strings.Contains(detail, keyA) || strings.Contains(actor, keyA) {
			t.Fatalf("audit row leaks a raw key: %+v", []string{actor, action, resource, detail})
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows: %v", err)
	}
	if n != 1 {
		t.Fatalf("api_key_scope_denied rows = %d, want 1", n)
	}
}

func TestSessionDeleteRevokesScopedKeys(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		s, h := newScopeTestServer(t)
		sid := scopeTestSessions(t, s, "A")[0]
		cookie := scopeAdminCookie(t, s)
		created := scopePostSessionKey(t, h, cookie, sid, "ci")
		if created.Code != http.StatusCreated {
			t.Fatalf("create key: got %d (body=%s)", created.Code, created.Body.String())
		}
		raw, _ := scopeCreatedKey(t, created)["key"].(string)

		rec := scopeRequest(t, h, http.MethodDelete, "/api/sessions/"+sid, "", scopeCookieCred(cookie))
		if rec.Code != http.StatusNoContent {
			t.Fatalf("delete session: got %d, want 204 (body=%s)", rec.Code, rec.Body.String())
		}
		if _, ok := s.sessions.Get(sid); ok {
			t.Fatal("session is still registered after a successful delete")
		}
		var n int
		if err := s.auth.db.QueryRowContext(context.Background(),
			`SELECT COUNT(*) FROM sessions WHERE id = ?`, sid).Scan(&n); err != nil || n != 0 {
			t.Fatalf("session row count = %d, err=%v; want 0, nil", n, err)
		}
		if err := s.auth.db.QueryRowContext(context.Background(),
			`SELECT COUNT(*) FROM api_keys WHERE session_id = ? AND revoked = 0`, sid).Scan(&n); err != nil || n != 0 {
			t.Fatalf("live scoped keys after delete = %d, err=%v; want 0, nil", n, err)
		}
		auth := scopeRequest(t, h, http.MethodGet, "/api/sessions", "", scopeAPIKey(raw))
		if auth.Code != http.StatusUnauthorized {
			t.Fatalf("revoked key still authenticates: got %d, want 401 (body=%s)", auth.Code, auth.Body.String())
		}
		scopeAssertErrorBody(t, auth)
	})

	t.Run("db error preserves the session", func(t *testing.T) {
		s, h := newScopeTestServer(t)
		sid := scopeTestSessions(t, s, "B")[0]
		cookie := scopeAdminCookie(t, s)
		created := scopePostSessionKey(t, h, cookie, sid, "ci")
		if created.Code != http.StatusCreated {
			t.Fatalf("create key: got %d (body=%s)", created.Code, created.Body.String())
		}
		raw, _ := scopeCreatedKey(t, created)["key"].(string)
		s.sessions.deleteSessionTx = func(context.Context, string) error {
			return errors.New("simulated db failure")
		}

		rec := scopeRequest(t, h, http.MethodDelete, "/api/sessions/"+sid, "", scopeCookieCred(cookie))
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("delete with db error: got %d, want 500 (body=%s)", rec.Code, rec.Body.String())
		}
		scopeAssertErrorBody(t, rec)
		if _, ok := s.sessions.Get(sid); !ok {
			t.Fatal("session was removed despite the DB failure")
		}
		var n int
		if err := s.auth.db.QueryRowContext(context.Background(),
			`SELECT COUNT(*) FROM sessions WHERE id = ?`, sid).Scan(&n); err != nil || n != 1 {
			t.Fatalf("session row count = %d, err=%v; want 1, nil", n, err)
		}
		auth := scopeRequest(t, h, http.MethodGet, "/api/sessions", "", scopeAPIKey(raw))
		if auth.Code != http.StatusOK {
			t.Fatalf("key stopped authenticating after a rolled-back delete: got %d", auth.Code)
		}
	})
}

func TestSSETicketCarriesKeyScope(t *testing.T) {
	s := &server{auth: migrationTestDBAsAuth(t), log: scopeTestLogger(), sseTickets: make(map[string]*sseTicket)}
	info := authInfo{
		userID:       "u",
		role:         "operator",
		method:       "api_key",
		keyID:        "key-with-scope",
		keyPrefix:    "wc_123456",
		keySessionID: sql.NullString{String: "session-A", Valid: true},
	}
	// A real key row is needed because consumeSSETicket revalidates keyID.
	if err := s.auth.insertApiKey(context.Background(), info.keyID, info.userID, "test",
		"hash", info.keyPrefix, time.Now().UnixMilli(), &info.keySessionID.String); err != nil {
		t.Fatalf("seed key: %v", err)
	}
	raw, _, err := s.issueSSETicket(info)
	if err != nil {
		t.Fatalf("issue ticket: %v", err)
	}
	got, ok := s.consumeSSETicket(raw)
	if !ok {
		t.Fatal("ticket was not consumed")
	}
	if got.keySessionID != info.keySessionID {
		t.Fatalf("ticket keySessionID = %+v, want %+v", got.keySessionID, info.keySessionID)
	}
	if got.sessionID != "" {
		t.Fatalf("ticket sessionID = %q, want empty (key scope must not reuse it)", got.sessionID)
	}
}

func migrationTestDBAsAuth(t *testing.T) *authStore {
	t.Helper()
	db := migrationTestDB(t)
	st, err := newAuthStore(context.Background(), db, scopeTestLogger())
	if err != nil {
		t.Fatalf("new auth store: %v", err)
	}
	if _, err := db.ExecContext(context.Background(),
		`INSERT INTO users (id, username, password_hash, role, created_at) VALUES (?, ?, ?, ?, ?)`,
		"u", "ticket-user", "not-a-login-password", "operator", time.Now().UnixMilli()); err != nil {
		t.Fatalf("seed user: %v", err)
	}
	return st
}

func scopeMintTicket(t *testing.T, h http.Handler, cred func(*http.Request), body string) string {
	t.Helper()
	rec := scopeRequest(t, h, http.MethodPost, "/api/auth/sse-ticket", body, cred)
	if rec.Code != http.StatusCreated {
		t.Fatalf("mint sse ticket: got %d, want 201 (body=%s)", rec.Code, rec.Body.String())
	}
	var out struct {
		Ticket string `json:"ticket"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out.Ticket == "" {
		t.Fatalf("decode ticket: %v (body=%s)", err, rec.Body.String())
	}
	return out.Ticket
}

func scopeOpenEvents(t *testing.T, h http.Handler, path string, cred func(*http.Request)) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	ctx, cancel := context.WithCancel(req.Context())
	req = req.WithContext(ctx)
	if cred != nil {
		cred(req)
	}
	rec := &cancelOnFlushRecorder{ResponseRecorder: httptest.NewRecorder(), cancel: cancel}
	h.ServeHTTP(rec, req)
	cancel()
	return rec.ResponseRecorder
}

func TestSSEScopeIsolation(t *testing.T) {
	s, h := newScopeTestServer(t)
	ids := scopeTestSessions(t, s, "A", "B")
	scopeSeedOperator(t, s, "op-sse", "opsse")
	const (
		keyA      = "wc_eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
		keyGlobal = "wc_ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff"
	)
	scopeSeedKey(t, s, "op-sse", "key-sse-a", keyA, &ids[0])
	scopeSeedKey(t, s, "op-sse", "key-sse-global", keyGlobal, nil)

	// Deterministic replay: the first frames a subscriber sees come from the
	// broker snapshot, so no timing/sleep is needed to prove A cannot see B.
	s.broker.SnapshotFn = func() []any {
		return []any{
			map[string]any{"type": "incoming", "sessionId": ids[0], "id": "call-A", "peer": "A"},
			map[string]any{"type": "call-status", "sessionId": ids[1], "id": "call-B", "status": "ringing"},
			map[string]any{"type": "auth-state", "sessionId": ids[1], "paired": true, "state": "logged_out"},
			map[string]any{"type": "session-list", "sessions": []SessionInfo{
				{ID: ids[0], Name: "Account A"}, {ID: ids[1], Name: "Account B"},
			}},
		}
	}

	// A ticket minted by key A is bound to A, even though the ticket URL has
	// no credential headers.
	ticket := scopeMintTicket(t, h, scopeAPIKey(keyA), "")
	rec := scopeOpenEvents(t, h, "/api/events?ticket="+ticket+"&sessions="+ids[0], nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("scoped SSE: got %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, "call-A") {
		t.Fatalf("scoped stream did not receive its own frame: %s", body)
	}
	for _, forbidden := range []string{"call-B", ids[1], "Account B"} {
		if strings.Contains(body, forbidden) {
			t.Fatalf("scoped stream leaked %q: %s", forbidden, body)
		}
	}

	// A scoped key cannot subscribe to B explicitly, with a ticket or with
	// the raw credential in either supported header.
	ticketB := scopeMintTicket(t, h, scopeAPIKey(keyA), "")
	denied := scopeRequest(t, h, http.MethodGet,
		"/api/events?ticket="+ticketB+"&sessions="+ids[1], "", nil)
	if denied.Code != http.StatusForbidden {
		t.Fatalf("ticket A selecting B: got %d, want 403 (body=%s)", denied.Code, denied.Body.String())
	}
	scopeAssertErrorBody(t, denied)
	for _, cred := range []func(*http.Request){scopeAPIKey(keyA), scopeBearer(keyA)} {
		denied = scopeRequest(t, h, http.MethodGet, "/api/events?sessions="+ids[1], "", cred)
		if denied.Code != http.StatusForbidden {
			t.Fatalf("key A selecting B: got %d, want 403 (body=%s)", denied.Code, denied.Body.String())
		}
	}
	// The ticket mint itself refuses a named session outside the scope.
	ticketDenied := scopeRequest(t, h, http.MethodPost, "/api/auth/sse-ticket",
		fmt.Sprintf(`{"sessionId":%q}`, ids[1]), scopeAPIKey(keyA))
	if ticketDenied.Code != http.StatusForbidden {
		t.Fatalf("ticket mint for B: got %d, want 403 (body=%s)", ticketDenied.Code, ticketDenied.Body.String())
	}

	// Control: a legacy global key still sees both sessions.
	globalTicket := scopeMintTicket(t, h, scopeAPIKey(keyGlobal), "")
	global := scopeOpenEvents(t, h, "/api/events?ticket="+globalTicket+"&sessions="+ids[1], nil)
	if global.Code != http.StatusOK {
		t.Fatalf("global SSE: got %d, want 200 (body=%s)", global.Code, global.Body.String())
	}
	if !strings.Contains(global.Body.String(), "call-B") {
		t.Fatalf("global stream did not receive B's frame: %s", global.Body.String())
	}
}

func TestScopedEventFilter(t *testing.T) {
	const scopeA = "session-A"
	scoped := sql.NullString{String: scopeA, Valid: true}
	cases := []struct {
		name    string
		scope   sql.NullString
		event   any
		allowed bool
		kind    string
	}{
		{name: "incoming A", scope: scoped, event: map[string]any{"type": "incoming", "sessionId": scopeA}, allowed: true},
		{name: "incoming B", scope: scoped, event: map[string]any{"type": "incoming", "sessionId": "session-B"}, allowed: false},
		{name: "call-status B", scope: scoped, event: map[string]any{"type": "call-status", "sessionId": "session-B"}, allowed: false},
		{name: "auth-state B", scope: scoped, event: map[string]any{"type": "auth-state", "sessionId": "session-B"}, allowed: false},
		{name: "session-list trimmed", scope: scoped, event: map[string]any{"type": "session-list", "sessions": []SessionInfo{{ID: scopeA}, {ID: "session-B"}}}, allowed: true, kind: "session-list"},
		{name: "call-list trimmed", scope: scoped, event: map[string]any{"type": "call-list", "calls": []CallRecord{{SessionID: scopeA}, {SessionID: "session-B"}}}, allowed: true, kind: "call-list"},
		{name: "global key sees B", scope: sql.NullString{}, event: map[string]any{"type": "incoming", "sessionId": "session-B"}, allowed: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := scopedEvent(tc.event, tc.scope)
			if ok != tc.allowed {
				t.Fatalf("allowed = %v, want %v (event=%v)", ok, tc.allowed, got)
			}
			switch tc.kind {
			case "session-list":
				m := got.(map[string]any)
				list := m["sessions"].([]any)
				if len(list) != 1 {
					t.Fatalf("trimmed session-list = %v, want one entry", list)
				}
			case "call-list":
				m := got.(map[string]any)
				list := m["calls"].([]CallRecord)
				if len(list) != 1 || list[0].SessionID != scopeA {
					t.Fatalf("trimmed call-list = %v, want only A", list)
				}
			}
		})
	}
}

// TestBrokerScopeFilterLive exercises the live broadcast path (not just the
// replay snapshot): a scoped subscriber must receive no cross-session frame.
func TestBrokerScopeFilterLive(t *testing.T) {
	b := NewBroker()
	scope := sql.NullString{String: "session-A", Valid: true}
	scopedSub := b.Subscribe("scoped-client", ssePrincipal{keySessionID: scope})
	defer b.unsubscribe(scopedSub)
	globalSub := b.Subscribe("global-client", ssePrincipal{})
	defer b.unsubscribe(globalSub)

	for _, ev := range []map[string]any{
		{"type": "incoming", "sessionId": "session-B", "id": "call-B"},
		{"type": "call-status", "sessionId": "session-B", "id": "call-B-2"},
		{"type": "incoming", "sessionId": "session-A", "id": "call-A"},
	} {
		b.broadcast(ev)
	}
	drain := func(ch <-chan []byte) string {
		var all strings.Builder
		for {
			select {
			case data := <-ch:
				all.Write(data)
			default:
				return all.String()
			}
		}
	}
	scoped := drain(scopedSub.ch)
	if strings.Contains(scoped, "session-B") || strings.Contains(scoped, "call-B") {
		t.Fatalf("scoped subscriber received B frames: %s", scoped)
	}
	if !strings.Contains(scoped, "call-A") {
		t.Fatalf("scoped subscriber did not receive A's frame: %s", scoped)
	}
	global := drain(globalSub.ch)
	if !strings.Contains(global, "call-B") || !strings.Contains(global, "call-A") {
		t.Fatalf("unscoped subscriber should see both sessions: %s", global)
	}
}

func TestKeyAndSessionResponsesNoStore(t *testing.T) {
	s, h := newScopeTestServer(t)
	sid := scopeTestSessions(t, s, "A")[0]
	cookie := scopeAdminCookie(t, s)
	created := scopePostSessionKey(t, h, cookie, sid, "cache-check")
	if created.Code != http.StatusCreated {
		t.Fatalf("create: got %d (body=%s)", created.Code, created.Body.String())
	}
	keyID, _ := scopeCreatedKey(t, created)["id"].(string)

	cases := []struct {
		name               string
		cred               func(*http.Request)
		method, path, body string
		status             int
	}{
		{name: "session list", cred: scopeCookieCred(cookie), method: http.MethodGet, path: "/api/sessions", status: http.StatusOK},
		{name: "session get", cred: scopeCookieCred(cookie), method: http.MethodGet, path: "/api/sessions/" + sid, status: http.StatusOK},
		{name: "session key create", cred: scopeCookieCred(cookie), method: http.MethodPost, path: "/api/sessions/" + sid + "/keys", body: `{"name":"another"}`, status: http.StatusCreated},
		{name: "session key create error", cred: scopeCookieCred(cookie), method: http.MethodPost, path: "/api/sessions/" + sid + "/keys", body: `{"name":""}`, status: http.StatusBadRequest},
		{name: "global key list", cred: scopeCookieCred(cookie), method: http.MethodGet, path: "/api/auth/keys", status: http.StatusOK},
		{name: "global key delete", cred: scopeCookieCred(cookie), method: http.MethodDelete, path: "/api/auth/keys/" + keyID, status: http.StatusNoContent},
		{name: "anonymous session list", method: http.MethodGet, path: "/api/sessions", status: http.StatusUnauthorized},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := scopeRequest(t, h, tc.method, tc.path, tc.body, tc.cred)
			if rec.Code != tc.status {
				t.Fatalf("%s %s: got %d, want %d (body=%s)", tc.method, tc.path, rec.Code, tc.status, rec.Body.String())
			}
			if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
				t.Fatalf("Cache-Control = %q, want no-store", cc)
			}
			if tc.status >= 400 {
				scopeAssertErrorBody(t, rec)
			}
		})
	}
}

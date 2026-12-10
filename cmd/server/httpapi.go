package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"wacalls/internal/voip/core"
	"wacalls/internal/voip/logbuf"

	"go.mau.fi/whatsmeow/types"
)

func (s *server) routes() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("POST /api/auth/login", s.handleLogin)
	mux.HandleFunc("POST /api/auth/logout", s.handleLogout)
	mux.HandleFunc("GET /api/auth/me", s.handleMe)
	// Short-lived, single-use credential for EventSource (which cannot send
	// headers); keeps long-lived session tokens out of URLs.
	mux.HandleFunc("POST /api/auth/sse-ticket", s.handleSSETicket)

	// API key management (admin only). Raw keys are only ever returned by the
	// create call.
	mux.HandleFunc("POST /api/auth/keys", s.requireRole("admin", s.handleApiKeyCreate))
	mux.HandleFunc("GET /api/auth/keys", s.requireRole("admin", s.handleApiKeyList))
	mux.HandleFunc("DELETE /api/auth/keys/{id}", s.requireRole("admin", s.handleApiKeyDelete))

	mux.HandleFunc("GET /api/sessions", s.handleSessionList)
	mux.HandleFunc("GET /api/sessions/{sid}", s.handleSessionGet)
	mux.HandleFunc("POST /api/sessions", s.handleSessionCreate)
	mux.HandleFunc("DELETE /api/sessions/{sid}", s.handleSessionDelete)
	mux.HandleFunc("POST /api/sessions/{sid}/logout", s.handleSessionLogout)
	// Session-scoped API key issuance: admin-only, raw key returned once.
	mux.HandleFunc("POST /api/sessions/{sid}/keys", s.requireRole("admin", s.handleSessionKeyCreate))
	mux.HandleFunc("POST /api/sessions/{sid}/pair", s.handleSessionPair)
	mux.HandleFunc("POST /api/sessions/{sid}/calls", s.handleStartCall)
	mux.HandleFunc("POST /api/sessions/{sid}/calls/{id}/webrtc", s.handleWebRTC)
	mux.HandleFunc("POST /api/sessions/{sid}/calls/{id}/accept", s.handleAccept)
	mux.HandleFunc("POST /api/sessions/{sid}/calls/{id}/reject", s.handleReject)
	mux.HandleFunc("DELETE /api/sessions/{sid}/calls/{id}", s.handleEndCall)
	mux.HandleFunc("GET /api/sessions/{sid}/history", s.handleHistory)

	mux.HandleFunc("GET /api/events", s.handleEvents)

	// Webhook management (outbound HTTP POST notifications). Requires auth;
	// the payload itself is HMAC-signed so external receivers can verify
	// authenticity — see docs/api.md.
	mux.HandleFunc("POST /api/webhooks", s.requireRole("admin", s.handleWebhookCreate))
	mux.HandleFunc("GET /api/webhooks", s.requireRole("admin", s.handleWebhookList))
	mux.HandleFunc("DELETE /api/webhooks/{id}", s.requireRole("admin", s.handleWebhookDelete))

	// Debug log ring (fed by logbuf; toggle with -debug-log). Admin-only:
	// the payload exposes call IDs, SSRCs and audio telemetry.
	mux.HandleFunc("GET /api/debug/logs", s.requireRole("admin", s.handleDebugLogs))

	// Aggregated admin overview: sessions, process stats and recent diagnostics
	// in one request. Admin-only, and additionally denied in auth-disabled mode
	// by the handler (requireRole alone opens up there).
	mux.HandleFunc("GET /api/admin/overview", s.requireRole("admin", s.handleAdminOverview))

	// Health/readiness (no auth; LAN-facing). /healthz is liveness; /readyz
	// reports active calls and relay readiness for orchestrators.
	mux.HandleFunc("GET /healthz", s.handleHealthz)
	mux.HandleFunc("GET /readyz", s.handleReadyz)
	mux.HandleFunc("GET /api/stats", s.handleStats)

	if s.staticDir != "" {
		if _, err := os.Stat(s.staticDir); err == nil {
			mux.Handle("/", s.spaHandler(s.staticDir))
		}
	}
	return s.withSecurityHeaders(s.withNoStore(s.withCORS(s.authMiddleware(mux))))
}

// withNoStore marks every credential/session response uncacheable, including
// 401/403/429 errors emitted by the auth middleware before a handler runs.
// Keys (list/create/revoke) and session metadata must never be replayed from a
// browser or shared proxy cache. SSE keeps its own "no-cache" header.
func (s *server) withNoStore(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if noStorePath(r.URL.Path) {
			w.Header().Set("Cache-Control", "no-store")
		}
		h.ServeHTTP(w, r)
	})
}

func noStorePath(p string) bool {
	if p == "/api/sessions" || strings.HasPrefix(p, "/api/sessions/") {
		return true
	}
	if p == "/api/auth/keys" || strings.HasPrefix(p, "/api/auth/keys/") {
		return true
	}
	return p == "/api/auth/users" || p == "/api/auth/login-sessions" || p == "/api/auth/audit" ||
		p == "/api/admin/overview" ||
		strings.HasPrefix(p, "/api/auth/login-sessions/")
}

// cspHeader is a same-origin-only policy for the SPA and the API. Inline
// styles are tolerated because Radix/React attach style attributes at runtime;
// inline scripts, remote script hosts and plugins are not. The client uses
// fetch and EventSource (no WebSockets), so connect-src needs only 'self'.
// A full cross-origin API base must therefore be configured with the SPA
// hosted outside this server, where the page's own CSP applies.
const cspHeader = "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; " +
	"img-src 'self' data: blob:; font-src 'self' data:; connect-src 'self'; " +
	"media-src 'self' blob:; worker-src 'self' blob:; object-src 'none'; " +
	"base-uri 'self'; frame-ancestors 'none'; form-action 'self'"

// withSecurityHeaders wraps every response, including CORS preflights, 404s
// and auth failures, so no handler can omit the policy by accident.
func (s *server) withSecurityHeaders(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Security-Policy", cspHeader)
		h.ServeHTTP(w, r)
	})
}

// spaHandler serves the built client with history-API fallback:
//
//   - paths under /api/ are never static: unknown API routes get a JSON 404;
//   - an existing file under dir is served as-is;
//   - a missing path that has a file extension is a JSON 404 (no shell);
//   - anything else is the SPA shell (index.html) for GET/HEAD;
//   - other methods get 405.
func (s *server) spaHandler(dir string) http.Handler {
	root, err := filepath.Abs(dir)
	if err != nil {
		root = dir
	}
	root = filepath.Clean(root)
	// withinRoot below is lexical only. Resolve the trusted root once so a
	// symlink inside staticDir cannot point a request at a file outside it.
	resolvedRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		resolvedRoot = root
	}
	index := filepath.Join(root, "index.html")

	notFound := func(w http.ResponseWriter) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api" || strings.HasPrefix(r.URL.Path, "/api/") {
			notFound(w)
			return
		}
		// Reject Windows separator smuggling after URL-decoding: on Windows,
		// "..\.." and percent-encoded "%5c" would otherwise reach the
		// filesystem through filepath.FromSlash while path.Clean only knows
		// about "/". Check the raw form too so double-encoded variants are
		// refused as well.
		decoded := r.URL.Path
		if unescaped, uerr := url.PathUnescape(decoded); uerr == nil {
			decoded = unescaped
		}
		if strings.ContainsRune(decoded, '\\') ||
			strings.Contains(strings.ToLower(decoded), "%5c") ||
			strings.Contains(strings.ToLower(r.URL.EscapedPath()), "%5c") ||
			strings.Contains(strings.ToLower(r.URL.RawPath), "%5c") {
			notFound(w)
			return
		}
		// Clean the request path before touching the filesystem so ".."
		// segments cannot escape the static root.
		rel := strings.TrimPrefix(path.Clean("/"+decoded), "/")
		if rel != "" {
			abs := filepath.Clean(filepath.Join(root, filepath.FromSlash(rel)))
			if !withinRoot(root, abs) {
				notFound(w)
				return
			}
			if resolved, err := filepath.EvalSymlinks(abs); err == nil && !withinRoot(resolvedRoot, resolved) {
				notFound(w)
				return
			}
			if serveStaticFile(w, r, abs) {
				return
			}
		}
		// A path that looks like a concrete asset (it has an extension) but did
		// not resolve to a file is a missing asset, not a client-side route.
		// Falling back to index.html would answer JS/CSS/image requests with
		// HTML and hide the 404 from monitoring.
		if rel != "" && filepath.Ext(rel) != "" {
			notFound(w)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
			return
		}
		if resolved, err := filepath.EvalSymlinks(index); err != nil || !withinRoot(resolvedRoot, resolved) {
			notFound(w)
			return
		}
		if !serveStaticFile(w, r, index) {
			notFound(w)
		}
	})
}

// withinRoot reports whether abs is root itself or lives underneath it. Both
// paths are expected to be already cleaned.
func withinRoot(root, abs string) bool {
	if abs == root {
		return true
	}
	prefix := root
	if !strings.HasSuffix(prefix, string(os.PathSeparator)) {
		prefix += string(os.PathSeparator)
	}
	return strings.HasPrefix(abs, prefix)
}

// serveStaticFile serves one already-resolved path, reporting whether it did.
// It uses ServeContent (not ServeFile) so the response depends on the resolved
// path rather than the raw request URL.
func serveStaticFile(w http.ResponseWriter, r *http.Request, name string) bool {
	f, err := os.Open(name)
	if err != nil {
		return false
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || info.IsDir() {
		return false
	}
	http.ServeContent(w, r, info.Name(), info.ModTime(), f)
	return true
}

// withCORS sets CORS headers. With no configured origins it falls back to a
// wildcard (dev); otherwise it echoes only allowlisted request origins.
func (s *server) withCORS(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if len(s.allowedOrigins) == 0 || s.wildcardOrigin() {
			w.Header().Set("Access-Control-Allow-Origin", "*")
		} else if origin := r.Header.Get("Origin"); origin != "" && s.originAllowed(origin) {
			w.Header().Set("Access-Control-Allow-Origin", origin)
			w.Header().Add("Vary", "Origin")
			w.Header().Set("Access-Control-Allow-Credentials", "true")
		}
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, X-Client-Id, Authorization, X-API-Key")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, DELETE, OPTIONS")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		h.ServeHTTP(w, r)
	})
}

// wildcardOrigin reports whether "*" was configured as an allowed origin.
// parseOrigins already turns that into an empty allowlist on the CLI path, but
// servers constructed directly (tests or embeddings) may pass it verbatim, so
// check here too rather than echoing a literal "*" with credentials.
func (s *server) wildcardOrigin() bool {
	for _, allowed := range s.allowedOrigins {
		if strings.TrimSpace(allowed) == "*" {
			return true
		}
	}
	return false
}

func (s *server) originAllowed(origin string) bool {
	for _, allowed := range s.allowedOrigins {
		if strings.TrimSpace(allowed) == "*" {
			continue
		}
		if strings.EqualFold(strings.TrimSuffix(allowed, "/"), strings.TrimSuffix(origin, "/")) {
			return true
		}
	}
	return false
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func clientID(r *http.Request) string {
	if id := r.Header.Get("X-Client-Id"); id != "" {
		return id
	}
	return r.URL.Query().Get("clientId")
}

// ownerKey returns the ownership bucket for call-claim operations. An
// authenticated principal is identified solely by its userID, so a spoofed
// X-Client-Id can never move the caller into another user's bucket. Callers
// with no real principal — no auth info, or the synthetic -auth-disabled
// principal (which shares one userID across every client) — fall back to the
// client-supplied id, namespaced so it can never collide with a "user:" bucket.
// When even that id is absent every such caller would share the single bucket
// "client:", so fall back to the peer IP to keep them separated.
func (s *server) ownerKey(r *http.Request) string {
	if info, ok := authInfoFromContext(r.Context()); ok && info.userID != "" && info.method != "disabled" {
		return "user:" + info.userID
	}
	cid := clientID(r)
	if cid == "" {
		cid = s.clientIP(r)
	}
	return "client:" + cid
}

// requestedSessions parses the optional ?sessions= filter shared by the SSE
// handler and the broker. An empty slice means every session.
func requestedSessions(r *http.Request) []string {
	var out []string
	for _, sid := range strings.Split(r.URL.Query().Get("sessions"), ",") {
		if sid = strings.TrimSpace(sid); sid != "" {
			out = append(out, sid)
		}
	}
	return out
}

// denyScopedKey audits and returns 403 when a session-scoped API key reaches
// a session (or set of sessions) other than its own. Cookie/session
// credentials, admins and legacy NULL-scope keys are never denied here.
func (s *server) denyScopedKey(w http.ResponseWriter, r *http.Request, scope string, resource, requested string) bool {
	s.auditRecord(r, actorFromContext(r.Context()), "api_key_scope_denied", resource, "scope="+scope+",requested="+requested)
	writeJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden"})
	return false
}

// sessionByID resolves a session and enforces the API-key scope guard. The
// scope check runs BEFORE the lookup so a key scoped to A cannot probe B's
// existence: every cross-scope request gets the same 403.
func (s *server) sessionByID(w http.ResponseWriter, r *http.Request, sid string) *Session {
	if info, ok := authInfoFromContext(r.Context()); ok {
		if scope, scoped := apiKeyScope(info); scoped && scope != sid {
			s.denyScopedKey(w, r, scope, "session:"+sid, sid)
			return nil
		}
	}
	sess, ok := s.sessions.Get(sid)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no such session"})
		return nil
	}
	return sess
}

// handleEvents streams broker events over SSE. The authenticated principal is
// attached to the stream so revocation can target it; when no principal is in
// the context (auth-less server) the stream opens with an empty principal.
func (s *server) handleEvents(w http.ResponseWriter, r *http.Request) {
	if s.broker == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "broker unavailable"})
		return
	}
	info, ok := authInfoFromContext(r.Context())
	if !ok && s.auth != nil {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		return
	}
	// A scoped key cannot subscribe to another session's stream, even via the
	// one-time ticket (which carries the same scope). The broker additionally
	// filters every frame so an omitted ?sessions= cannot widen the scope.
	if scope, scoped := apiKeyScope(info); scoped {
		for _, sid := range requestedSessions(r) {
			if sid != scope {
				s.denyScopedKey(w, r, scope, "events", sid)
				return
			}
		}
	}
	s.broker.serveSSEWithPrincipal(w, r, clientID(r), ssePrincipal{
		sessionID:    info.sessionID,
		keyID:        info.keyID,
		userID:       info.userID,
		keySessionID: info.keySessionID,
		role:         info.role,
		authDisabled: s.authDisabled || info.method == "disabled" || s.auth == nil,
	})
}

// handleWebhookCreate registers an outbound webhook endpoint.
//
//	POST /api/webhooks {"url": "...", "secret": "...", "events": ["incoming", "call-ended"]}
//	→ 201 {"id": "..."}
//
// An empty or omitted "events" list subscribes the webhook to every event.
// Each event name must be one of the allowlisted types (incoming, call-status,
// call-ended); unknown or empty names are rejected with 400.
func (s *server) handleWebhookCreate(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	var body struct {
		URL    string   `json:"url"`
		Secret string   `json:"secret"`
		Events []string `json:"events"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body"})
		return
	}
	body.URL = strings.TrimSpace(body.URL)
	if err := validateWebhookURL(body.URL, s.webhookAllowHosts); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	body.Secret = strings.TrimSpace(body.Secret)
	if body.Secret == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "secret required"})
		return
	}
	// Normalize and validate the events list against the allowlist.
	normalized := make([]string, 0, len(body.Events))
	for _, e := range body.Events {
		e = strings.TrimSpace(e)
		if e == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "empty event name"})
			return
		}
		if !webhookEvents[e] {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "unknown event: " + e})
			return
		}
		normalized = append(normalized, e)
	}
	id, err := s.webhooks.Create(r.Context(), body.URL, body.Secret, normalized)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusCreated, map[string]string{"id": id})
}

// handleWebhookList returns all registered webhooks. The secret is intentionally
// omitted: it is write-only (used to HMAC-sign outbound payloads).
func (s *server) handleWebhookList(w http.ResponseWriter, r *http.Request) {
	hooks, err := s.webhooks.List(r.Context())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	type view struct {
		ID        string    `json:"id"`
		URL       string    `json:"url"`
		Events    []string  `json:"events"`
		CreatedAt time.Time `json:"createdAt"`
	}
	out := make([]view, 0, len(hooks))
	for _, h := range hooks {
		events := h.Events
		if events == nil {
			events = []string{}
		}
		out = append(out, view{ID: h.ID, URL: h.URL, Events: events, CreatedAt: h.CreatedAt})
	}
	writeJSON(w, http.StatusOK, map[string]any{"webhooks": out})
}

// handleWebhookDelete removes a webhook by id.
//
//	DELETE /api/webhooks/{id} → 204 | 404 | 500
func (s *server) handleWebhookDelete(w http.ResponseWriter, r *http.Request) {
	if err := s.webhooks.Delete(r.Context(), r.PathValue("id")); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "no such webhook"})
		} else {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		}
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleDebugLogs serves the in-memory diagnostic ring for the front-end logs
// page.
//
//	GET /api/debug/logs?since=<seq>&limit=100
//	→ {"events":[{"seq","ts","source","level","msg","fields"}],"nextSeq":N}
//
// Poll with since=nextSeq to tail. limit is capped at 500 (default 100).
//
// SECURITY: admin role required. The payload exposes call IDs, SSRCs and
// audio-level telemetry, so keep the server on a trusted network as well.
func (s *server) handleDebugLogs(w http.ResponseWriter, r *http.Request) {
	since := int64(0)
	if v := r.URL.Query().Get("since"); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil && n >= 0 {
			since = n
		}
	}
	limit := 100
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			limit = min(n, 500)
		}
	}
	events, nextSeq := logbuf.Default().EventsSince(since, limit)
	writeJSON(w, http.StatusOK, map[string]any{
		"events":  events,
		"nextSeq": nextSeq,
	})
}

func (s *server) handleSessionList(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"sessions": s.sessions.infos()})
}

func (s *server) handleSessionGet(w http.ResponseWriter, r *http.Request) {
	sess := s.sessionByID(w, r, r.PathValue("sid"))
	if sess == nil {
		return
	}
	writeJSON(w, http.StatusOK, sess.info())
}

func (s *server) handleSessionCreate(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name string `json:"name"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil && err != io.EOF {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body"})
		return
	}
	name := strings.TrimSpace(body.Name)
	if name == "" {
		name = "Session"
	}
	id, err := s.sessions.Create(name)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusCreated, map[string]string{"id": id})
}

// handleSessionKeyCreate issues an API key bound to one WhatsApp session.
//
//	POST /api/sessions/{sid}/keys {"name":"..."}
//	→ 201 {"id","name","key","prefix","createdAt"}
//
// The raw key is returned in this response only: never logged, never audited,
// never listed. The scope (sid) is written to api_keys.session_id and becomes
// part of the credential's authorization boundary on every later request.
func (s *server) handleSessionKeyCreate(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	// requireRole opens up when auth is disabled/absent; minting a durable
	// credential there would be a privilege escalation on a later secure boot.
	if s.authDisabled {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "auth disabled"})
		return
	}
	if s.auth == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "auth not configured"})
		return
	}
	sid := r.PathValue("sid")
	if s.sessionByID(w, r, sid) == nil {
		return
	}
	userID, _, ok := userFromContext(r.Context())
	if !ok || userID == "" {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 8<<10)
	var body struct {
		Name string `json:"name"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON body"})
		return
	}
	name := strings.TrimSpace(body.Name)
	if name == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "name required"})
		return
	}
	if len(name) > apiKeyNameMax {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "name too long"})
		return
	}
	scope := sql.NullString{String: sid, Valid: true}
	exists, err := s.auth.apiKeyNameInScope(r.Context(), name, scope)
	if err != nil {
		s.log.Error("api key: scope duplicate check failed", "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
		return
	}
	if exists {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "key name already used in this scope"})
		return
	}
	// Dedicated user+scope budget; a rejected attempt is not charged and
	// login attempts remain untouched.
	if !s.reserveKeyCreation(s.keyCreateBucketKey(userID, sid)) {
		writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "too many key creations"})
		return
	}
	raw, err := newApiKey()
	if err != nil {
		s.log.Error("api key: generation failed", "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
		return
	}
	id, err := newSessionID()
	if err != nil {
		s.log.Error("api key: id generation failed", "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
		return
	}
	prefix := raw[:apiKeyPrefixLen]
	createdAt := time.Now().UnixMilli()
	keyScope := sid
	if err := s.auth.insertApiKey(r.Context(), id, userID, name, sha256Hex(raw), prefix, createdAt, &keyScope); err != nil {
		s.log.Error("api key: insert failed", "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
		return
	}
	actor := actorFromContext(r.Context())
	if actor == "" {
		actor = userID
	}
	// Only the stored prefix is safe to persist: the raw key exists in this
	// response and nowhere else (not in audit, logs, GET or the SPA).
	s.auditRecord(r, actor, "create_key", "api_key", "id="+id+",prefix="+prefix+",session="+sid)
	writeJSON(w, http.StatusCreated, map[string]any{
		"id":        id,
		"name":      name,
		"key":       raw,
		"prefix":    prefix,
		"createdAt": createdAt,
	})
}

func (s *server) handleSessionDelete(w http.ResponseWriter, r *http.Request) {
	sid := r.PathValue("sid")
	if s.sessionByID(w, r, sid) == nil {
		return
	}
	if err := s.sessions.Delete(r.Context(), sid); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) handleSessionLogout(w http.ResponseWriter, r *http.Request) {
	sid := r.PathValue("sid")
	if s.sessionByID(w, r, sid) == nil {
		return
	}
	if err := s.sessions.Logout(r.Context(), sid); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) handleSessionPair(w http.ResponseWriter, r *http.Request) {
	sid := r.PathValue("sid")
	if s.sessionByID(w, r, sid) == nil {
		return
	}
	if err := s.sessions.Pair(sid); err != nil {
		if strings.Contains(err.Error(), "already paired") {
			writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		} else {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		}
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) handleStartCall(w http.ResponseWriter, r *http.Request) {
	if sess := s.sessionByID(w, r, r.PathValue("sid")); sess != nil {
		s.doStartCall(sess, w, r)
	}
}

func (s *server) handleWebRTC(w http.ResponseWriter, r *http.Request) {
	if sess := s.sessionByID(w, r, r.PathValue("sid")); sess != nil {
		s.doWebRTC(sess, w, r)
	}
}

func (s *server) handleAccept(w http.ResponseWriter, r *http.Request) {
	if sess := s.sessionByID(w, r, r.PathValue("sid")); sess != nil {
		s.doAccept(sess, w, r)
	}
}

func (s *server) handleReject(w http.ResponseWriter, r *http.Request) {
	if sess := s.sessionByID(w, r, r.PathValue("sid")); sess != nil {
		s.doReject(sess, w, r)
	}
}

func (s *server) handleEndCall(w http.ResponseWriter, r *http.Request) {
	if sess := s.sessionByID(w, r, r.PathValue("sid")); sess != nil {
		s.doEndCall(sess, w, r)
	}
}

func (s *server) handleHistory(w http.ResponseWriter, r *http.Request) {
	if sess := s.sessionByID(w, r, r.PathValue("sid")); sess != nil {
		info, _ := authInfoFromContext(r.Context())
		authDisabled := s.authDisabled || info.method == "disabled" || s.auth == nil
		writeJSON(w, http.StatusOK, map[string]any{"rows": s.broker.historyRows(sess.id, 50, func(c *CallRecord) bool {
			return canSeeCall(info.role, info.userID, authDisabled, c.ownerKey)
		})})
	}
}

func (s *server) doStartCall(sess *Session, w http.ResponseWriter, r *http.Request) {
	sess.mu.Lock()
	client := sess.client
	sess.mu.Unlock()
	if client.Store.ID == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "not paired"})
		return
	}
	var body struct {
		Phone      string `json:"phone"`
		DurationMs int    `json:"duration_ms"`
		Record     bool   `json:"record"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || strings.TrimSpace(body.Phone) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "phone required"})
		return
	}
	// ownerKey scopes the conflict bucket to the authenticated principal;
	// recordOwner is what the SPA compares against its own client id.
	ownerKey := s.ownerKey(r)
	recordOwner := clientID(r)
	// Reserve the bucket atomically before touching the session so two
	// concurrent start requests for the same operator cannot both pass the
	// "already on a call" check (TOCTOU). The empty callID marks a reservation
	// for a call that does not exist yet; setOwner clears it once the call is
	// registered. Every path that does not commit the claim — including an
	// unexpected return or panic — releases the reservation via defer.
	if !s.broker.ReserveOwner(ownerKey, "") {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "operator already on a call", "code": "operator_busy"})
		return
	}
	committed := false
	defer func() {
		if !committed {
			s.broker.ReleaseOwner(ownerKey, "")
		}
	}()
	if max := s.sessions.maxCalls; max > 0 && sess.reg.count() >= max {
		writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "max concurrent calls", "code": "session_limit"})
		return
	}
	if !s.broker.tryAdmit() {
		writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "max total calls", "code": "global_limit"})
		return
	}
	peer := types.NewJID(normalizePhone(body.Phone), types.DefaultUserServer)

	callID, err := sess.startOutgoing(r.Context(), peer, false)
	if err != nil {
		// startOutgoing already released the admission slot via removeCall.
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	s.broker.upsertCall(CallRecord{
		SessionID: sess.id, CallID: callID, Owner: &recordOwner, ownerKey: ownerKey,
		Direction: "outbound", Peer: peer.String(),
		StartedAt: time.Now().UnixMilli(), Status: StatusRinging,
	})
	// Commits the claim and releases the pending reservation for this bucket.
	if !s.broker.setOwner(callID, recordOwner, ownerKey) {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "failed to claim call"})
		return
	}
	committed = true
	writeJSON(w, http.StatusOK, map[string]any{"call": map[string]string{"callId": callID}})
}

func (s *server) doWebRTC(sess *Session, w http.ResponseWriter, r *http.Request) {
	callID := r.PathValue("id")
	ac, ok := sess.reg.get(callID)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no such call"})
		return
	}
	// Validate the body BEFORE claiming ownership, so a bad request cannot
	// leave the call claimed with no bridge.
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	var body struct {
		SDPOffer string `json:"sdp_offer"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.SDPOffer == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "sdp_offer required"})
		return
	}
	owner := clientID(r)
	// The busy check is principal-scoped (ownerKey) so a spoofed X-Client-Id
	// cannot hide an operator's live call; the claim below keeps main's raw
	// owner guard.
	if osid, oid, ok := s.broker.ownerActiveCall(s.ownerKey(r)); ok && !(osid == sess.id && oid == callID) {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "operator already on a call", "code": "operator_busy"})
		return
	}
	if !s.broker.setOwner(sess.id, callID, owner) {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "claimed by another client", "code": "call_claimed"})
		return
	}
	s.broker.broadcastCallList()
	bridge, answer, err := s.newBridge(body.SDPOffer, s.log)
	if err != nil {
		sess.removeCall(callID)
		s.broker.endCall(sess.id, callID, string(core.EndCallReasonUserEnded))
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	bridge.SetCallID(callID)

	// Track every assignment: OnBrowserPCM assigned twice for the same call
	// (two bridges surviving setBridge) is a duplication path.
	logbuf.LogEvent("webrtc-assign", logbuf.LevelInfo, "OnBrowserPCM assigned", map[string]any{
		"call_id": callID, "session_id": sess.id, "peer": func() string {
			if rec, ok := s.broker.getCall(sess.id, callID); ok {
				return maskPeer(rec.Peer)
			}
			return "unknown"
		}(),
	})
	bridge.SetOnBrowserPCM(func(pcm []float32) {
		// Rate-limited 5/s: mic pushes ~125 frames/s into this closure.
		if logbuf.Enabled() && logbuf.Allow("uplink-mic:"+callID, 5) {
			rms, peak := logbuf.PCMStats(pcm)
			logbuf.LogEvent("uplink-mic", logbuf.LevelDebug, "browser pcm captured", map[string]any{
				"call_id": callID,
				"len":     len(pcm),
				"rms":     logbuf.Round4(rms),
				"peak":    logbuf.Round4(peak),
			})
		}
		ac.cm.FeedCapturedPCM(pcm)
	})
	bridge.SetOnTerminalICE(func() {
		go sess.holdCallOnBridgeDetach(callID, bridge)
	})
	// The call can vanish (end/reject/teardown) between the registry check
	// above and this swap: setBridge reports it, and we answer 404 rather
	// than 200 with an SDP answer for a call that no longer exists (the
	// bridge it just built is closed by setBridge itself).
	if !sess.setBridge(callID, bridge) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no such call"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"sdp_answer": answer})
}

func (s *server) doAccept(sess *Session, w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	ac, ok := sess.reg.get(id)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no such call"})
		return
	}
	// ownerKey scopes the conflict bucket to the authenticated principal;
	// recordOwner is what the SPA compares against its own client id.
	ownerKey := s.ownerKey(r)
	recordOwner := clientID(r)
	owner := recordOwner

	// Only an inbound ringing call can be accepted. A stray accept for an
	// outbound/live call must not claim or tear it down.
	if !ac.cm.CanAcceptID(id) {
		// Retry by the owner of an already-accepted call is a no-op.
		if ac.cm.AlreadyAccepted(id) && s.broker.isOwnerOrUnclaimed(sess.id, id, owner) {
			writeJSON(w, http.StatusOK, map[string]any{"call": map[string]string{"callId": id}})
			return
		}
		writeJSON(w, http.StatusConflict, map[string]string{"error": "call is not in an acceptable state", "code": "not_acceptable"})
		return
	}

	// Reserve the bucket atomically for this specific call before the
	// ownership checks, closing the TOCTOU window between the check and the
	// commit. The reservation is released by the deferred cleanup on every
	// path that does not reach a successful setOwner, including panics.
	if !s.broker.ReserveOwner(ownerKey, id) {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "operator already on a call", "code": "operator_busy"})
		return
	}
	committed := false
	defer func() {
		if !committed {
			s.broker.ReleaseOwner(ownerKey, id)
		}
	}()
	if osid, oid, ok := s.broker.ownerActiveCall(ownerKey); ok && !(osid == sess.id && oid == id) {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "operator already on a call", "code": "operator_busy"})
		return
	}
	// Accept first, claim afterwards: committing the ownership before the
	// call is actually accepted would leave the bucket held by a call that
	// never got accepted when AcceptCall fails.
	if err := ac.cm.AcceptCall(r.Context(), id); err != nil {
		// AbortAccept is atomic: it rolls back only if the call is still
		// ringing, so a concurrent accept that already won is never torn down.
		aborted, accepted, gone := ac.cm.AbortAccept(r.Context(), id)
		switch {
		case aborted:
			sess.removeCall(id)
			s.broker.endCall(sess.id, id, string(core.EndCallReasonUserEnded))
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		case gone:
			// The call ended meanwhile: release the claim/registry slot.
			sess.removeCall(id)
			s.broker.endCall(sess.id, id, string(core.EndCallReasonUserEnded))
		case accepted:
			// Another accept won the race; keep its live call untouched.
		}
		writeJSON(w, http.StatusOK, map[string]any{"call": map[string]string{"callId": id}})
		return
	}
	if !s.broker.setOwner(id, recordOwner, ownerKey) {
		// Compensation: the call was accepted but could not be claimed; end it
		// so no accepted, unowned call lingers in the registry. When the call
		// is already owned by a different bucket, ending it would tear down
		// that bucket's live call — leave it untouched and just report the
		// conflict.
		if otherKey, ok := s.broker.callOwnerKey(id); !ok || otherKey == "" || otherKey == ownerKey {
			_ = ac.cm.EndCall(r.Context(), core.EndCallReasonUserEnded)
			sess.removeCall(id)
			s.broker.endCall(id, string(core.EndCallReasonUserEnded))
		}
		writeJSON(w, http.StatusConflict, map[string]string{"error": "claimed by another client"})
		return
	}
	committed = true
	s.broker.broadcastCallList()
	s.broker.emitIncomingClaimed(sess.id, id, recordOwner)
	writeJSON(w, http.StatusOK, map[string]any{"call": map[string]string{"callId": id}})
}

func (s *server) doReject(sess *Session, w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	owner := clientID(r)
	// Resolve the call through THIS session first: a callID from another
	// session must never be rejected/ended through this session's handler.
	ac, ok := sess.reg.get(id)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no such call"})
		return
	}
	if !s.broker.isOwnerOrUnclaimed(sess.id, id, owner) {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "claimed by another client", "code": "call_claimed"})
		return
	}
	_ = ac.cm.RejectCall(r.Context(), id, core.EndCallReasonDeclined)
	sess.removeCall(id)
	s.broker.endCall(sess.id, id, string(core.EndCallReasonDeclined))
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *server) doEndCall(sess *Session, w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	owner := clientID(r)
	// Resolve through THIS session: never end another session's call.
	ac, ok := sess.reg.get(id)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no such call"})
		return
	}
	if !s.broker.isOwnerOrUnclaimed(sess.id, id, owner) {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "claimed by another client", "code": "call_claimed"})
		return
	}
	_ = ac.cm.EndCallForID(r.Context(), id, core.EndCallReasonUserEnded)
	sess.removeCall(id)
	s.broker.endCall(sess.id, id, string(core.EndCallReasonUserEnded))
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]any{"status": "ok"})
}

func (s *server) handleReadyz(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	status := http.StatusOK
	state := "ok"
	if s.broker.Draining() {
		status = http.StatusServiceUnavailable
		state = "draining"
	}
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"status":      state,
		"activeCalls": s.broker.ActiveCallCount(),
		"maxTotal":    s.broker.MaxTotalCalls(),
	})
}

func (s *server) handleStats(w http.ResponseWriter, r *http.Request) {
	stats, ok := s.serverStatsSnapshot()
	if !ok {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "stats unavailable"})
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"activeCalls":   stats.ActiveCalls,
		"maxTotal":      stats.MaxTotal,
		"goroutines":    stats.Goroutines,
		"memoryBytes":   stats.MemoryBytes,
		"sysBytes":      stats.SysBytes,
		"gcPauseNs":     stats.GCPauseNs,
		"openFds":       stats.OpenFds,
		"droppedEvents": stats.DroppedEvents,
		"calls":         s.sessions.callStats(),
	})
}
func normalizePhone(p string) string {
	p = strings.TrimSpace(p)
	p = strings.TrimPrefix(p, "+")
	var b strings.Builder
	for _, c := range p {
		if c >= '0' && c <= '9' {
			b.WriteRune(c)
		}
	}
	return b.String()
}

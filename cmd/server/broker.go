package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type CallStatus string

const (
	StatusStarting  CallStatus = "starting"
	StatusRinging   CallStatus = "ringing"
	StatusConnected CallStatus = "connected"
	StatusEnded     CallStatus = "ended"
)

type CallRecord struct {
	SessionID string     `json:"sessionId"`
	CallID    string     `json:"callId"`
	Owner     *string    `json:"owner"`
	Direction string     `json:"direction"`
	Peer      string     `json:"peer"`
	StartedAt int64      `json:"startedAt"`
	Status    CallStatus `json:"status"`
	EndedAt   *int64     `json:"endedAt,omitempty"`
	EndReason string     `json:"endReason,omitempty"`

	// ownerKey is the principal-scoped conflict bucket: "user:<userID>" for an
	// authenticated principal, else "client:<clientID>" for an anonymous
	// caller, falling back to "client:<clientIP>" when no client id is
	// supplied. It is never serialized: clients only ever see Owner, which
	// the SPA compares against its own client id. Owner alone cannot be the
	// conflict bucket because a client-supplied id is spoofable across users.
	ownerKey string
}

// conflictKey returns the bucket used to detect that an operator is already on
// a call: the principal-scoped ownerKey when known, else the UI-facing owner
// (records created without an authenticated principal).
func (c *CallRecord) conflictKey() string {
	if c.ownerKey != "" {
		return c.ownerKey
	}
	if c.Owner != nil {
		return *c.Owner
	}
	return ""
}

type AuthSnapshot struct {
	State  string `json:"state"`
	Paired bool   `json:"paired"`
	QR     string `json:"qr,omitempty"`
}

type SessionInfo struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	JID    string `json:"jid"`
	State  string `json:"state"`
	Paired bool   `json:"paired"`
}

// authVerdict is the tri-state result of a keepalive revalidation. It lets a
// transient lookup failure (timeout, busy database, scan error) keep the
// stream open for up to maxTransientKeepalives (3) consecutive ticks instead
// of tearing down every stream during a brief outage, while a definitive
// invalid verdict still fails closed.
type authVerdict int

const (
	authValid authVerdict = iota
	authInvalid
	authTransient
)

// maxTransientKeepalives bounds how many consecutive authTransient verdicts a
// single stream may absorb. At the 20s keepalive interval that is ~60s of
// tolerated database stall before the stream is closed, so a wedged auth store
// cannot keep a possibly-dead principal connected indefinitely.
const maxTransientKeepalives = 3

type authChecker func(sessionID, keyID string) authVerdict

// ssePrincipal identifies the authenticated principal behind an SSE stream.
// Empty fields are unset; every stream opened by the SSE handler carries at
// least one of sessionID or keyID (plus userID), so revocation can target it.
type ssePrincipal struct {
	sessionID string
	keyID     string
	userID    string

	// keySessionID is the API key's session scope. Non-NULL means this stream
	// belongs to one session and must never receive frames from another one.
	// It is visibility data only: matches() keeps using sessionID/keyID/userID
	// so revocation by credential is unaffected.
	keySessionID sql.NullString

	// role and authDisabled scope call-list/history visibility only (see
	// canSeeCall). They deliberately do NOT participate in matches(): a
	// Revoke caller that only knows a sessionID or keyID must still select
	// every stream of that principal regardless of how it authenticated.
	role         string
	authDisabled bool
}

type subscriber struct {
	clientID  string
	sessionID string
	keyID     string
	userID    string

	// principal carries the full authenticated identity (including role and
	// authDisabled) for per-subscriber call-list visibility filtering.
	// sessionID/keyID/userID above stay in sync with it: matches() must keep
	// reading only those three.
	principal ssePrincipal

	// sessions restricts this stream to the listed session IDs (main's
	// per-connection ?sessions= scoping). nil means every session.
	sessions map[string]bool

	ch          chan []byte
	done        chan struct{}
	closeOnce   sync.Once
	chCloseOnce sync.Once

	// sendMu serializes sends on ch against closeCh. broadcast snapshots the
	// subscriber set under b.mu and releases it before sending, so unsubscribe
	// may close ch in that window; chClosed (guarded by sendMu) makes such a
	// late send a no-op instead of a panic.
	sendMu   sync.RWMutex
	chClosed bool
}

// closeCh closes the data channel exactly once. Safe to call concurrently
// and from multiple sites (unsubscribe and revokeMatching).
func (s *subscriber) closeCh() {
	s.chCloseOnce.Do(func() {
		s.sendMu.Lock()
		s.chClosed = true
		close(s.ch)
		s.sendMu.Unlock()
	})
}

// trySend performs a non-blocking send of data. It reports false when the
// subscriber's buffer is full or the channel was already closed.
func (s *subscriber) trySend(data []byte) bool {
	s.sendMu.RLock()
	defer s.sendMu.RUnlock()
	if s.chClosed {
		return false
	}
	select {
	case s.ch <- data:
		return true
	default:
		return false
	}
}

// close signals the serving goroutine that this subscriber was revoked. It is
// idempotent and safe to call concurrently. It never closes ch; only
// unsubscribe may do that.
func (s *subscriber) close() {
	s.closeOnce.Do(func() { close(s.done) })
}

// matches reports whether this subscriber is selected by the revocation
// predicate p. Empty p fields are wildcards; p is never entirely empty.
//
// IMPORTANT: matches compares ONLY sessionID/keyID/userID. The role and
// authDisabled fields on ssePrincipal are visibility-scoping data, never
// revocation criteria — including them would break partial-field Revoke
// calls (e.g. Revoke(ssePrincipal{sessionID: ...})). Keep it that way.
func (s *subscriber) matches(p ssePrincipal) bool {
	if p.sessionID != "" && s.sessionID != p.sessionID {
		return false
	}
	if p.keyID != "" && s.keyID != p.keyID {
		return false
	}
	if p.userID != "" && s.userID != p.userID {
		return false
	}
	return true
}

// wantsSession reports whether this subscriber is interested in sid.
func (s *subscriber) wantsSession(sid string) bool {
	if s.sessions == nil {
		return true
	}
	return s.sessions[sid]
}

// wantsEvent applies main's per-event session/owner scoping. call-list is
// handled separately by broadcastCallList (which also applies the principal
// visibility filter).
func (s *subscriber) wantsEvent(ev any) bool {
	m, ok := ev.(map[string]any)
	if !ok {
		return true
	}
	if t, ok := m["type"].(string); ok && t == "call-list" {
		return true
	}
	if sid, ok := m["sessionId"].(string); ok && sid != "" && !s.wantsSession(sid) {
		return false
	}
	// incoming-claimed is a global claim notice: every operator on the session
	// must clear its ringing entry, so it is exempt from the owner filter.
	if t, ok := m["type"].(string); ok && t == "incoming-claimed" {
		return true
	}
	// Owner-bearing events are only delivered to the owning client (empty
	// clientID = anonymous LAN client, which sees everything by design).
	if s.clientID != "" {
		if own, ok := m["owner"].(string); ok && own != "" && own != s.clientID {
			return false
		}
		if own, ok := m["owner"].(*string); ok && own != nil && *own != "" && *own != s.clientID {
			return false
		}
	}
	return true
}

// scopedEvent adapts one frame for a subscriber behind a session-scoped API
// key. Unscoped principals (cookies, admins, legacy keys) see it unchanged.
// A scoped subscriber never receives a frame tagged with another session —
// including call-status/incoming/auth-state — while aggregate frames are
// trimmed to its own session instead of dropped so its UI still has state.
// This is visibility filtering only: canSeeCall/ownerKey are untouched.
func scopedEvent(ev any, scope sql.NullString) (any, bool) {
	if !scope.Valid || scope.String == "" {
		return ev, true
	}
	m, ok := ev.(map[string]any)
	if !ok {
		return ev, true
	}
	if sid, ok := m["sessionId"].(string); ok && sid != "" && sid != scope.String {
		return nil, false
	}
	copyMap := func() map[string]any {
		cp := make(map[string]any, len(m))
		for k, v := range m {
			cp[k] = v
		}
		return cp
	}
	switch m["type"] {
	case "session-list":
		out := make([]any, 0)
		switch sessions := m["sessions"].(type) {
		case []SessionInfo:
			for _, si := range sessions {
				if si.ID == scope.String {
					out = append(out, si)
				}
			}
		case []any:
			for _, si := range sessions {
				if sm, ok := si.(map[string]any); ok {
					if id, _ := sm["id"].(string); id == scope.String {
						out = append(out, si)
					}
				}
			}
		}
		cp := copyMap()
		cp["sessions"] = out
		return cp, true
	case "call-list":
		out := make([]CallRecord, 0)
		switch calls := m["calls"].(type) {
		case []CallRecord:
			for _, c := range calls {
				if c.SessionID == scope.String {
					out = append(out, c)
				}
			}
		case []any:
			for _, c := range calls {
				if rec, ok := c.(CallRecord); ok && rec.SessionID == scope.String {
					out = append(out, rec)
				}
			}
		}
		cp := copyMap()
		cp["calls"] = out
		return cp, true
	}
	return ev, true
}

// writeScopedSSE writes one frame through the API-key scope filter.
func writeScopedSSE(w http.ResponseWriter, f http.Flusher, scope sql.NullString, ev any) {
	if scoped, ok := scopedEvent(ev, scope); ok {
		writeSSE(w, f, scoped)
	}
}

// callKey identifies a call by session and call id. Two different sessions
// must never share a slot (an inbound WhatsApp call id could in principle be
// reused across accounts), so the composite key is the map key.
type callKey struct {
	sessionID string
	callID    string
}

type Broker struct {
	mu            sync.RWMutex
	subs          map[*subscriber]struct{}
	calls         map[callKey]*CallRecord
	history       []CallRecord
	maxTotalCalls int
	totalActive   int
	draining      bool
	dropped       atomic.Int64

	// pending holds in-flight owner reservations (ownerKey→callID, with "" for
	// a call that has not been created yet). It closes the TOCTOU window
	// between an ownership check and the claim: ReserveOwner/ReleaseOwner
	// manipulate it under mu, and setOwner clears the bucket on commit.
	pending map[string]string

	SnapshotFn func() []any

	// keepaliveInterval bounds how long a stream may go without revalidating
	// its principal. Zero falls back to 20s.
	keepaliveInterval time.Duration

	// authCheck revalidates a stream's principal read-only. A verdict of
	// authInvalid closes the stream on the next keepalive; authTransient keeps
	// it open until maxTransientKeepalives consecutive transient verdicts are
	// reached. Nil disables revalidation.
	authCheck authChecker

	// revokeCh carries revocation predicates from Revoke to the single
	// consumer started by StartRevocations. It is bounded so a slow/absent
	// consumer can never block a caller.
	revokeCh chan ssePrincipal

	startOnce sync.Once

	// Cached SSE replay snapshot (H0-11). Recomputed only when dirty.
	snapshotMu    sync.RWMutex
	snapshot      []any
	snapshotDirty bool
	snapshotGen   uint64

	// computeMu serializes SnapshotFn computation to avoid double-compute
	// under contention.
	computeMu sync.Mutex

	// Dispatcher, when non-nil, receives every broadcast event for outbound
	// webhook delivery (Phase B). Dispatch must be non-blocking.
	Dispatcher EventDispatcher
}

func NewBroker() *Broker {
	return &Broker{
		subs:              map[*subscriber]struct{}{},
		calls:             map[callKey]*CallRecord{},
		pending:           map[string]string{},
		snapshotDirty:     true,
		snapshotGen:       0,
		keepaliveInterval: 20 * time.Second,
		revokeCh:          make(chan ssePrincipal, 1024),
	}
}

// SetMaxTotalCalls sets the global admission cap (0 = unlimited).
func (b *Broker) SetMaxTotalCalls(n int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.maxTotalCalls = n
}

func (b *Broker) tryAdmit() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.draining {
		return false
	}
	if b.maxTotalCalls > 0 && b.totalActive >= b.maxTotalCalls {
		return false
	}
	b.totalActive++
	return true
}

// SetDraining rejects new calls (used on shutdown so the drain window cannot
// admit a call that will never be terminated).
func (b *Broker) SetDraining(v bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.draining = v
}

// Draining reports whether the broker is shutting down and refusing new calls.
func (b *Broker) Draining() bool {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.draining
}

func (b *Broker) releaseAdmission() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.totalActive > 0 {
		b.totalActive--
	}
}

func (b *Broker) ActiveCallCount() int {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.totalActive
}

func (b *Broker) MaxTotalCalls() int {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.maxTotalCalls
}

// DroppedEvents counts SSE events dropped because a subscriber's buffer was
// full (slow client). Exposed by /api/stats for observability.
func (b *Broker) DroppedEvents() int64 { return b.dropped.Load() }

// subscribeWithPrincipal is the shared subscribe path. Both the
// principal-bound Subscribe (security) and the session-scoped subscribe
// (main) funnel through it so a stream carries identity AND session scope.
func (b *Broker) subscribeWithPrincipal(clientID string, p ssePrincipal, sessions []string) *subscriber {
	s := &subscriber{
		clientID:  clientID,
		sessionID: p.sessionID,
		keyID:     p.keyID,
		userID:    p.userID,
		principal: p,
		ch:        make(chan []byte, 128),
		done:      make(chan struct{}),
	}
	if len(sessions) > 0 {
		s.sessions = make(map[string]bool, len(sessions))
		for _, sid := range sessions {
			s.sessions[sid] = true
		}
	}
	b.mu.Lock()
	b.subs[s] = struct{}{}
	b.mu.Unlock()
	return s
}

// Subscribe registers an SSE subscriber bound to the authenticated principal.
// The caller owns the returned subscriber and must call unsubscribe exactly
// once when the stream ends.
func (b *Broker) Subscribe(clientID string, p ssePrincipal) *subscriber {
	return b.subscribeWithPrincipal(clientID, p, nil)
}

// subscribe is the session-scoped form retained from main. It opens a stream
// with no authenticated principal (LAN-trust mode) restricted to sessions.
func (b *Broker) subscribe(clientID string, sessions []string) *subscriber {
	return b.subscribeWithPrincipal(clientID, ssePrincipal{}, sessions)
}

// unsubscribe removes s and closes its data channel. It is idempotent: if s is
// already gone (e.g. removed by Revoke) it does nothing, so a revoked stream's
// channel is never closed twice. closeCh is safe against a concurrent send
// because sends go through trySend (sendMu/chClosed).
func (b *Broker) unsubscribe(s *subscriber) {
	b.mu.Lock()
	if _, ok := b.subs[s]; ok {
		delete(b.subs, s)
		s.closeCh()
	}
	b.mu.Unlock()
}

// Revoke enqueues a non-blocking revocation. Empty fields are wildcards; at
// least one field must be set. When the queue is full the request is dropped
// and logged: revocation is also enforced by the keepalive revalidation, so a
// dropped hint cannot keep a dead stream alive indefinitely.
//
// Limitation: streams opened in auth-disabled (dev) mode carry no sessionID or
// keyID, so they are not revalidated by keepalive and a dropped revocation
// hint cannot be recovered for them. Dev mode is insecure by design.
func (b *Broker) Revoke(p ssePrincipal) {
	if p.sessionID == "" && p.keyID == "" && p.userID == "" {
		return
	}
	select {
	case b.revokeCh <- p:
	default:
		slog.Default().Warn("revocation queue full, dropping",
			"sessionId", p.sessionID, "keyId", p.keyID, "userId", p.userID)
	}
}

// StartRevocations starts the single revocation consumer. It closes matching
// streams and removes them from the subscription set; it never closes sub.ch
// (unsubscribe owns that). Safe to call more than once.
func (b *Broker) StartRevocations(ctx context.Context) {
	if ctx == nil {
		ctx = context.Background()
	}
	b.startOnce.Do(func() {
		go func() {
			defer func() {
				if r := recover(); r != nil {
					slog.Error("revocation worker panic", "panic", r)
				}
			}()
			for {
				select {
				case <-ctx.Done():
					return
				case p := <-b.revokeCh:
					b.revokeMatching(p)
				}
			}
		}()
	})
}

func (b *Broker) revokeMatching(p ssePrincipal) {
	var matched []*subscriber
	b.mu.Lock()
	for s := range b.subs {
		if s.matches(p) {
			delete(b.subs, s)
			s.closeCh()
			matched = append(matched, s)
		}
	}
	b.mu.Unlock()
	// Close outside the lock: closing done only unblocks the serving goroutine.
	for _, s := range matched {
		s.close()
	}
}

func (b *Broker) broadcast(ev any) {
	// call-list frames are filtered per subscriber (principal visibility,
	// raw owner and session scope) in broadcastCallList, which also owns the
	// single server-side Dispatcher delivery for that event.
	if m, ok := ev.(map[string]any); ok {
		if t, _ := m["type"].(string); t == "call-list" {
			b.broadcastCallList()
			return
		}
	}

	if b.Dispatcher != nil {
		if m, ok := ev.(map[string]any); ok {
			if t, ok := m["type"].(string); ok {
				b.Dispatcher.Dispatch(t, ev)
			}
		}
	}

	data, err := json.Marshal(ev)
	if err != nil {
		return
	}

	// Snapshot the subscriber set under RLock and send outside it, so a slow
	// or contended receiver never blocks Subscribe/unsubscribe/Revoke.
	b.mu.RLock()
	subs := make([]*subscriber, 0, len(b.subs))
	for s := range b.subs {
		subs = append(subs, s)
	}
	b.mu.RUnlock()
	for _, s := range subs {
		if !s.wantsEvent(ev) {
			continue
		}
		payload := data
		if s.principal.keySessionID.Valid && s.principal.keySessionID.String != "" {
			scoped, ok := scopedEvent(ev, s.principal.keySessionID)
			if !ok {
				continue
			}
			payload, err = json.Marshal(scoped)
			if err != nil {
				continue
			}
		}
		if !s.trySend(payload) {
			b.dropped.Add(1)
			slog.Default().Warn("dropped broadcast frame", "subscriber", s.clientID)
		}
	}
}

func (b *Broker) emitAuthState(sessionID string, a AuthSnapshot) {
	b.broadcast(map[string]any{
		"type": "auth-state", "sessionId": sessionID,
		"paired": a.Paired, "state": a.State, "qr": a.QR,
	})
	b.invalidateSnapshot()
}

func (b *Broker) emitSessionList(sessions []SessionInfo) {
	b.broadcast(map[string]any{"type": "session-list", "sessions": sessions})
	b.invalidateSnapshot()
}

func (b *Broker) emitSessionQR(sessionID, qr string) {
	b.broadcast(map[string]any{"type": "session-qr", "sessionId": sessionID, "qr": qr})
	b.invalidateSnapshot()
}

func (b *Broker) upsertCall(r CallRecord) {
	b.mu.Lock()
	cp := r
	key := callKey{r.SessionID, r.CallID}
	// A state-change rebuild (session.wireCall) copies only the UI-facing
	// Owner, so carry the principal-scoped bucket over instead of dropping it.
	if prev, ok := b.calls[key]; ok && cp.ownerKey == "" && cp.Owner != nil {
		cp.ownerKey = prev.ownerKey
	}
	b.calls[key] = &cp
	b.mu.Unlock()
	b.broadcastCallList()
	b.broadcast(map[string]any{
		"type": "call-status", "sessionId": r.SessionID, "id": r.CallID, "owner": r.Owner,
		"status": r.Status, "peer": r.Peer, "direction": r.Direction, "startedAt": r.StartedAt,
	})
}

// getCall looks up a call. Two forms are accepted for merge compatibility:
//   - getCall(sessionID, callID): the precise composite-key lookup;
//   - getCall(callID): a lookup by call id alone (first matching session).
func (b *Broker) getCall(args ...string) (*CallRecord, bool) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	if len(args) >= 2 {
		c, ok := b.calls[callKey{args[0], args[1]}]
		if !ok {
			return nil, false
		}
		cp := *c
		return &cp, true
	}
	if len(args) == 1 {
		for _, c := range b.calls {
			if c.CallID == args[0] {
				cp := *c
				return &cp, true
			}
		}
	}
	return nil, false
}

// ReserveOwner atomically reserves the conflict bucket ownerKey for callID.
// It fails when the bucket is already held by an in-flight reservation for a
// different call, or by an active (non-ended) call of a different callID.
// callID may be empty for a call that does not exist yet; an empty-callID
// reservation is exclusive so two concurrent starts for one operator cannot
// both pass. On success the reservation is recorded in pending until setOwner
// commits the claim or ReleaseOwner cancels it.
func (b *Broker) ReserveOwner(ownerKey, callID string) bool {
	if ownerKey == "" {
		return true
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if held, ok := b.pending[ownerKey]; ok && (callID == "" || held != callID) {
		return false
	}
	for k, c := range b.calls {
		if k.callID != callID && c.Status != StatusEnded && c.conflictKey() == ownerKey {
			return false
		}
	}
	b.pending[ownerKey] = callID
	return true
}

// ReleaseOwner cancels an in-flight reservation for ownerKey, but only when it
// belongs to callID (empty callID matches an empty reservation). It is a no-op
// after setOwner has already cleared the bucket.
func (b *Broker) ReleaseOwner(ownerKey, callID string) {
	if ownerKey == "" {
		return
	}
	b.mu.Lock()
	if held, ok := b.pending[ownerKey]; ok && held == callID {
		delete(b.pending, ownerKey)
	}
	b.mu.Unlock()
}

// setOwner claims a call for owner (the UI-facing client id) and records the
// principal-scoped bucket used by ownerActiveCall. Two call shapes are
// accepted, distinguished by whether the composite key exists:
//   - (sessionID, callID, owner): main's scoped claim; leaves ownerKey intact;
//   - (callID, owner, ownerKey): the principal-scoped claim, which refuses a
//     cross-principal claim and clears the pending reservation on commit.
func (b *Broker) setOwner(args ...string) bool {
	if len(args) != 3 {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if c, ok := b.calls[callKey{args[0], args[1]}]; ok {
		// (sessionID, callID, owner) — scoped form from main.
		owner := args[2]
		if c.Owner != nil && *c.Owner != owner {
			return false
		}
		c.Owner = &owner
		if c.ownerKey != "" {
			if held, ok := b.pending[c.ownerKey]; ok && (held == "" || held == args[1]) {
				delete(b.pending, c.ownerKey)
			}
		}
		return true
	}
	// (callID, owner, ownerKey) — principal-scoped form from security.
	id, owner, ownerKey := args[0], args[1], args[2]
	for k, c := range b.calls {
		if k.callID != id {
			continue
		}
		if c.ownerKey != "" && c.ownerKey != ownerKey {
			return false
		}
		c.Owner = &owner
		c.ownerKey = ownerKey
		if held, ok := b.pending[ownerKey]; ok && (held == "" || held == id) {
			delete(b.pending, ownerKey)
		}
		return true
	}
	return false
}

// isOwnerOrUnclaimed reports whether owner may act on id: either the call has
// no owner yet, or it is already owned by owner. Unlike setOwner it does not
// claim an unowned call, so only an existing owner (or a never-claimed call)
// can reject/end it.
func (b *Broker) isOwnerOrUnclaimed(sessionID, callID, owner string) bool {
	b.mu.RLock()
	defer b.mu.RUnlock()
	c, ok := b.calls[callKey{sessionID, callID}]
	if !ok {
		return true
	}
	if c.Owner == nil {
		return true
	}
	return *c.Owner == owner
}

// ownerActiveCall reports the (sessionID, callID) of the live call claimed by
// the given conflict bucket, or ok=false when the operator is idle. The bucket
// is the principal-scoped ownerKey when known, falling back to the raw owner
// for calls created without one.
func (b *Broker) ownerActiveCall(owner string) (string, string, bool) {
	if owner == "" {
		return "", "", false
	}
	b.mu.RLock()
	defer b.mu.RUnlock()
	for k, c := range b.calls {
		if c.Owner != nil && c.Status != StatusEnded && c.conflictKey() == owner {
			return k.sessionID, k.callID, true
		}
	}
	return "", "", false
}

// ownerActiveCallKey is the single-result form of ownerActiveCall: it returns
// only the call ID for callers that just need "is this operator busy?" and do
// not need the session. Kept as a convenience for legacy callers.
func (b *Broker) ownerActiveCallKey(owner string) string {
	_, callID, _ := b.ownerActiveCall(owner)
	return callID
}

// callOwnerKey reports the conflict bucket currently recorded for a call.
func (b *Broker) callOwnerKey(id string) (string, bool) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	for k, c := range b.calls {
		if k.callID == id && c != nil {
			return c.ownerKey, true
		}
	}
	return "", false
}

// endCall terminates a call. It accepts (sessionID, callID, reason) or, for
// compatibility, (callID, reason) — the latter searches all sessions for the
// call id.
func (b *Broker) endCall(args ...string) {
	var sessionID, callID, reason string
	switch len(args) {
	case 3:
		sessionID, callID, reason = args[0], args[1], args[2]
	case 2:
		callID, reason = args[0], args[1]
	default:
		return
	}
	b.mu.Lock()
	if len(args) == 2 {
		for k := range b.calls {
			if k.callID == callID {
				sessionID = k.sessionID
				break
			}
		}
	}
	key := callKey{sessionID, callID}
	c, ok := b.calls[key]
	if !ok {
		b.mu.Unlock()
		return
	}
	now := time.Now().UnixMilli()
	c.Status = StatusEnded
	c.EndedAt = &now
	c.EndReason = reason
	ended := *c
	delete(b.calls, key)
	b.history = append(b.history, ended)
	if len(b.history) > 1000 {
		trimmed := make([]CallRecord, 1000)
		copy(trimmed, b.history[len(b.history)-1000:])
		b.history = trimmed
	}
	owner := c.Owner
	sid := c.SessionID
	peer := ended.Peer
	direction := ended.Direction
	b.mu.Unlock()

	b.broadcast(map[string]any{
		"type": "call-ended", "sessionId": sid, "id": callID, "owner": owner,
		"peer": peer, "direction": direction, "reason": reason, "endedAt": now,
	})
	b.broadcastCallList()
}

func (b *Broker) broadcastCallList() {
	b.mu.RLock()
	calls := make([]CallRecord, 0, len(b.calls))
	for _, c := range b.calls {
		calls = append(calls, *c)
	}
	subs := make([]*subscriber, 0, len(b.subs))
	for s := range b.subs {
		subs = append(subs, s)
	}
	b.mu.RUnlock()

	// Webhooks get exactly ONE dispatch with the FULL list: Dispatcher
	// delivery is server-side, not bound to a browser principal.
	if b.Dispatcher != nil {
		b.Dispatcher.Dispatch("call-list", map[string]any{"type": "call-list", "calls": calls})
	}

	// RESIDUAL (owner exposure): call-status and the session events still
	// carry the raw Owner (UI client id) to every subscriber. That exposes an
	// opaque identifier used for own-call detection, not a credential, so it
	// cannot be replayed to claim a call (claims are authorized by ownerKey).
	// call-list itself is filtered per subscriber below.
	for _, s := range subs {
		list := make([]CallRecord, 0, len(calls))
		for _, c := range calls {
			// Principal visibility (security): admin/auth-disabled see all,
			// operators only their own principal bucket.
			if !s.principal.authDisabled && s.principal.role != "admin" &&
				!canSeeCall(s.principal.role, s.principal.userID, s.principal.authDisabled, c.ownerKey) {
				continue
			}
			// Raw owner filter (main): hide other operators' calls. Admin and
			// auth-disabled streams are exempt, matching their visibility.
			if !s.principal.authDisabled && s.principal.role != "admin" &&
				c.Owner != nil && s.clientID != "" && *c.Owner != s.clientID {
				continue
			}
			// Session scoping (main's per-connection ?sessions=).
			if !s.wantsSession(c.SessionID) {
				continue
			}
			list = append(list, c)
		}
		frame := map[string]any{"type": "call-list", "calls": list}
		scoped, ok := scopedEvent(frame, s.principal.keySessionID)
		if !ok {
			continue
		}
		data, err := json.Marshal(scoped)
		if err != nil {
			continue
		}
		if !s.trySend(data) {
			b.dropped.Add(1)
			slog.Default().Warn("dropped broadcast frame", "subscriber", s.clientID)
		}
	}
}

func (b *Broker) emitIncoming(sessionID, id, peer string) {
	b.broadcast(map[string]any{
		"type": "incoming", "sessionId": sessionID, "id": id, "peer": peer, "offeredAt": time.Now().UnixMilli(),
	})
}

func (b *Broker) emitIncomingClaimed(sessionID, id, owner string) {
	b.broadcast(map[string]any{"type": "incoming-claimed", "sessionId": sessionID, "id": id, "owner": owner})
}

// historyRows returns up to limit ended-call rows (newest first), optionally
// scoped to sessionID. visible, when supplied and non-nil, is applied during
// the scan BEFORE the limit: a row failing the predicate consumes no slot, so
// callers get up to limit *visible* rows.
func (b *Broker) historyRows(sessionID string, limit int, visible ...func(*CallRecord) bool) []CallRecord {
	b.mu.RLock()
	defer b.mu.RUnlock()
	rows := make([]CallRecord, 0, limit)
	for i := len(b.history) - 1; i >= 0 && len(rows) < limit; i-- {
		if sessionID != "" && b.history[i].SessionID != sessionID {
			continue
		}
		if len(visible) > 0 && visible[0] != nil {
			rec := b.history[i]
			if !visible[0](&rec) {
				continue
			}
		}
		rows = append(rows, b.history[i])
	}
	return rows
}

// Snapshot returns the cached SSE replay snapshot, recomputing via SnapshotFn
// when dirty (H0-11). Safe for concurrent use.
func (b *Broker) Snapshot() []any {
	b.snapshotMu.RLock()
	if !b.snapshotDirty && b.snapshot != nil {
		out := append([]any(nil), b.snapshot...)
		b.snapshotMu.RUnlock()
		return out
	}
	b.snapshotMu.RUnlock()

	// Serialize computation to avoid double SnapshotFn calls under contention.
	b.computeMu.Lock()
	defer b.computeMu.Unlock()

	// Re-check cache after acquiring computeMu.
	b.snapshotMu.RLock()
	if !b.snapshotDirty && b.snapshot != nil {
		out := append([]any(nil), b.snapshot...)
		b.snapshotMu.RUnlock()
		return out
	}
	gen := b.snapshotGen
	b.snapshotMu.RUnlock()

	// Compute outside snapshotMu so invalidations aren't blocked (M4).
	var evs []any
	if b.SnapshotFn != nil {
		evs = b.SnapshotFn()
	}

	b.snapshotMu.Lock()
	defer b.snapshotMu.Unlock()
	// Re-check: another goroutine may have recomputed while we were unlocked.
	if !b.snapshotDirty && b.snapshot != nil {
		return append([]any(nil), b.snapshot...)
	}
	// Only cache if no invalidation occurred during compute.
	if b.snapshotGen == gen {
		b.snapshot = evs
		b.snapshotDirty = false
	}
	if evs == nil {
		return nil
	}
	return append([]any(nil), evs...)
}

// invalidateSnapshot marks the cached SSE snapshot stale.
func (b *Broker) invalidateSnapshot() {
	b.snapshotMu.Lock()
	b.snapshotGen++
	b.snapshotDirty = true
	b.snapshot = nil
	b.snapshotMu.Unlock()
}

// serveSSEWithPrincipal streams events for the authenticated principal p,
// scoped to the sessions requested via ?sessions= (main). The stream ends when
// the request is canceled, when the subscriber is revoked (sub.done), or when
// a keepalive revalidation reports the principal invalid. Revalidation is
// read-only: a transient lookup failure is tolerated for at most
// maxTransientKeepalives consecutive ticks, then the stream is closed.
func (b *Broker) serveSSEWithPrincipal(w http.ResponseWriter, r *http.Request, clientID string, p ssePrincipal) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("Access-Control-Allow-Origin", "*")

	var sessions []string
	if v := r.URL.Query().Get("sessions"); v != "" {
		for _, sid := range strings.Split(v, ",") {
			sid = strings.TrimSpace(sid)
			if sid != "" {
				sessions = append(sessions, sid)
			}
		}
	}

	sub := b.subscribeWithPrincipal(clientID, p, sessions)
	defer b.unsubscribe(sub)

	if snap := b.Snapshot(); snap != nil {
		for _, ev := range snap {
			if !sub.wantsEvent(ev) {
				continue
			}
			writeScopedSSE(w, flusher, p.keySessionID, ev)
		}
	}
	// Send the current call list only to this new subscriber instead of
	// broadcasting to all subscribers (avoids O(subs) per connect). Scoped to
	// the connecting principal's visibility (canSeeCall) and to the requested
	// sessions, under the same RLock as the copy.
	b.mu.RLock()
	list := make([]CallRecord, 0, len(b.calls))
	for _, c := range b.calls {
		if !canSeeCall(p.role, p.userID, p.authDisabled, c.ownerKey) {
			continue
		}
		if !sub.wantsSession(c.SessionID) {
			continue
		}
		list = append(list, *c)
	}
	b.mu.RUnlock()
	writeScopedSSE(w, flusher, p.keySessionID, map[string]any{"type": "call-list", "calls": list})

	interval := b.keepaliveInterval
	if interval <= 0 {
		interval = 20 * time.Second
	}
	keepalive := time.NewTicker(interval)
	defer keepalive.Stop()

	// transient counts consecutive inconclusive revalidations for this
	// stream. Any definitive verdict resets or ends it.
	transient := 0

	for {
		select {
		case <-r.Context().Done():
			return
		case <-sub.done:
			// Revoked: the principal lost its session or key.
			return
		case data, ok := <-sub.ch:
			if !ok {
				return
			}
			if _, err := w.Write(append(append([]byte("data: "), data...), '\n', '\n')); err != nil {
				return
			}
			flusher.Flush()
		case <-keepalive.C:
			if b.authCheck != nil && (p.sessionID != "" || p.keyID != "") {
				switch b.authCheck(p.sessionID, p.keyID) {
				case authValid:
					transient = 0
				case authInvalid:
					slog.Default().Debug("keepalive revalidation failed: principal invalid",
						"sessionID", p.sessionID, "keyID", p.keyID)
					return
				case authTransient:
					transient++
					if transient >= maxTransientKeepalives {
						slog.Default().Warn("keepalive revalidation kept failing; closing stream",
							"sessionID", p.sessionID, "keyID", p.keyID, "consecutive", transient)
						return
					}
					// Inconclusive lookup: only the DB verdict is deferred.
					// Still emit this tick's ping so the client sees liveness,
					// then retry the revalidation on the next tick.
					slog.Default().Debug("keepalive revalidation inconclusive; deferring verdict",
						"sessionID", p.sessionID, "keyID", p.keyID, "consecutive", transient)
				}
			}
			if _, err := w.Write([]byte(": ping\n\n")); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

// serveSSE is the LAN-trust (auth-less) form retained from main. It opens a
// session-scoped stream with no authenticated principal, so visibility
// filtering is disabled.
func (b *Broker) serveSSE(w http.ResponseWriter, r *http.Request, clientID string) {
	b.serveSSEWithPrincipal(w, r, clientID, ssePrincipal{authDisabled: true})
}

func writeSSE(w http.ResponseWriter, f http.Flusher, ev any) {
	data, _ := json.Marshal(ev)
	w.Write(append(append([]byte("data: "), data...), '\n', '\n'))
	f.Flush()
}

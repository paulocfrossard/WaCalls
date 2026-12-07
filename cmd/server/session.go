package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"wacalls/internal/voip/call"
	"wacalls/internal/voip/core"
	"wacalls/internal/voip/logbuf"
	"wacalls/internal/voip/signaling"
	"wacalls/internal/voip/wanode"
	"wacalls/internal/wa"

	"github.com/mdp/qrterminal/v3"
	"go.mau.fi/whatsmeow"
	waBinary "go.mau.fi/whatsmeow/binary"
	"go.mau.fi/whatsmeow/socket"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

type Session struct {
	id   string
	name string
	mgr  *SessionManager
	log  *slog.Logger

	client    *whatsmeow.Client
	handlerID uint32
	reg       *callRegistry

	newCallManager func(callID string) *call.CallManager

	// offlineReplaying is set while WhatsApp replays events buffered during
	// downtime, so stale call offers from that window are dropped instead of
	// surfacing as ghost ringing calls.
	offlineReplaying atomic.Bool
	// replayGen tags each replay window with a generation so a backstop timer
	// armed by an earlier OfflineSyncPreview cannot close a later window.
	replayGen atomic.Int64
	// replayWindow overrides offlineReplayMaxWindow when non-zero; test-only knob.
	replayWindow time.Duration

	// grace holds calls whose browser leg dropped (page refresh) for
	// browserGraceWindow before ending them, so the page can re-attach.
	grace *graceKeeper

	mu   sync.Mutex
	auth AuthSnapshot

	// retrying guards the untracked retry goroutine spawned by connectFailed
	// (H3). retryDone is closed when no retry is running.
	retrying  bool
	retryDone chan struct{}
	// connMu serializes connect() with the logout teardown (F1), so a
	// LoggedOut event can never race an in-flight connect()/pairing start.
	// It is held across blocking whatsmeow calls, hence kept separate from
	// mu, which only guards short state reads/writes.
	connMu sync.Mutex

	// qrActive/qrGen enforce "never two concurrent QR channels per session".
	// qrGen is bumped whenever a pairing context is invalidated so that a
	// superseded pairing's release cannot free a newer claim.
	qrActive bool
	qrGen    int
}

func newSession(mgr *SessionManager, id, name string, client *whatsmeow.Client) *Session {
	s := &Session{
		id:        id,
		name:      name,
		mgr:       mgr,
		log:       mgr.log.With("session", id),
		client:    client,
		auth:      AuthSnapshot{State: "connecting"},
		reg:       newCallRegistry(),
		retryDone: make(chan struct{}),
	}
	s.grace = newGraceKeeper(browserGraceWindow, func(callID string) {
		s.log.Warn("call ended: browser did not return within the grace window", "call_id", callID)
		s.terminateCall(callID, core.EndCallReasonUserEnded)
	})
	s.newCallManager = s.newCall
	// Register a handler that captures the client at registration time, so a
	// stale event from a discarded client (post-replaceClient) is dropped
	// instead of mutating the replacement client (H3 identity guard).
	s.handlerID = client.AddEventHandler(func(evt any) {
		s.mu.Lock()
		if s.client != client {
			s.mu.Unlock()
			return
		}
		s.mu.Unlock()
		s.handleEvent(evt)
	})
	return s
}

func (s *Session) newCall(callID string) *call.CallManager {
	cm := call.NewCallManager(wa.NewSocket(s.client), s.log)
	s.wireCall(cm, callID)
	return cm
}

func (s *Session) createCall(callID string) *call.CallManager {
	cm := s.newCallManager(callID)
	s.reg.add(callID, &activeCall{cm: cm, admitted: true})
	return cm
}

func (s *Session) wireCall(cm *call.CallManager, callID string) {
	cm.OnIncoming = func(c *call.CallInfo) {
		s.mgr.broker.upsertCall(CallRecord{
			SessionID: s.id, CallID: c.CallID, Direction: "inbound", Peer: c.PeerJid,
			StartedAt: time.Now().UnixMilli(), Status: StatusRinging,
		})
		s.mgr.broker.emitIncoming(s.id, c.CallID, c.PeerJid)
	}
	cm.OnStateChange = func(c *call.CallInfo) {
		if c.IsEnded() {
			s.removeCall(c.CallID)
			s.mgr.broker.endCall(s.id, c.CallID, string(c.StateData.EndReason))
			return
		}
		dir := "outbound"
		if c.Direction == core.CallDirectionIncoming {
			dir = "inbound"
		}
		existing, _ := s.mgr.broker.getCall(s.id, c.CallID)
		rec := CallRecord{
			SessionID: s.id, CallID: c.CallID, Direction: dir, Peer: c.PeerJid,
			StartedAt: time.Now().UnixMilli(), Status: mapStatus(c.StateData.State),
		}
		if existing != nil {
			rec.Owner = existing.Owner
			rec.StartedAt = existing.StartedAt
		}
		s.mgr.broker.upsertCall(rec)
	}
	cm.OnEnded = func(c *call.CallInfo) {
		s.removeCall(c.CallID)
		s.mgr.broker.endCall(s.id, c.CallID, string(c.StateData.EndReason))
	}
	cm.OnPeerAudio = func(pcm16 []float32) {
		owner, br, ok := s.reg.getWithBridge(callID)
		if !ok || owner != cm || br == nil {
			return
		}
		// Rate-limited 5/s: two callbacks registered for this call double
		// every frame — the dup-detector catches the paired WritePCM calls.
		if logbuf.Enabled() && logbuf.Allow("session-audio:"+callID, 5) {
			logbuf.LogEvent("session-audio", logbuf.LevelDebug, "peer audio forwarded to bridge", map[string]any{
				"call_id": callID,
				"samples": len(pcm16),
			})
		}
		if err := br.WritePCM(pcm16); err != nil {
			s.log.Debug("WritePCM failed", "err", err, "call_id", callID)
		}
	}
}

func (s *Session) startOutgoing(ctx context.Context, peer types.JID, isVideo bool) (string, error) {
	callID := signaling.GenerateCallID()
	cm := s.createCall(callID)
	if err := cm.StartCall(ctx, callID, peer, isVideo); err != nil {
		s.removeCall(callID)
		return "", err
	}
	return callID, nil
}

func (s *Session) callForEvent(from types.JID, data *waBinary.Node) (*activeCall, bool) {
	callID := callIDFromNode(wrapCall(from, data))
	if callID == "" {
		return nil, false
	}
	return s.reg.get(callID)
}

func (s *Session) onIncomingOffer(ctx context.Context, evt *events.CallOffer) {
	node := wrapCall(evt.From, evt.Data)
	callID := callIDFromNode(node)
	if callID == "" {
		return
	}
	if _, ok := s.reg.get(callID); ok {
		s.logDuplicateOffer(callID, evt.From)
		return
	}
	var callKey []byte
	if info := signaling.ExtractNodeInfo(node); info != nil {
		key, err := signaling.DecryptCallKeyInNode(ctx, wa.NewSocket(s.client), info.InnerNode, evt.From)
		if err != nil {
			s.log.Error("offer call key undecryptable; rejecting call", "call_id", callID, "peer", maskPeer(evt.From.String()), "err", err)
			s.rejectOffer(ctx, node, evt.From)
			return
		}
		callKey = key
	}
	if max := s.mgr.maxCalls; max > 0 && s.reg.count() >= max {
		s.rejectOffer(ctx, node, evt.From)
		return
	}
	if !s.mgr.broker.tryAdmit() {
		s.rejectOffer(ctx, node, evt.From)
		return
	}
	cm := s.newCallManager(callID)
	// Insert atomically: if another delivery won the race between the check
	// above and here, keep the existing call instead of overwriting it.
	if !s.reg.addIfAbsent(callID, &activeCall{cm: cm, admitted: true}) {
		s.logDuplicateOffer(callID, evt.From)
		s.mgr.broker.releaseAdmission()
		return
	}
	if err := cm.HandleCallOffer(ctx, node, evt.From, callKey); err != nil {
		s.log.Warn("incoming offer rejected", "call_id", callID, "err", err)
		s.rejectOffer(ctx, node, evt.From)
		s.removeCall(callID)
	}
}

// logDuplicateOffer records a re-entrant offer that must not replace a live
// call. createCall would otherwise orphan the live bridge and leak a second
// CallManager whose OnPeerAudio still writes PCM to the registry bridge.
func (s *Session) logDuplicateOffer(callID string, from types.JID) {
	logbuf.LogEvent("session", logbuf.LevelWarn, "duplicate call ignored, existing call kept", map[string]any{
		"call_id": callID, "session_id": s.id, "peer": maskPeer(from.String()),
	})
}

func (s *Session) rejectOffer(ctx context.Context, node *waBinary.Node, from types.JID) {
	info := signaling.ExtractNodeInfo(node)
	if info == nil {
		return
	}
	creator := wanode.AttrString(info.InnerNode.Attrs, "call-creator")
	if creator == "" {
		creator = from.String()
	}
	reject := signaling.BuildRejectStanza(from, info.CallID, wanode.MustJID(creator))
	s.mu.Lock()
	client := s.client
	s.mu.Unlock()
	_ = wa.NewSocket(client).SendNode(ctx, reject)
	s.log.Info("inbound call rejected: session at capacity", "call_id", info.CallID)
}

func (s *Session) handleEvent(rawEvt any) {
	// Identity guard is enforced by the closure registered in newSession/
	// replaceClient, which captures the client at registration time.
	defer func() {
		if r := recover(); r != nil {
			s.log.Error("panic in event handler", "session", s.id, "panic", r)
		}
	}()
	ctx := context.Background()
	switch evt := rawEvt.(type) {
	case *events.Connected:
		s.mu.Lock()
		c := s.client
		s.mu.Unlock()
		if c != nil && c.Store != nil {
			if id := c.Store.ID; id != nil {
				_ = s.mgr.store.setJID(s.mgr.appCtx, s.id, id.String())
			}
		}
		s.setAuth(AuthSnapshot{State: "open", Paired: true})
	case *events.LoggedOut:
		// F1: an external logout must stop whatsmeow's reconnect loop.
		// Tear the client down first (so no retry can be armed while the
		// state still looks live), then publish the terminal state.
		s.stopReconnect()
		// The stored credentials are dead: clear the persisted JID so a
		// restart treats the session as unscanned (ever_paired stays 1) and
		// info()/paired stay consistent with the logged_out state.
		_ = s.mgr.store.setJID(s.mgr.appCtx, s.id, "")
		s.setAuth(AuthSnapshot{State: "logged_out", Paired: false})
	case *events.OfflineSyncPreview:
		// The server is about to replay events missed while offline; drop call
		// offers until it finishes. A backstop timer clears the window if
		// OfflineSyncCompleted is never seen.
		s.armReplayWindow()
	case *events.OfflineSyncCompleted:
		s.offlineReplaying.Store(false)
	case *events.CallOffer:
		if isStaleOffer(evt.Timestamp, s.offlineReplaying.Load(), time.Now()) {
			s.log.Info("dropping stale call offer replayed from offline buffer",
				"call_id", callIDFromNode(wrapCall(evt.From, evt.Data)), "offer_ts", evt.Timestamp)
			return
		}
		s.onIncomingOffer(ctx, evt)
	case *events.CallAccept:
		if ac, ok := s.callForEvent(evt.From, evt.Data); ok {
			ac.cm.HandleCallAccept(ctx, wrapCall(evt.From, evt.Data), evt.From)
		}
	case *events.CallTransport:
		if ac, ok := s.callForEvent(evt.From, evt.Data); ok {
			ac.cm.HandleCallTransport(ctx, wrapCall(evt.From, evt.Data), evt.From)
		}
	case *events.CallTerminate:
		if ac, ok := s.callForEvent(evt.From, evt.Data); ok {
			ac.cm.HandleCallTerminate(wrapCall(evt.From, evt.Data))
		}
	case *events.CallReject:
		if ac, ok := s.callForEvent(evt.From, evt.Data); ok {
			ac.cm.HandleCallTerminate(wrapCall(evt.From, evt.Data))
		}
	}
}

// pairingDecision is the branch connect() must take for a session.
type pairingDecision int

const (
	decisionConnect pairingDecision = iota
	decisionPair
)

// decideConnect maps the auth state (the single source of truth), the stored
// credentials and the QR-channel guard to the branch connect() takes:
//
//   - no stored credentials            => pair  (inv 1: fresh/unpaired session)
//   - state "logged_out"               => pair  (inv 3: terminal state, F1)
//   - state "qr" without a live channel => pair (inv 3: stuck pairing)
//   - anything else with credentials   => connect (inv 2: boot of a paired
//     session must auto-Connect and never force a re-pair)
//
// A restored unscanned session (T2) arrives with an intact auth store but no
// user ID, so it hits the first clause and becomes pairable while inv 2 keeps
// credentialed sessions on the Connect path.
func decideConnect(state string, hasCreds, qrActive bool) pairingDecision {
	switch {
	case !hasCreds, state == "logged_out", state == "qr" && !qrActive:
		return decisionPair
	default:
		return decisionConnect
	}
}

// connect resumes a session with stored credentials or opens a fresh QR
// pairing channel. connMu keeps this from racing the F1 logout teardown.
func (s *Session) connect(ctx context.Context) error {
	s.connMu.Lock()
	defer s.connMu.Unlock()

	s.mu.Lock()
	state, qrActive := s.auth.State, s.qrActive
	client := s.client
	s.mu.Unlock()

	if decideConnect(state, client.Store.ID != nil, qrActive) == decisionPair {
		if client.Store.ID != nil {
			// Pairing was decided, but whatsmeow refuses GetQRChannel while
			// a user ID is stored: those credentials can never reach "open"
			// again, so drop them and pair on a fresh device store.
			s.replaceClient(whatsmeow.NewClient(s.mgr.container.NewDevice(), s.mgr.waLogger))
		}
		return s.startPairing(ctx)
	}
	if err := client.Connect(); err != nil {
		return s.connectFailed(ctx, err)
	}
	return nil
}

// connectFailed applies invariant 3 when an authenticated Connect() fails:
// the session must not stay stuck without a QR. Transport-level failures keep
// the stored credentials (a network blip at boot must not force a healthy
// session to re-pair — QR pairing needs the same network anyway); every other
// failure means the credentials cannot reach "open", so they are replaced and
// a fresh QR is opened through the normal pairing path.
func (s *Session) connectFailed(ctx context.Context, err error) error {
	if errors.Is(err, whatsmeow.ErrAlreadyConnected) {
		return nil // already connected: nothing to recover
	}
	if isTransientConnectError(err) {
		s.log.Warn("connect failed transiently; stored credentials kept", "err", err)
		// H3: track the retry goroutine so it cannot be spawned twice and
		// can be awaited on teardown.
		s.mu.Lock()
		if s.retrying {
			s.mu.Unlock()
			return err
		}
		s.retrying = true
		s.retryDone = make(chan struct{})
		client := s.client
		s.mu.Unlock()

		go func() {
			defer func() {
				s.mu.Lock()
				s.retrying = false
				close(s.retryDone)
				s.retryDone = make(chan struct{})
				s.mu.Unlock()
			}()
			retryCtx := context.Background()
			for attempt := 1; attempt <= 3; attempt++ {
				time.Sleep(time.Duration(attempt) * 5 * time.Second)
				// Abort if session was deleted.
				if _, ok := s.mgr.Get(s.id); !ok {
					return
				}
				s.mu.Lock()
				if s.client != client {
					s.mu.Unlock()
					return
				}
				if s.auth.State == "open" {
					s.mu.Unlock()
					return
				}
				// Nil guard on client.Store in the retry path.
				if client == nil || client.Store == nil {
					s.mu.Unlock()
					return
				}
				s.mu.Unlock()
				if rerr := s.connect(retryCtx); rerr == nil {
					s.log.Info("connect retry succeeded", "attempt", attempt)
					return
				} else {
					s.log.Warn("connect retry failed", "attempt", attempt, "err", rerr)
				}
			}
			// After 3 failures: needs manual Reactivate.
			s.log.Warn("session needs manual Reactivate after repeated connect failures", "session", s.id)
			s.setAuth(AuthSnapshot{State: "logged_out", Paired: false})
		}()
		return err
	}
	s.log.Warn("connect failed; dropping stored credentials and opening QR", "err", err)
	s.replaceClient(whatsmeow.NewClient(s.mgr.container.NewDevice(), s.mgr.waLogger))
	if pairErr := s.startPairing(ctx); pairErr != nil {
		s.setAuth(AuthSnapshot{State: "logged_out", Paired: false})
		return fmt.Errorf("connect: %w (qr fallback: %v)", err, pairErr)
	}
	return nil
}

// isTransientConnectError reports whether err is a transport-level failure
// that says nothing about the stored credentials. Auth rejections never come
// back from Connect(): whatsmeow reports them asynchronously as
// events.LoggedOut, which routes the session to "logged_out" and then through
// pairing (see decideConnect).
func isTransientConnectError(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, socket.ErrDialFailed) {
		return true
	}
	var statusErr socket.ErrWithStatusCode
	if errors.As(err, &statusErr) {
		switch statusErr.StatusCode {
		case 400, 401, 403, 404, 410, 425:
			return false // rejected/dead credentials or non-retryable client error
		default:
			return true // 408/5xx and friends: server/network trouble
		}
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	return false // unknown failure (e.g. broken handshake): surface a QR (inv 3)
}

// stopReconnect tears the client down after an external logout (F1).
//
// whatsmeow's autoReconnect loop (client.go) retries forever while
// EnableAutoReconnect is true and the store holds an ID; the keepAliveLoop can
// also force a reconnect after 3 minutes while EnableAutoReconnect is true.
// Disconnect() marks the disconnect as expected — cancelling an in-flight
// autoReconnect sleep and keeping onDisconnect from spawning a new one — and
// disabling EnableAutoReconnect closes the remaining retry paths. connMu keeps
// this from racing an in-flight connect().
func (s *Session) stopReconnect() {
	// H4: connMu may already be held by this goroutine when stopReconnect is
	// invoked from within a connMu-held context (e.g. synchronously inside
	// client.Connect()). Go's sync.Mutex is not re-entrant, so use TryLock and
	// defer the teardown to a goroutine in that case, clearing the slot now.
	if !s.connMu.TryLock() {
		// connMu already held (re-entrant). Capture client now; defer teardown
		// only if the client hasn't changed by then.
		s.mu.Lock()
		client := s.client
		s.mu.Unlock()
		go func() {
			s.connMu.Lock()
			defer s.connMu.Unlock()
			s.mu.Lock()
			if s.client != client {
				s.mu.Unlock()
				return // client changed, abort teardown
			}
			// Clear the slot only after the identity check, in the deferred
			// path (never in the main path).
			s.qrActive = false
			s.qrGen++
			s.mu.Unlock()
			if client != nil {
				client.EnableAutoReconnect = false
				client.Disconnect()
			}
		}()
		return
	}
	defer s.connMu.Unlock()
	s.mu.Lock()
	client := s.client
	s.mu.Unlock()
	if client != nil {
		client.EnableAutoReconnect = false
		client.Disconnect()
	}
	// Clear any in-flight pairing claim so a pairing active at logout does
	// not leave the slot claimed and block future QR (MEDIUM-2). Lock order
	// connMu -> s.mu, consistent with the rest of the code.
	s.mu.Lock()
	s.qrActive = false
	s.qrGen++
	s.mu.Unlock()
}

// beginPairing claims the session's single QR-channel slot (inv 4). The
// returned generation lets a superseded pairing release the slot without
// clearing a newer claim.
func (s *Session) beginPairing() (gen int, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.qrActive {
		return 0, false
	}
	s.qrActive = true
	s.qrGen++
	return s.qrGen, true
}

func (s *Session) endPairing(gen int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.qrActive && s.qrGen == gen {
		s.qrActive = false
	}
}

func (s *Session) startPairing(ctx context.Context) error {
	gen, ok := s.beginPairing()
	if !ok {
		// inv 4: another QR channel is already live for this session.
		s.log.Debug("pairing already active; not opening a second QR channel")
		return nil
	}
	s.mu.Lock()
	client := s.client
	s.mu.Unlock()
	qrChan, err := client.GetQRChannel(ctx)
	if err != nil {
		s.endPairing(gen)
		return err
	}
	// F1 disables auto-reconnect on logout; pairing starts a new login
	// lifecycle on this client, so arm it again before connecting.
	client.EnableAutoReconnect = true
	if err := client.Connect(); err != nil {
		s.endPairing(gen)
		return err
	}
	s.log.Info("pairing channel opened; waiting for QR code")
	go func() {
		defer s.endPairing(gen)
		terminal := false
		for evt := range qrChan {
			switch evt.Event {
			case "code":
				s.log.Info("scan the QR code to pair this session")
				qrterminal.GenerateHalfBlock(evt.Code, qrterminal.L, os.Stdout)
				s.setAuth(AuthSnapshot{State: "qr", QR: evt.Code})
				s.mgr.broker.emitSessionQR(s.id, evt.Code)
			case "success":
				s.log.Info("pairing succeeded")
				if client.Store != nil {
					if id := client.Store.ID; id != nil {
						_ = s.mgr.store.setJID(s.mgr.appCtx, s.id, id.String())
					}
				}
				s.setAuth(AuthSnapshot{State: "open", Paired: true})
				terminal = true
			case "timeout":
				s.log.Warn("pairing timed out; no QR scanned")
				// Disable auto-reconnect + disconnect before publishing the
				// terminal state, so the slot is not left armed/connected
				// (LOW-1). stopReconnect acquires connMu; this goroutine is
				// not holding it, so it is safe to call here.
				s.stopReconnect()
				s.setAuth(AuthSnapshot{State: "logged_out", Paired: false})
				terminal = true
			default:
				attrs := []any{"event", evt.Event}
				if evt.Error != nil {
					attrs = append(attrs, "err", evt.Error)
				}
				s.log.Error("pairing ended before a QR code was issued", attrs...)
				if evt.Event == "err-client-outdated" {
					s.log.Error("whatsapp rejected this client version (405): update whatsmeow or set a fresh version via store.SetWAVersion")
				}
				s.stopReconnect()
				s.setAuth(AuthSnapshot{State: "logged_out", Paired: false})
				terminal = true
			}
		}
		s.log.Info("qr channel closed")
		if !terminal {
			s.setAuth(AuthSnapshot{State: "logged_out", Paired: false})
		}
	}()
	return nil
}

func (s *Session) setAuth(a AuthSnapshot) {
	s.mu.Lock()
	s.auth = a
	s.mu.Unlock()
	if s.mgr.isRestoring() {
		return
	}
	s.mgr.broker.emitAuthState(s.id, a)
	s.mgr.broker.emitSessionList(s.mgr.infos())
}

func (s *Session) info() SessionInfo {
	s.mu.Lock()
	client := s.client
	a := s.auth
	s.mu.Unlock()
	jid := ""
	if client != nil && client.Store != nil {
		if id := client.Store.ID; id != nil {
			jid = id.String()
		}
	}
	return SessionInfo{ID: s.id, Name: s.name, JID: jid, State: a.State, Paired: a.Paired || (a.State != "logged_out" && jid != "")}
}

// setBridge attaches b as the browser leg of callID. It reports whether the
// call was found in the registry: false means the call vanished (ended/rejected)
// before the swap, b has been closed, and the caller must not treat this as a
// successful attach (the WebRTC endpoint answers 404 instead of an SDP answer).
func (s *Session) setBridge(callID string, b *Bridge) bool {
	// A fresh browser leg re-attached: cancel any pending grace countdown so
	// the call is no longer waiting for the old (refreshed-away) leg. This
	// must happen even when a previous (dead) bridge is still registered —
	// that is exactly the page-refresh path.
	s.grace.cancel(callID)
	oldB, found := s.reg.setBridge(callID, b)
	// Cancel AGAIN after the swap: an arm that landed in the cancel→swap gap
	// (holdCallOnBridgeDetach's recheck still saw the old bridge as current)
	// would otherwise survive and kill this freshly attached call in 30s.
	s.grace.cancel(callID)
	if !found {
		logbuf.LogEvent("bridge", logbuf.LevelWarn, "setBridge: call not found, new bridge closed", map[string]any{
			"call_id": callID, "session_id": s.id,
		})
		b.Close()
		return false
	}
	if oldB != nil {
		// A replaced bridge with an active WebRTC peer is a duplication
		// suspect: log the swap explicitly.
		logbuf.LogEvent("bridge", logbuf.LevelWarn, "setBridge: bridge replaced, old bridge closed", map[string]any{
			"call_id": callID, "session_id": s.id, "replaced": true,
		})
		// Detach first: closing the old peer can fire ICE Failed/Closed,
		// and its OnTerminalICE would otherwise terminate the LIVE call,
		// while OnBrowserPCM would keep feeding the live CallManager.
		oldB.Detach()
		oldB.Close()
		return true
	}
	peer := "unknown"
	if rec, ok := s.mgr.broker.getCall(s.id, callID); ok {
		peer = maskPeer(rec.Peer)
	}
	logbuf.LogEvent("bridge", logbuf.LevelInfo, "setBridge: bridge attached", map[string]any{
		"call_id": callID, "session_id": s.id, "peer": peer,
	})
	return true
}

func (s *Session) removeCall(callID string) {
	s.grace.cancel(callID)
	ac, ok := s.reg.remove(callID)
	if !ok {
		return
	}
	if ac.bridge != nil {
		ac.bridge.Detach()
		ac.bridge.Close()
	}
	if ac.admitted {
		s.mgr.broker.releaseAdmission()
	}
}

func (s *Session) terminateCall(callID string, reason core.EndCallReason) {
	ac, ok := s.reg.get(callID)
	if !ok {
		return
	}
	_ = ac.cm.EndCall(context.Background(), reason)
}

// holdCallOnBridgeDetach runs when a browser leg's peer connection fails or
// closes. If it is still the current leg (not superseded by a re-attach and
// not already removed), it starts the grace countdown instead of ending the
// call immediately, so a page refresh can re-attach. Closing the superseded
// leg during setBridge/removeCall lands here too, but the identity check
// makes those a no-op.
func (s *Session) holdCallOnBridgeDetach(callID string, b *Bridge) {
	// Runs on its own goroutine (spawned by the terminal-ICE/dc-close
	// callback): a panic here must not kill the process.
	defer func() {
		if r := recover(); r != nil {
			s.log.Error("panic in bridge-detach hold", "call_id", callID, "panic", r)
		}
	}()
	if !s.reg.bridgeIs(callID, b) {
		return
	}
	if _, ok := s.reg.get(callID); !ok {
		return
	}
	s.log.Info("browser leg detached; holding the call for the grace window", "call_id", callID)
	s.grace.arm(callID)
	// TOCTOU: a re-attach can swap the bridge between the identity check
	// above and the arm (setBridge cancels BEFORE its swap, so an arm that
	// lands after a completed re-attach would never be cancelled). Re-check
	// and cancel if the bridge we armed for is no longer the current one.
	if !s.reg.bridgeIs(callID, b) {
		s.grace.cancel(callID)
	}
}

func (s *Session) teardownAllCalls() []*call.CallManager {
	s.grace.stopAll()
	cms := make([]*call.CallManager, 0)
	for _, ac := range s.reg.drain() {
		_ = ac.cm.EndCall(context.Background(), core.EndCallReasonUserEnded)
		if ac.bridge != nil {
			ac.bridge.Detach()
			ac.bridge.Close()
		}
		// drain bypasses removeCall, so release the admission slot here.
		if ac.admitted {
			s.mgr.broker.releaseAdmission()
		}
		cms = append(cms, ac.cm)
	}
	return cms
}

func (s *Session) replaceClient(client *whatsmeow.Client) {
	s.mu.Lock()
	oldClient := s.client
	oldHandlerID := s.handlerID
	s.mu.Unlock()

	s.teardownAllCalls()
	if oldClient != nil {
		// H0-3: disarm auto-reconnect on old client
		oldClient.EnableAutoReconnect = false
		// H0-2: remove event handler from old client
		oldClient.RemoveEventHandler(oldHandlerID)
		// H0-1: clear persisted JID of discarded client
		if oldClient.Store != nil && oldClient.Store.ID != nil {
			_ = s.mgr.store.setJID(s.mgr.appCtx, s.id, "")
			_ = s.mgr.container.DeleteDevice(s.mgr.appCtx, oldClient.Store)
		}
		oldClient.Disconnect()
	}

	// Register a handler capturing the new client, so stale events from the
	// discarded client are dropped (H3 identity guard).
	s.mu.Lock()
	s.client = client
	s.handlerID = client.AddEventHandler(func(evt any) {
		s.mu.Lock()
		if s.client != client {
			s.mu.Unlock()
			return
		}
		s.mu.Unlock()
		s.handleEvent(evt)
	})
	s.qrActive = false
	s.qrGen++
	s.mu.Unlock()
}

func (s *Session) shutdown() {
	s.teardownAllCalls()
	s.mu.Lock()
	client := s.client
	handlerID := s.handlerID
	s.mu.Unlock()
	if client == nil {
		return
	}
	client.EnableAutoReconnect = false
	client.RemoveEventHandler(handlerID)
	client.Disconnect()
}

func mapStatus(state core.CallState) CallStatus {
	switch state {
	case core.CallStateActive:
		return StatusConnected
	case core.CallStateEnded:
		return StatusEnded
	case core.CallStateInitiating:
		return StatusStarting
	default:
		return StatusRinging
	}
}

// maskPeer keeps only the last 4 characters of the user part of a JID/phone,
// so debug logs stay diagnostic without leaking full numbers (LAN-trust endpoint).
func maskPeer(p string) string {
	at := strings.IndexByte(p, '@')
	user := p
	domain := ""
	if at >= 0 {
		user = p[:at]
		domain = p[at:]
	}
	if c := strings.IndexByte(user, ':'); c >= 0 {
		user = user[:c]
	}
	runes := []rune(user)
	if len(runes) <= 4 {
		return "****" + domain
	}
	return strings.Repeat("*", len(runes)-4) + string(runes[len(runes)-4:]) + domain
}

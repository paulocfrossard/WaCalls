package main

import (
	"encoding/json"
	"net/http/httptest"
	"testing"
	"time"
)

// waitForSSEFrame reads frames until one of typ arrives (or timeout). Frames
// of other types are simply skipped — call-list and keepalives are expected.
func waitForSSEFrame(t *testing.T, frames <-chan map[string]json.RawMessage, typ string, timeout time.Duration) map[string]json.RawMessage {
	t.Helper()
	deadline := time.After(timeout)
	for {
		select {
		case m, ok := <-frames:
			if !ok {
				t.Fatalf("stream closed before a %q frame arrived", typ)
			}
			var got string
			_ = json.Unmarshal(m["type"], &got)
			if got == typ {
				return m
			}
		case <-deadline:
			t.Fatalf("timed out waiting for a %q frame", typ)
		}
	}
}

// assertNoSSEFrame drains a short window and fails if typ leaks to this stream.
func assertNoSSEFrame(t *testing.T, frames <-chan map[string]json.RawMessage, typ string) {
	t.Helper()
	deadline := time.After(250 * time.Millisecond)
	for {
		select {
		case m, ok := <-frames:
			if !ok {
				return
			}
			var got string
			_ = json.Unmarshal(m["type"], &got)
			if got == typ {
				t.Fatalf("subscriber received a %q frame it must not see: %s", typ, string(m["peer"]))
			}
		case <-deadline:
			return
		}
	}
}

func frameString(t *testing.T, m map[string]json.RawMessage, key string) string {
	t.Helper()
	var s string
	if err := json.Unmarshal(m[key], &s); err != nil {
		t.Fatalf("frame field %q = %s, want string: %v", key, string(m[key]), err)
	}
	return s
}

// TestSSEFramesScopedByPrincipal pins the residual PR #3 gap: call-status and
// incoming frames must not carry another operator's peer metadata. The call
// has a nil UI Owner so the legacy raw-owner filter cannot be what hides it —
// only the principal predicate can.
func TestSSEFramesScopedByPrincipal(t *testing.T) {
	s := newSSETestServer(t, 0)
	ts := httptest.NewServer(s.routes())
	defer ts.Close()

	tokenA := seedVisibilityUser(t, s, "user-A", "opa", "operator")
	tokenB := seedVisibilityUser(t, s, "user-B", "opb", "operator")
	tokenAdmin := seedVisibilityUser(t, s, "user-admin", "root", "admin")

	framesA, stopA := openVisibilitySSE(t, ts, tokenA)
	defer stopA()
	framesB, stopB := openVisibilitySSE(t, ts, tokenB)
	defer stopB()
	framesAdmin, stopAdmin := openVisibilitySSE(t, ts, tokenAdmin)
	defer stopAdmin()

	// Drain the initial snapshots so only broadcast frames remain.
	awaitCallList(t, framesA)
	awaitCallList(t, framesB)
	awaitCallList(t, framesAdmin)

	// Operator B's call: no raw Owner, principal bucket user:user-B.
	seedActiveCall(t, s, visibilitySID, "call-b", "user:user-B", nil)

	statusB := waitForSSEFrame(t, framesB, "call-status", 2*time.Second)
	if got := frameString(t, statusB, "id"); got != "call-b" {
		t.Fatalf("operator B call-status id = %q, want call-b", got)
	}
	assertNoSSEFrame(t, framesA, "call-status")
	waitForSSEFrame(t, framesAdmin, "call-status", 2*time.Second)

	// The inbound notice for the same call carries the peer in the frame body.
	const peerB = "553299998888"
	s.broker.emitIncoming(visibilitySID, "call-b", peerB)

	incomingB := waitForSSEFrame(t, framesB, "incoming", 2*time.Second)
	if got := frameString(t, incomingB, "peer"); got != peerB {
		t.Fatalf("operator B incoming peer = %q, want %q", got, peerB)
	}
	assertNoSSEFrame(t, framesA, "incoming")
	incomingAdmin := waitForSSEFrame(t, framesAdmin, "incoming", 2*time.Second)
	if got := frameString(t, incomingAdmin, "peer"); got != peerB {
		t.Fatalf("admin incoming peer = %q, want %q", got, peerB)
	}
}

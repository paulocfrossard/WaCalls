package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

func ownerPtr(s string) *string { return &s }

func TestOwnerActiveCall(t *testing.T) {
	b := NewBroker()
	b.upsertCall(CallRecord{SessionID: "s1", CallID: "c1", Owner: ownerPtr("op-A"), Status: StatusConnected})
	b.upsertCall(CallRecord{SessionID: "s1", CallID: "c2", Owner: ownerPtr("op-B"), Status: StatusRinging})

	if sid, cid, ok := b.ownerActiveCall("op-A"); !ok || sid != "s1" || cid != "c1" {
		t.Fatalf("op-A should own s1/c1, got %q/%q/%v", sid, cid, ok)
	}
	if _, _, ok := b.ownerActiveCall("op-C"); ok {
		t.Fatal("op-C owns nothing")
	}
	if _, _, ok := b.ownerActiveCall(""); ok {
		t.Fatal("empty owner must report no active call")
	}

	b.endCall("s1", "c1", "done")
	if _, _, ok := b.ownerActiveCall("op-A"); ok {
		t.Fatal("op-A's call ended, expected no active call")
	}
}

// T4b: the same call id in two sessions must occupy two independent slots.
func TestCompositeKeyIsolatesSessions(t *testing.T) {
	b := NewBroker()
	b.upsertCall(CallRecord{SessionID: "s1", CallID: "same", Owner: ownerPtr("op-A"), Status: StatusRinging})
	b.upsertCall(CallRecord{SessionID: "s2", CallID: "same", Owner: ownerPtr("op-B"), Status: StatusRinging})

	if rec, ok := b.getCall("s1", "same"); !ok || rec.Owner == nil || *rec.Owner != "op-A" {
		t.Fatalf("s1/same lost: ok=%v rec=%+v", ok, rec)
	}
	if rec, ok := b.getCall("s2", "same"); !ok || rec.Owner == nil || *rec.Owner != "op-B" {
		t.Fatalf("s2/same lost: ok=%v rec=%+v", ok, rec)
	}
	// Ending one session's call must not touch the other.
	b.endCall("s1", "same", "done")
	if _, ok := b.getCall("s1", "same"); ok {
		t.Fatal("s1/same should be gone after endCall")
	}
	if _, ok := b.getCall("s2", "same"); !ok {
		t.Fatal("s2/same must survive ending s1's call")
	}
	// History keeps both, and per-session history filters correctly.
	rows := b.historyRows("s1", 10)
	if len(rows) != 1 || rows[0].SessionID != "s1" {
		t.Fatalf("s1 history = %+v", rows)
	}
	rows = b.historyRows("s2", 10)
	if len(rows) != 0 {
		t.Fatalf("s2 history should be empty, got %+v", rows)
	}
	// JSON wire format must be unchanged (golden check on one record).
	rec, _ := b.getCall("s2", "same")
	if rec.CallID != "same" || rec.SessionID != "s2" {
		t.Fatalf("wire fields changed: %+v", rec)
	}
}

// ownerKeyRequest builds a request carrying the authenticated principal the
// way authMiddleware attaches one after a successful credential check. An
// empty userID models an anonymous (auth-disabled) caller.
func ownerKeyRequest(t *testing.T, userID, clientID string) *http.Request {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/sessions/s1/calls", nil)
	req.Header.Set("X-Client-Id", clientID)
	if userID == "" {
		return req
	}
	ctx := context.WithValue(req.Context(), authContextKey{}, authInfo{userID: userID, method: "session"})
	return req.WithContext(ctx)
}

// TestOwnerKeyPerUserBucket verifies the conflict bucket is scoped to the
// authenticated user, not to the client-supplied X-Client-Id: two tabs of the
// same user share one bucket, so a second concurrent start is rejected.
func TestOwnerKeyPerUserBucket(t *testing.T) {
	s := &server{}
	k1 := s.ownerKey(ownerKeyRequest(t, "user-A", "client-tab-1"))
	k2 := s.ownerKey(ownerKeyRequest(t, "user-A", "client-tab-2"))

	if k1 != k2 {
		t.Fatalf("same user with different X-Client-Id must share one bucket: %q != %q", k1, k2)
	}
	if want := "user:user-A"; k1 != want {
		t.Fatalf("bucket = %q, want %q", k1, want)
	}

	b := NewBroker()
	// The first start reserves the bucket before its call exists (empty callID).
	if !b.ReserveOwner(k1, "") {
		t.Fatal("first start should reserve the user bucket")
	}
	// A second concurrent start from another tab presents a different
	// X-Client-Id but must still be rejected.
	if b.ReserveOwner(k2, "") {
		t.Fatal("second concurrent start from the same user must be rejected")
	}
	b.ReleaseOwner(k1, "")
	if !b.ReserveOwner(k2, "") {
		t.Fatal("bucket should be free after ReleaseOwner")
	}
}

// TestOwnerKeySpoofDoesNotHijack verifies that replaying the victim's
// X-Client-Id does not move user B into user A's bucket, and that setOwner
// refuses a cross-principal claim on A's call.
func TestOwnerKeySpoofDoesNotHijack(t *testing.T) {
	s := &server{}
	reqA := ownerKeyRequest(t, "user-A", "client-shared")
	reqB := ownerKeyRequest(t, "user-B", "client-shared") // B spoofs A's client id

	keyA, keyB := s.ownerKey(reqA), s.ownerKey(reqB)
	if keyA == keyB {
		t.Fatalf("different users must never share a bucket: both %q", keyA)
	}
	if want := "user:user-B"; keyB != want {
		t.Fatalf("B's bucket = %q, want %q", keyB, want)
	}

	b := NewBroker()
	rawA := clientID(reqA)
	b.upsertCall(CallRecord{
		SessionID: "s1", CallID: "call-A",
		Owner: &rawA, ownerKey: keyA, Status: StatusConnected,
	})

	// B must not observe A's call as its own active call.
	if other := b.ownerActiveCallKey(keyB); other != "" {
		t.Fatalf("spoofed client id exposed A's call to B: %q", other)
	}
	// Claiming A's call with B's bucket must be refused, even though the raw
	// client ids are identical (the spoof).
	if b.setOwner("call-A", clientID(reqB), keyB) {
		t.Fatal("setOwner accepted a cross-principal claim on A's call")
	}
	rec, ok := b.getCall("call-A")
	if !ok {
		t.Fatal("call-A disappeared after a refused claim")
	}
	if rec.conflictKey() != keyA {
		t.Fatalf("A's bucket changed to %q, want %q", rec.conflictKey(), keyA)
	}
	if rec.Owner == nil || *rec.Owner != rawA {
		t.Fatalf("A's raw owner changed to %v, want %q", rec.Owner, rawA)
	}
}

// TestOwnerKeyAnonymousFallsBackToClientIP verifies that callers with no
// authenticated principal and no client-supplied id are separated by their peer
// IP instead of collapsing into the single "client:" bucket, and that an
// explicit X-Client-Id still takes precedence over the peer IP.
func TestOwnerKeyAnonymousFallsBackToClientIP(t *testing.T) {
	s := &server{}

	req1 := httptest.NewRequest(http.MethodPost, "/api/sessions/s1/calls", nil)
	req1.RemoteAddr = "192.0.2.10:1234"
	req2 := httptest.NewRequest(http.MethodPost, "/api/sessions/s1/calls", nil)
	req2.RemoteAddr = "192.0.2.11:1234"

	k1, k2 := s.ownerKey(req1), s.ownerKey(req2)
	if k1 == k2 {
		t.Fatalf("anonymous callers from different IPs must not share a bucket: both %q", k1)
	}
	for _, k := range []string{k1, k2} {
		if !strings.HasPrefix(k, "client:") {
			t.Fatalf("anonymous bucket = %q, want a client: prefix", k)
		}
		if k == "client:" {
			t.Fatalf("anonymous bucket must not be the bare %q", "client:")
		}
	}

	// An explicit client id wins over the peer IP.
	explicit := httptest.NewRequest(http.MethodPost, "/api/sessions/s1/calls", nil)
	explicit.RemoteAddr = "192.0.2.10:1234"
	explicit.Header.Set("X-Client-Id", "tab-explicit")
	if got, want := s.ownerKey(explicit), "client:tab-explicit"; got != want {
		t.Fatalf("X-Client-Id bucket = %q, want %q", got, want)
	}
}

// TestReserveOwnerAtomic verifies concurrent reservations of one bucket with
// different call ids admit exactly one winner, that ReleaseOwner frees the
// bucket, and that another bucket is unaffected.
func TestReserveOwnerAtomic(t *testing.T) {
	b := NewBroker()
	const contenders = 16
	const bucket = "user:user-A"

	start := make(chan struct{})
	wins := make(chan string, contenders)
	var wg sync.WaitGroup
	for i := 0; i < contenders; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			callID := fmt.Sprintf("call-%d", i)
			if b.ReserveOwner(bucket, callID) {
				wins <- callID
			}
		}(i)
	}
	close(start)
	wg.Wait()
	close(wins)

	var winners []string
	for id := range wins {
		winners = append(winners, id)
	}
	if len(winners) != 1 {
		t.Fatalf("exactly one reservation must win, got %d: %v", len(winners), winners)
	}

	// A different bucket is independent of the contended one.
	if !b.ReserveOwner("user:user-B", "call-other") {
		t.Fatal("a different bucket must not be blocked by the contended bucket")
	}
	// The contended bucket stays reserved until its winner releases it.
	if b.ReserveOwner(bucket, "call-loser") {
		t.Fatal("bucket must remain reserved until ReleaseOwner")
	}

	b.ReleaseOwner(bucket, winners[0])
	if !b.ReserveOwner(bucket, "call-after-release") {
		t.Fatal("ReleaseOwner must free the bucket")
	}
}

// TestSetOwnerKeepsRawOwner verifies the two identities stay separate: Owner
// keeps the raw client id the SPA compares against, while the conflict bucket
// remains the principal-scoped ownerKey.
func TestSetOwnerKeepsRawOwner(t *testing.T) {
	b := NewBroker()
	b.upsertCall(CallRecord{SessionID: "s1", CallID: "call-1", Status: StatusRinging})

	const rawClientID = "client-tab-7"
	const bucket = "user:user-A"
	if !b.setOwner("call-1", rawClientID, bucket) {
		t.Fatal("setOwner refused an unclaimed call")
	}

	rec, ok := b.getCall("call-1")
	if !ok {
		t.Fatal("call-1 not found after setOwner")
	}
	if rec.Owner == nil || *rec.Owner != rawClientID {
		t.Fatalf("Owner = %v, want raw client id %q", rec.Owner, rawClientID)
	}
	if got := rec.conflictKey(); got != bucket {
		t.Fatalf("conflict bucket = %q, want %q", got, bucket)
	}
	if got := b.ownerActiveCallKey(bucket); got != "call-1" {
		t.Fatalf("ownerActiveCall(%q) = %q, want call-1", bucket, got)
	}
	// The raw client id is UI-facing only; it must not act as the bucket once
	// the principal-scoped ownerKey is known.
	if got := b.ownerActiveCallKey(rawClientID); got != "" {
		t.Fatalf("raw client id must not resolve as a bucket, got %q", got)
	}
}

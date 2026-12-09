package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// TestSSETicketExpiryDuringRevalidationRejected covers the window between the
// ticket's first expiry check and the single-use claim: principal revalidation
// can take up to sseTicketRevalidateTimeout, so expiry must be re-checked
// under the ticket lock before the frame is consumed.
func TestSSETicketExpiryDuringRevalidationRejected(t *testing.T) {
	s := newSSETestServer(t, 0)
	const userID = "ticket-expiry-user"
	seedAuthAPIUser(t, s.auth, userID, "ticketexp", "pw-ticketexp", "operator")
	sessionID := seedSSESession(t, s, userID, "ticket-expiry-token")

	info := authInfo{userID: userID, role: "operator", sessionID: sessionID, method: "session"}
	ticket, _, err := s.issueSSETicket(info)
	if err != nil {
		t.Fatalf("issue ticket: %v", err)
	}
	hash := sha256Hex(ticket)

	// Move the ticket's deadline close enough that the fake clock can cross it
	// between the initial check and the claim, without touching real time.
	s.sseTicketMu.Lock()
	stored := s.sseTickets[hash]
	if stored == nil {
		s.sseTicketMu.Unlock()
		t.Fatal("issued ticket missing from the store")
	}
	expiry := time.Now().Add(time.Hour)
	stored.expiresAt = expiry
	s.sseTicketMu.Unlock()

	clockCalls := 0
	s.clock = func() time.Time {
		clockCalls++
		if clockCalls == 1 {
			return expiry.Add(-time.Second) // initial check: still valid
		}
		return expiry.Add(time.Second) // claim: already expired
	}

	if got, ok := s.consumeSSETicket(ticket); ok {
		t.Fatalf("expired ticket was consumed: %+v", got)
	}
	if clockCalls < 2 {
		t.Fatalf("clock read %d times, want at least 2 (initial + claim)", clockCalls)
	}
	s.sseTicketMu.Lock()
	_, stillPresent := s.sseTickets[hash]
	s.sseTicketMu.Unlock()
	if stillPresent {
		t.Fatal("expired ticket was not burned")
	}

	// The middleware surfaces the same rejection as 401 for GET /api/events.
	ticket2, _, err := s.issueSSETicket(info)
	if err != nil {
		t.Fatalf("issue second ticket: %v", err)
	}
	s.sseTicketMu.Lock()
	s.sseTickets[sha256Hex(ticket2)].expiresAt = expiry
	s.sseTicketMu.Unlock()
	clockCalls = 0
	ts := httptest.NewServer(s.routes())
	defer ts.Close()
	if got := eventsTicketStatus(t, ts, ticket2); got != http.StatusUnauthorized {
		t.Fatalf("GET /api/events with expired-during-revalidation ticket: got %d, want 401", got)
	}
}

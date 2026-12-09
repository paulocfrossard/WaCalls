package main

import (
	"strings"
	"testing"
)

func TestSecurityHeadersIncludeCSP(t *testing.T) {
	s := &server{log: spaLogger(), broker: NewBroker()}
	h := s.routes()

	rec := spaGet(h, "/healthz")
	csp := rec.Header().Get("Content-Security-Policy")
	if csp == "" {
		t.Fatal("healthz response has no Content-Security-Policy header")
	}
	for _, directive := range []string{
		"default-src 'self'",
		"object-src 'none'",
		"base-uri 'self'",
		"frame-ancestors 'none'",
	} {
		if !strings.Contains(csp, directive) {
			t.Fatalf("CSP %q is missing %q", csp, directive)
		}
	}
	if strings.Contains(csp, "unsafe-eval") {
		t.Fatalf("CSP %q must not allow unsafe-eval", csp)
	}
	// The SPA uses fetch/EventSource only; WebSocket scheme sources would
	// widen egress to arbitrary hosts for no functional benefit.
	for _, forbidden := range []string{"ws:", "wss:"} {
		if strings.Contains(csp, forbidden) {
			t.Fatalf("CSP %q must not grant %s", csp, forbidden)
		}
	}

	// The header must also cover static assets and API responses, not just
	// the health endpoint.
	for _, target := range []string{"/no-such-route", "/api/auth/login"} {
		if got := spaGet(h, target).Header().Get("Content-Security-Policy"); got != csp {
			t.Fatalf("GET %s: CSP = %q, want %q", target, got, csp)
		}
	}
}

package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestClientIPNormalizesLoopbackAliases(t *testing.T) {
	s := &server{}
	requestFrom := func(remote string) *http.Request {
		req := httptest.NewRequest("GET", "https://console.test/", nil)
		req.RemoteAddr = remote
		return req
	}

	canonical := s.clientIP(requestFrom("127.0.0.1:1234"))
	for _, remote := range []string{"127.0.0.2:1234", "127.0.0.255:1234", "[::1]:1234"} {
		if got := s.clientIP(requestFrom(remote)); got != canonical {
			t.Fatalf("clientIP(%q) = %q, want canonical loopback key %q", remote, got, canonical)
		}
	}
	if got := s.clientIP(requestFrom("203.0.113.5:1234")); got == canonical {
		t.Fatalf("non-loopback address was normalized to %q", got)
	}

	// The point of normalization: aliases must share one rate-limit bucket.
	first := loginBucket{key: "ip:" + s.clientIP(requestFrom("127.0.0.1:1234")), limit: loginMaxAttempts}
	alias := loginBucket{key: "ip:" + s.clientIP(requestFrom("127.0.0.2:4321")), limit: loginMaxAttempts}
	for i := 0; i < loginMaxAttempts; i++ {
		if !s.reserveLoginAttempts([]loginBucket{first}) {
			t.Fatalf("reservation %d from 127.0.0.1 was rejected", i+1)
		}
	}
	if s.reserveLoginAttempts([]loginBucket{alias}) {
		t.Fatal("127.0.0.2 got a fresh bucket after 127.0.0.1 was saturated")
	}
}

func TestClientIPTrustProxyRightmostHop(t *testing.T) {
	s := &server{trustProxy: true}
	req := httptest.NewRequest("GET", "https://console.test/", nil)
	req.RemoteAddr = "127.0.0.1:1234"
	req.Header.Set("X-Forwarded-For", "1.2.3.4, 203.0.113.9")
	if got := s.clientIP(req); got != "203.0.113.9" {
		t.Fatalf("clientIP with trusted proxy = %q, want rightmost hop 203.0.113.9", got)
	}
}

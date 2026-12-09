package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func corsTestHandler(s *server) http.Handler {
	return s.withCORS(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
}

func TestWildcardOriginsDoNotEchoCredentials(t *testing.T) {
	// A literal "*" in ALLOWED_ORIGINS must behave like "no allowlist": the
	// wildcard ACAO response is safe because the server never pairs it with
	// Access-Control-Allow-Credentials or a reflected origin.
	for _, origins := range [][]string{nil, {"*"}} {
		h := corsTestHandler(&server{allowedOrigins: origins})
		for _, origin := range []string{"*", "https://evil.example"} {
			req := httptest.NewRequest(http.MethodGet, "https://console.test/api/stats", nil)
			req.Header.Set("Origin", origin)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "*" {
				t.Fatalf("origins=%v Origin=%q: ACAO = %q, want *", origins, origin, got)
			}
			if got := rec.Header().Get("Access-Control-Allow-Credentials"); got != "" {
				t.Fatalf("origins=%v Origin=%q: Allow-Credentials = %q, want empty", origins, origin, got)
			}
			if got := rec.Header().Get("Vary"); got != "" {
				t.Fatalf("origins=%v Origin=%q: Vary = %q, want empty", origins, origin, got)
			}
		}
	}
}

func TestExplicitOriginsStillEchoWithCredentials(t *testing.T) {
	h := corsTestHandler(&server{allowedOrigins: []string{"https://console.test"}})

	req := httptest.NewRequest(http.MethodGet, "https://console.test/api/stats", nil)
	req.Header.Set("Origin", "https://console.test")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "https://console.test" {
		t.Fatalf("allowed origin: ACAO = %q", got)
	}
	if got := rec.Header().Get("Access-Control-Allow-Credentials"); got != "true" {
		t.Fatalf("allowed origin: Allow-Credentials = %q, want true", got)
	}

	req = httptest.NewRequest(http.MethodGet, "https://console.test/api/stats", nil)
	req.Header.Set("Origin", "https://evil.example")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "" {
		t.Fatalf("hostile origin: ACAO = %q, want empty", got)
	}
	if got := rec.Header().Get("Access-Control-Allow-Credentials"); got != "" {
		t.Fatalf("hostile origin: Allow-Credentials = %q, want empty", got)
	}
}

func TestParseOriginsTreatsWildcardAsNoAllowlist(t *testing.T) {
	tests := []struct {
		raw  string
		want []string
	}{
		{"*", nil},
		{" https://a.test , * ", nil},
		{" https://a.test , https://b.test/ ", []string{"https://a.test", "https://b.test/"}},
		{"", nil},
	}
	for _, tc := range tests {
		got := parseOrigins(tc.raw)
		if len(got) != len(tc.want) {
			t.Fatalf("parseOrigins(%q) = %v, want %v", tc.raw, got, tc.want)
		}
		for i := range got {
			if got[i] != tc.want[i] {
				t.Fatalf("parseOrigins(%q)[%d] = %q, want %q", tc.raw, i, got[i], tc.want[i])
			}
		}
	}
}

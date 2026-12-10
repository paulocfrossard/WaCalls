package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"wacalls/internal/voip/logbuf"
)

const (
	overviewAdminToken    = "overview-admin-token"
	overviewOperatorToken = "overview-operator-token"
	overviewTestSource    = "overview-test"
)

// newAdminOverviewServer builds a real authenticated server (or an
// -auth-disabled one) and seeds a session token for each principal.
func newAdminOverviewServer(t *testing.T, authDisabled bool) *server {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	s, err := newServer(ctx, serverOptions{
		DBPath:       filepath.Join(t.TempDir(), "admin_overview.db"),
		AdminUser:    "admin",
		AdminPass:    "overview-pass-123",
		SessionTTL:   time.Hour,
		AuthDisabled: authDisabled,
	}, testLogger())
	if err != nil {
		t.Fatalf("newServer: %v", err)
	}
	t.Cleanup(func() { s.audit.Close() })
	if authDisabled {
		return s
	}

	if _, err := s.auth.insertUserIfAbsent(ctx, "overview-op-id", "operator", []byte("operator-password"), "operator", time.Now().UnixMilli()); err != nil {
		t.Fatalf("seed operator: %v", err)
	}
	adminID, _, _, err := s.auth.getUserByUsername(ctx, "admin")
	if err != nil {
		t.Fatalf("lookup admin: %v", err)
	}
	now := time.Now()
	seed := func(userID, token string) {
		t.Helper()
		if err := s.auth.insertSession(ctx, mustSessionID(t), userID, sha256Hex(token), now.UnixMilli(), now.Add(time.Hour).UnixMilli()); err != nil {
			t.Fatalf("seed session for %s: %v", userID, err)
		}
	}
	seed(adminID, overviewAdminToken)
	seed("overview-op-id", overviewOperatorToken)
	return s
}

// resetOverviewRing isolates each case from the process-wide ring and puts
// the global toggle back the way it was found.
func resetOverviewRing(t *testing.T, enabled bool) {
	t.Helper()
	previous := logbuf.Enabled()
	logbuf.Default().Reset()
	logbuf.SetEnabled(enabled)
	t.Cleanup(func() {
		logbuf.SetEnabled(previous)
		logbuf.Default().Reset()
	})
}

func overviewRequest(t *testing.T, h http.Handler, token string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/api/admin/overview", nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func decodeOverview(t *testing.T, rec *httptest.ResponseRecorder, dst any) {
	t.Helper()
	if err := json.Unmarshal(rec.Body.Bytes(), dst); err != nil {
		t.Fatalf("decode response (%d): %v; body=%s", rec.Code, err, rec.Body.String())
	}
}

func assertJSONKeys(t *testing.T, label string, obj map[string]any, want ...string) {
	t.Helper()
	if len(obj) != len(want) {
		t.Fatalf("%s keys = %v, want exactly %v", label, sortedKeys(obj), want)
	}
	for _, key := range want {
		if _, ok := obj[key]; !ok {
			t.Fatalf("%s missing key %q (keys=%v)", label, key, sortedKeys(obj))
		}
	}
}

func sortedKeys(obj map[string]any) []string {
	out := make([]string, 0, len(obj))
	for k := range obj {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func nestedObject(t *testing.T, obj map[string]any, key string) map[string]any {
	t.Helper()
	child, ok := obj[key].(map[string]any)
	if !ok {
		t.Fatalf("%s is not an object: %T", key, obj[key])
	}
	return child
}

// TestAdminOverview is table-driven over the RBAC, degraded and redaction
// paths. Two real servers are shared across cases: starting one costs a
// bcrypt bootstrap, and this suite already runs under -race.
func TestAdminOverview(t *testing.T) {
	authS := newAdminOverviewServer(t, false)
	// -auth-disabled needs no second bcrypt bootstrap: the handler denies the
	// request before reading any state from this server anyway.
	disabledS := &server{
		auth:         authS.auth,
		audit:        authS.audit,
		log:          authS.log,
		authDisabled: true,
		sessions:     newSessionManager(context.Background(), nil, nil, nil, nil, testLogger(), 0),
	}

	var tailWantSeqs []int64
	cases := []struct {
		name         string
		authDisabled bool
		token        string
		ringEnabled  bool
		noBroker     bool
		seedEvents   func(t *testing.T)
		wantStatus   int
		wantError    string
		assert       func(t *testing.T, s *server, rec *httptest.ResponseRecorder)
	}{
		{
			name:        "admin gets complete payload with no-store",
			token:       overviewAdminToken,
			ringEnabled: true,
			seedEvents: func(t *testing.T) {
				logbuf.LogEvent(overviewTestSource, logbuf.LevelWarn, "warn from test", map[string]any{"safe": "ok"})
				logbuf.LogEvent(overviewTestSource, logbuf.LevelInfo, "info from test", nil)
			},
			wantStatus: http.StatusOK,
			assert: func(t *testing.T, _ *server, rec *httptest.ResponseRecorder) {
				var body adminOverviewResponse
				decodeOverview(t, rec, &body)
				if body.Sessions == nil {
					t.Fatal("sessions must serialize as [], not null")
				}
				if body.RecentErrors == nil {
					t.Fatal("recentErrors must serialize as [], not null")
				}
				if body.FetchedAt <= 0 {
					t.Fatalf("fetchedAt = %d, want unix ms", body.FetchedAt)
				}
				if body.Stats.Goroutines <= 0 || body.Stats.MemoryBytes == 0 {
					t.Fatalf("stats not populated: %+v", body.Stats)
				}
				if body.Degraded.Errors || body.Degraded.Stats {
					t.Fatalf("unexpected degraded flags: %+v", body.Degraded)
				}
				if len(body.RecentErrors) != 1 || body.RecentErrors[0].Level != logbuf.LevelWarn {
					t.Fatalf("recentErrors = %+v, want only the warn event", body.RecentErrors)
				}
				if body.RecentErrors[0].Fields["safe"] != "ok" {
					t.Fatalf("fields lost safe value: %v", body.RecentErrors[0].Fields)
				}

				// Exact wire shape: no extra or renamed fields anywhere.
				var raw map[string]any
				decodeOverview(t, rec, &raw)
				assertJSONKeys(t, "root", raw, "sessions", "stats", "recentErrors", "fetchedAt", "degraded")
				assertJSONKeys(t, "stats", nestedObject(t, raw, "stats"), "activeCalls", "maxTotal", "droppedEvents", "goroutines", "memoryBytes")
				assertJSONKeys(t, "degraded", nestedObject(t, raw, "degraded"), "errors", "stats")
				events, ok := raw["recentErrors"].([]any)
				if !ok || len(events) != 1 {
					t.Fatalf("recentErrors array = %v", raw["recentErrors"])
				}
				event, ok := events[0].(map[string]any)
				if !ok {
					t.Fatalf("event is not an object: %T", events[0])
				}
				assertJSONKeys(t, "event", event, "seq", "ts", "source", "level", "msg", "fields")
			},
		},
		{
			name:        "operator forbidden",
			token:       overviewOperatorToken,
			ringEnabled: true,
			wantStatus:  http.StatusForbidden,
			wantError:   "forbidden",
		},
		{
			name:        "anonymous unauthorized",
			ringEnabled: true,
			wantStatus:  http.StatusUnauthorized,
			wantError:   "unauthorized",
		},
		{
			name:         "auth disabled explicitly denied",
			authDisabled: true,
			ringEnabled:  true,
			wantStatus:   http.StatusForbidden,
			wantError:    "admin overview unavailable",
		},
		{
			name:        "ring off reports degraded errors",
			token:       overviewAdminToken,
			ringEnabled: false,
			wantStatus:  http.StatusOK,
			assert: func(t *testing.T, _ *server, rec *httptest.ResponseRecorder) {
				var body adminOverviewResponse
				decodeOverview(t, rec, &body)
				if body.RecentErrors == nil || len(body.RecentErrors) != 0 {
					t.Fatalf("recentErrors = %+v, want empty array", body.RecentErrors)
				}
				if !body.Degraded.Errors || body.Degraded.Stats {
					t.Fatalf("degraded = %+v, want errors=true stats=false", body.Degraded)
				}
				if strings.Contains(rec.Body.String(), "\"recentErrors\":null") {
					t.Fatal("recentErrors serialized as null")
				}
			},
		},
		{
			name:        "server-side redaction",
			token:       overviewAdminToken,
			ringEnabled: true,
			seedEvents: func(t *testing.T) {
				fields := map[string]any{
					"call_id":       "secret-call-id",
					"peer":          "secret-peer",
					"jid":           "secret-jid",
					"Authorization": "Bearer secret-authorization",
					"Bearer":        "secret-bearer",
					"api_key":       "secret-api-key",
					"key":           "secret-key",
					"password":      "secret-password",
					"senha":         "secret-senha",
					"key_hash":      "secret-key-hash",
					"token_sha256":  "secret-token-hash",
					"cookieHash":    "secret-cookie-hash",
					"nested":        map[string]any{"api_key": "secret-nested", "safe": "visible"},
					"safe":          "visible",
				}
				logbuf.LogEvent(overviewTestSource, logbuf.LevelError, "redaction probe", fields)
				// Redaction must deep-copy: the ring's original map stays intact.
				wantOriginal := map[string]string{
					"call_id": "secret-call-id", "api_key": "secret-api-key",
					"password": "secret-password", "key_hash": "secret-key-hash",
				}
				t.Cleanup(func() {
					for name, want := range wantOriginal {
						if fields[name] != want {
							t.Errorf("original fields[%q] = %v, want %q", name, fields[name], want)
						}
					}
				})
			},
			wantStatus: http.StatusOK,
			assert: func(t *testing.T, _ *server, rec *httptest.ResponseRecorder) {
				body := rec.Body.String()
				if strings.Contains(body, "secret-") {
					t.Fatalf("sensitive value leaked in response: %s", body)
				}
				if !strings.Contains(body, redactedFieldValue) || !strings.Contains(body, "visible") {
					t.Fatalf("expected masked secrets and preserved safe fields: %s", body)
				}
				var decoded adminOverviewResponse
				decodeOverview(t, rec, &decoded)
				if len(decoded.RecentErrors) != 1 {
					t.Fatalf("recentErrors = %+v", decoded.RecentErrors)
				}
				fields := decoded.RecentErrors[0].Fields
				for _, name := range []string{"call_id", "peer", "jid", "Authorization", "Bearer", "api_key", "key", "password", "senha", "key_hash", "token_sha256", "cookieHash"} {
					if fields[name] != redactedFieldValue {
						t.Errorf("field %q = %v, want %q", name, fields[name], redactedFieldValue)
					}
				}
				nested, ok := fields["nested"].(map[string]any)
				if !ok || nested["api_key"] != redactedFieldValue || nested["safe"] != "visible" {
					t.Fatalf("nested redaction failed: %v", fields["nested"])
				}
			},
		},
		{
			name:        "recent errors take ring tail",
			token:       overviewAdminToken,
			ringEnabled: true,
			seedEvents: func(t *testing.T) {
				tailWantSeqs = nil
				// 12 events, but only the last 10 are considered; warn/error
				// inside that window are returned newest first.
				for i := 1; i <= 12; i++ {
					level := logbuf.LevelInfo
					if i%3 == 0 {
						level = logbuf.LevelError
					} else if i%4 == 0 {
						level = logbuf.LevelWarn
					}
					logbuf.LogEvent(overviewTestSource, level, fmt.Sprintf("event-%d", i), map[string]any{"i": i})
					if i >= 3 && (level == logbuf.LevelError || level == logbuf.LevelWarn) {
						tailWantSeqs = append([]int64{int64(i)}, tailWantSeqs...) // newest first
					}
				}
			},
			wantStatus: http.StatusOK,
			assert: func(t *testing.T, _ *server, rec *httptest.ResponseRecorder) {
				var body adminOverviewResponse
				decodeOverview(t, rec, &body)
				gotSeqs := make([]int64, 0, len(body.RecentErrors))
				for _, ev := range body.RecentErrors {
					gotSeqs = append(gotSeqs, ev.Seq)
				}
				if fmt.Sprint(gotSeqs) != fmt.Sprint(tailWantSeqs) {
					t.Fatalf("seqs = %v, want %v (last 10 events, warn/error, ts desc)", gotSeqs, tailWantSeqs)
				}
				if len(body.RecentErrors) > adminOverviewMaxErrors {
					t.Fatalf("got %d errors, cap is %d", len(body.RecentErrors), adminOverviewMaxErrors)
				}
			},
		},
		{
			name:        "server stats helper shared, no HTTP",
			token:       overviewAdminToken,
			ringEnabled: true,
			wantStatus:  http.StatusOK,
			assert: func(t *testing.T, s *server, rec *httptest.ResponseRecorder) {
				// Direct in-process call: no Handler, no RoundTripper,
				// no self-HTTP.
				got, ok := s.serverStatsSnapshot()
				if !ok {
					t.Fatal("serverStatsSnapshot failed with a live broker")
				}
				if got.ActiveCalls != s.broker.ActiveCallCount() ||
					got.MaxTotal != s.broker.MaxTotalCalls() ||
					got.DroppedEvents != s.broker.DroppedEvents() {
					t.Fatalf("snapshot broker fields disagree: %+v", got)
				}
				if got.Goroutines <= 0 || got.MemoryBytes == 0 {
					t.Fatalf("snapshot runtime fields empty: %+v", got)
				}
				if _, ok := (&server{}).serverStatsSnapshot(); ok {
					t.Fatal("snapshot must report unavailable when broker is nil")
				}

				// handleStats consumes the same helper and keeps its wider
				// field set.
				statsRec := httptest.NewRecorder()
				s.handleStats(statsRec, httptest.NewRequest(http.MethodGet, "/api/stats", nil))
				if statsRec.Code != http.StatusOK {
					t.Fatalf("handleStats status = %d: %s", statsRec.Code, statsRec.Body.String())
				}
				var stats map[string]any
				decodeOverview(t, statsRec, &stats)
				assertJSONKeys(t, "stats", stats, "activeCalls", "maxTotal", "goroutines", "memoryBytes", "sysBytes", "gcPauseNs", "openFds", "droppedEvents", "calls")
				if stats["activeCalls"] != float64(got.ActiveCalls) ||
					stats["maxTotal"] != float64(got.MaxTotal) ||
					stats["droppedEvents"] != float64(got.DroppedEvents) {
					t.Fatalf("handleStats and snapshot disagree: %v vs %+v", stats, got)
				}
				if mem, ok := stats["memoryBytes"].(float64); !ok || mem <= 0 {
					t.Fatalf("handleStats memoryBytes = %v", stats["memoryBytes"])
				}
			},
		},
		{
			name:        "missing broker degrades stats",
			token:       overviewAdminToken,
			ringEnabled: true,
			noBroker:    true,
			wantStatus:  http.StatusOK,
			assert: func(t *testing.T, _ *server, rec *httptest.ResponseRecorder) {
				var body adminOverviewResponse
				decodeOverview(t, rec, &body)
				if !body.Degraded.Stats || body.Degraded.Errors {
					t.Fatalf("degraded = %+v, want stats=true errors=false", body.Degraded)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resetOverviewRing(t, tc.ringEnabled)
			s := authS
			if tc.authDisabled {
				s = disabledS
			}
			if tc.noBroker {
				// A server without a broker has no stats source; the overview
				// must still answer and flag degraded.stats.
				s = &server{
					auth:     authS.auth,
					audit:    authS.audit,
					log:      authS.log,
					sessions: newSessionManager(context.Background(), nil, nil, nil, nil, testLogger(), 0),
				}
			}
			if tc.seedEvents != nil {
				tc.seedEvents(t)
			}

			rec := overviewRequest(t, s.routes(), tc.token)
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d; body=%s", rec.Code, tc.wantStatus, rec.Body.String())
			}
			if got := rec.Header().Get("Cache-Control"); got != "no-store" {
				t.Fatalf("Cache-Control = %q, want no-store", got)
			}
			if tc.wantError != "" {
				var errBody struct {
					Error string `json:"error"`
				}
				decodeOverview(t, rec, &errBody)
				if errBody.Error != tc.wantError {
					t.Fatalf("error = %q, want %q", errBody.Error, tc.wantError)
				}
			}
			if tc.assert != nil {
				tc.assert(t, s, rec)
			}
		})
	}
}

package main

import (
	"net/http"
	"os"
	"runtime"
	"sort"
	"strings"
	"time"

	"wacalls/internal/voip/logbuf"
)

// admin overview response contract. Structs (rather than map[string]any) keep
// the wire shape exact: no extra fields may sneak into this endpoint.
type adminOverviewStats struct {
	ActiveCalls   int    `json:"activeCalls"`
	MaxTotal      int    `json:"maxTotal"`
	DroppedEvents int64  `json:"droppedEvents"`
	Goroutines    int    `json:"goroutines"`
	MemoryBytes   uint64 `json:"memoryBytes"`
}

type adminOverviewEvent struct {
	Seq    int64          `json:"seq"`
	TS     time.Time      `json:"ts"`
	Source string         `json:"source"`
	Level  string         `json:"level"`
	Msg    string         `json:"msg"`
	Fields map[string]any `json:"fields"`
}

type adminOverviewDegraded struct {
	Errors bool `json:"errors"`
	Stats  bool `json:"stats"`
}

type adminOverviewResponse struct {
	Sessions     []SessionInfo         `json:"sessions"`
	Stats        adminOverviewStats    `json:"stats"`
	RecentErrors []adminOverviewEvent  `json:"recentErrors"`
	FetchedAt    int64                 `json:"fetchedAt"`
	Degraded     adminOverviewDegraded `json:"degraded"`
}

const (
	// EventsSince walks the ring oldest-first. Page through it instead of
	// calling EventsSince(0, 500) (which returns the 500 OLDEST events).
	adminOverviewPageSize = 500
	// Upper bound on error/warn rows in the overview payload.
	adminOverviewMaxErrors = 10
	// One scan of the 2000-event ring takes 4 pages. The extra headroom keeps
	// the loop bounded even under concurrent emission.
	adminOverviewMaxPages = 16
)

// handleAdminOverview serves one aggregated request for the admin dashboard.
//
//	GET /api/admin/overview
//	→ {"sessions":[...],"stats":{...},"recentErrors":[...],"fetchedAt":N,
//	   "degraded":{"errors":bool,"stats":bool}}
//
// RBAC alone is not enough: requireRole deliberately passes requests through
// when auth is disabled or the auth store is nil. This endpoint exposes
// session identities and diagnostic events, so it denies those modes itself.
// Every response (including 401/403 from middleware) is no-store: see
// noStorePath in httpapi.go.
func (s *server) handleAdminOverview(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.authDisabled || s.auth == nil {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "admin overview unavailable"})
		return
	}

	sessions := []SessionInfo{}
	if s.sessions != nil {
		if infos := s.sessions.infos(); infos != nil {
			sessions = infos
		}
	}

	stats, statsOK := s.serverStatsSnapshot()
	recentErrors, errorsOK := recentOverviewEvents(adminOverviewMaxErrors)

	writeJSON(w, http.StatusOK, adminOverviewResponse{
		Sessions: sessions,
		Stats: adminOverviewStats{
			ActiveCalls:   stats.ActiveCalls,
			MaxTotal:      stats.MaxTotal,
			DroppedEvents: stats.DroppedEvents,
			Goroutines:    stats.Goroutines,
			MemoryBytes:   stats.MemoryBytes,
		},
		RecentErrors: recentErrors,
		FetchedAt:    time.Now().UnixMilli(),
		Degraded: adminOverviewDegraded{
			Errors: !errorsOK,
			Stats:  !statsOK,
		},
	})
}

// serverStatsSnapshot is the shared process/broker snapshot used by both
// handleStats and handleAdminOverview. It reads state directly in-process —
// no self-HTTP call — and is intentionally named differently from
// callRegistry.statsSnapshot() (per-call media counters) to avoid collisions.
// ok is false when the broker is unavailable; callers surface that as
// degraded.stats rather than publishing zeroed metrics as real ones.
func (s *server) serverStatsSnapshot() (serverStats, bool) {
	if s == nil || s.broker == nil {
		return serverStats{}, false
	}
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	fds := -1
	if entries, err := os.ReadDir("/proc/self/fd"); err == nil {
		fds = len(entries) - 1 // the directory fd itself appears in the listing
		if fds < 0 {
			fds = 0
		}
	}
	return serverStats{
		ActiveCalls:   s.broker.ActiveCallCount(),
		MaxTotal:      s.broker.MaxTotalCalls(),
		Goroutines:    runtime.NumGoroutine(),
		MemoryBytes:   m.Alloc,
		SysBytes:      m.Sys,
		GCPauseNs:     m.PauseNs[(m.NumGC+255)%256],
		OpenFds:       fds,
		DroppedEvents: s.broker.DroppedEvents(),
	}, true
}

// serverStats carries every field handleStats emits; the overview selects
// the five public overview fields from it.
type serverStats struct {
	ActiveCalls   int
	MaxTotal      int
	Goroutines    int
	MemoryBytes   uint64
	SysBytes      uint64
	GCPauseNs     uint64
	OpenFds       int
	DroppedEvents int64
}

// recentOverviewEvents returns the last limit events in the ring, filtered
// to warn/error and newest first. A sliding tail is kept while paging the
// ring because EventsSince is oldest-first; callers must not mistake a single
// EventsSince(0, 500) page for the newest events. ok is false when the ring
// is disabled, so the caller can mark degraded.errors instead of reporting
// an empty-but-healthy result.
func recentOverviewEvents(limit int) ([]adminOverviewEvent, bool) {
	if !logbuf.Enabled() {
		return []adminOverviewEvent{}, false
	}
	if limit <= 0 {
		return []adminOverviewEvent{}, true
	}

	buf := logbuf.Default()
	tail := make([]logbuf.Event, 0, limit)
	since := int64(0)
	for page := 0; page < adminOverviewMaxPages; page++ {
		events, next := buf.EventsSince(since, adminOverviewPageSize)
		for _, ev := range events {
			if len(tail) == limit {
				copy(tail, tail[1:])
				tail[limit-1] = ev
			} else {
				tail = append(tail, ev)
			}
		}
		if len(events) < adminOverviewPageSize || next <= since {
			break
		}
		since = next
	}

	out := make([]adminOverviewEvent, 0, limit)
	for _, ev := range tail {
		if ev.Level != logbuf.LevelError && ev.Level != logbuf.LevelWarn {
			continue
		}
		out = append(out, adminOverviewEvent{
			Seq:    ev.Seq,
			TS:     ev.TS,
			Source: ev.Source,
			Level:  ev.Level,
			Msg:    ev.Msg,
			Fields: redactLogFields(ev.Fields),
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].TS.Equal(out[j].TS) {
			return out[i].Seq > out[j].Seq // seq disambiguates equal timestamps
		}
		return out[i].TS.After(out[j].TS)
	})
	return out, true
}

const redactedFieldValue = "[REDACTED]"

// sensitiveFieldWords identifies field NAMES whose values must never reach a
// client. Short ambiguous tokens (key/jid/pwd) match whole words;
// distinctive ones also match inside compound names such as apiKeyHash or
// session_token_sha256. A bare "hash" (e.g. an audio PCM fingerprint) stays.
var sensitiveFieldWords = map[string]bool{
	"peer": true, "jid": true, "callid": true, "key": true, "pwd": true,
	"bearer": true, "apikey": true, "authorization": true, "token": true,
	"cookie": true, "password": true, "passwd": true, "senha": true,
	"secret": true, "credential": true,
}

func isSensitiveFieldName(name string) bool {
	normalized := strings.Map(func(r rune) rune {
		switch {
		case r >= 'A' && r <= 'Z':
			return r + ('a' - 'A')
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			return r
		default:
			return ' '
		}
	}, name)
	for _, word := range strings.Fields(normalized) {
		if sensitiveFieldWords[word] {
			return true
		}
	}
	// Compound names with separators (call_id, api-key, session.token) read as
	// multiple words above; check the separator-free form as well.
	compact := strings.ReplaceAll(normalized, " ", "")
	for word := range sensitiveFieldWords {
		if len(word) > 3 && (strings.Contains(normalized, word) || strings.Contains(compact, word)) {
			return true
		}
	}
	// Hashes of credentials are credentials too; never serialize key_hash,
	// token_sha256, cookieHash and friends.
	if strings.Contains(normalized, "hash") {
		for _, word := range []string{"key", "token", "cookie", "secret", "password", "senha", "credential", "session"} {
			if strings.Contains(normalized, word) {
				return true
			}
		}
	}
	return false
}

// redactLogFields deep-copies fields before redaction: the ring owns the
// original maps and mutating them would corrupt later /api/debug/logs reads.
// Client-side masking is defense in depth, never the sole barrier.
func redactLogFields(src map[string]any) map[string]any {
	out := make(map[string]any, len(src))
	for name, value := range src {
		if isSensitiveFieldName(name) {
			out[name] = redactedFieldValue
			continue
		}
		out[name] = redactLogValue(value)
	}
	return out
}

func redactLogValue(value any) any {
	switch v := value.(type) {
	case map[string]any:
		return redactLogFields(v)
	case map[string]string:
		converted := make(map[string]any, len(v))
		for name, item := range v {
			converted[name] = item
		}
		return redactLogFields(converted)
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = redactLogValue(item)
		}
		return out
	case []string:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = item
		}
		return out
	default:
		return value
	}
}

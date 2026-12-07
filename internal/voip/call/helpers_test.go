package call

import (
	"strings"
	"testing"
)

func TestMaskJID(t *testing.T) {
	cases := []struct {
		name, jid, want string
	}{
		{"full user with domain", "5511999999999:5@example.com", "*********9999@example.com"},
		{"device suffix removed", "551299998888:5@lid", "********8888@lid"},
		{"bare JID", "5511999999999@example.com", "*********9999@example.com"},
		{"short user", "123@lid", "****@lid"},
		{"exactly four chars", "abcd@lid", "****@lid"},
		{"no domain", "1234567890", "******7890"},
		{"empty", "", "****"},
		{"unicode user", "ΑΒΓΔΕΖΗΘ@x", "****ΕΖΗΘ@x"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := maskJID(tc.jid); got != tc.want {
				t.Errorf("maskJID(%q) = %q, want %q", tc.jid, got, tc.want)
			}
			if strings.Contains(tc.jid, "@") && !strings.Contains(maskJID(tc.jid), "@") {
				t.Errorf("maskJID(%q) dropped the domain", tc.jid)
			}
		})
	}
}

func TestTruncateForLog(t *testing.T) {
	if got := truncateForLog("short", 64); got != "short" {
		t.Errorf("short value changed: %q", got)
	}
	long := strings.Repeat("a", 100)
	got := truncateForLog(long, 64)
	if len([]rune(got)) != 64 || got != strings.Repeat("a", 64) {
		t.Errorf("long value not truncated to 64 runes: %q", got)
	}
	unicode := strings.Repeat("界", 100)
	if got := truncateForLog(unicode, 64); len([]rune(got)) != 64 {
		t.Errorf("unicode value not truncated to 64 runes: %d", len([]rune(got)))
	}
}

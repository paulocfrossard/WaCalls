package main

import (
	"context"
	"errors"
	"net"
	"net/http"
	"testing"
)

// TestWebhookURLValidationContract pins the trust model: webhook egress is
// opt-in and fail-closed. An empty allowlist denies every target, including
// loopback and the instance-metadata address; an explicit allowlist permits
// only its exact hostnames.
func TestWebhookURLValidationContract(t *testing.T) {
	for _, raw := range []string{
		"http://127.0.0.1:8080/hook",
		"http://192.168.1.10:5678/hook",
		"http://169.254.169.254/latest/meta-data/",
		"https://example.com/hook",
	} {
		if err := validateWebhookURL(raw, nil); err == nil {
			t.Fatalf("validateWebhookURL(%q, nil) = nil, want deny by default", raw)
		}
	}
	if err := validateWebhookURL("http://example.com/hook", []string{"example.com"}); err != nil {
		t.Fatalf("explicit allowlist with public host: %v", err)
	}
	if err := validateWebhookURL("http://evil.example.com/hook", []string{"example.com"}); err == nil {
		t.Fatal("host outside the explicit allowlist was accepted")
	}
}

// TestValidateWebhookTargetRejectsInternalIPs covers the resolved-address
// policy independently of the hostname allowlist: a public-looking hostname
// must not be usable to reach loopback, metadata, RFC1918, CGNAT or any other
// non-global address.
func TestValidateWebhookTargetRejectsInternalIPs(t *testing.T) {
	resolver := func(ip net.IP) func(context.Context, string) ([]net.IP, error) {
		return func(context.Context, string) ([]net.IP, error) { return []net.IP{ip}, nil }
	}
	cases := []struct {
		name string
		ip   string
	}{
		{"loopback", "127.0.0.1"},
		{"loopback-v6", "::1"},
		{"metadata", "169.254.169.254"},
		{"link-local", "169.254.10.20"},
		{"private-v4", "10.1.2.3"},
		{"private-v6-ula", "fd00::1"},
		{"cgnat", "100.64.0.1"},
		{"multicast", "224.0.0.1"},
		{"unspecified", "0.0.0.0"},
		{"ipv4-mapped-metadata", "::ffff:169.254.169.254"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ip := net.ParseIP(tc.ip)
			if ip == nil {
				t.Fatalf("bad test IP %q", tc.ip)
			}
			err := validateWebhookTarget(context.Background(),
				"https://hooks.example.com/hook", []string{"hooks.example.com"}, resolver(ip))
			if err == nil {
				t.Fatalf("target resolving to %s was accepted", tc.ip)
			}
		})
	}
}

func TestValidateWebhookTargetAllowsPublicIP(t *testing.T) {
	resolver := func(context.Context, string) ([]net.IP, error) {
		return []net.IP{net.ParseIP("93.184.216.34")}, nil
	}
	if err := validateWebhookTarget(context.Background(),
		"https://hooks.example.com/hook", []string{"hooks.example.com"}, resolver); err != nil {
		t.Fatalf("public target with explicit allowlist: %v", err)
	}
}

func TestValidateWebhookTargetRejectsMixedDNSAnswers(t *testing.T) {
	resolver := func(context.Context, string) ([]net.IP, error) {
		return []net.IP{net.ParseIP("93.184.216.34"), net.ParseIP("127.0.0.1")}, nil
	}
	if err := validateWebhookTarget(context.Background(),
		"https://hooks.example.com/hook", []string{"hooks.example.com"}, resolver); err == nil {
		t.Fatal("a mixed DNS answer containing loopback was accepted")
	}
}

func TestValidateWebhookTargetFailsClosedOnLookupError(t *testing.T) {
	boom := errors.New("dns unavailable")
	resolver := func(context.Context, string) ([]net.IP, error) { return nil, boom }
	if err := validateWebhookTarget(context.Background(),
		"https://hooks.example.com/hook", []string{"hooks.example.com"}, resolver); err == nil {
		t.Fatal("resolution failure was treated as success")
	}
}

// Redirects remain disabled by construction; this contract check makes sure
// the client does not silently start following them again.
func TestWebhookClientDoesNotFollowRedirects(t *testing.T) {
	w := newWebhookWorker(nil, testLogger(), []string{"hooks.example.com"})
	if w.client.CheckRedirect == nil {
		t.Fatal("webhook client has no redirect policy")
	}
	err := w.client.CheckRedirect(nil, nil)
	if !errors.Is(err, http.ErrUseLastResponse) {
		t.Fatalf("redirect policy = %v, want http.ErrUseLastResponse", err)
	}
}

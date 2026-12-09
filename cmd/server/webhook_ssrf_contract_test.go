package main

import "testing"

// TestWebhookURLValidationContract locks in the documented trust model from
// docs/security.md:123-141: with an empty allowlist any http/https host is
// accepted (receivers are commonly on localhost/LAN), delivery is blind, and
// registration is restricted to the admin role. Operators who need to exclude
// internal or metadata addresses must configure -webhook-allow-hosts.
func TestWebhookURLValidationContract(t *testing.T) {
	for _, raw := range []string{
		"http://127.0.0.1:8080/hook",
		"http://192.168.1.10:5678/hook",
		"http://169.254.169.254/latest/meta-data/",
	} {
		if err := validateWebhookURL(raw, nil); err != nil {
			t.Fatalf("validateWebhookURL(%q, nil) = %v, want nil per documented default", raw, err)
		}
		if err := validateWebhookURL(raw, []string{"chatwoot.local"}); err == nil {
			t.Fatalf("validateWebhookURL(%q, allowlist) = nil, want rejection", raw)
		}
	}
}

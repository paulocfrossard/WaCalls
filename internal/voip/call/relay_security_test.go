package call

import (
	"fmt"
	"testing"

	"wacalls/internal/voip/core"
)

func TestBuildRelayConfigsRejectsNonPublicIPs(t *testing.T) {
	cases := []struct {
		name string
		ip   string
		want bool
	}{
		{"private 10/8", "10.0.0.5", false},
		{"loopback", "127.0.0.1", false},
		{"link-local", "169.254.1.1", false},
		{"cgnat", "100.64.0.1", false},
		{"invalid", "not-an-ip", false},
		{"unspecified", "0.0.0.0", false},
		{"multicast", "224.0.0.1", false},
		{"ipv6 loopback", "::1", false},
		{"public ipv4", "1.2.3.4", true},
		{"public ipv6", "2606:4700::1111", true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			endpoints := []core.RelayEndpoint{{
				IP: tc.ip, Protocol: 0, Key: "k", RawToken: []byte{1},
			}}
			got := buildRelayConfigs(endpoints)
			if !tc.want {
				if len(got) != 0 {
					t.Fatalf("non-routable IP %q produced configs: %+v", tc.ip, got)
				}
				return
			}
			if len(got) != 1 || got[0].IP != tc.ip {
				t.Fatalf("public IP %q: got %+v, want one config with that IP", tc.ip, got)
			}
		})
	}
}

func TestBuildRelayConfigsCapsRelays(t *testing.T) {
	var endpoints []core.RelayEndpoint
	for i := 1; i <= 20; i++ {
		endpoints = append(endpoints, core.RelayEndpoint{
			IP: fmt.Sprintf("8.8.8.%d", i), Protocol: 0,
			Key: "k", RawToken: []byte{byte(i)},
		})
	}

	got := buildRelayConfigs(endpoints)
	if len(got) != maxRelaysPerCall {
		t.Fatalf("got %d relay configs, want %d", len(got), maxRelaysPerCall)
	}
	for i, relay := range got {
		wantIP := fmt.Sprintf("8.8.8.%d", i+1)
		if relay.IP != wantIP {
			t.Errorf("relay[%d].IP = %q, want %q", i, relay.IP, wantIP)
		}
	}
}

package signaling

import (
	"bytes"
	"fmt"
	"testing"

	waBinary "go.mau.fi/whatsmeow/binary"
)

func TestParseRelayFromAckCapsRelays(t *testing.T) {
	content := []waBinary.Node{
		{Tag: "key", Content: []byte("relaykey123")},
		{Tag: "token", Attrs: waBinary.Attrs{"id": "0"}, Content: []byte{0xAA, 0xBB}},
	}
	for i := 0; i < 20; i++ {
		content = append(content, waBinary.Node{
			Tag: "te2",
			Attrs: waBinary.Attrs{
				"token_id": "0",
				"c2r_rtt":  fmt.Sprint(20 - i),
			},
			Content: []byte{1, 2, 3, byte(i + 1), 0x0d, 0x98},
		})
	}
	ack := &waBinary.Node{Tag: "ack", Content: []waBinary.Node{{
		Tag: "relay", Content: content,
	}}}

	res := ParseRelayFromAck(ack)
	if len(res.Relays) != maxRelaysPerCall {
		t.Fatalf("got %d relays from 20 te2 nodes, want %d", len(res.Relays), maxRelaysPerCall)
	}
	// The retained relays must still be ordered by RTT (9..20 here).
	last := -1
	for i, relay := range res.Relays {
		if relay.C2RRtt == nil {
			t.Fatalf("relay[%d] lost c2r_rtt: %+v", i, relay)
		}
		if *relay.C2RRtt <= last {
			t.Errorf("relay[%d].C2RRtt = %d, expected increasing order after %d", i, *relay.C2RRtt, last)
		}
		last = *relay.C2RRtt
	}
	if got := res.Relays[0].IP; got != "1.2.3.12" {
		t.Errorf("first relay IP = %q, want 1.2.3.12 (lowest RTT)", got)
	}
}

func TestParseRelayFromAckDiscardsOversizedSecrets(t *testing.T) {
	cases := []struct {
		name                           string
		tokenLen, authTokenLen, keyLen int
		wantToken, wantAuth, wantKey   bool
	}{
		{"within limits", 64, 64, 64, true, true, true},
		{"oversized token", 100, 2, 11, false, true, true},
		{"oversized auth token", 2, 100, 11, true, false, true},
		{"oversized key", 2, 2, 100, true, true, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ack := &waBinary.Node{Tag: "ack", Content: []waBinary.Node{{
				Tag: "relay",
				Content: []waBinary.Node{
					{Tag: "key", Content: bytes.Repeat([]byte{'k'}, tc.keyLen)},
					{Tag: "token", Attrs: waBinary.Attrs{"id": "0"}, Content: bytes.Repeat([]byte{'t'}, tc.tokenLen)},
					{Tag: "auth_token", Attrs: waBinary.Attrs{"id": "1"}, Content: bytes.Repeat([]byte{'a'}, tc.authTokenLen)},
					{Tag: "te2", Attrs: waBinary.Attrs{
						"token_id": "0", "auth_token_id": "1", "relay_name": "relay-A",
					}, Content: []byte{1, 2, 3, 4, 0x0d, 0x98}},
				},
			}}}

			res := ParseRelayFromAck(ack)
			if len(res.Relays) != 1 {
				t.Fatalf("got %d relays, want 1", len(res.Relays))
			}
			ep := res.Relays[0]
			if got := ep.Token != ""; got != tc.wantToken {
				t.Errorf("token present = %v, want %v (raw token len %d)", got, tc.wantToken, len(ep.RawToken))
			}
			if got := ep.AuthToken != ""; got != tc.wantAuth {
				t.Errorf("auth token present = %v, want %v (raw auth token len %d)", got, tc.wantAuth, len(ep.RawAuthToken))
			}
			if got := ep.Key != ""; got != tc.wantKey {
				t.Errorf("key present = %v, want %v", got, tc.wantKey)
			}
		})
	}
}

func TestParseRelayFromAckCapsParticipants(t *testing.T) {
	var devices []waBinary.Node
	for i := 0; i < 40; i++ {
		devices = append(devices, waBinary.Node{
			Tag:   "device",
			Attrs: waBinary.Attrs{"jid": fmt.Sprintf("%d:0@lid", i)},
		})
	}
	ack := &waBinary.Node{Tag: "ack", Content: []waBinary.Node{{
		Tag: "user", Content: devices,
	}}}

	res := ParseRelayFromAck(ack)
	if len(res.ParticipantJids) != maxRelayParticipants {
		t.Fatalf("got %d participants from 40 JIDs, want %d", len(res.ParticipantJids), maxRelayParticipants)
	}
	if res.ParticipantJids[0] != "0:0@lid" || res.ParticipantJids[len(res.ParticipantJids)-1] != "31:0@lid" {
		t.Errorf("participants = %v, want first 32 in stanza order", res.ParticipantJids)
	}
}

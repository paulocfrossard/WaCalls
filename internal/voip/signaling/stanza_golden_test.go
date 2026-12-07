package signaling

import (
	"context"
	"encoding/hex"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"testing"

	"wacalls/internal/voip/core"

	waBinary "go.mau.fi/whatsmeow/binary"
	"go.mau.fi/whatsmeow/types"
)

const (
	// GenerateCallStanzaID() is random; golden trees pin every "id" attribute to this value.
	goldenStanzaID = "0123456789ABCDEF0123456789ABCDEF"
	// Call IDs are passed explicitly to the builders, so GenerateCallID() is not involved.
	goldenCallID = "FEDCBA9876543210FEDCBA9876543210"

	// Baseline (v0.0.0-20261102152715-54038813c47f) wire encoding of
	// EncodeCallKeyMessage([]byte{0,1,...,31}). Wires: 0x52 = Message.call (field 10, LEN),
	// 0x22 = 34 bytes, 0x0a = Call.callKey (field 1, LEN), 0x20 = 32 bytes.
	// This literal is the regression anchor for the proto bump (v1054751086).
	goldenCallKeyProtoHex = "52220a20000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f"
)

var (
	goldenCallKey = []byte{
		0x00, 0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07,
		0x08, 0x09, 0x0a, 0x0b, 0x0c, 0x0d, 0x0e, 0x0f,
		0x10, 0x11, 0x12, 0x13, 0x14, 0x15, 0x16, 0x17,
		0x18, 0x19, 0x1a, 0x1b, 0x1c, 0x1d, 0x1e, 0x1f,
	}
	goldenCallKeyProto = []byte{
		0x52, 0x22, 0x0a, 0x20,
		0x00, 0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07,
		0x08, 0x09, 0x0a, 0x0b, 0x0c, 0x0d, 0x0e, 0x0f,
		0x10, 0x11, 0x12, 0x13, 0x14, 0x15, 0x16, 0x17,
		0x18, 0x19, 0x1a, 0x1b, 0x1c, 0x1d, 0x1e, 0x1f,
	}

	// Capability bytes are copied literally (not read from the production vars)
	// so a change to the wire payload is caught by the golden comparison.
	goldenCapabilityOffer     = []byte{0x01, 0x05, 0xf7, 0x09, 0xe4, 0xbb, 0x07}
	goldenCapabilityPreaccept = []byte{0x01, 0x05, 0xff, 0x09, 0xe4, 0xbb, 0x07}
	goldenTCToken             = []byte{0xaa, 0xbb, 0xcc}

	goldenPN        = types.NewJID("5511999999999", types.DefaultUserServer)
	goldenLID       = types.NewJID("9876543210987", types.HiddenUserServer)
	goldenPeerAD    = types.NewADJID("5511888888888", 0, 1)
	goldenPeerPlain = types.NewJID("5511888888888", types.DefaultUserServer)
	goldenDevice    = types.NewADJID("5511999999999", 0, 1)

	goldenEncNode = waBinary.Node{
		Tag:     "enc",
		Attrs:   waBinary.Attrs{"type": "1"},
		Content: []byte{0xca, 0xfe},
	}
	goldenParticipants = []waBinary.Node{{
		Tag:     "to",
		Attrs:   waBinary.Attrs{"jid": goldenDevice},
		Content: []waBinary.Node{goldenEncNode},
	}}
	goldenDeviceIdentity = waBinary.Node{
		Tag:     "device-identity",
		Attrs:   waBinary.Attrs{"jid": goldenDevice},
		Content: []byte{0x01, 0x02, 0x03},
	}
	goldenDevices = []types.JID{goldenDevice, types.NewADJID("5511999999999", 0, 2)}
)

// goldenSocket is a deterministic VoipSocket stub. The compile-time assertion
// guarantees it implements every method required by the production interface.
type goldenSocket struct {
	ownPN             types.JID
	ownLID            types.JID
	deviceIdentity    waBinary.Node
	hasDeviceIdentity bool
	devices           []types.JID
	participants      []waBinary.Node
	tcToken           []byte
	assertCalls       []goldenAssertCall
}

type goldenAssertCall struct {
	jids  []types.JID
	force bool
}

var _ core.VoipSocket = (*goldenSocket)(nil)

func newGoldenSocket() *goldenSocket {
	return &goldenSocket{
		ownPN:             goldenPN,
		ownLID:            goldenLID,
		deviceIdentity:    goldenDeviceIdentity,
		hasDeviceIdentity: true,
		devices:           goldenDevices,
		participants:      goldenParticipants,
		tcToken:           goldenTCToken,
	}
}

func (s *goldenSocket) OwnPN() types.JID { return s.ownPN }

func (s *goldenSocket) OwnLID() types.JID { return s.ownLID }

func (s *goldenSocket) AccountDeviceIdentityNode() (waBinary.Node, bool) {
	return s.deviceIdentity, s.hasDeviceIdentity
}

func (s *goldenSocket) SendNode(context.Context, waBinary.Node) error { return nil }

func (s *goldenSocket) Query(context.Context, waBinary.Node) (*waBinary.Node, error) {
	return nil, nil
}

func (s *goldenSocket) GetUSyncDevices(context.Context, []types.JID) ([]types.JID, error) {
	return s.devices, nil
}

func (s *goldenSocket) AssertSessions(_ context.Context, jids []types.JID, force bool) error {
	s.assertCalls = append(s.assertCalls, goldenAssertCall{
		jids:  append([]types.JID(nil), jids...),
		force: force,
	})
	return nil
}

func (s *goldenSocket) CreateParticipantNodes(context.Context, []types.JID, []byte, waBinary.Attrs) ([]waBinary.Node, bool, error) {
	return s.participants, s.hasDeviceIdentity, nil
}

func (s *goldenSocket) DecryptCallKey(context.Context, types.JID, *waBinary.Node) ([]byte, error) {
	return goldenCallKey, nil
}

func (s *goldenSocket) GetTCToken(context.Context, types.JID) ([]byte, error) {
	return s.tcToken, nil
}

func (s *goldenSocket) ResolveLIDForPN(_ context.Context, pn types.JID) types.JID { return pn }

// normalizeGoldenIDs replaces the random "id" attribute of every stanza node
// with a fixed value so golden trees can be compared with reflect.DeepEqual.
func normalizeGoldenIDs(n waBinary.Node) waBinary.Node {
	if _, hasID := n.Attrs["id"]; hasID {
		attrs := make(waBinary.Attrs, len(n.Attrs))
		for k, v := range n.Attrs {
			attrs[k] = v
		}
		attrs["id"] = goldenStanzaID
		n.Attrs = attrs
	}
	switch c := n.Content.(type) {
	case []waBinary.Node:
		kids := make([]waBinary.Node, len(c))
		for i, kid := range c {
			kids[i] = normalizeGoldenIDs(kid)
		}
		n.Content = kids
	case []byte:
		if c != nil {
			copied := make([]byte, len(c))
			copy(copied, c)
			n.Content = copied
		}
	}
	return n
}

func goldenCallWrap(to types.JID, inner waBinary.Node) waBinary.Node {
	return waBinary.Node{
		Tag:     "call",
		Attrs:   waBinary.Attrs{"to": to, "id": goldenStanzaID},
		Content: []waBinary.Node{inner},
	}
}

func goldenOfferNode(content []waBinary.Node) waBinary.Node {
	return waBinary.Node{
		Tag:     "offer",
		Attrs:   waBinary.Attrs{"call-id": goldenCallID, "call-creator": goldenLID},
		Content: content,
	}
}

func goldenAcceptNode(content []waBinary.Node) waBinary.Node {
	return waBinary.Node{
		Tag:     "accept",
		Attrs:   waBinary.Attrs{"call-id": goldenCallID, "call-creator": goldenLID},
		Content: content,
	}
}

func assertGoldenNode(t *testing.T, got, want waBinary.Node) {
	t.Helper()
	got = normalizeGoldenIDs(got)
	if reflect.DeepEqual(got, want) {
		return
	}
	var gotBuf, wantBuf strings.Builder
	writeGoldenNode(&gotBuf, got, 0)
	writeGoldenNode(&wantBuf, want, 0)
	t.Errorf("stanza mismatch\nwant:\n%s\ngot:\n%s", wantBuf.String(), gotBuf.String())
}

func writeGoldenNode(b *strings.Builder, n waBinary.Node, indent int) {
	fmt.Fprintf(b, "%s<%s", strings.Repeat("  ", indent), n.Tag)
	keys := make([]string, 0, len(n.Attrs))
	for k := range n.Attrs {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		fmt.Fprintf(b, " %s=%v", k, n.Attrs[k])
	}
	b.WriteString(">")
	switch c := n.Content.(type) {
	case []byte:
		fmt.Fprintf(b, " %x", c)
	case []waBinary.Node:
		for _, kid := range c {
			b.WriteString("\n")
			writeGoldenNode(b, kid, indent+1)
		}
		if len(c) > 0 {
			b.WriteString("\n" + strings.Repeat("  ", indent))
		}
	default:
		if c != nil {
			fmt.Fprintf(b, " %v", c)
		}
	}
	fmt.Fprintf(b, "</%s>", n.Tag)
}

// goldenCallKeyProtoBytes builds a wire message with the same layout as the
// golden bytes: Message.call (0x52) -> Call.callKey (0x0a).
func goldenCallKeyProtoBytes(keyLen int) []byte {
	key := make([]byte, keyLen)
	for i := range key {
		key[i] = byte(i)
	}
	call := append([]byte{0x0a, byte(keyLen)}, key...)
	return append([]byte{0x52, byte(len(call))}, call...)
}

func TestGoldenEncodeCallKeyMessage(t *testing.T) {
	// Arrange
	key := goldenCallKey

	// Act
	encoded, err := EncodeCallKeyMessage(key)

	// Assert
	if err != nil {
		t.Fatalf("EncodeCallKeyMessage() error = %v", err)
	}
	if got := hex.EncodeToString(encoded); got != goldenCallKeyProtoHex {
		t.Errorf("EncodeCallKeyMessage() hex = %s, want %s", got, goldenCallKeyProtoHex)
	}
}

func TestGoldenDecodeCallKeyPlaintextRoundTrip(t *testing.T) {
	// Arrange
	encoded, err := EncodeCallKeyMessage(goldenCallKey)
	if err != nil {
		t.Fatalf("EncodeCallKeyMessage() error = %v", err)
	}
	cases := []struct {
		name      string
		plaintext []byte
	}{
		{"encode/decode roundtrip", encoded},
		{"baseline golden bytes", goldenCallKeyProto},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Act
			key, err := DecodeCallKeyPlaintext(tc.plaintext)

			// Assert
			if err != nil {
				t.Fatalf("DecodeCallKeyPlaintext() error = %v", err)
			}
			if !reflect.DeepEqual(key, goldenCallKey) {
				t.Errorf("DecodeCallKeyPlaintext() key = %x, want %x", key, goldenCallKey)
			}
		})
	}
}

func TestGoldenDecodeCallKeyPlaintextRejectsInvalidLength(t *testing.T) {
	cases := []struct {
		name      string
		plaintext []byte
	}{
		{"no call field", nil},
		{"zero length key", goldenCallKeyProtoBytes(0)},
		{"31 byte key", goldenCallKeyProtoBytes(31)},
		{"33 byte key", goldenCallKeyProtoBytes(33)},
		{"malformed protobuf", []byte{0xff, 0xff, 0xff}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Act
			key, err := DecodeCallKeyPlaintext(tc.plaintext)

			// Assert
			if err == nil || key != nil {
				t.Errorf("DecodeCallKeyPlaintext(%x) = (%x, %v), want error and nil key", tc.plaintext, key, err)
			}
		})
	}
}

func TestGoldenBuildOfferStanza(t *testing.T) {
	audio8000 := waBinary.Node{Tag: "audio", Attrs: waBinary.Attrs{"enc": "opus", "rate": "8000"}}
	audio16000 := waBinary.Node{Tag: "audio", Attrs: waBinary.Attrs{"enc": "opus", "rate": "16000"}}
	net3 := waBinary.Node{Tag: "net", Attrs: waBinary.Attrs{"medium": "3"}}
	capability := waBinary.Node{Tag: "capability", Attrs: waBinary.Attrs{"ver": "1"}, Content: goldenCapabilityOffer}
	destination := waBinary.Node{Tag: "destination", Content: goldenParticipants}
	encopt := waBinary.Node{Tag: "encopt", Attrs: waBinary.Attrs{"keygen": "2"}}
	video := waBinary.Node{Tag: "video", Attrs: waBinary.Attrs{
		"enc": "vp8", "dec": "vp8", "orientation": "0",
		"screen_width": "1920", "screen_height": "1080", "device_orientation": "0",
	}}

	cases := []struct {
		name           string
		isVideo        bool
		deviceIdentity bool
		tcToken        []byte
		wantContent    []waBinary.Node
	}{
		{
			name:           "audio with tc token and device identity",
			isVideo:        false,
			deviceIdentity: true,
			tcToken:        goldenTCToken,
			wantContent: []waBinary.Node{
				{Tag: "privacy", Content: goldenTCToken},
				audio8000, audio16000, net3, capability, destination, encopt,
				goldenDeviceIdentity,
			},
		},
		{
			name:           "video without tc token and device identity",
			isVideo:        true,
			deviceIdentity: false,
			tcToken:        nil,
			wantContent: []waBinary.Node{
				audio8000, audio16000, video, net3, capability, destination, encopt,
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Arrange
			sock := newGoldenSocket()
			sock.hasDeviceIdentity = tc.deviceIdentity
			sock.tcToken = tc.tcToken

			// Act
			got, devices, err := BuildOfferStanza(context.Background(), sock, goldenCallID, goldenCallKey, goldenPeerAD, tc.isVideo)

			// Assert
			if err != nil {
				t.Fatalf("BuildOfferStanza() error = %v", err)
			}
			assertGoldenNode(t, got, goldenCallWrap(goldenPeerAD, goldenOfferNode(tc.wantContent)))
			if !reflect.DeepEqual(devices, goldenDevices) {
				t.Errorf("BuildOfferStanza() devices = %#v, want %#v", devices, goldenDevices)
			}
			wantAsserts := []goldenAssertCall{{jids: goldenDevices, force: false}}
			if !reflect.DeepEqual(sock.assertCalls, wantAsserts) {
				t.Errorf("AssertSessions calls = %#v, want %#v", sock.assertCalls, wantAsserts)
			}
		})
	}
}

func TestGoldenBuildAcceptStanza(t *testing.T) {
	audio16000 := waBinary.Node{Tag: "audio", Attrs: waBinary.Attrs{"enc": "opus", "rate": "16000"}}
	net3 := waBinary.Node{Tag: "net", Attrs: waBinary.Attrs{"medium": "3"}}
	encopt := waBinary.Node{Tag: "encopt", Attrs: waBinary.Attrs{"keygen": "2"}}
	video := waBinary.Node{Tag: "video", Attrs: waBinary.Attrs{"enc": "vp8"}}

	cases := []struct {
		name           string
		isVideo        bool
		deviceIdentity bool
		wantContent    []waBinary.Node
	}{
		{
			name:           "audio without device identity",
			isVideo:        false,
			deviceIdentity: false,
			wantContent: []waBinary.Node{
				audio16000, net3, goldenEncNode, encopt,
			},
		},
		{
			name:           "video with device identity",
			isVideo:        true,
			deviceIdentity: true,
			wantContent: []waBinary.Node{
				audio16000, net3, goldenEncNode, encopt, goldenDeviceIdentity, video,
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Arrange
			sock := newGoldenSocket()
			sock.hasDeviceIdentity = tc.deviceIdentity

			// Act
			got, err := BuildAcceptStanza(context.Background(), sock, goldenCallID, goldenCallKey, goldenPeerAD, goldenLID, tc.isVideo)

			// Assert
			if err != nil {
				t.Fatalf("BuildAcceptStanza() error = %v", err)
			}
			assertGoldenNode(t, got, goldenCallWrap(goldenPeerPlain, goldenAcceptNode(tc.wantContent)))
			wantAsserts := []goldenAssertCall{{jids: []types.JID{goldenLID}, force: true}}
			if !reflect.DeepEqual(sock.assertCalls, wantAsserts) {
				t.Errorf("AssertSessions calls = %#v, want %#v", sock.assertCalls, wantAsserts)
			}
		})
	}
}

func TestGoldenBuildTransportStanza(t *testing.T) {
	// Arrange
	want := goldenCallWrap(goldenPeerPlain, waBinary.Node{
		Tag: "transport",
		Attrs: waBinary.Attrs{
			"call-id": goldenCallID, "call-creator": goldenLID,
			"transport-message-type": "0", "p2p-cand-round": "0",
		},
		Content: []waBinary.Node{{Tag: "net", Attrs: waBinary.Attrs{"medium": "2", "protocol": "0"}}},
	})

	// Act
	got := BuildTransportStanza(goldenPeerAD, goldenCallID, goldenLID)

	// Assert
	assertGoldenNode(t, got, want)
}

func TestGoldenBuildTerminateStanza(t *testing.T) {
	// Arrange
	want := goldenCallWrap(goldenPeerAD, waBinary.Node{
		Tag:   "terminate",
		Attrs: waBinary.Attrs{"call-id": goldenCallID, "call-creator": goldenLID},
	})

	// Act
	got := BuildTerminateStanza(goldenPeerAD, goldenCallID, goldenLID)

	// Assert
	assertGoldenNode(t, got, want)
}

func TestGoldenBuildRejectStanza(t *testing.T) {
	// Arrange
	want := goldenCallWrap(goldenPeerAD, waBinary.Node{
		Tag:   "reject",
		Attrs: waBinary.Attrs{"call-id": goldenCallID, "call-creator": goldenLID},
	})

	// Act
	got := BuildRejectStanza(goldenPeerAD, goldenCallID, goldenLID)

	// Assert
	assertGoldenNode(t, got, want)
}

func TestGoldenBuildPreacceptStanza(t *testing.T) {
	// Arrange
	want := goldenCallWrap(goldenPeerAD, waBinary.Node{
		Tag:   "preaccept",
		Attrs: waBinary.Attrs{"call-id": goldenCallID, "call-creator": goldenLID},
		Content: []waBinary.Node{
			{Tag: "audio", Attrs: waBinary.Attrs{"enc": "opus", "rate": "16000"}},
			{Tag: "encopt", Attrs: waBinary.Attrs{"keygen": "2"}},
			{Tag: "capability", Attrs: waBinary.Attrs{"ver": "1"}, Content: goldenCapabilityPreaccept},
		},
	})

	// Act
	got := BuildPreacceptStanza(goldenPeerAD, goldenCallID, goldenLID)

	// Assert
	assertGoldenNode(t, got, want)
}

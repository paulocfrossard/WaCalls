package wa

import (
	"context"
	"testing"
	"time"

	"wacalls/internal/voip/core"

	"go.mau.fi/whatsmeow"
	waBinary "go.mau.fi/whatsmeow/binary"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
	waLog "go.mau.fi/whatsmeow/util/log"
)

// Compile-time contract with the whatsmeow API consumed by WaCalls.
// If the dependency bump drifts any signature below, this file stops compiling
// and the gate fails before runtime — which is the purpose of T04.
var (
	_ func(*store.Device, waLog.Logger) *whatsmeow.Client                                                                                           = whatsmeow.NewClient
	_ func(*whatsmeow.Client) *whatsmeow.DangerousInternalClient                                                                                    = (*whatsmeow.Client).DangerousInternals
	_ func(*whatsmeow.DangerousInternalClient) types.JID                                                                                            = (*whatsmeow.DangerousInternalClient).GetOwnID
	_ func(*whatsmeow.DangerousInternalClient) types.JID                                                                                            = (*whatsmeow.DangerousInternalClient).GetOwnLID
	_ func(*whatsmeow.DangerousInternalClient, context.Context, waBinary.Node) error                                                                = (*whatsmeow.DangerousInternalClient).SendNode
	_ func(*whatsmeow.DangerousInternalClient, string) chan *waBinary.Node                                                                          = (*whatsmeow.DangerousInternalClient).WaitResponse
	_ func(*whatsmeow.DangerousInternalClient, string, chan *waBinary.Node)                                                                         = (*whatsmeow.DangerousInternalClient).CancelResponse
	_ func(*whatsmeow.DangerousInternalClient, context.Context, []types.JID, string, []byte, []byte, waBinary.Attrs) ([]waBinary.Node, bool, error) = (*whatsmeow.DangerousInternalClient).EncryptMessageForDevices
	_ func(*whatsmeow.DangerousInternalClient, context.Context, *waBinary.Node, types.JID, bool, time.Time) ([]byte, *[32]byte, error)              = (*whatsmeow.DangerousInternalClient).DecryptDM
	_ func(*whatsmeow.DangerousInternalClient) waBinary.Node                                                                                        = (*whatsmeow.DangerousInternalClient).MakeDeviceIdentityNode
	_ func(*whatsmeow.Client, context.Context, []types.JID) (map[types.JID]types.UserInfo, error)                                                   = (*whatsmeow.Client).GetUserInfo
	_ func(*whatsmeow.Client) types.MessageID                                                                                                       = (*whatsmeow.Client).GenerateMessageID
)

func TestContractSocketWiring(t *testing.T) {
	cli := &whatsmeow.Client{}
	s := NewSocket(cli)
	if s == nil {
		t.Fatal("NewSocket returned nil")
	}
	if s.cli != cli {
		t.Fatalf("socket client = %p, want %p", s.cli, cli)
	}
	var _ core.VoipSocket = s
}

func TestContractZeroValueSafety(t *testing.T) {
	// Paths that must not dereference an unconnected/zero-value client.
	s := NewSocket(&whatsmeow.Client{})

	if _, ok := s.AccountDeviceIdentityNode(); ok {
		t.Error("AccountDeviceIdentityNode = true on a client without Store")
	}
	if tok, err := s.GetTCToken(context.Background(), types.JID{}); err != nil || tok != nil {
		t.Errorf("GetTCToken = (%v, %v), want (nil, nil)", tok, err)
	}
	if err := s.AssertSessions(context.Background(), nil, false); err != nil {
		t.Errorf("AssertSessions = %v, want nil", err)
	}
}

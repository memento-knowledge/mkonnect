package gateway

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/memento-knowledge/mkonnect/internal/auth"
	"github.com/memento-knowledge/mkonnect/internal/proto"
)

type nopHandler struct{}

func (nopHandler) OnHandshake(HandshakeInfo)                                      {}
func (nopHandler) OnConnected(context.Context, Sender)                            {}
func (nopHandler) OnHeartbeat(context.Context, Sender) error                      { return nil }
func (nopHandler) HandleMessage(context.Context, Sender, string, json.RawMessage) {}
func (nopHandler) OnDraining(context.Context)                                     {}

// A key can be visible in the key file without being flushed to disk. Logging in with it as the
// current key does not make it durable, so it must stay marked as unsaved; a login with another key
// shows that the gateway does not know the unsaved one.
func TestPlainLoginKeepsTheUnsavedKeyUntilItIsDurable(t *testing.T) {
	ks := auth.NewKeyStore(filepath.Join(t.TempDir(), "key"))
	old, key := seededKey(t, make([]byte, 32)), seededKey(t, append(make([]byte, 31), 1))
	c := NewClient(Config{}, ks, nopHandler{})
	c.unsaved, c.replaces = key, old
	if err := c.settleKeys(keyPair{current: key}, loginCurrent, proto.HandshakeOkMsg{}); err != nil {
		t.Fatal(err)
	}
	if c.unsaved == nil || c.replaces == nil {
		t.Error("the unsaved key was dropped after a login with that key")
	}
	if err := c.settleKeys(keyPair{current: old}, loginCurrent, proto.HandshakeOkMsg{}); err != nil {
		t.Fatal(err)
	}
	if c.unsaved != nil {
		t.Error("the unsaved key was kept although the gateway accepted another one")
	}
	if _, err := os.Stat(ks.CandidatePath()); err == nil {
		t.Error("unexpected candidate")
	}
}

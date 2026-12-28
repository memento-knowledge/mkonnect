package gateway_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/cloudflare/circl/sign/mldsa/mldsa65"
	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/memento-knowledge/mkonnect/internal/auth"
	"github.com/memento-knowledge/mkonnect/internal/gateway"
)

// binaryHandler reads the first two bytes of each binary message, echoes them back as a
// binary message, and records each text message's type.
type binaryHandler struct {
	noopHandler
	binary chan []byte
	text   chan string
}

func (h *binaryHandler) HandleMessage(_ context.Context, _ gateway.Sender, typ string, _ json.RawMessage) {
	h.text <- typ
}

func (h *binaryHandler) HandleBinary(ctx context.Context, s gateway.Sender, r io.Reader) {
	head := make([]byte, 2)
	if _, err := io.ReadFull(r, head); err != nil {
		return
	}
	h.binary <- head
	_ = s.(gateway.BinarySender).SendBinary(ctx, head)
}

func TestBinaryMessagesReachABinaryHandler(t *testing.T) {
	_, priv, err := mldsa65.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	keyBytes := make([]byte, mldsa65.PrivateKeySize)
	priv.Pack((*[mldsa65.PrivateKeySize]byte)(keyBytes))

	echoed := make(chan []byte, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow() //nolint:errcheck
		ctx := r.Context()
		var nonce [32]byte
		_ = writeGatewayChallenge(ctx, conn, nonce)
		var hello gatewayHelloMsg
		if err := wsjson.Read(ctx, conn, &hello); err != nil {
			return
		}
		_ = wsjson.Write(ctx, conn, gatewayHandshakeOkMsg{Type: "handshake_ok", PrivateKey: base64.StdEncoding.EncodeToString(keyBytes)})
		// A binary message larger than what the handler reads: the rest must be discarded
		// and the next (text) message read normally.
		_ = conn.Write(ctx, websocket.MessageBinary, append([]byte{7, 8}, bytes.Repeat([]byte{9}, 1000)...))
		_ = wsjson.Write(ctx, conn, map[string]string{"type": "after_binary"})
		for {
			typ, b, err := conn.Read(ctx)
			if err != nil {
				return
			}
			if typ == websocket.MessageBinary {
				echoed <- b
				_ = wsjson.Write(ctx, conn, map[string]string{"type": "going_away"})
			}
		}
	}))
	defer srv.Close()

	h := &binaryHandler{binary: make(chan []byte, 1), text: make(chan string, 4)}
	client := gateway.NewClient(newTestConfig(srv.URL), auth.NewKeyStore(filepath.Join(t.TempDir(), "key")), h)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- client.Connect(ctx) }()

	select {
	case got := <-h.binary:
		if !bytes.Equal(got, []byte{7, 8}) {
			t.Fatalf("binary head = %v", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no binary message handled")
	}
	select {
	case typ := <-h.text:
		if typ != "after_binary" {
			t.Fatalf("text type = %q", typ)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the text message after a partly read binary message was not handled")
	}
	select {
	case b := <-echoed:
		if !bytes.Equal(b, []byte{7, 8}) {
			t.Fatalf("echoed = %v", b)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("SendBinary did not reach the gateway")
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Connect: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Connect did not return after going_away")
	}
}

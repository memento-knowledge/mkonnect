package gateway_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cloudflare/circl/sign/mldsa/mldsa65"
	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/memento-knowledge/mkonnect/internal/auth"
	"github.com/memento-knowledge/mkonnect/internal/gateway"
)

// fakeGateway keeps one connector's stored key and applies the gateway's side of the key handshake.
// It verifies signatures with the literal context strings, not with mkonnect's helpers, and closes
// each connection with going_away after an accepted handshake, so that Connect returns nil.
type fakeGateway struct {
	t  *testing.T
	mu sync.Mutex // held by serve while it uses the fields below; see connector.connect

	old         bool              // an older gateway: ignores the new fields and makes the key itself
	stored      []byte            // the connector's public key, packed
	token       string            // the unspent registration token
	gatewayMade bool              // the gateway made the stored key: ask for a new one
	dropAnswer  bool              // accept the next HELLO, then close without answering
	refuse      int               // refuse this many HELLOs before looking at them
	refuseCode  int               // the code of those refusals; 4001 when zero
	onDial      func()            // runs before the challenge is sent
	onHello     func()            // runs while a HELLO is being answered
	hold        chan struct{}     // keep an accepted connection open until this is closed
	hellos      []rotationHello   // every HELLO received
	raw         []json.RawMessage // the same, as sent
	srv         *httptest.Server
}

type rotationHello struct {
	ConnectorID       string `json:"connector_id"`
	RegistrationToken string `json:"registration_token"`
	Signature         []byte `json:"signature"`
	NewPublicKey      []byte `json:"new_public_key"`
	NewKeyProof       []byte `json:"new_key_proof"`
	RotationSignature []byte `json:"rotation_signature"`
}

// shape names what a HELLO presents, to compare sequences of them.
func (h rotationHello) shape() string {
	var parts []string
	for _, f := range []struct {
		name string
		set  bool
	}{
		{"token", h.RegistrationToken != ""}, {"login", h.Signature != nil},
		{"new", h.NewPublicKey != nil && h.NewKeyProof != nil}, {"rotation", h.RotationSignature != nil},
	} {
		if f.set {
			parts = append(parts, f.name)
		}
	}
	return strings.Join(parts, "+")
}

func newFakeGateway(t *testing.T) *fakeGateway {
	g := &fakeGateway{t: t}
	g.srv = httptest.NewServer(http.HandlerFunc(g.serve))
	t.Cleanup(g.srv.Close)
	return g
}

func (g *fakeGateway) serve(w http.ResponseWriter, r *http.Request) {
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		g.t.Errorf("accept: %v", err)
		return
	}
	defer conn.CloseNow() //nolint:errcheck
	ctx := r.Context()
	g.mu.Lock()
	if g.onDial != nil {
		g.onDial()
	}
	g.mu.Unlock()
	var challenge [32]byte
	_, _ = rand.Read(challenge[:])
	if err := writeGatewayChallenge(ctx, conn, challenge); err != nil {
		g.t.Errorf("write challenge: %v", err)
		return
	}
	var raw json.RawMessage
	if err := wsjson.Read(ctx, conn, &raw); err != nil { // the library's default limit, 32 KiB
		g.t.Errorf("read hello: %v", err)
		return
	}
	var hello rotationHello
	if err := json.Unmarshal(raw, &hello); err != nil {
		g.t.Errorf("hello: %v", err)
		return
	}
	g.mu.Lock()
	g.hellos, g.raw = append(g.hellos, hello), append(g.raw, raw)

	answer := g.judge(hello, challenge)
	if g.onHello != nil {
		g.onHello()
	}
	drop := g.dropAnswer
	g.dropAnswer = false
	hold := g.hold
	g.mu.Unlock()
	if drop {
		return
	}
	if err := wsjson.Write(ctx, conn, answer); err != nil {
		g.t.Errorf("write answer: %v", err)
		return
	}
	if answer["type"] == "handshake_ok" {
		if hold != nil {
			<-hold
		}
		_ = wsjson.Write(ctx, conn, map[string]string{"type": "going_away"})
	}
	_, _, _ = conn.Read(ctx)
}

func verify(pub []byte, context string, sig []byte, parts ...[]byte) bool {
	var pk mldsa65.PublicKey
	if len(sig) != mldsa65.SignatureSize || pk.UnmarshalBinary(pub) != nil {
		return false
	}
	return mldsa65.Verify(&pk, bytes.Join(parts, nil), []byte(context), sig)
}

func (g *fakeGateway) judge(h rotationHello, challenge [32]byte) map[string]any {
	refused := map[string]any{"type": "handshake_error", "code": 4001, "reason": "refused"}
	ok := map[string]any{"type": "handshake_ok"}
	if g.refuse > 0 {
		g.refuse--
		if g.refuseCode != 0 {
			refused["code"] = g.refuseCode
		}
		return refused
	}
	id := []byte(h.ConnectorID)
	offered := !g.old && h.NewPublicKey != nil
	if offered {
		if !verify(h.NewPublicKey, "memento-bridge-new-key-proof-v1", h.NewKeyProof, challenge[:], id, h.NewPublicKey) {
			return refused
		}
		if bytes.Equal(g.stored, h.NewPublicKey) {
			ok["key_accepted"] = true
			return ok
		}
	}
	if h.RegistrationToken != "" {
		if h.RegistrationToken != g.token {
			return refused
		}
		g.token = ""
		if offered {
			g.stored, g.gatewayMade = h.NewPublicKey, false
			ok["key_accepted"] = true
			return ok
		}
		pub, priv, err := mldsa65.GenerateKey(rand.Reader)
		if err != nil {
			g.t.Fatal(err)
		}
		g.stored, g.gatewayMade = pub.Bytes(), true
		ok["private_key"] = priv.Bytes()
		return ok
	}
	if !verify(g.stored, "", h.Signature, challenge[:], id) {
		return refused
	}
	if offered {
		if !verify(g.stored, "memento-bridge-rotation-v1", h.RotationSignature, challenge[:], id, h.NewPublicKey) {
			return refused
		}
		g.stored, g.gatewayMade = h.NewPublicKey, false
		ok["key_accepted"] = true
		return ok
	}
	if g.gatewayMade && !g.old {
		ok["rotate_key"] = true
	}
	return ok
}

// connector is one mkonnect process with its key files.
type connector struct {
	t      *testing.T
	g      *fakeGateway
	path   string
	client *gateway.Client
}

func newConnector(t *testing.T, g *fakeGateway, path, token string) *connector {
	cfg := newTestConfig(g.srv.URL)
	cfg.RegistrationToken = token
	return &connector{t: t, g: g, path: path, client: gateway.NewClient(cfg, auth.NewKeyStore(path), noopHandler{})}
}

// connect runs one Connect. Taking the gateway's lock before and after it hands the gateway's fields
// over to the server goroutine and back, so a test may use them freely between connects.
func (c *connector) connect() error {
	c.g.mu.Lock()
	//lint:ignore SA2001 a hand-over, not a critical section
	c.g.mu.Unlock()
	defer func() {
		c.g.mu.Lock()
		//lint:ignore SA2001 as above
		c.g.mu.Unlock()
	}()
	return c.client.Connect(context.Background())
}

func (c *connector) mustConnect() {
	c.t.Helper()
	if err := c.connect(); err != nil {
		c.t.Fatalf("Connect: %v", err)
	}
}

func (c *connector) mustFail(want string) {
	c.t.Helper()
	if err := c.connect(); err == nil || !strings.Contains(err.Error(), want) {
		c.t.Fatalf("Connect = %v, want an error containing %q", err, want)
	}
}

// publicKeyIn returns the public key of the private key in path, or nil if there is no file.
func publicKeyIn(t *testing.T, path string) []byte {
	t.Helper()
	priv, found, err := auth.NewKeyStore(path).Load()
	if err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	if !found {
		return nil
	}
	return auth.PublicKey(priv)
}

// wantSettled checks that KEY_FILE holds the key the gateway stores and that no candidate is left.
func (c *connector) wantSettled() {
	c.t.Helper()
	if key := publicKeyIn(c.t, c.path); key == nil || !bytes.Equal(key, c.g.stored) {
		c.t.Error("KEY_FILE does not hold the key the gateway stores")
	}
	if publicKeyIn(c.t, c.path+".next") != nil {
		c.t.Error("a candidate file is left")
	}
}

func (g *fakeGateway) wantShapes(want ...string) {
	g.t.Helper()
	var got []string
	for _, h := range g.hellos {
		got = append(got, h.shape())
	}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		g.t.Errorf("HELLOs = %q, want %q", got, want)
	}
}

// enrolled returns a connector whose key the gateway made, as every one enrolled before this was.
func enrolled(t *testing.T) (*fakeGateway, *connector) {
	g := newFakeGateway(t)
	c := newConnector(t, g, filepath.Join(t.TempDir(), "key"), "")
	priv := genPrivKey(t)
	if err := auth.NewKeyStore(c.path).Save(priv); err != nil {
		t.Fatal(err)
	}
	g.stored, g.gatewayMade = auth.PublicKey(priv), true
	return g, c
}

func (c *connector) makeCandidate() {
	c.t.Helper()
	ks := auth.NewKeyStore(c.path)
	current, _, err := ks.Load()
	if err != nil {
		c.t.Fatal(err)
	}
	if _, err := ks.CreateCandidate(current); err != nil {
		c.t.Fatal(err)
	}
}

func TestRegistersWithItsOwnKey(t *testing.T) {
	g := newFakeGateway(t)
	g.token = "tok"
	c := newConnector(t, g, filepath.Join(t.TempDir(), "key"), "tok")
	c.mustConnect()
	c.wantSettled()
	c.mustConnect() // the token is still configured, but must not be sent again
	g.wantShapes("token+new", "login")
}

func TestRegistrationAnswerLost(t *testing.T) {
	g := newFakeGateway(t)
	g.token, g.dropAnswer = "tok", true
	c := newConnector(t, g, filepath.Join(t.TempDir(), "key"), "tok")
	c.mustFail("registration")
	if publicKeyIn(t, c.path) != nil {
		t.Fatal("an unconfirmed key must not become the current key")
	}
	// Restarted without the token: the gateway knows the key already.
	c = newConnector(t, g, c.path, "")
	c.mustConnect()
	c.wantSettled()
	g.wantShapes("token+new", "new")
}

func TestUnconfirmedRegistrationRefusedWithoutToken(t *testing.T) {
	g := newFakeGateway(t)
	c := newConnector(t, g, filepath.Join(t.TempDir(), "key"), "")
	c.makeCandidate()
	c.mustFail("REGISTRATION_TOKEN")
	g.token = "fresh"
	c = newConnector(t, g, c.path, "fresh")
	c.mustConnect()
	c.wantSettled()
}

func TestNoKeyNoCandidateNoTokenFailsBeforeDialing(t *testing.T) {
	g := newFakeGateway(t)
	c := newConnector(t, g, filepath.Join(t.TempDir(), "key"), "")
	c.mustFail("REGISTRATION_TOKEN is not set")
	g.wantShapes()
}

func TestRegistersWithAnOlderGateway(t *testing.T) {
	g := newFakeGateway(t)
	g.old, g.token = true, "tok"
	c := newConnector(t, g, filepath.Join(t.TempDir(), "key"), "tok")
	c.mustConnect()
	if !bytes.Equal(publicKeyIn(t, c.path), g.stored) {
		t.Fatal("the issued key is not the current key")
	}
	// The candidate stays: another process may be offering it. Once the gateway supports it, it replaces
	// the issued key.
	candidate := publicKeyIn(t, c.path+".next")
	if candidate == nil {
		t.Fatal("the candidate was removed")
	}
	c.mustConnect()
	g.old = false
	c.mustConnect()
	c.wantSettled()
	if !bytes.Equal(candidate, g.stored) {
		t.Error("the candidate did not replace the issued key")
	}
	g.wantShapes("token+new", "login+new+rotation", "login+new+rotation")
}

func TestRotatesAtTheNextConnect(t *testing.T) {
	g, c := enrolled(t)
	c.mustConnect() // returns only when the server ends the connection: rotate_key does not end it
	if publicKeyIn(t, c.path+".next") == nil {
		t.Fatal("no candidate was saved")
	}
	g.wantShapes("login")
	c.mustConnect()
	c.wantSettled()
	c.mustConnect()
	g.wantShapes("login", "login+new+rotation", "login")
}

func TestRotationAnswerLost(t *testing.T) {
	g, c := enrolled(t)
	c.makeCandidate()
	g.dropAnswer = true
	c.mustFail("read handshake response")
	c.mustConnect()
	c.wantSettled()
	g.wantShapes("login+new+rotation", "login+new+rotation")
}

func TestOlderGatewayKeepsTheCandidate(t *testing.T) {
	g, c := enrolled(t)
	g.old = true
	c.makeCandidate()
	before := g.stored
	c.mustConnect()
	c.mustConnect()
	if !bytes.Equal(publicKeyIn(t, c.path), before) || publicKeyIn(t, c.path+".next") == nil {
		t.Error("an older gateway must leave both key files as they were")
	}
	g.old = false
	c.mustConnect()
	c.wantSettled()
}

// The gateway stored the candidate, the answer was lost, and the gateway was rolled back: it refuses
// the current key, and only a plain login with the candidate gets in.
func TestRolledBackGatewayAcceptsTheCandidateLogin(t *testing.T) {
	g, c := enrolled(t)
	c.makeCandidate()
	g.dropAnswer = true
	c.mustFail("read handshake response")
	g.old = true
	c.mustFail("4001")
	c.mustFail("4001")
	c.mustConnect()
	c.wantSettled()
	g.wantShapes("login+new+rotation", "login+new+rotation", "login", "login")
}

// The same at registration: the gateway stored the key and spent the token, then was rolled back.
func TestRolledBackGatewayAcceptsTheCandidateLoginAfterRegistration(t *testing.T) {
	for _, token := range []string{"tok", ""} {
		t.Run("token="+token, func(t *testing.T) {
			g := newFakeGateway(t)
			g.token, g.dropAnswer = "tok", true
			c := newConnector(t, g, filepath.Join(t.TempDir(), "key"), "tok")
			c.mustFail("registration")
			g.old = true
			c = newConnector(t, g, c.path, token)
			c.mustFail("4001")
			c.mustConnect()
			c.wantSettled()
			if last := g.hellos[len(g.hellos)-1].shape(); last != "login" {
				t.Errorf("the last HELLO was %q, want a plain login", last)
			}
		})
	}
}

// A connector about to log in with the candidate finds that another process has promoted it.
func TestCandidatePromotedElsewhereBetweenLogins(t *testing.T) {
	g, c := enrolled(t)
	c.makeCandidate()
	g.refuse = 2
	c.mustFail("4001")
	c.mustFail("4001")
	if err := os.Rename(c.path+".next", c.path); err != nil {
		t.Fatal(err)
	}
	g.stored, g.gatewayMade = publicKeyIn(t, c.path), false
	c.mustConnect()
	c.wantSettled()
}

// A connector about to log in with its current key finds only a candidate.
func TestCurrentKeyGoneBetweenLogins(t *testing.T) {
	g, c := enrolled(t)
	c.makeCandidate()
	g.refuse = 1
	c.mustFail("4001")
	if err := os.Remove(c.path); err != nil {
		t.Fatal(err)
	}
	c.mustFail("4001")
	g.wantShapes("login+new+rotation", "login")
}

// breakVolume makes the key directory unusable, for any user, until the returned function is called.
func breakVolume(t *testing.T, dir string) (repair func()) {
	t.Helper()
	if err := os.Rename(dir, dir+".away"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dir, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	return func() {
		if err := errors.Join(os.Remove(dir), os.Rename(dir+".away", dir)); err != nil {
			t.Error(err)
		}
	}
}

// The gateway accepts a key whose file is gone, and it cannot be saved either. The client has the only
// copy, and must log in with it and save it as soon as it can.
func TestAcceptedKeyIsKeptUntilItIsSaved(t *testing.T) {
	for _, tt := range []struct {
		name string
		old  bool // an older gateway, which issues the key
	}{{"own key", false}, {"issued key", true}} {
		t.Run(tt.name, func(t *testing.T) {
			g := newFakeGateway(t)
			g.token, g.old = "tok", tt.old
			dir := filepath.Join(t.TempDir(), "keys")
			c := newConnector(t, g, filepath.Join(dir, "key"), "tok")
			var repair func()
			g.onHello = func() {
				if err := os.Remove(c.path + ".next"); err != nil {
					t.Error(err)
				}
				repair = breakVolume(t, dir)
			}
			c.mustConnect()
			g.onHello = nil
			c.mustConnect() // still broken
			c.mustConnect()
			repair()
			c.mustConnect()
			c.wantSettled()
			g.wantShapes("token+new", "login", "login", "login")
		})
	}
}

// A repaired volume gets the key while the connection stands: the operator cannot cause a reconnect
// without the restart that would lose it.
func TestUnsavedKeyIsSavedWithoutAReconnect(t *testing.T) {
	defer gateway.SetSaveRetryIntervalForTest(10 * time.Millisecond)()
	g := newFakeGateway(t)
	g.token, g.old, g.hold = "tok", true, make(chan struct{})
	dir := filepath.Join(t.TempDir(), "keys")
	c := newConnector(t, g, filepath.Join(dir, "key"), "tok")
	repairs := make(chan func(), 1)
	g.onHello = func() { repairs <- breakVolume(t, dir) }
	done := make(chan error, 1)
	go func() { done <- c.connect() }()
	repair := <-repairs
	time.Sleep(50 * time.Millisecond) // some tries fail first
	repair()
	for deadline := time.Now().Add(5 * time.Second); publicKeyIn(t, c.path) == nil; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the key was not saved while the connection stood")
		}
	}
	close(g.hold)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(publicKeyIn(t, c.path), g.stored) {
		t.Error("KEY_FILE does not hold the key the gateway stores")
	}
}

// The process is stopped while a key is unsaved, after the volume was repaired: the last try saves it.
func TestUnsavedKeyIsSavedAtShutdown(t *testing.T) {
	g := newFakeGateway(t)
	g.token, g.old, g.hold = "tok", true, make(chan struct{})
	dir := filepath.Join(t.TempDir(), "keys")
	c := newConnector(t, g, filepath.Join(dir, "key"), "tok")
	repairs := make(chan func(), 1)
	g.onHello = func() { repairs <- breakVolume(t, dir) }
	ctx, cancel := context.WithCancel(context.Background())
	connected := make(chan struct{})
	cfg := newTestConfig(g.srv.URL)
	cfg.RegistrationToken = "tok"
	client := gateway.NewClient(cfg, auth.NewKeyStore(c.path), connectedHandler{connected: connected})
	done := make(chan struct{})
	go func() { client.Run(ctx); close(done) }()
	repair := <-repairs
	<-connected // the first try to save has failed
	repair()
	cancel()
	<-done
	close(g.hold)
	if publicKeyIn(t, c.path) == nil {
		t.Error("the key was lost at shutdown")
	}
}

// connectedHandler reports that the handshake is complete.
type connectedHandler struct {
	noopHandler
	connected chan struct{}
}

func (h connectedHandler) OnConnected(context.Context, gateway.Sender) { close(h.connected) }

// The same for a replacement, when the gateway accepts the new key only.
func TestAcceptedReplacementIsKeptUntilItIsSaved(t *testing.T) {
	g := newFakeGateway(t)
	dir := filepath.Join(t.TempDir(), "keys")
	c := newConnector(t, g, filepath.Join(dir, "key"), "")
	priv := genPrivKey(t)
	if err := auth.NewKeyStore(c.path).Save(priv); err != nil {
		t.Fatal(err)
	}
	g.stored, g.gatewayMade = auth.PublicKey(priv), true
	c.makeCandidate()
	var repair func()
	g.onHello = func() {
		if err := os.Remove(c.path + ".next"); err != nil {
			t.Error(err)
		}
		repair = breakVolume(t, dir)
	}
	c.mustConnect()
	g.onHello = nil
	c.mustConnect() // still broken, so the old key cannot be read: the client must remember it
	c.mustConnect()
	repair()
	c.mustConnect()
	c.wantSettled()
	g.wantShapes("login+new+rotation", "login", "login", "login")
}

// Another process registers while this one is dialing: its key is used and the token is not sent.
func TestTokenIsNotSentOnceAnotherProcessRegistered(t *testing.T) {
	g := newFakeGateway(t)
	g.token = "tok"
	c := newConnector(t, g, filepath.Join(t.TempDir(), "key"), "tok")
	priv := genPrivKey(t)
	g.onDial = func() {
		if err := auth.NewKeyStore(c.path).Save(priv); err != nil {
			t.Error(err)
		}
		g.stored = auth.PublicKey(priv)
	}
	c.mustConnect()
	g.wantShapes("login")
	if g.token == "" {
		t.Error("the token was spent")
	}
}

// The key file exists but cannot be read, so it is not known that there is no current key: the token
// must not be sent, but the candidate can still log in.
func TestTokenIsNotSentWhenTheKeyFileCannotBeChecked(t *testing.T) {
	g := newFakeGateway(t)
	g.token = "tok"
	c := newConnector(t, g, filepath.Join(t.TempDir(), "key"), "tok")
	g.onDial = func() {
		if err := os.WriteFile(c.path, []byte("x"), 0o644); err != nil {
			t.Error(err)
		}
		g.stored = publicKeyIn(t, c.path+".next")
	}
	c.mustConnect()
	g.wantShapes("login")
	if g.token == "" {
		t.Error("the token was spent")
	}
}

// The key directory becomes unwritable while the client waits for the challenge. The lock file can still
// be opened, but a key that the gateway issues could not be saved, so the token must not be spent.
func TestTokenIsNotSentWhenTheVolumeBecomesUnwritable(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("file permissions are not enforced for root")
	}
	g := newFakeGateway(t)
	g.token, g.old = "tok", true
	c := newConnector(t, g, filepath.Join(t.TempDir(), "key"), "tok")
	dir := filepath.Dir(c.path)
	g.onDial = func() {
		if err := os.Chmod(dir, 0o500); err != nil {
			t.Error(err)
		}
	}
	defer os.Chmod(dir, 0o700) //nolint:errcheck
	c.mustFail("not writable")
	g.wantShapes("login")
	if g.token == "" {
		t.Error("the token was spent")
	}
	g.onDial = nil
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	c.mustConnect()
	g.wantShapes("login", "token+new")
}

// The gateway accepted the registration, the answer was lost, and the volume is read-only now. The
// token must not be used, because a key could not be saved, but the accepted key logs in.
func TestAcceptedRegistrationLogsInFromAReadOnlyVolume(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("file permissions are not enforced for root")
	}
	g := newFakeGateway(t)
	g.token, g.dropAnswer = "tok", true
	c := newConnector(t, g, filepath.Join(t.TempDir(), "key"), "tok")
	c.mustFail("registration")
	dir := filepath.Dir(c.path)
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(dir, 0o700) //nolint:errcheck
	c = newConnector(t, g, c.path, "tok")
	c.mustConnect()
	c.mustConnect()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	c.mustConnect()
	c.wantSettled()
	g.wantShapes("token+new", "login", "login", "login")

	// A key the gateway does not know is refused, and the error names the volume.
	if err := errors.Join(os.Rename(c.path, c.path+".next"), os.Chmod(dir, 0o500)); err != nil {
		t.Fatal(err)
	}
	g.stored = nil
	c.mustFail("not writable")
}

func TestRefusedLoginsTakeTurns(t *testing.T) {
	g, c := enrolled(t)
	c.makeCandidate()
	current, candidate := publicKeyIn(t, c.path), publicKeyIn(t, c.path+".next")
	g.refuse = 4
	for range 4 {
		c.mustFail("4001")
	}
	g.wantShapes("login+new+rotation", "login", "login", "login+new+rotation")
	c.mustConnect() // plain login with the current key works, and the offer is made again after it
	c.mustConnect()
	c.wantSettled()
	g.wantShapes("login+new+rotation", "login", "login", "login+new+rotation", "login", "login+new+rotation")
	if !bytes.Equal(g.stored, candidate) || bytes.Equal(current, candidate) {
		t.Error("the candidate was not accepted")
	}
}

// Only a refusal changes how the keys are presented; a dropped connection does not.
func TestDroppedConnectionKeepsTheLoginMode(t *testing.T) {
	g, c := enrolled(t)
	c.makeCandidate()
	g.refuse = 2
	g.dropAnswer = true
	c.mustFail("read handshake response")
	c.mustFail("4001")
	c.mustConnect()
	g.wantShapes("login+new+rotation", "login+new+rotation", "login")
}

// A refusal for another reason says nothing about the keys.
func TestOtherRefusalKeepsTheLoginMode(t *testing.T) {
	g, c := enrolled(t)
	c.makeCandidate()
	g.refuse, g.refuseCode = 1, 4003
	c.mustFail("4003")
	c.mustConnect()
	c.wantSettled()
	g.wantShapes("login+new+rotation", "login+new+rotation")
}

func TestDamagedCandidateDoesNotStopTheConnector(t *testing.T) {
	g, c := enrolled(t)
	if err := os.WriteFile(c.path+".next", []byte("half"), 0o600); err != nil {
		t.Fatal(err)
	}
	c.mustConnect()
	c.mustConnect()
	c.wantSettled()
	g.wantShapes("login", "login+new+rotation")
}

func TestDamagedCandidateIsReplacedAtRegistration(t *testing.T) {
	g := newFakeGateway(t)
	g.token = "tok"
	c := newConnector(t, g, filepath.Join(t.TempDir(), "key"), "tok")
	if err := os.WriteFile(c.path+".next", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	c.mustConnect()
	c.wantSettled()
}

// A candidate other users can read is not offered, and not deleted either: the gateway may have
// accepted it already.
func TestUnsafeCandidateDoesNotStopTheConnector(t *testing.T) {
	g, c := enrolled(t)
	c.makeCandidate()
	if err := os.Chmod(c.path+".next", 0o640); err != nil {
		t.Fatal(err)
	}
	c.mustConnect()
	g.wantShapes("login")
	if _, err := os.Stat(c.path + ".next"); err != nil {
		t.Errorf("the candidate must be left alone: %v", err)
	}
}

func TestUnwritableKeyDirectoryDoesNotStopTheConnector(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("file permissions are not enforced for root")
	}
	g, c := enrolled(t)
	dir := filepath.Dir(c.path)
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(dir, 0o700) //nolint:errcheck
	c.mustConnect()
	c.mustConnect()
	g.wantShapes("login", "login")
}

// A new key that could not become the current key is not offered: once the gateway accepts it, an older
// version on the same volume, which reads only KEY_FILE, would be refused.
func TestCandidateIsNotOfferedFromAnUnwritableDirectory(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("file permissions are not enforced for root")
	}
	g, c := enrolled(t)
	c.makeCandidate()
	dir := filepath.Dir(c.path)
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	c.mustConnect()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	c.mustConnect()
	c.wantSettled()
	g.wantShapes("login", "login+new+rotation")
}

// Two processes share one volume during a rolling update and take turns at every step.
func TestTwoProcessesOnOneVolume(t *testing.T) {
	g, a := enrolled(t)
	b := newConnector(t, g, a.path, "")
	a.mustConnect()
	b.mustConnect() // is asked too, and finds the candidate that a made
	a.mustConnect()
	a.wantSettled()
	b.mustConnect()
	b.wantSettled()
	g.wantShapes("login", "login+new+rotation", "login", "login")
}

func TestTwoProcessesRegisterAtOnce(t *testing.T) {
	g := newFakeGateway(t)
	g.token, g.dropAnswer = "tok", true
	a := newConnector(t, g, filepath.Join(t.TempDir(), "key"), "tok")
	b := newConnector(t, g, a.path, "tok")
	a.mustFail("registration") // the gateway stored the key and spent the token
	b.mustConnect()            // offers the same key, so the spent token does not matter
	b.wantSettled()
	a.mustConnect()
	a.wantSettled()
}

// A confirmation for a key that was not offered must not change the key files.
func TestPlainLoginIgnoresAStrayConfirmation(t *testing.T) {
	_, c := enrolled(t)
	before := publicKeyIn(t, c.path)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow() //nolint:errcheck
		_ = writeGatewayChallenge(r.Context(), conn, [32]byte{})
		_, _, _ = conn.Read(r.Context())
		_ = wsjson.Write(r.Context(), conn, map[string]any{"type": "handshake_ok", "key_accepted": true, "private_key": []byte("x")})
		_ = wsjson.Write(r.Context(), conn, map[string]string{"type": "going_away"})
		_, _, _ = conn.Read(r.Context())
	}))
	defer srv.Close()
	c.client = gateway.NewClient(newTestConfig(srv.URL), auth.NewKeyStore(c.path), noopHandler{})
	c.mustConnect()
	if !bytes.Equal(publicKeyIn(t, c.path), before) {
		t.Error("KEY_FILE changed")
	}
}

// The gateway reads at most 32 KiB. The largest HELLO carries all three signatures.
func TestLargestHelloFitsTheGatewaysLimit(t *testing.T) {
	g, c := enrolled(t)
	c.makeCandidate()
	c.mustConnect()
	g.wantShapes("login+new+rotation")
	if size := len(g.raw[0]); size < 15<<10 || size > 20<<10 {
		t.Errorf("the HELLO is %d bytes; want about 16 KiB, well below 32 KiB", size)
	}
}

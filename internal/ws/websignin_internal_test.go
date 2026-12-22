package ws

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/memento-knowledge/mkonnect/internal/creds"
	"github.com/memento-knowledge/mkonnect/internal/proto"
	"github.com/memento-knowledge/mkonnect/internal/websignin"
)

const webTestPassword = "form-password-0123"

// recordingSender collects every message the client sends.
type recordingSender struct {
	mu   sync.Mutex
	msgs []any
	ch   chan any
}

func newRecordingSender() *recordingSender { return &recordingSender{ch: make(chan any, 16)} }

func (r *recordingSender) Send(_ context.Context, v any) error {
	r.mu.Lock()
	r.msgs = append(r.msgs, v)
	r.mu.Unlock()
	r.ch <- v
	return nil
}

func (r *recordingSender) next(t *testing.T) any {
	t.Helper()
	select {
	case v := <-r.ch:
		return v
	case <-time.After(10 * time.Second):
		t.Fatal("no reply sent")
		return nil
	}
}

func (r *recordingSender) none(t *testing.T) {
	t.Helper()
	select {
	case v := <-r.ch:
		t.Fatalf("expected no reply, got %#v", v)
	case <-time.After(200 * time.Millisecond):
	}
}

// webFixture is a client with a session table whose tool signs in to a local TLS
// application. The application's certificate is trusted through CA_BUNDLE.
type webFixture struct {
	client   *Client
	sender   *recordingSender
	signOuts atomic.Int32
	logins   atomic.Int32
}

func newWebFixture(t *testing.T) *webFixture {
	t.Helper()
	f := &webFixture{sender: newRecordingSender()}
	app := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/login":
			f.logins.Add(1)
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["p"] != webTestPassword {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			fmt.Fprint(w, `{"token":"session-token-abc"}`)
		case "/me":
			if r.Header.Get("Authorization") != "Bearer session-token-abc" {
				w.WriteHeader(http.StatusUnauthorized)
			}
		case "/logout":
			f.signOuts.Add(1)
		}
	}))
	t.Cleanup(app.Close)
	dir := t.TempDir()
	caPath := filepath.Join(dir, "ca.pem")
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: app.Certificate().Raw})
	if err := os.WriteFile(caPath, pemBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := creds.New(filepath.Join(dir, "credentials.json"))
	if err != nil {
		t.Fatal(err)
	}
	cred := signInOnlyCredential(app.URL)
	cred.Form.SignOutPath = "/logout"
	cred.Form.TokenStorageValue = `{"t":"${token}"}`
	if err := store.Set("webapp", cred); err != nil {
		t.Fatal(err)
	}
	table, err := websignin.NewTable(websignin.NewSigner(caPath), store, filepath.Join(dir, "web-sessions.json"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { table.Shutdown(5 * time.Second) })
	f.client = &Client{
		credsStore:   store,
		statusCache:  map[string]proto.PluginStatus{},
		statusCh:     make(chan struct{}, 1),
		workerSem:    make(chan struct{}, 4),
		webSignInSem: make(chan struct{}, webSignInSlots),
	}
	f.client.SetWebSignIn(table)
	return f
}

func signInRaw(owner, replyBy string) json.RawMessage {
	raw, _ := json.Marshal(proto.WebSignInMsg{
		Type: "web_sign_in", RequestID: "req-1", ResponderID: "replica-7",
		Tool: "webapp", Host: "127.0.0.1", Owner: owner, MaxSeconds: 600, ReplyBy: replyBy,
	})
	return raw
}

func inTenSeconds() string { return time.Now().Add(10 * time.Second).UTC().Format(time.RFC3339) }

func (f *webFixture) signIn(t *testing.T, owner, replyBy string) proto.WebSignInResultMsg {
	t.Helper()
	f.client.HandleMessage(context.Background(), f.sender, "web_sign_in", signInRaw(owner, replyBy))
	reply, ok := f.sender.next(t).(proto.WebSignInResultMsg)
	if !ok {
		t.Fatal("expected a web_sign_in_result")
	}
	return reply
}

func TestWebSignInReturnsTheSessionAndEchoesTheResponder(t *testing.T) {
	f := newWebFixture(t)
	reply := f.signIn(t, "run-1", inTenSeconds())
	if reply.Error != "" {
		t.Fatalf("unexpected error %q", reply.Error)
	}
	if reply.RequestID != "req-1" || reply.ResponderID != "replica-7" || len(reply.SessionID) != 32 || reply.ExpiresAt == "" {
		t.Fatalf("bad envelope: %+v", reply)
	}
	s := reply.Session
	if s == nil || s.Kind != "token" || s.Storage != "local" || s.Key != "t" || s.Value != `{"t":"session-token-abc"}` {
		t.Fatalf("bad session: %+v", s)
	}
	raw, _ := json.Marshal(reply)
	if strings.Contains(string(raw), webTestPassword) {
		t.Fatal("the password must never be in a reply")
	}
}

func TestWebSignInRefusals(t *testing.T) {
	tests := []struct {
		name    string
		setup   func(*webFixture)
		replyBy string
		want    string
	}{
		{"past reply_by", nil, time.Now().Add(-time.Second).UTC().Format(time.RFC3339), websignin.CodeExpired},
		{"missing reply_by", nil, "", websignin.CodeExpired},
		{"unparseable reply_by", nil, "soon", websignin.CodeExpired},
		{"critical patch", func(f *webFixture) { f.client.criticalPatchRequired.Store(true) }, inTenSeconds(), websignin.CodeCriticalPatchRequired},
		{"no free slot", func(f *webFixture) {
			for i := 0; i < webSignInSlots; i++ {
				f.client.webSignInSem <- struct{}{}
			}
		}, inTenSeconds(), websignin.CodeConnectorBusy},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newWebFixture(t)
			if tt.setup != nil {
				tt.setup(f)
			}
			if reply := f.signIn(t, "run-1", tt.replyBy); reply.Error != tt.want || reply.ResponderID != "replica-7" {
				t.Fatalf("got %+v, want %s", reply, tt.want)
			}
			if f.logins.Load() != 0 {
				t.Fatal("a refused sign-in must not reach the application")
			}
		})
	}
}

func TestWebSignInUnknownToolAndInvalidOwner(t *testing.T) {
	f := newWebFixture(t)
	raw, _ := json.Marshal(proto.WebSignInMsg{Type: "web_sign_in", RequestID: "r", Tool: "other", Host: "127.0.0.1", Owner: "run-1", MaxSeconds: 60, ReplyBy: inTenSeconds()})
	f.client.HandleMessage(context.Background(), f.sender, "web_sign_in", raw)
	if reply := f.sender.next(t).(proto.WebSignInResultMsg); reply.Error != websignin.CodeToolNotConfigured {
		t.Fatalf("got %q", reply.Error)
	}
	f.client.HandleMessage(context.Background(), f.sender, "web_sign_in", signInRaw("bad owner!", inTenSeconds()))
	f.sender.none(t)
}

func TestWebSignInSecondOwnerIsBusyWithExpiry(t *testing.T) {
	f := newWebFixture(t)
	first := f.signIn(t, "run-1", inTenSeconds())
	busy := f.signIn(t, "run-2", inTenSeconds())
	if busy.Error != websignin.CodeAccountBusy || busy.ExpiresAt != first.ExpiresAt || busy.Session != nil {
		t.Fatalf("got %+v", busy)
	}
}

func TestWebSignOut(t *testing.T) {
	f := newWebFixture(t)
	first := f.signIn(t, "run-1", inTenSeconds())
	raw, _ := json.Marshal(proto.WebSignOutMsg{Type: "web_sign_out", RequestID: "req-2", ResponderID: "replica-7", Tool: "webapp", SessionID: first.SessionID})
	f.client.HandleMessage(context.Background(), f.sender, "web_sign_out", raw)
	reply := f.sender.next(t).(proto.WebSignOutResultMsg)
	if !reply.OK || reply.Error != "" || reply.ResponderID != "replica-7" || reply.RequestID != "req-2" {
		t.Fatalf("got %+v", reply)
	}
	if f.signOuts.Load() != 1 {
		t.Fatal("the session must be signed out at the application")
	}
	// Signing out again (a retried activity) is still success.
	f.client.HandleMessage(context.Background(), f.sender, "web_sign_out", raw)
	if reply := f.sender.next(t).(proto.WebSignOutResultMsg); !reply.OK {
		t.Fatalf("got %+v", reply)
	}
}

func TestTestConnectionSignsInAndOut(t *testing.T) {
	f := newWebFixture(t)
	result := f.client.probePlugin(context.Background(), "webapp")
	if result.Status != "connected" || result.Diagnostic != "" {
		t.Fatalf("got %+v", result)
	}
	if f.logins.Load() != 1 || f.signOuts.Load() != 1 {
		t.Fatal("a test must sign in and out once")
	}
}

func TestTestConnectionWhileASessionIsLiveDoesNotSignIn(t *testing.T) {
	f := newWebFixture(t)
	f.signIn(t, "run-1", inTenSeconds())
	f.client.statusCache["webapp"] = proto.PluginStatus{ProviderKey: "webapp", Status: "configured_connected"}
	f.client.HandleMessage(context.Background(), f.sender, "test_connection", json.RawMessage(`{"type":"test_connection","provider_key":"webapp"}`))
	result := f.sender.next(t).(proto.TestResultMsg)
	if result.Status != "connected" || result.Diagnostic != websignin.CodeAccountBusy {
		t.Fatalf("got %+v", result)
	}
	if f.logins.Load() != 1 {
		t.Fatal("a test must not sign in while a session is live")
	}
	if got := f.client.statusCache["webapp"]; got.ErrorDetail != "" || got.Status != "configured_connected" {
		t.Fatalf("account_busy must leave the cached status, got %+v", got)
	}
}

func TestTestStatusMapping(t *testing.T) {
	for code, want := range map[string]string{
		websignin.CodeCredentialRejected:   "auth_failure",
		websignin.CodeSecondFactorRequired: "auth_failure",
		websignin.CodeSignInTimeout:        "timeout",
		websignin.CodeNotSignedIn:          "unreachable",
		websignin.CodeUpstreamUnreachable:  "unreachable",
		websignin.CodeTokenUnbounded:       "unreachable",
	} {
		if got := testStatusFor(code); got != want {
			t.Errorf("%s: got %s, want %s", code, got, want)
		}
	}
}

func TestTestConnectionIsSuspendedByTheCriticalPatchGate(t *testing.T) {
	f := newWebFixture(t)
	f.client.criticalPatchRequired.Store(true)
	result := f.client.probePlugin(context.Background(), "webapp")
	if result.Status != "unreachable" || result.Diagnostic != websignin.CodeCriticalPatchRequired {
		t.Fatalf("got %+v", result)
	}
	if f.logins.Load() != 0 {
		t.Fatal("a suspended connector must not post the password")
	}
}

func TestWireSessionRendersTheExtraStoredValues(t *testing.T) {
	recipe := creds.FormRecipe{
		SessionKind:  creds.SessionKindToken,
		TokenStorage: "local:app.access",
		TokenStorageExtra: []creds.StoredValue{
			{Storage: "local", Key: "app.client", Value: "client-1"},
			{Storage: "local", Key: "app.signed_in", Value: "${signed_in_at_ms}"},
			{Storage: "session", Key: "app.ttl", Value: "${expires_in}"},
			{Storage: "local", Key: "app.copy", Value: `{"t":"${token}"}`},
		},
	}
	at := time.UnixMilli(1700000000123)
	sess := &websignin.Session{Kind: creds.SessionKindToken, Token: "tok", SignedInAt: at, TokenExpiry: at.Add(86400 * time.Second)}
	got := wireSession(recipe, sess)
	if got.Storage != "local" || got.Key != "app.access" || got.Value != "tok" {
		t.Fatalf("the primary token changed: %+v", got)
	}
	want := []proto.WebStoredValue{
		{Storage: "local", Key: "app.client", Value: "client-1"},
		{Storage: "local", Key: "app.signed_in", Value: "1700000000123"},
		{Storage: "session", Key: "app.ttl", Value: "86400"},
		{Storage: "local", Key: "app.copy", Value: `{"t":"tok"}`},
	}
	if len(got.Stored) != len(want) {
		t.Fatalf("stored = %+v", got.Stored)
	}
	for i := range want {
		if got.Stored[i] != want[i] {
			t.Fatalf("stored[%d] = %+v, want %+v", i, got.Stored[i], want[i])
		}
	}
}

func TestWireSessionOmitsStoredWhenNone(t *testing.T) {
	recipe := creds.FormRecipe{SessionKind: creds.SessionKindToken, TokenStorage: "local:k"}
	raw, err := json.Marshal(wireSession(recipe, &websignin.Session{Kind: creds.SessionKindToken, Token: "tok"}))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "stored") {
		t.Fatalf("an older platform must see the same session shape: %s", raw)
	}
}

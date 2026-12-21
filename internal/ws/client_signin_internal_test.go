package ws

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/memento-knowledge/mkonnect/internal/creds"
	"github.com/memento-knowledge/mkonnect/internal/proto"
)

func signInOnlyCredential(baseURL string) creds.Credential {
	return creds.Credential{
		BaseURL: baseURL, Auth: creds.AuthForm, Username: "svc-reader", Token: "form-password-0123",
		Form: &creds.FormRecipe{
			LoginPostPath: "/login", LoginFormat: creds.LoginFormatJSON,
			UsernameField: "u", PasswordField: "p",
			SessionKind: creds.SessionKindToken, TokenJSONField: "token",
			TokenStorage: "local:t", TokenHeader: "Authorization: Bearer ${token}",
			SignedInCheckPath: "/me",
		},
	}
}

// TestProbeSignInOnlyToolDoesNotProbeAnonymously checks that test_connection on a
// sign-in-only tool reports that signing in is not available yet, without any request.
func TestProbeSignInOnlyToolDoesNotProbeAnonymously(t *testing.T) {
	var hits atomic.Int32
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
	}))
	defer upstream.Close()

	store, err := creds.New(filepath.Join(t.TempDir(), "credentials.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Set("webapp", signInOnlyCredential(upstream.URL)); err != nil {
		t.Fatal(err)
	}
	result := (&Client{credsStore: store}).probePlugin(context.Background(), "webapp")
	if result.Status != "unreachable" || result.Diagnostic != signInNotSupportedDiagnostic {
		t.Fatalf("got %q %q", result.Status, result.Diagnostic)
	}
	if hits.Load() != 0 {
		t.Fatal("a sign-in-only tool must not be probed anonymously")
	}
}

// TestConnectionStatusFlagsSignInOnlyTools checks the sign_in_recipe flag is set for a
// sign-in-only tool, absent for others, and that no recipe or password value appears.
func TestConnectionStatusFlagsSignInOnlyTools(t *testing.T) {
	store, err := creds.New(filepath.Join(t.TempDir(), "credentials.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Set("webapp", signInOnlyCredential("https://app.example.test")); err != nil {
		t.Fatal(err)
	}
	if err := store.Set("api", creds.Credential{BaseURL: "https://api.example.test"}); err != nil {
		t.Fatal(err)
	}
	c := &Client{credsStore: store, statusCache: map[string]proto.PluginStatus{}}
	msg := c.buildConnectionStatus()
	raw, err := json.Marshal(msg)
	if err != nil {
		t.Fatal(err)
	}
	for _, leak := range []string{"form-password-0123", "/login", "local:t", "Bearer"} {
		if strings.Contains(string(raw), leak) {
			t.Fatalf("connection_status must not carry recipe or password values: %s", raw)
		}
	}
	flags := map[string]bool{}
	for _, p := range msg.Plugins {
		flags[p.ProviderKey] = p.SignInRecipe
	}
	if !flags["webapp"] || flags["api"] {
		t.Fatalf("sign_in_recipe flags = %v", flags)
	}
}

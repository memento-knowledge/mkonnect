package plugin

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/memento-knowledge/mkonnect/internal/creds"
	"github.com/memento-knowledge/mkonnect/internal/proto"
)

// TestSignInOnlyToolNeverForwards checks that an http_request to a sign-in-only tool is
// refused with the sign_in_only_tool marker for every method, and never reaches the
// upstream nor carries the password anywhere in the reply.
func TestSignInOnlyToolNeverForwards(t *testing.T) {
	var hits atomic.Int32
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	const password = "form-password-0123"
	store, err := creds.New(filepath.Join(t.TempDir(), "credentials.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Set("webapp", creds.Credential{
		BaseURL: upstream.URL, Auth: creds.AuthForm, Username: "svc-reader", Token: password,
		Form: &creds.FormRecipe{
			LoginPostPath: "/login", LoginFormat: creds.LoginFormatJSON,
			UsernameField: "u", PasswordField: "p",
			SessionKind: creds.SessionKindToken, TokenJSONField: "token",
			TokenStorage: "local:t", TokenHeader: "Authorization: Bearer ${token}",
			SignedInCheckPath: "/me",
		},
	}); err != nil {
		t.Fatal(err)
	}
	handler := HTTPHandler(newRegistry("webapp", upstream.URL), store, "")

	for _, method := range []string{"GET", "HEAD", "POST", "PUT", "DELETE", "TRACE", ""} {
		status, headers, body, err := handler(context.Background(), proto.HTTPRequestMsg{
			ProviderKey: "webapp", Method: method, Path: "/anything",
		})
		if err != nil {
			t.Fatalf("%s: unexpected error: %v", method, err)
		}
		if status != http.StatusForbidden || marker(headers) != ErrCodeSignInOnlyTool {
			t.Fatalf("%s: got %d %q, want 403 %q", method, status, marker(headers), ErrCodeSignInOnlyTool)
		}
		if body != nil && strings.Contains(*body, password) {
			t.Fatalf("%s: the reply must not carry the password", method)
		}
	}
	if hits.Load() != 0 {
		t.Fatalf("the upstream was called %d times; a sign-in-only tool must never forward", hits.Load())
	}
}

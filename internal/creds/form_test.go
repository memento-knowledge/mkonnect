// internal/creds/form_test.go
package creds_test

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/memento-knowledge/mkonnect/internal/creds"
)

const formPassword = "form-password-0123"

func tokenRecipe() *creds.FormRecipe {
	return &creds.FormRecipe{
		LoginPostPath:     "/api/login",
		LoginFormat:       creds.LoginFormatJSON,
		UsernameField:     "username",
		PasswordField:     "password",
		SessionKind:       creds.SessionKindToken,
		TokenJSONField:    "data.token",
		TokenStorage:      "local:app.token",
		TokenHeader:       "Authorization: Bearer ${token}",
		SignedInCheckPath: "/api/me",
	}
}

func cookieRecipe() *creds.FormRecipe {
	return &creds.FormRecipe{
		LoginPagePath:     "/login",
		HiddenFields:      []string{"csrf_token"},
		LoginPostPath:     "/login",
		LoginFormat:       creds.LoginFormatForm,
		UsernameField:     "user",
		PasswordField:     "pass",
		SessionKind:       creds.SessionKindCookie,
		SessionCookies:    []string{"session_id"},
		SignedInCheckPath: "/account?view=summary",
		SignOutPath:       "/logout",
	}
}

func formCredential(r *creds.FormRecipe) creds.Credential {
	return creds.Credential{
		BaseURL:  "https://app.example.test",
		Auth:     creds.AuthForm,
		Username: "svc-reader",
		Token:    formPassword,
		Form:     r,
	}
}

func TestFormCredentialValidRecipes(t *testing.T) {
	for name, r := range map[string]*creds.FormRecipe{"token": tokenRecipe(), "cookie": cookieRecipe()} {
		t.Run(name, func(t *testing.T) {
			if err := formCredential(r).Validate(); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func TestFormCredentialRejectsInvalidSettingsWithoutLeakingThePassword(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(c *creds.Credential)
	}{
		{"no username", func(c *creds.Credential) { c.Username = "" }},
		{"short password", func(c *creds.Credential) { c.Token = "short-pw1" }},
		{"http base URL", func(c *creds.Credential) { c.BaseURL = "http://app.example.test" }},
		{"no recipe", func(c *creds.Credential) { c.Form = nil }},
		{"no login post path", func(c *creds.Credential) { c.Form.LoginPostPath = "" }},
		{"login path without slash", func(c *creds.Credential) { c.Form.LoginPostPath = "api/login" }},
		{"login path naming another host", func(c *creds.Credential) { c.Form.LoginPostPath = "//other.example.test/login" }},
		{"login path with backslash", func(c *creds.Credential) { c.Form.LoginPostPath = `/\other.example.test` }},
		{"login path with query", func(c *creds.Credential) { c.Form.LoginPostPath = "/login?next=/" }},
		{"login path with fragment", func(c *creds.Credential) { c.Form.LoginPostPath = "/login#x" }},
		{"bad login format", func(c *creds.Credential) { c.Form.LoginFormat = "xml" }},
		{"no username field", func(c *creds.Credential) { c.Form.UsernameField = "" }},
		{"same field names", func(c *creds.Credential) { c.Form.PasswordField = c.Form.UsernameField }},
		{"hidden fields without page", func(c *creds.Credential) { c.Form.HiddenFields = []string{"csrf"} }},
		{"bad session kind", func(c *creds.Credential) { c.Form.SessionKind = "jwt" }},
		{"no token field", func(c *creds.Credential) { c.Form.TokenJSONField = "" }},
		{"token field with empty segment", func(c *creds.Credential) { c.Form.TokenJSONField = "data..token" }},
		{"bad token storage area", func(c *creds.Credential) { c.Form.TokenStorage = "indexeddb:k" }},
		{"token storage without key", func(c *creds.Credential) { c.Form.TokenStorage = "local:" }},
		{"storage value without placeholder", func(c *creds.Credential) { c.Form.TokenStorageValue = `{"t":"x"}` }},
		{"storage value with two placeholders", func(c *creds.Credential) { c.Form.TokenStorageValue = "${token}${token}" }},
		{"no token header", func(c *creds.Credential) { c.Form.TokenHeader = "" }},
		{"token header without placeholder", func(c *creds.Credential) { c.Form.TokenHeader = "Authorization: Bearer x" }},
		{"token header with bad name", func(c *creds.Credential) { c.Form.TokenHeader = "Bad Name: ${token}" }},
		{"token header with newline", func(c *creds.Credential) { c.Form.TokenHeader = "X-Token: ${token}\r\nX-Other: y" }},
		{"cookies on a token kind", func(c *creds.Credential) { c.Form.SessionCookies = []string{"sid"} }},
		{"no check path", func(c *creds.Credential) { c.Form.SignedInCheckPath = "" }},
		{"login host with scheme", func(c *creds.Credential) { c.Form.LoginHost = "https://login.example.test" }},
		{"login host with path", func(c *creds.Credential) { c.Form.LoginHost = "login.example.test/x" }},
		{"login host with userinfo", func(c *creds.Credential) { c.Form.LoginHost = "user@login.example.test" }},
		{"zero max session", func(c *creds.Credential) { c.Form.MaxSession = "0s" }},
		{"max session above 4h", func(c *creds.Credential) { c.Form.MaxSession = "5h" }},
		{"unitless max session", func(c *creds.Credential) { c.Form.MaxSession = "60" }},
		{"max token life above 24h", func(c *creds.Credential) { c.Form.MaxTokenLife = "25h" }},
		{"base URL without host name", func(c *creds.Credential) { c.BaseURL = "https://:443" }},
		{"login path with percent escape", func(c *creds.Credential) { c.Form.LoginPostPath = "/a%2Fb" }},
		{"cookie token storage with bad name", func(c *creds.Credential) { c.Form.TokenStorage = "cookie:a=b;c" }},
		{"hidden field duplicated", func(c *creds.Credential) {
			c.Form.LoginPagePath = "/login"
			c.Form.HiddenFields = []string{"csrf", "csrf"}
		}},
		{"hidden field is the password field", func(c *creds.Credential) {
			c.Form.LoginPagePath = "/login"
			c.Form.HiddenFields = []string{c.Form.PasswordField}
		}},
		{"strip headers on a form tool", func(c *creds.Credential) { c.StripHeaders = []string{"X-A"} }},
		{"strip query params on a form tool", func(c *creds.Credential) { c.StripQueryParams = []string{"a"} }},
		{"upstream timeout on a form tool", func(c *creds.Credential) { c.UpstreamTimeout = "30s" }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := formCredential(tokenRecipe())
			tt.mutate(&c)
			err := c.Validate()
			if err == nil {
				t.Fatal("expected a validation error")
			}
			if strings.Contains(err.Error(), formPassword) {
				t.Fatal("the password must not appear in an error")
			}
		})
	}
}

func TestCookieRecipeRules(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(r *creds.FormRecipe)
	}{
		{"no session cookies", func(r *creds.FormRecipe) { r.SessionCookies = nil }},
		{"bad cookie name", func(r *creds.FormRecipe) { r.SessionCookies = []string{"bad;name"} }},
		{"no sign-out path", func(r *creds.FormRecipe) { r.SignOutPath = "" }},
		{"token settings on a cookie kind", func(r *creds.FormRecipe) { r.TokenHeader = "X: ${token}" }},
		{"max token life on a cookie kind", func(r *creds.FormRecipe) { r.MaxTokenLife = "1h" }},
		{"cookie listed twice", func(r *creds.FormRecipe) { r.SessionCookies = []string{"sid", "sid"} }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := cookieRecipe()
			tt.mutate(r)
			if err := formCredential(r).Validate(); err == nil {
				t.Fatal("expected a validation error")
			}
		})
	}
}

func TestLoginHostAcceptsHostAndPort(t *testing.T) {
	for _, h := range []string{"login.example.test", "login.example.test:8443", "[2001:db8::1]:8443", "192.0.2.10"} {
		c := formCredential(tokenRecipe())
		c.Form.LoginHost = h
		if err := c.Validate(); err != nil {
			t.Fatalf("login host %q: unexpected error: %v", h, err)
		}
	}
}

func TestRecipeRequiresFormMode(t *testing.T) {
	c := creds.Credential{BaseURL: "https://app.example.test", Auth: "bearer", Token: strings.Repeat("t", 16), Form: tokenRecipe()}
	if err := c.Validate(); err == nil {
		t.Fatal("a recipe on a bearer credential must be refused")
	}
}

func TestFormCredentialNeverInjectsAuthorization(t *testing.T) {
	c := formCredential(tokenRecipe())
	if c.HasAuthorization() {
		t.Fatal("a sign-in-only tool must never report a header credential")
	}
	req, _ := http.NewRequest(http.MethodGet, "https://app.example.test/", nil)
	c.ApplyAuthorization(req)
	if got := req.Header.Get("Authorization"); got != "" {
		t.Fatal("a sign-in-only tool must never add an Authorization header")
	}
	if !c.IsSignInOnly() {
		t.Fatal("expected IsSignInOnly")
	}
}

func TestFormRecipeDefaults(t *testing.T) {
	r := tokenRecipe()
	if r.MaxSessionDuration() != creds.DefaultMaxSession || r.MaxTokenLifeDuration() != creds.DefaultMaxSession {
		t.Fatal("lifetimes must default to 60m")
	}
	if !r.IsSingleSession() {
		t.Fatal("single session must default to on")
	}
	off := false
	r.SingleSession = &off
	r.MaxSession, r.MaxTokenLife = "2h", "12h"
	if r.IsSingleSession() || r.MaxSessionDuration().Hours() != 2 || r.MaxTokenLifeDuration().Hours() != 12 {
		t.Fatal("configured values must be used")
	}
	if area, key := r.TokenStorageParts(); area != "local" || key != "app.token" {
		t.Fatalf("storage parts: %q %q", area, key)
	}
	if name, tmpl := r.TokenHeaderParts(); name != "Authorization" || tmpl != "Bearer ${token}" {
		t.Fatalf("header parts: %q %q", name, tmpl)
	}
}

func TestStoreFormRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "credentials.json")
	store, err := creds.New(path)
	if err != nil {
		t.Fatal(err)
	}
	want := formCredential(cookieRecipe())
	if err := store.Set("portal", want); err != nil {
		t.Fatalf("set: %v", err)
	}
	reloaded, err := creds.New(path)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	got, ok := reloaded.Get("portal")
	if !ok || got.Form == nil || got.Form.SessionCookies[0] != "session_id" || got.Form.SignOutPath != "/logout" {
		t.Fatalf("recipe not persisted: %+v", got)
	}
	raw, _ := os.ReadFile(path)
	var m map[string]map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	if m["portal"]["auth"] != "form" || m["portal"]["form"] == nil {
		t.Fatalf("unexpected file shape: %s", raw)
	}
}

func TestLoginHostRejectsMalformedHosts(t *testing.T) {
	for _, h := range []string{
		"login.example.test:", "login.example.test:0", "login.example.test:65536", "login.example.test:08443",
		"a,b", "*", "a;b", "a=b&c", "login\u00a0host", "login\u2028host", "[::1", "[192.0.2.1]", "[::1]x", ":8443",
	} {
		c := formCredential(tokenRecipe())
		c.Form.LoginHost = h
		if err := c.Validate(); err == nil {
			t.Errorf("login host %q: expected a validation error", h)
		}
	}
}

func TestMaxTokenLifeShorterThanMaxSessionIsAllowed(t *testing.T) {
	r := tokenRecipe()
	r.MaxTokenLife = "30m"
	if err := formCredential(r).Validate(); err != nil {
		t.Fatalf("a stricter token life must be accepted: %v", err)
	}
}

func TestRecipeRefusesUnknownKeys(t *testing.T) {
	var r creds.FormRecipe
	err := json.Unmarshal([]byte(`{"login_post_path":"/login","sign_out_paht":"/logout"}`), &r)
	if err == nil {
		t.Fatal("a misspelt recipe key must be refused")
	}
}

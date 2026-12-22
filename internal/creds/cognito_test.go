// internal/creds/cognito_test.go
package creds_test

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/memento-knowledge/mkonnect/internal/creds"
)

func cognitoRecipe() *creds.FormRecipe {
	return &creds.FormRecipe{
		Cognito:           &creds.CognitoLogin{UserPoolID: "eu-west-1_Example1", ClientID: "0a1b2c3d4e5f6g7h8i9j0k1l2m"},
		SessionKind:       creds.SessionKindToken,
		TokenStorage:      "local:app.access",
		TokenHeader:       "Authorization: Bearer ${token}",
		SignedInCheckPath: "/api/me",
		MaxTokenLife:      "24h",
	}
}

func TestCognitoRecipeIsValid(t *testing.T) {
	r := cognitoRecipe()
	r.TokenStorageExtra = []creds.StoredValue{
		{Storage: "local", Key: "app.client", Value: "0a1b2c3d4e5f6g7h8i9j0k1l2m"},
		{Storage: "session", Key: "app.signed_in", Value: "${signed_in_at_ms}"},
		{Storage: "local", Key: "app.ttl", Value: `{"s":${expires_in}}`},
	}
	if err := formCredential(r).Validate(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if r.Cognito.Region() != "eu-west-1" || r.Cognito.PoolName() != "Example1" {
		t.Fatalf("region %q pool %q", r.Cognito.Region(), r.Cognito.PoolName())
	}
	if !r.CanSignOut() || !r.BoundsTokenLife() || !r.UsesExpiresIn() {
		t.Fatal("a cognito recipe signs out, bounds the token life and here uses expires_in")
	}
}

func TestCognitoRecipeRules(t *testing.T) {
	tests := map[string]func(r *creds.FormRecipe){
		"no pool id":              func(r *creds.FormRecipe) { r.Cognito.UserPoolID = "" },
		"pool id without _":       func(r *creds.FormRecipe) { r.Cognito.UserPoolID = "eu-west-1Example1" },
		"pool id bad region":      func(r *creds.FormRecipe) { r.Cognito.UserPoolID = "europe_Example1" },
		"china region":            func(r *creds.FormRecipe) { r.Cognito.UserPoolID = "cn-north-1_Example1" },
		"pool id with dot":        func(r *creds.FormRecipe) { r.Cognito.UserPoolID = "eu-west-1_Ex.ample" },
		"no client id":            func(r *creds.FormRecipe) { r.Cognito.ClientID = "" },
		"upper-case client id":    func(r *creds.FormRecipe) { r.Cognito.ClientID = "ABC123" },
		"login post path":         func(r *creds.FormRecipe) { r.LoginPostPath = "/login" },
		"username field":          func(r *creds.FormRecipe) { r.UsernameField = "user" },
		"token json field":        func(r *creds.FormRecipe) { r.TokenJSONField = "token" },
		"login host":              func(r *creds.FormRecipe) { r.LoginHost = "login.example.test" },
		"sign out path":           func(r *creds.FormRecipe) { r.SignOutPath = "/logout" },
		"cookie session kind":     func(r *creds.FormRecipe) { r.SessionKind = creds.SessionKindCookie; r.SessionCookies = []string{"sid"} },
		"no token storage":        func(r *creds.FormRecipe) { r.TokenStorage = "" },
		"no token header":         func(r *creds.FormRecipe) { r.TokenHeader = "" },
		"no signed-in check":      func(r *creds.FormRecipe) { r.SignedInCheckPath = "" },
		"max token life too long": func(r *creds.FormRecipe) { r.MaxTokenLife = "25h" },
	}
	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			r := cognitoRecipe()
			mutate(r)
			err := formCredential(r).Validate()
			if err == nil {
				t.Fatal("expected a validation error")
			}
			if strings.Contains(err.Error(), formPassword) {
				t.Fatal("the password must not appear in an error")
			}
		})
	}
}

func TestStoredValueRules(t *testing.T) {
	many := make([]creds.StoredValue, creds.MaxStoredValues+1)
	for i := range many {
		many[i] = creds.StoredValue{Storage: "local", Key: "k" + strings.Repeat("x", i), Value: "v"}
	}
	tests := map[string][]creds.StoredValue{
		"too many":            many,
		"cookie storage":      {{Storage: "cookie", Key: "k", Value: "v"}},
		"empty key":           {{Storage: "local", Key: "", Value: "v"}},
		"key with space":      {{Storage: "local", Key: "a b", Value: "v"}},
		"key too long":        {{Storage: "local", Key: strings.Repeat("k", creds.MaxStoredValueKey+1), Value: "v"}},
		"repeated key":        {{Storage: "local", Key: "k", Value: "a"}, {Storage: "local", Key: "k", Value: "b"}},
		"the token key again": {{Storage: "local", Key: "app.token", Value: "v"}},
		"value too long":      {{Storage: "local", Key: "k", Value: strings.Repeat("v", creds.MaxStoredValueLength+1)}},
		"value with newline":  {{Storage: "local", Key: "k", Value: "a\nb"}},
		"unknown variable":    {{Storage: "local", Key: "k", Value: "${password}"}},
		"token twice":         {{Storage: "local", Key: "k", Value: "${token}${token}"}},
		"empty value":         {{Storage: "local", Key: "k", Value: ""}},
		"misspelt variable":   {{Storage: "local", Key: "k", Value: "${expires}"}},
	}
	for name, extra := range tests {
		t.Run(name, func(t *testing.T) {
			r := tokenRecipe()
			r.TokenStorageExtra = extra
			if err := formCredential(r).Validate(); err == nil {
				t.Fatal("expected a validation error")
			}
		})
	}
	t.Run("same key in the other storage area is allowed", func(t *testing.T) {
		r := tokenRecipe()
		r.TokenStorageExtra = []creds.StoredValue{{Storage: "session", Key: "app.token", Value: "${token}"}}
		if err := formCredential(r).Validate(); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})
	t.Run("cookie kind takes no stored values", func(t *testing.T) {
		r := cookieRecipe()
		r.TokenStorageExtra = []creds.StoredValue{{Storage: "local", Key: "k", Value: "v"}}
		if err := formCredential(r).Validate(); err == nil {
			t.Fatal("expected a validation error")
		}
	})
}

func TestStoredValueRenderIsSinglePass(t *testing.T) {
	v := creds.StoredValue{Storage: "local", Key: "k", Value: `{"t":"${token}","at":${signed_in_at_ms},"ttl":${expires_in}}`}
	got := v.Render(creds.StoredValueVars{
		Token:      "abc${expires_in}",
		SignedInAt: time.UnixMilli(1700000000123),
		ExpiresIn:  3600*time.Second + 900*time.Millisecond,
	})
	want := `{"t":"abc${expires_in}","at":1700000000123,"ttl":3600}`
	if got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
}

func TestFormRecipeSignOutAndTokenLifeRules(t *testing.T) {
	withPath := tokenRecipe()
	withPath.SignOutPath = "/logout"
	noPath := tokenRecipe()
	if !withPath.CanSignOut() || withPath.BoundsTokenLife() {
		t.Fatal("a form recipe with a sign-out path signs out and does not bound the token life")
	}
	if noPath.CanSignOut() || !noPath.BoundsTokenLife() {
		t.Fatal("a form recipe without a sign-out path cannot sign out and bounds the token life")
	}
}

func TestStoreCognitoRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "credentials.json")
	store, err := creds.New(path)
	if err != nil {
		t.Fatal(err)
	}
	r := cognitoRecipe()
	r.TokenStorageExtra = []creds.StoredValue{{Storage: "local", Key: "app.client", Value: "x"}}
	if err := store.Set("app", formCredential(r)); err != nil {
		t.Fatalf("set: %v", err)
	}
	reloaded, err := creds.New(path)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	got, _ := reloaded.Get("app")
	if got.Form == nil || got.Form.Cognito == nil || got.Form.Cognito.ClientID != r.Cognito.ClientID || len(got.Form.TokenStorageExtra) != 1 {
		t.Fatalf("cognito recipe not persisted: %+v", got.Form)
	}
	raw, err := json.Marshal(got.Form)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "login_post_path") || strings.Contains(string(raw), "username_field") {
		t.Fatalf("empty login fields must not be stored: %s", raw)
	}
}

func TestCognitoRecipeRefusesUnknownKeys(t *testing.T) {
	var r creds.FormRecipe
	err := json.Unmarshal([]byte(`{"cognito":{"user_pool_id":"eu-west-1_A","client_id":"a","region":"x"}}`), &r)
	if err == nil {
		t.Fatal("an unknown key inside cognito must be refused")
	}
}

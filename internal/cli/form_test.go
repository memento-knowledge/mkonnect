// internal/cli/form_test.go
package cli_test

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/memento-knowledge/mkonnect/internal/cli"
	"github.com/memento-knowledge/mkonnect/internal/creds"
)

const cliFormPassword = "form-password-0123"

func tokenFormArgs(extra ...string) []string {
	args := []string{"config", "set", "webapp",
		"--base-url", "https://app.example.test",
		"--auth", "form", "--username", "svc-reader", "--token-stdin",
		"--login-post-path", "/api/login", "--login-format", "json",
		"--username-field", "username", "--password-field", "password",
		"--session-kind", "token", "--token-json-field", "data.token",
		"--token-storage", "local:app.token", "--token-header", "Authorization: Bearer ${token}",
		"--signed-in-check-path", "/api/me", "--max-session", "30m",
	}
	return append(args, extra...)
}

func TestConfigSetFormStoresRecipeAndMasksPassword(t *testing.T) {
	credsPath := filepath.Join(t.TempDir(), "credentials.json")
	t.Setenv("CREDS_FILE", credsPath)

	var out bytes.Buffer
	if err := cli.Run(tokenFormArgs(), strings.NewReader(cliFormPassword+"\n"), &out); err != nil {
		t.Fatalf("config set: %v", err)
	}
	store, err := creds.New(credsPath)
	if err != nil {
		t.Fatal(err)
	}
	got, ok := store.Get("webapp")
	if !ok || got.Auth != creds.AuthForm || got.Token != cliFormPassword || got.Form == nil {
		t.Fatalf("form credential not stored: %+v", got)
	}
	if got.Form.TokenJSONField != "data.token" || got.Form.MaxSession != "30m" || !got.Form.IsSingleSession() {
		t.Fatalf("recipe not stored as given: %+v", got.Form)
	}

	for _, cmd := range [][]string{{"config", "list"}, {"status"}} {
		out.Reset()
		if err := cli.Run(cmd, noStdin(), &out); err != nil {
			t.Fatalf("%v: %v", cmd, err)
		}
		if strings.Contains(out.String(), cliFormPassword) {
			t.Fatalf("%v must not print the password:\n%s", cmd, out.String())
		}
		if !strings.Contains(out.String(), "/api/login") || !strings.Contains(out.String(), "data.token") {
			t.Fatalf("%v must show the recipe:\n%s", cmd, out.String())
		}
	}
}

func TestConfigSetFormSingleSessionCanBeTurnedOff(t *testing.T) {
	credsPath := filepath.Join(t.TempDir(), "credentials.json")
	t.Setenv("CREDS_FILE", credsPath)
	var out bytes.Buffer
	if err := cli.Run(tokenFormArgs("--single-session=false"), strings.NewReader(cliFormPassword), &out); err != nil {
		t.Fatalf("config set: %v", err)
	}
	store, _ := creds.New(credsPath)
	got, _ := store.Get("webapp")
	if got.Form.IsSingleSession() {
		t.Fatal("--single-session=false must be stored")
	}
}

func TestConfigSetFormRejections(t *testing.T) {
	tests := []struct {
		name string
		args []string
	}{
		{"recipe flag without form", []string{"config", "set", "api", "--base-url", "https://api.example.test", "--login-post-path", "/login"}},
		{"form over http", replaceArg(tokenFormArgs(), "https://app.example.test", "http://app.example.test")},
		{"form without username", removeArgPair(tokenFormArgs(), "--username")},
		{"form without token-stdin", removeArg(tokenFormArgs(), "--token-stdin")},
		{"form without login path", removeArgPair(tokenFormArgs(), "--login-post-path")},
		{"cookie kind without sign-out", replaceArg(tokenFormArgs(), "token", "cookie")},
		{"max session above 4h", tokenFormArgs("--max-session", "5h")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			credsPath := filepath.Join(t.TempDir(), "credentials.json")
			t.Setenv("CREDS_FILE", credsPath)
			var out bytes.Buffer
			err := cli.Run(tt.args, strings.NewReader(cliFormPassword), &out)
			if err == nil {
				t.Fatal("expected an error")
			}
			if strings.Contains(err.Error(), cliFormPassword) || strings.Contains(out.String(), cliFormPassword) {
				t.Fatal("the password must not be repeated")
			}
			if _, statErr := os.Stat(credsPath); statErr == nil {
				data, _ := os.ReadFile(credsPath)
				if strings.Contains(string(data), "webapp") {
					t.Fatal("a refused command must not store anything")
				}
			}
		})
	}
}

func TestConfigSetWarnsWhenSignInRecipeCleared(t *testing.T) {
	credsPath := filepath.Join(t.TempDir(), "credentials.json")
	t.Setenv("CREDS_FILE", credsPath)
	var out bytes.Buffer
	if err := cli.Run(tokenFormArgs(), strings.NewReader(cliFormPassword), &out); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := cli.Run([]string{"config", "set", "webapp", "--base-url", "https://app.example.test"}, noStdin(), &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "cleared the previously configured sign-in recipe") {
		t.Fatalf("expected a warning:\n%s", out.String())
	}
}

func TestConfigSetWarnsWhenARecipeSettingIsDropped(t *testing.T) {
	credsPath := filepath.Join(t.TempDir(), "credentials.json")
	t.Setenv("CREDS_FILE", credsPath)
	var out bytes.Buffer
	if err := cli.Run(tokenFormArgs("--sign-out-path", "/api/logout"), strings.NewReader(cliFormPassword), &out); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	// A password rotation that re-passes the required flags but not the optional ones.
	rotate := replaceArg(tokenFormArgs(), "30m", "60m")
	if err := cli.Run(rotate, strings.NewReader(cliFormPassword), &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "cleared the previously configured sign-out-path") {
		t.Fatalf("expected a sign-out-path warning:\n%s", out.String())
	}
}

func replaceArg(args []string, from, to string) []string {
	out := append([]string(nil), args...)
	for i, a := range out {
		if a == from {
			out[i] = to
		}
	}
	return out
}

func removeArg(args []string, name string) []string {
	var out []string
	for _, a := range args {
		if a != name {
			out = append(out, a)
		}
	}
	return out
}

func removeArgPair(args []string, name string) []string {
	var out []string
	for i := 0; i < len(args); i++ {
		if args[i] == name {
			i++
			continue
		}
		out = append(out, args[i])
	}
	return out
}

// A sign-in-only tool's password follows the application's own policy, often 8 or 9
// characters; it is refused below creds.MinFormPasswordLength and accepted from there.
func TestConfigSetFormPasswordMinimumLength(t *testing.T) {
	tests := []struct {
		name     string
		password string
		wantErr  string
	}{
		{name: "seven characters refused", password: "seven-7", wantErr: "form password must be at least 8"},
		{name: "eight characters accepted", password: "eight-88"},
		{name: "nine characters accepted", password: "nine-9999"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			credsPath := filepath.Join(t.TempDir(), "credentials.json")
			t.Setenv("CREDS_FILE", credsPath)

			var out bytes.Buffer
			err := cli.Run(tokenFormArgs(), strings.NewReader(tt.password), &out)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("config set form with a %d-character password: %v", len(tt.password), err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("expected %q error, got %v", tt.wantErr, err)
			}
			if strings.Contains(err.Error(), tt.password) || strings.Contains(out.String(), tt.password) {
				t.Fatal("a refused password must not be repeated in an error or output")
			}
			if _, statErr := os.Stat(credsPath); !os.IsNotExist(statErr) {
				t.Fatalf("credential file was created after a refused password: %v", statErr)
			}
		})
	}
}

// internal/cli/cognito_test.go
package cli_test

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"

	"github.com/memento-knowledge/mkonnect/internal/cli"
	"github.com/memento-knowledge/mkonnect/internal/creds"
)

func cognitoFormArgs(extra ...string) []string {
	args := []string{"config", "set", "webapp",
		"--base-url", "https://app.example.test",
		"--auth", "form", "--username", "svc-reader@example.test", "--token-stdin",
		"--cognito-user-pool-id", "eu-west-1_Example1", "--cognito-client-id", "0a1b2c3d4e5f6g7h8i9j",
		"--session-kind", "token",
		"--token-storage", "local:app.access", "--token-header", "Authorization: Bearer ${token}",
		"--token-storage-extra", "local:app.client=0a1b2c3d4e5f6g7h8i9j",
		"--token-storage-extra", "local:app.signed_in=${signed_in_at_ms}",
		"--signed-in-check-path", "/api/me", "--max-token-life", "24h",
	}
	return append(args, extra...)
}

func TestConfigSetCognitoStoresTheRecipe(t *testing.T) {
	credsPath := filepath.Join(t.TempDir(), "credentials.json")
	t.Setenv("CREDS_FILE", credsPath)
	var out bytes.Buffer
	if err := cli.Run(cognitoFormArgs(), strings.NewReader(cliFormPassword+"\n"), &out); err != nil {
		t.Fatalf("config set: %v", err)
	}
	store, err := creds.New(credsPath)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := store.Get("webapp")
	if got.Form == nil || got.Form.Cognito == nil || got.Form.Cognito.UserPoolID != "eu-west-1_Example1" {
		t.Fatalf("cognito login not stored: %+v", got.Form)
	}
	want := []creds.StoredValue{
		{Storage: "local", Key: "app.client", Value: "0a1b2c3d4e5f6g7h8i9j"},
		{Storage: "local", Key: "app.signed_in", Value: "${signed_in_at_ms}"},
	}
	if len(got.Form.TokenStorageExtra) != 2 || got.Form.TokenStorageExtra[0] != want[0] || got.Form.TokenStorageExtra[1] != want[1] {
		t.Fatalf("stored values: %+v", got.Form.TokenStorageExtra)
	}
	for _, cmd := range [][]string{{"config", "list"}, {"status"}} {
		out.Reset()
		if err := cli.Run(cmd, noStdin(), &out); err != nil {
			t.Fatal(err)
		}
		text := out.String()
		if strings.Contains(text, cliFormPassword) {
			t.Fatalf("%v must not print the password", cmd)
		}
		for _, s := range []string{"Amazon Cognito SRP, user pool eu-west-1_Example1", "cognito-client-id: 0a1b2c3d4e5f6g7h8i9j", "token-storage-extra: local:app.signed_in=${signed_in_at_ms}"} {
			if !strings.Contains(text, s) {
				t.Fatalf("%v must show %q:\n%s", cmd, s, text)
			}
		}
		if strings.Contains(text, " POST ") {
			t.Fatalf("%v must not show a form login for a cognito recipe:\n%s", cmd, text)
		}
	}
}

func TestConfigSetCognitoRejections(t *testing.T) {
	tests := map[string][]string{
		"pool id without client":    removeFlag(cognitoFormArgs(), "--cognito-client-id"),
		"client id without pool":    removeFlag(cognitoFormArgs(), "--cognito-user-pool-id"),
		"cognito with a login form": cognitoFormArgs("--login-post-path", "/login"),
		"malformed stored value":    cognitoFormArgs("--token-storage-extra", "local-no-key"),
		"stored value without =":    cognitoFormArgs("--token-storage-extra", "local:key"),
		"unknown template variable": cognitoFormArgs("--token-storage-extra", "local:k=${password}"),
	}
	for name, args := range tests {
		t.Run(name, func(t *testing.T) {
			t.Setenv("CREDS_FILE", filepath.Join(t.TempDir(), "credentials.json"))
			var out bytes.Buffer
			err := cli.Run(args, strings.NewReader(cliFormPassword), &out)
			if err == nil {
				t.Fatal("expected an error")
			}
			if strings.Contains(err.Error(), cliFormPassword) {
				t.Fatal("the password must not appear in an error")
			}
		})
	}
	t.Run("cognito flags need --auth form", func(t *testing.T) {
		t.Setenv("CREDS_FILE", filepath.Join(t.TempDir(), "credentials.json"))
		var out bytes.Buffer
		err := cli.Run([]string{"config", "set", "webapp", "--base-url", "https://app.example.test", "--cognito-user-pool-id", "eu-west-1_Example1"}, noStdin(), &out)
		if err == nil || !strings.Contains(err.Error(), "--cognito-user-pool-id is only valid with --auth form") {
			t.Fatalf("got %v", err)
		}
	})
}

func TestConfigSetWarnsForEachDroppedStoredValue(t *testing.T) {
	t.Setenv("CREDS_FILE", filepath.Join(t.TempDir(), "credentials.json"))
	var out bytes.Buffer
	if err := cli.Run(cognitoFormArgs(), strings.NewReader(cliFormPassword), &out); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	// The rotation keeps app.client and loses app.signed_in.
	args := removeFlag(cognitoFormArgs(), "--token-storage-extra")
	args = replaceArg(args, "local:app.signed_in=${signed_in_at_ms}", "local:app.client=0a1b2c3d4e5f6g7h8i9j")
	args = removeFlag(args, "--token-storage-extra")
	args = append(args, "--token-storage-extra", "local:app.client=0a1b2c3d4e5f6g7h8i9j")
	if err := cli.Run(args, strings.NewReader(cliFormPassword), &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "token-storage-extra local:app.signed_in") || strings.Contains(out.String(), "local:app.client") {
		t.Fatalf("expected a warning naming only the dropped value:\n%s", out.String())
	}
}

func TestConfigSetWarnsWhenStoredValuesAreDropped(t *testing.T) {
	t.Setenv("CREDS_FILE", filepath.Join(t.TempDir(), "credentials.json"))
	var out bytes.Buffer
	if err := cli.Run(cognitoFormArgs(), strings.NewReader(cliFormPassword), &out); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := cli.Run(removeFlag(removeFlag(cognitoFormArgs(), "--token-storage-extra"), "--token-storage-extra"), strings.NewReader(cliFormPassword), &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "token-storage-extra") {
		t.Fatalf("expected a token-storage-extra warning:\n%s", out.String())
	}
}

// removeFlag drops the first occurrence of a flag and its value.
func removeFlag(args []string, name string) []string {
	for i, a := range args {
		if a == name && i+1 < len(args) {
			return append(append([]string(nil), args[:i]...), args[i+2:]...)
		}
	}
	return args
}

package cli_test

import (
	"bytes"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/memento-knowledge/mkonnect/internal/cli"
	"github.com/memento-knowledge/mkonnect/internal/creds"
)

func TestConfigSetFormBrowserHosts(t *testing.T) {
	credsPath := filepath.Join(t.TempDir(), "credentials.json")
	t.Setenv("CREDS_FILE", credsPath)
	var out bytes.Buffer
	args := tokenFormArgs("--browser-hosts", "App.example.test, api.example.test")
	if err := cli.Run(args, strings.NewReader(cliFormPassword), &out); err != nil {
		t.Fatalf("config set: %v", err)
	}
	store, err := creds.New(credsPath)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := store.Get("webapp")
	if !slices.Equal(got.Form.BrowserHosts, []string{"app.example.test", "api.example.test"}) {
		t.Fatalf("browser hosts must be stored lower-case, got %v", got.Form.BrowserHosts)
	}
	out.Reset()
	if err := cli.Run([]string{"config", "list"}, noStdin(), &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "browser-hosts: app.example.test, api.example.test") {
		t.Fatalf("config list must show the browser hosts:\n%s", out.String())
	}
	out.Reset()
	if err := cli.Run(tokenFormArgs(), strings.NewReader(cliFormPassword), &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "cleared the previously configured browser-hosts") {
		t.Fatalf("dropping --browser-hosts must warn:\n%s", out.String())
	}
}

func TestConfigSetBrowserHostsNeedsFormAuth(t *testing.T) {
	t.Setenv("CREDS_FILE", filepath.Join(t.TempDir(), "credentials.json"))
	var out bytes.Buffer
	err := cli.Run([]string{"config", "set", "plain", "--base-url", "https://app.example.test", "--browser-hosts", "app.example.test"}, noStdin(), &out)
	if err == nil || !strings.Contains(err.Error(), "--browser-hosts is only valid with --auth form") {
		t.Fatalf("expected a refusal, got %v", err)
	}
}

func TestConfigSetRefusesABadBrowserHost(t *testing.T) {
	t.Setenv("CREDS_FILE", filepath.Join(t.TempDir(), "credentials.json"))
	var out bytes.Buffer
	if err := cli.Run(tokenFormArgs("--browser-hosts", "app.example.test:8443"), strings.NewReader(cliFormPassword), &out); err == nil {
		t.Fatal("a host with a port must be refused")
	}
}

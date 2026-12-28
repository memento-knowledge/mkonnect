package creds_test

import (
	"fmt"
	"strings"
	"testing"
)

func TestFormRecipeBrowserHosts(t *testing.T) {
	r := tokenRecipe()
	r.BrowserHosts = []string{"app.example.test", "api.example.test"}
	if err := r.Validate(); err != nil {
		t.Fatalf("valid browser hosts refused: %v", err)
	}
	if !r.HasBrowserHost("api.example.test") || r.HasBrowserHost("other.example.test") || r.HasBrowserHost("API.example.test") {
		t.Fatal("HasBrowserHost must match a listed lower-case host only")
	}
	for _, bad := range [][]string{
		{"App.example.test"},
		{"app.example.test:443"},
		{"*.example.test"},
		{"localhost"},
		{"10.0.0.1"},
		{"[::1]"},
		{"https://app.example.test"},
		{"-app.example.test"},
		{"app.example.test", "app.example.test"},
		{"app..example.test"},
	} {
		r.BrowserHosts = bad
		if err := r.Validate(); err == nil {
			t.Errorf("browser hosts %v must be refused", bad)
		}
	}
	many := make([]string, 33)
	for i := range many {
		many[i] = fmt.Sprintf("h%d.example.test", i)
	}
	r.BrowserHosts = many
	if err := r.Validate(); err == nil || !strings.Contains(err.Error(), "more than") {
		t.Fatalf("more than 32 browser hosts must be refused, got %v", err)
	}
}

package websignin

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/memento-knowledge/mkonnect/internal/creds"
)

// fakeSource is a CredentialSource the test can change.
type fakeSource struct {
	mu sync.Mutex
	m  map[string]creds.Credential
}

func (f *fakeSource) Get(name string) (creds.Credential, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c, ok := f.m[name]
	return c, ok
}

func (f *fakeSource) List() map[string]creds.Credential {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[string]creds.Credential{}
	for k, v := range f.m {
		out[k] = v
	}
	return out
}

func (f *fakeSource) set(name string, c creds.Credential) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.m[name] = c
}

// tableFixture is an application that issues a fresh JWT per login and counts logins
// and sign-outs.
type tableFixture struct {
	h        *harness
	table    *Table
	source   *fakeSource
	path     string
	logins   atomic.Int32
	signOuts atomic.Int32
	reject   atomic.Bool
}

func newTableFixture(t *testing.T, recipe func(*creds.FormRecipe)) *tableFixture {
	t.Helper()
	f := &tableFixture{}
	f.h = newHarness(t, map[string]http.HandlerFunc{appHost: mux(map[string]http.HandlerFunc{
		"/api/login": func(w http.ResponseWriter, r *http.Request) {
			f.logins.Add(1)
			if f.reject.Load() {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			jsonLogin(jwt(float64(time.Now().Add(time.Hour).Unix())))(w, r)
		},
		"/api/me": func(w http.ResponseWriter, r *http.Request) {
			if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
				w.WriteHeader(http.StatusUnauthorized)
			}
		},
		"/api/logout": func(w http.ResponseWriter, _ *http.Request) { f.signOuts.Add(1) },
	})})
	f.h.signer.now = time.Now
	f.source = &fakeSource{m: map[string]creds.Credential{"webapp": tokenCred(recipe)}}
	f.path = filepath.Join(t.TempDir(), "web-sessions.json")
	table, err := NewTable(f.h.signer, f.source, f.path)
	if err != nil {
		t.Fatal(err)
	}
	f.table = table
	t.Cleanup(func() { table.Shutdown(5 * time.Second) })
	return f
}

func (f *tableFixture) signIn(owner string) (*SignInResult, *Error) {
	return f.table.SignIn(context.Background(), "webapp", appHost, owner, time.Hour, time.Time{})
}

func TestTableSameOwnerGetsItsLiveSession(t *testing.T) {
	f := newTableFixture(t, nil)
	first, err := f.signIn("run-1")
	if err != nil {
		t.Fatal(err)
	}
	again, err := f.signIn("run-1")
	if err != nil {
		t.Fatal(err)
	}
	if again.SessionID != first.SessionID || again.Session.Token != first.Session.Token {
		t.Fatal("a retry from the same owner must get the same session")
	}
	if f.logins.Load() != 1 {
		t.Fatalf("a retry must not sign in again, got %d logins", f.logins.Load())
	}
	if len(first.SessionID) != 32 {
		t.Fatalf("session id must be 128 bits in hex, got %q", first.SessionID)
	}
}

func TestTableSingleSessionRefusesAnotherOwner(t *testing.T) {
	f := newTableFixture(t, nil)
	first, err := f.signIn("run-1")
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.signIn("run-2")
	if err == nil || err.Code != CodeAccountBusy {
		t.Fatalf("got %v, want account_busy", err)
	}
	if !err.ExpiresAt.Equal(first.ExpiresAt) {
		t.Fatal("account_busy must carry the live session's expiry")
	}
}

func TestTableMultiSessionAllowsOwnersUpToTheCap(t *testing.T) {
	off := false
	f := newTableFixture(t, func(r *creds.FormRecipe) { r.SingleSession = &off })
	for i := 0; i < maxSessionsPerTool; i++ {
		if _, err := f.signIn("run-" + string(rune('a'+i))); err != nil {
			t.Fatalf("owner %d: %v", i, err)
		}
	}
	if _, err := f.signIn("run-z"); err == nil || err.Code != CodeAccountBusy {
		t.Fatalf("got %v, want account_busy past the cap", err)
	}
}

func TestTableSignOutByIDAndByOwner(t *testing.T) {
	f := newTableFixture(t, nil)
	res, err := f.signIn("run-1")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.table.SignOut("webapp", res.SessionID, ""); err != nil {
		t.Fatal(err)
	}
	if f.signOuts.Load() != 1 {
		t.Fatal("sign-out must reach the application")
	}
	if err := f.table.SignOut("webapp", res.SessionID, ""); err != nil {
		t.Fatal("signing out an ended session must succeed")
	}
	if _, err := f.signIn("run-2"); err != nil {
		t.Fatalf("after sign-out another owner may sign in: %v", err)
	}
	if err := f.table.SignOut("webapp", "", "run-2"); err != nil {
		t.Fatal(err)
	}
	if f.signOuts.Load() != 2 {
		t.Fatal("sign-out by owner must reach the application")
	}
}

func TestTableFileHoldsNoSessionValue(t *testing.T) {
	f := newTableFixture(t, nil)
	res, err := f.signIn("run-1")
	if err != nil {
		t.Fatal(err)
	}
	data, rerr := os.ReadFile(f.path)
	if rerr != nil {
		t.Fatal(rerr)
	}
	if strings.Contains(string(data), res.Session.Token) || strings.Contains(string(data), testPassword) {
		t.Fatal("the session file must hold no session value or password")
	}
	if !strings.Contains(string(data), res.SessionID) || !strings.Contains(string(data), "run-1") {
		t.Fatal("the session file must hold the owner and session id")
	}
	info, _ := os.Stat(f.path)
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("the session file must be 0600, got %v", info.Mode().Perm())
	}
}

func TestTableAfterRestartSessionIsLost(t *testing.T) {
	f := newTableFixture(t, nil)
	res, err := f.signIn("run-1")
	if err != nil {
		t.Fatal(err)
	}
	// A new process reads the same file.
	restarted, lerr := NewTable(f.h.signer, f.source, f.path)
	if lerr != nil {
		t.Fatal(lerr)
	}
	t.Cleanup(func() { restarted.Shutdown(time.Second) })
	_, err = restarted.SignIn(context.Background(), "webapp", appHost, "run-1", time.Hour, time.Time{})
	if err == nil || err.Code != CodeSessionLost || !err.ExpiresAt.Equal(res.ExpiresAt.UTC()) {
		t.Fatalf("got %v, want session_lost with the kept expiry", err)
	}
	_, err = restarted.SignIn(context.Background(), "webapp", appHost, "run-2", time.Hour, time.Time{})
	if err == nil || err.Code != CodeAccountBusy {
		t.Fatalf("got %v, want account_busy for another owner", err)
	}
	if serr := restarted.SignOut("webapp", res.SessionID, ""); serr == nil || serr.Code != CodeSessionLost {
		t.Fatalf("got %v, want session_lost on sign-out", serr)
	}
	if f.logins.Load() != 1 {
		t.Fatal("a lost session must never sign in again")
	}
}

func TestTableCorruptFileFailsStartup(t *testing.T) {
	path := filepath.Join(t.TempDir(), "web-sessions.json")
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewTable(NewSigner(""), &fakeSource{m: map[string]creds.Credential{}}, path); err == nil {
		t.Fatal("a corrupt session file must fail startup")
	}
}

func TestTableDropsExpiredEntriesOnLoad(t *testing.T) {
	path := filepath.Join(t.TempDir(), "web-sessions.json")
	data, _ := json.Marshal(sessionFile{Version: sessionFileVersion, Sessions: []persistedEntry{
		{Tool: "webapp", Owner: "old", SessionID: "x", ExpiresAt: time.Now().Add(-time.Minute)},
	}})
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	table, err := NewTable(NewSigner(""), &fakeSource{m: map[string]creds.Credential{}}, path)
	if err != nil {
		t.Fatal(err)
	}
	if table.IsBusy("webapp") {
		t.Fatal("an expired entry must be dropped on load")
	}
}

func TestTableRejectedPasswordIsNotRetriedUntilItChanges(t *testing.T) {
	f := newTableFixture(t, nil)
	f.reject.Store(true)
	for i := 0; i < 3; i++ {
		if _, err := f.signIn("run-1"); err == nil || err.Code != CodeCredentialRejected {
			t.Fatalf("got %v, want credential_rejected", err)
		}
	}
	if f.logins.Load() != 1 {
		t.Fatalf("a refused password must be posted once, got %d", f.logins.Load())
	}
	f.reject.Store(false)
	// Any change to the stored credential lifts the guard (here the recipe; in practice
	// usually the password, which this fixture's application would refuse).
	f.source.set("webapp", tokenCred(func(r *creds.FormRecipe) { r.MaxSession = "30m" }))
	if _, err := f.signIn("run-1"); err != nil {
		t.Fatalf("a changed credential must be tried: %v", err)
	}
}

func TestTableExpirySignsOut(t *testing.T) {
	f := newTableFixture(t, nil)
	res, err := f.table.SignIn(context.Background(), "webapp", appHost, "run-1", 200*time.Millisecond, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if res.ExpiresAt.Sub(time.Now()) > time.Second {
		t.Fatal("max_seconds must bound the session")
	}
	deadline := time.Now().Add(5 * time.Second)
	for f.table.IsBusy("webapp") && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if f.table.IsBusy("webapp") || f.signOuts.Load() != 1 {
		t.Fatalf("expiry must sign out and drop the entry (sign-outs: %d)", f.signOuts.Load())
	}
}

func TestTableReloadSignsOutChangedTools(t *testing.T) {
	f := newTableFixture(t, nil)
	if _, err := f.signIn("run-1"); err != nil {
		t.Fatal(err)
	}
	f.table.Reload()
	if !f.table.IsBusy("webapp") {
		t.Fatal("an unchanged tool keeps its session")
	}
	changed := tokenCred(func(r *creds.FormRecipe) { r.MaxSession = "30m" })
	f.source.set("webapp", changed)
	f.table.Reload()
	f.table.work.Wait()
	if f.table.IsBusy("webapp") || f.signOuts.Load() != 1 {
		t.Fatal("a changed recipe must sign out the session")
	}
}

func TestTableTestSignsInAndOut(t *testing.T) {
	f := newTableFixture(t, nil)
	lifetime, err := f.table.Test(context.Background(), "webapp", time.Now().Add(10*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if lifetime < 50*time.Minute {
		t.Fatalf("the JWT lifetime must be reported, got %v", lifetime)
	}
	if f.logins.Load() != 1 || f.signOuts.Load() != 1 || f.table.IsBusy("webapp") {
		t.Fatal("a test must sign in once and sign out")
	}
}

func TestTableUnknownToolIsNotConfigured(t *testing.T) {
	f := newTableFixture(t, nil)
	_, err := f.table.SignIn(context.Background(), "other", appHost, "run-1", time.Hour, time.Time{})
	if err == nil || err.Code != CodeToolNotConfigured {
		t.Fatalf("got %v, want tool_not_configured", err)
	}
}

func TestValidID(t *testing.T) {
	for s, want := range map[string]bool{
		"run-1.cmd_2":            true,
		"":                       false,
		TestOwner:                false,
		"a b":                    false,
		strings.Repeat("a", 200): true,
		strings.Repeat("a", 201): false,
	} {
		if ValidID(s) != want {
			t.Errorf("ValidID(%q) = %v, want %v", s, !want, want)
		}
	}
}

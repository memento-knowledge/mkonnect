package websignin

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/memento-knowledge/mkonnect/internal/creds"
)

// idleRecorder records the tools the idle hook was called for.
type idleRecorder struct {
	mu    sync.Mutex
	tools []string
}

func (r *idleRecorder) hook(tool string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.tools = append(r.tools, tool)
}

func (r *idleRecorder) calls() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.tools...)
}

func waitForIdle(t *testing.T, r *idleRecorder, want int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for len(r.calls()) < want && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := r.calls(); len(got) != want {
		t.Fatalf("idle hook calls = %v, want %d", got, want)
	}
}

func TestTableHasLiveSessionFollowsSignInAndSignOut(t *testing.T) {
	f := newTableFixture(t, nil)
	rec := &idleRecorder{}
	f.table.SetIdleHook(rec.hook)
	if f.table.HasLiveSession("webapp") {
		t.Fatal("no session yet")
	}
	res, err := f.signIn("run-1")
	if err != nil {
		t.Fatal(err)
	}
	if !f.table.HasLiveSession("webapp") {
		t.Fatal("a signed-in tool has a live session")
	}
	if err := f.table.SignOut("webapp", res.SessionID, ""); err != nil {
		t.Fatal(err)
	}
	if f.table.HasLiveSession("webapp") {
		t.Fatal("a signed-out tool has no live session")
	}
	if got := rec.calls(); len(got) != 1 || got[0] != "webapp" {
		t.Fatalf("sign-out of the last session must call the idle hook once, got %v", got)
	}
}

func TestTableIdleHookWaitsForTheLastSession(t *testing.T) {
	f := newTableFixture(t, func(r *creds.FormRecipe) {
		single := false
		r.SingleSession = &single
	})
	rec := &idleRecorder{}
	f.table.SetIdleHook(rec.hook)
	first, err := f.signIn("run-1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.signIn("run-2"); err != nil {
		t.Fatal(err)
	}
	if err := f.table.SignOut("webapp", first.SessionID, ""); err != nil {
		t.Fatal(err)
	}
	if len(rec.calls()) != 0 || !f.table.HasLiveSession("webapp") {
		t.Fatal("another live session keeps the tool live")
	}
	if err := f.table.SignOut("webapp", "", "run-2"); err != nil {
		t.Fatal(err)
	}
	waitForIdle(t, rec, 1)
}

func TestTableExpiryCallsTheIdleHook(t *testing.T) {
	f := newTableFixture(t, nil)
	rec := &idleRecorder{}
	f.table.SetIdleHook(rec.hook)
	if _, err := f.table.SignIn(context.Background(), "webapp", appHost, "run-1", 200*time.Millisecond, time.Time{}); err != nil {
		t.Fatal(err)
	}
	waitForIdle(t, rec, 1)
	if f.table.HasLiveSession("webapp") {
		t.Fatal("an expired session is not live")
	}
}

func TestTableReloadCallsTheIdleHook(t *testing.T) {
	f := newTableFixture(t, nil)
	rec := &idleRecorder{}
	f.table.SetIdleHook(rec.hook)
	if _, err := f.signIn("run-1"); err != nil {
		t.Fatal(err)
	}
	f.source.set("webapp", tokenCred(func(r *creds.FormRecipe) { r.MaxSession = "30m" }))
	f.table.Reload()
	waitForIdle(t, rec, 1)
}

func TestTableTestSessionIsNotLive(t *testing.T) {
	f := newTableFixture(t, nil)
	if _, err := f.table.SignIn(context.Background(), "webapp", appHost, TestOwner, time.Minute, time.Time{}); err != nil {
		t.Fatal(err)
	}
	if f.table.HasLiveSession("webapp") {
		t.Fatal("the session a test_connection makes must not open browser reach")
	}
}

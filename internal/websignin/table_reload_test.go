package websignin

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/memento-knowledge/mkonnect/internal/creds"
)

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for end := time.Now().Add(3 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if cond() {
			return
		}
	}
	t.Fatalf("timed out: %s", what)
}

// Reload with a failing sign-out: the entry is kept as lost and freed at its expiry.
func TestReloadFailedSignOutIsKeptThenRetriedAtExpiry(t *testing.T) {
	f := newTableFixture(t, nil)
	res, err := f.table.SignIn(context.Background(), "webapp", appHost, "run-1", 600*time.Millisecond, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	f.failSignOut.Store(true)
	f.source.set("webapp", tokenCred(func(r *creds.FormRecipe) { r.MaxSession = "30m" }))
	f.table.Reload()
	waitFor(t, "lost", func() bool {
		serr := f.table.SignOut("webapp", res.SessionID, "")
		return serr != nil && serr.Code == CodeSessionLost
	})
	_, busy := f.signIn("run-2")
	if busy == nil || busy.Code != CodeAccountBusy {
		t.Fatalf("got %v", busy)
	}
	data, _ := os.ReadFile(f.path)
	if !strings.Contains(string(data), "run-1") {
		t.Fatalf("record must stay: %s", data)
	}
	f.failSignOut.Store(false)
	waitFor(t, "freed at expiry", func() bool { return !f.table.IsBusy("webapp") })
	if f.signOuts.Load() != 1 {
		t.Fatalf("the kept session must be signed out once more at its expiry, got %d", f.signOuts.Load())
	}
	if _, err := f.signIn("run-2"); err != nil {
		t.Fatalf("after expiry: %v", err)
	}
}

// SignOut fails while the credential changed: lost, not handed out, freed at expiry.
func TestFailedSignOutAfterACredentialChangeIsLost(t *testing.T) {
	f := newTableFixture(t, nil)
	res, err := f.table.SignIn(context.Background(), "webapp", appHost, "run-1", 600*time.Millisecond, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	f.failSignOut.Store(true)
	f.source.set("webapp", tokenCred(func(r *creds.FormRecipe) { r.MaxSession = "30m" }))
	if serr := f.table.SignOut("webapp", res.SessionID, ""); serr == nil || serr.Code != CodeUpstreamError {
		t.Fatalf("got %v", serr)
	}
	_, again := f.signIn("run-1")
	if again == nil || again.Code != CodeSessionLost {
		t.Fatalf("got %v, want session_lost", again)
	}
	f.table.Reload()
	waitFor(t, "freed at expiry", func() bool { return !f.table.IsBusy("webapp") })
}

// Expiry racing a reload's failing sign-out.
func TestExpiryRacingAReloadSignOut(t *testing.T) {
	for i := 0; i < 20; i++ {
		f := newTableFixture(t, nil)
		if _, err := f.table.SignIn(context.Background(), "webapp", appHost, "run-1", time.Duration(20+i*3)*time.Millisecond, time.Time{}); err != nil {
			t.Fatal(err)
		}
		f.failSignOut.Store(i%2 == 0)
		f.source.set("webapp", tokenCred(func(r *creds.FormRecipe) { r.MaxSession = "30m" }))
		time.Sleep(time.Duration(i) * 3 * time.Millisecond)
		f.table.Reload()
		waitFor(t, "freed", func() bool { return !f.table.IsBusy("webapp") })
		data, _ := os.ReadFile(f.path)
		if !strings.Contains(string(data), `"sessions": []`) {
			t.Fatalf("file: %s", data)
		}
	}
}

// A change to the extra stored values alone ends the live session, and a session handed
// out again keeps its sign-in time.
func TestReloadEndsASessionWhenOnlyTheStoredValuesChange(t *testing.T) {
	f := newTableFixture(t, nil)
	first, err := f.table.SignIn(context.Background(), "webapp", appHost, "run-1", time.Minute, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	again, err := f.table.SignIn(context.Background(), "webapp", appHost, "run-1", time.Minute, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if again.SessionID != first.SessionID || !again.Session.SignedInAt.Equal(first.Session.SignedInAt) {
		t.Fatal("the same owner gets the same session, with the same sign-in time")
	}
	f.source.set("webapp", tokenCred(func(r *creds.FormRecipe) {
		r.TokenStorageExtra = []creds.StoredValue{{Storage: "local", Key: "app.client", Value: "client-2"}}
	}))
	f.table.Reload()
	waitFor(t, "signed out", func() bool { return f.signOuts.Load() == 1 && !f.table.IsBusy("webapp") })
}

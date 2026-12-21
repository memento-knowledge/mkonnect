package websignin

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/memento-knowledge/mkonnect/internal/creds"
)

func TestTestConnectionReportsAFailedSignOutAndHoldsTheAccountBriefly(t *testing.T) {
	f := newTableFixture(t, nil)
	f.failSignOut.Store(true)
	if _, err := f.table.Test(context.Background(), "webapp", time.Now().Add(15*time.Second)); err == nil || err.Code != CodeUpstreamError {
		t.Fatalf("got %v, want upstream_error", err)
	}
	_, serr := f.signIn("run-1")
	if serr == nil || serr.Code != CodeAccountBusy || time.Until(serr.ExpiresAt) > testSessionBound {
		t.Fatalf("the test session must hold the account for at most %v, got %v", testSessionBound, serr)
	}
}

func TestAFailedSignOutAtShutdownKeepsTheRecord(t *testing.T) {
	f := newTableFixture(t, nil)
	if _, err := f.signIn("run-1"); err != nil {
		t.Fatal(err)
	}
	f.failSignOut.Store(true)
	f.table.Shutdown(5 * time.Second)
	t2, err := NewTable(f.h.signer, f.source, f.path)
	if err != nil {
		t.Fatal(err)
	}
	defer t2.Shutdown(time.Second)
	f.failSignOut.Store(false)
	if _, serr := t2.SignIn(context.Background(), "webapp", appHost, "run-2", time.Hour, time.Time{}); serr == nil || serr.Code != CodeAccountBusy {
		t.Fatalf("after a restart another owner must wait, got %v", serr)
	}
}

func TestAReusedSessionEndsAtTheTimeItReports(t *testing.T) {
	f := newTableFixture(t, nil)
	if _, err := f.signIn("run-1"); err != nil {
		t.Fatal(err)
	}
	again, err := f.table.SignIn(context.Background(), "webapp", appHost, "run-1", time.Minute, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	_, busy := f.signIn("run-2")
	if busy == nil || busy.Code != CodeAccountBusy || !busy.ExpiresAt.Equal(again.ExpiresAt) {
		t.Fatalf("other owners must see the reported expiry %v, got %v", again.ExpiresAt, busy)
	}
}

func TestTableConcurrentUseStress(t *testing.T) {
	f := newTableFixture(t, func(r *creds.FormRecipe) { off := false; r.SingleSession = &off })
	var wg sync.WaitGroup
	for i := 0; i < 40; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			owner := fmt.Sprintf("run-%d", i%6)
			res, err := f.table.SignIn(context.Background(), "webapp", appHost, owner, time.Duration(1+i%3)*50*time.Millisecond, time.Time{})
			if err == nil && i%2 == 0 {
				_ = f.table.SignOut("webapp", res.SessionID, "")
			}
			if i%7 == 0 {
				f.table.Reload()
			}
		}(i)
	}
	go func() {
		for range f.loginStarted {
		}
	}()
	time.Sleep(60 * time.Millisecond)
	f.table.Shutdown(5 * time.Second)
	wg.Wait()
	if f.logins.Load() != f.signOuts.Load() || f.table.IsBusy("webapp") {
		t.Fatalf("every session must be signed out: logins=%d signOuts=%d", f.logins.Load(), f.signOuts.Load())
	}
	if data, _ := os.ReadFile(f.path); !strings.Contains(string(data), `"sessions": []`) {
		t.Fatalf("the session file must be empty, got %s", data)
	}
}

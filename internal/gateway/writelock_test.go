package gateway

import (
	"testing"
	"time"
)

func TestWriteLockLetsAHighWriterGoFirst(t *testing.T) {
	l := newWriteLock()
	l.lockLow()
	order := make(chan string, 2)
	lowStarted := make(chan struct{})
	go func() {
		close(lowStarted)
		l.lockLow()
		order <- "low"
		l.unlock()
	}()
	<-lowStarted
	time.Sleep(20 * time.Millisecond) // the low writer is now waiting
	go func() {
		l.lockHigh()
		order <- "high"
		l.unlock()
	}()
	deadline := time.Now().Add(time.Second)
	for {
		l.mu.Lock()
		waiting := l.highWaiting
		l.mu.Unlock()
		if waiting > 0 || time.Now().After(deadline) {
			break
		}
		time.Sleep(time.Millisecond)
	}
	l.unlock()
	if first := <-order; first != "high" {
		t.Fatalf("a waiting JSON write must go before a waiting binary frame, got %q first", first)
	}
	if second := <-order; second != "low" {
		t.Fatalf("the binary frame must still be written, got %q", second)
	}
}

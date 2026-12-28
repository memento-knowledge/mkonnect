package gateway

import "sync"

// writeLock serialises writes to the connection, which coder/websocket does not allow
// concurrently. A JSON message (control, health, replies) takes it ahead of any waiting
// binary stream frame, so bulk stream data cannot delay the heartbeat or a sign-in reply
// behind a queue of frames. Binary frames are bounded (64 KiB each), so a control write
// waits for at most the frame being written.
type writeLock struct {
	mu          sync.Mutex
	cond        *sync.Cond
	held        bool
	highWaiting int
}

func newWriteLock() *writeLock {
	l := &writeLock{}
	l.cond = sync.NewCond(&l.mu)
	return l
}

// lockHigh takes the lock ahead of every waiting lockLow.
func (l *writeLock) lockHigh() {
	l.mu.Lock()
	l.highWaiting++
	for l.held {
		l.cond.Wait()
	}
	l.highWaiting--
	l.held = true
	l.mu.Unlock()
}

// lockLow takes the lock once it is free and no lockHigh is waiting.
func (l *writeLock) lockLow() {
	l.mu.Lock()
	for l.held || l.highWaiting > 0 {
		l.cond.Wait()
	}
	l.held = true
	l.mu.Unlock()
}

func (l *writeLock) unlock() {
	l.mu.Lock()
	l.held = false
	l.cond.Broadcast()
	l.mu.Unlock()
}

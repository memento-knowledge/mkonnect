package gateway

import "time"

// SetHeartbeatIntervalForTest overrides the heartbeat interval for external tests (package
// gateway_test) that need to observe a heartbeat without waiting the real 30s. Call the
// returned restore func (e.g. via defer) to put the original interval back.
func SetHeartbeatIntervalForTest(d time.Duration) (restore func()) {
	old := heartbeatInterval
	heartbeatInterval = d
	return func() { heartbeatInterval = old }
}

// SetDialTimeoutForTest overrides the per-attempt dial timeout for external tests (package
// gateway_test) that need to observe a stuck dial timing out without waiting the real 30s.
// Call the returned restore func (e.g. via defer) to put the original timeout back.
func SetDialTimeoutForTest(d time.Duration) (restore func()) {
	old := dialTimeout
	dialTimeout = d
	return func() { dialTimeout = old }
}

// SetSaveRetryIntervalForTest overrides how often a connected client tries to save a key that the
// gateway accepted and that could not be saved. Call the returned restore func to put it back.
func SetSaveRetryIntervalForTest(d time.Duration) (restore func()) {
	old := saveRetryInterval
	saveRetryInterval = d
	return func() { saveRetryInterval = old }
}

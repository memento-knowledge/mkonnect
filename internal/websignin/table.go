package websignin

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"reflect"
	"slices"
	"sync"
	"time"

	"github.com/memento-knowledge/mkonnect/internal/creds"
)

const (
	// maxSessionsPerTool bounds the sessions of one tool when single-session is off.
	maxSessionsPerTool = 8
	// maxIDLength bounds a tool name or an owner.
	maxIDLength = 200
	// TestOwner is the owner of the sign-in a test_connection makes. Its ':' is outside
	// the owner character set, so no platform owner can collide with it.
	TestOwner = "mkonnect:test-connection"
	// sessionFileVersion is the version of the persisted session file.
	sessionFileVersion = 1
	// testSessionBound bounds the session test_connection makes.
	testSessionBound = time.Minute
	// replyByMargin is kept free before reply_by so the reply can still reach the
	// platform before it stops waiting.
	replyByMargin = time.Second
)

// CredentialSource gives the current credential of a tool. *creds.Store satisfies it.
type CredentialSource interface {
	Get(name string) (creds.Credential, bool)
	List() map[string]creds.Credential
}

// entryState is where an entry is in its life.
type entryState int

const (
	stateSigningIn  entryState = iota // reserved; the sign-in is running
	stateLive                         // signed in; the session values are held
	stateSigningOut                   // a sign-out is running
	stateLost                         // loaded after a restart: owner and expiry only
)

type entryKey struct{ tool, owner string }

// entry is one session. sess and cred are set only while live or signing out; a lost
// entry, loaded from the file, has neither.
type entry struct {
	tool      string
	owner     string
	sessionID string
	expiresAt time.Time
	state     entryState
	sess      *Session
	cred      creds.Credential // the credential the session was made with
	timer     *time.Timer
}

// SignInResult is a successful web_sign_in.
type SignInResult struct {
	SessionID string
	ExpiresAt time.Time
	Session   *Session
	// Recipe is the recipe the session was made with (where the page keeps a token).
	Recipe creds.FormRecipe
}

// Table holds the sessions of every sign-in-only tool of this connector. It is
// process-scoped: a reconnect to the gateway does not end a session. Session values
// stay in memory; only tool, owner, session id and expiry are written to the file, so
// that after a restart other owners are still refused until those sessions expire.
type Table struct {
	signer *Signer
	creds  CredentialSource
	path   string
	now    func() time.Time

	mu       sync.Mutex
	entries  map[entryKey]*entry
	rejected map[string]creds.Credential // tool -> the credential the application refused
	// work counts sign-ins and every sign-out run off the caller's goroutine (expiry,
	// reload). Add is called only under mu while closing is false, so Shutdown's Wait,
	// which follows setting closing under mu, never races an Add.
	work    sync.WaitGroup
	closing bool
	// idleHook, when set, is called (without mu held) after a tool's last live session
	// stops being live, so what depends on a live session can end.
	idleHook func(tool string)
}

// persistedEntry is one line of the session file: never a session value.
type persistedEntry struct {
	Tool      string    `json:"tool"`
	Owner     string    `json:"owner"`
	SessionID string    `json:"session_id"`
	ExpiresAt time.Time `json:"expires_at"`
}

type sessionFile struct {
	Version  int              `json:"version"`
	Sessions []persistedEntry `json:"sessions"`
}

// NewTable loads the session file at path (a missing file is an empty table) and
// returns the table. A file that cannot be read or parsed is an error: starting without
// it could hand a single-session account to a second owner.
func NewTable(signer *Signer, source CredentialSource, path string) (*Table, error) {
	t := &Table{
		signer:   signer,
		creds:    source,
		path:     path,
		now:      time.Now,
		entries:  map[entryKey]*entry{},
		rejected: map[string]creds.Credential{},
	}
	if err := t.load(); err != nil {
		return nil, err
	}
	return t, nil
}

func (t *Table) load() error {
	data, err := os.ReadFile(t.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read web session file: %w", err)
	}
	var f sessionFile
	if err := json.Unmarshal(data, &f); err != nil || f.Version != sessionFileVersion {
		return errors.New("web session file is corrupt or of an unknown version; remove it only after the sessions it lists have expired")
	}
	now := t.now()
	for _, p := range f.Sessions {
		if !p.ExpiresAt.After(now) {
			continue
		}
		e := &entry{tool: p.Tool, owner: p.Owner, sessionID: p.SessionID, expiresAt: p.ExpiresAt, state: stateLost}
		t.entries[entryKey{p.Tool, p.Owner}] = e
		t.armTimer(e)
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.persistLocked()
}

// persistLocked writes the table's metadata. The caller holds t.mu.
func (t *Table) persistLocked() error {
	f := sessionFile{Version: sessionFileVersion, Sessions: []persistedEntry{}}
	for _, e := range t.entries {
		f.Sessions = append(f.Sessions, persistedEntry{Tool: e.tool, Owner: e.owner, SessionID: e.sessionID, ExpiresAt: e.expiresAt.UTC()})
	}
	data, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return err
	}
	return creds.WriteFileAtomic(t.path, ".web-sessions-*.tmp", data)
}

// ValidID reports whether s may be a tool name or an owner: 1 to 200 characters from
// [A-Za-z0-9._-].
func ValidID(s string) bool {
	if s == "" || len(s) > maxIDLength {
		return false
	}
	for _, r := range s {
		if !(r == '.' || r == '_' || r == '-' || (r >= '0' && r <= '9') || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z')) {
			return false
		}
	}
	return true
}

func newSessionID() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// SignIn returns owner's session on tool, signing in if it has none. host is the page
// host the caller expects, maxSession its bound on the session, deadline when it stops
// waiting.
func (t *Table) SignIn(ctx context.Context, tool, host, owner string, maxSession time.Duration, deadline time.Time) (*SignInResult, *Error) {
	cred, ok := t.creds.Get(tool)
	if !ok || !cred.IsSignInOnly() || cred.Form == nil {
		return nil, codeErr(CodeToolNotConfigured)
	}
	origins, oerr := originsFor(cred)
	if oerr != nil {
		return nil, codeErr(CodeToolNotConfigured)
	}
	if !origins.sameHostName(host) {
		return nil, codeErr(CodeHostMismatch)
	}
	res, e, err := t.reserve(tool, owner, cred, maxSession)
	if res != nil || err != nil {
		return res, err
	}
	defer t.work.Done()
	if !deadline.IsZero() {
		deadline = deadline.Add(-replyByMargin)
	}
	sess, serr := t.signer.SignIn(ctx, cred, host, maxSession, deadline)
	if serr == nil && !deadline.IsZero() && t.now().After(deadline) {
		// Too late for the caller, who has stopped waiting: end it now.
		t.signOutDetached(cred, sess)
		sess, serr = nil, codeErr(CodeSignInTimeout)
	}
	if serr != nil {
		t.release(e, cred, serr)
		return nil, serr
	}
	return t.commit(e, cred, sess)
}

// reserve answers from the table or reserves an entry for a new sign-in. It returns a
// result or an error when no sign-in is needed, otherwise the reserved entry.
func (t *Table) reserve(tool, owner string, cred creds.Credential, maxSession time.Duration) (*SignInResult, *entry, *Error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closing {
		return nil, nil, codeErr(CodeConnectorBusy)
	}
	if refused, ok := t.rejected[tool]; ok {
		if reflect.DeepEqual(refused, cred) {
			// The account's password was refused: posting it again risks locking the
			// account. Wait for the credential to change.
			return nil, nil, codeErr(CodeCredentialRejected)
		}
		delete(t.rejected, tool)
	}
	if e, ok := t.entries[entryKey{tool, owner}]; ok {
		return t.existingLocked(e, maxSession)
	}
	if err := t.capacityLocked(tool, cred); err != nil {
		return nil, nil, err
	}
	id, err := newSessionID()
	if err != nil {
		return nil, nil, codeErr(CodeUpstreamError)
	}
	limit := cred.Form.MaxSessionDuration()
	if maxSession > 0 && maxSession < limit {
		limit = maxSession
	}
	e := &entry{tool: tool, owner: owner, sessionID: id, expiresAt: t.now().Add(limit), state: stateSigningIn}
	t.entries[entryKey{tool, owner}] = e
	if err := t.persistLocked(); err != nil {
		// Without the record, a restart could hand the account to a second owner.
		delete(t.entries, entryKey{tool, owner})
		slog.Error("web sign-in refused: session file not written", "tool", tool, "err", err)
		return nil, nil, codeErr(CodeUpstreamError)
	}
	t.work.Add(1)
	return nil, e, nil
}

// existingLocked answers a sign-in from an owner that already has an entry. A live
// session is returned with the earlier of its own expiry and this request's bound.
func (t *Table) existingLocked(e *entry, maxSession time.Duration) (*SignInResult, *entry, *Error) {
	switch e.state {
	case stateLive:
		if bound := t.now().Add(maxSession); maxSession > 0 && bound.Before(e.expiresAt) {
			// The connector ends the session at the time it reports.
			e.expiresAt = bound
			t.armTimer(e)
			if err := t.persistLocked(); err != nil {
				slog.Warn("web session file not updated", "tool", e.tool, "err", err)
			}
		}
		return &SignInResult{SessionID: e.sessionID, ExpiresAt: e.expiresAt, Session: e.sess, Recipe: *e.cred.Form}, nil, nil
	case stateLost:
		return nil, nil, &Error{Code: CodeSessionLost, ExpiresAt: e.expiresAt}
	default:
		return nil, nil, &Error{Code: CodeAccountBusy}
	}
}

// capacityLocked refuses a new session that the tool's single-session rule or session
// cap does not allow.
func (t *Table) capacityLocked(tool string, cred creds.Credential) *Error {
	count := 0
	for _, e := range t.entries {
		if e.tool != tool {
			continue
		}
		if cred.Form.IsSingleSession() {
			busy := &Error{Code: CodeAccountBusy}
			if e.state == stateLive || e.state == stateLost {
				busy.ExpiresAt = e.expiresAt
			}
			return busy
		}
		count++
	}
	if count >= maxSessionsPerTool {
		return &Error{Code: CodeAccountBusy}
	}
	return nil
}

// release drops a reservation whose sign-in failed.
func (t *Table) release(e *entry, cred creds.Credential, err *Error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if cur := t.entries[entryKey{e.tool, e.owner}]; cur == e {
		delete(t.entries, entryKey{e.tool, e.owner})
	}
	if err.Code == CodeCredentialRejected {
		t.rejected[e.tool] = cred
	}
	if perr := t.persistLocked(); perr != nil {
		slog.Warn("web session file not updated", "tool", e.tool, "err", perr)
	}
}

// commit makes a reserved entry live, unless shutdown began or the tool's credential
// changed during the sign-in: then the new session is signed out at once.
func (t *Table) commit(e *entry, cred creds.Credential, sess *Session) (*SignInResult, *Error) {
	t.mu.Lock()
	current, ok := t.creds.Get(e.tool)
	if t.closing || !ok || !reflect.DeepEqual(current, cred) {
		t.mu.Unlock()
		t.signOutDetached(cred, sess)
		t.release(e, cred, codeErr(CodeUpstreamError))
		return nil, codeErr(CodeUpstreamError)
	}
	defer t.mu.Unlock()
	e.state = stateLive
	e.sess = sess
	e.cred = cred
	e.expiresAt = sess.ExpiresAt
	t.armTimer(e)
	if err := t.persistLocked(); err != nil {
		slog.Warn("web session file not updated", "tool", e.tool, "err", err)
	}
	slog.Info("web sign-in", "tool", e.tool, "owner", e.owner, "session_id", e.sessionID, "expires_at", e.expiresAt.UTC().Format(time.RFC3339))
	return &SignInResult{SessionID: e.sessionID, ExpiresAt: e.expiresAt, Session: sess, Recipe: *cred.Form}, nil
}

// armTimer ends e at its expiry. The caller holds t.mu, or owns e exclusively.
func (t *Table) armTimer(e *entry) {
	if e.timer != nil {
		e.timer.Stop()
	}
	id := e.sessionID
	e.timer = time.AfterFunc(time.Until(e.expiresAt), func() { t.expire(e.tool, e.owner, id) })
}

// expire ends the entry at its expiry, if it is still the same session.
func (t *Table) expire(tool, owner, sessionID string) {
	t.mu.Lock()
	e, ok := t.entries[entryKey{tool, owner}]
	if t.closing || !ok || e.sessionID != sessionID || e.state == stateSigningIn || e.state == stateSigningOut {
		t.mu.Unlock()
		return
	}
	// A lost entry kept after a failed sign-out still holds its session and gets one
	// more try; one loaded from the file after a restart has no values to sign out with.
	holdsSession := e.sess != nil
	e.state = stateSigningOut
	t.work.Add(1)
	idle := !t.liveLocked(tool)
	t.mu.Unlock()
	defer t.work.Done()
	t.fireIdle(tool, idle)
	signedOut := false
	if holdsSession {
		signedOut = t.remoteSignOut(e.cred, e.sess) == nil
	}
	t.drop(e, signedOut)
}

// SignOut ends a session by session id or, when sessionID is empty, by owner. A session
// the table does not know is already ended: that is success.
func (t *Table) SignOut(tool, sessionID, owner string) *Error {
	t.mu.Lock()
	e := t.findLocked(tool, sessionID, owner)
	if e == nil {
		t.mu.Unlock()
		return nil
	}
	switch e.state {
	case stateLost:
		t.mu.Unlock()
		return &Error{Code: CodeSessionLost, ExpiresAt: e.expiresAt}
	case stateSigningIn, stateSigningOut:
		t.mu.Unlock()
		return codeErr(CodeAccountBusy)
	}
	e.state = stateSigningOut
	e.timer.Stop()
	idle := !t.liveLocked(tool)
	t.mu.Unlock()
	t.fireIdle(tool, idle)

	if err := t.remoteSignOut(e.cred, e.sess); err != nil {
		// Keep the entry: its expiry timer tries once more, then drops it. If the tool's
		// credential changed meanwhile (a reload skipped this entry while it was signing
		// out), it is no longer handed out: it is lost and ends at its expiry.
		t.mu.Lock()
		e.state = stateLive
		if current, ok := t.creds.Get(e.tool); !ok || !reflect.DeepEqual(current, e.cred) {
			e.state = stateLost
		}
		t.armTimer(e)
		t.mu.Unlock()
		return codeErr(CodeUpstreamError)
	}
	t.drop(e, true)
	return nil
}

func (t *Table) findLocked(tool, sessionID, owner string) *entry {
	if sessionID == "" {
		return t.entries[entryKey{tool, owner}]
	}
	for _, e := range t.entries {
		if e.tool == tool && e.sessionID == sessionID {
			return e
		}
	}
	return nil
}

// drop removes e and records the change. signedOut says whether the application's
// session was ended, for the log.
func (t *Table) drop(e *entry, signedOut bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if cur := t.entries[entryKey{e.tool, e.owner}]; cur == e {
		delete(t.entries, entryKey{e.tool, e.owner})
	}
	if e.timer != nil {
		e.timer.Stop()
	}
	if err := t.persistLocked(); err != nil {
		slog.Warn("web session file not updated", "tool", e.tool, "err", err)
	}
	slog.Info("web session ended", "tool", e.tool, "owner", e.owner, "session_id", e.sessionID, "signed_out", signedOut)
}

// remoteSignOut signs out with the credential the session was made with, under a fresh
// bounded context: the caller's may already be done.
func (t *Table) remoteSignOut(cred creds.Credential, sess *Session) *Error {
	err := t.signer.SignOut(context.Background(), cred, sess)
	if err != nil {
		slog.Warn("web sign-out failed", "code", err.Code)
	}
	return err
}

// signOutDetached signs out a session that was never handed out.
func (t *Table) signOutDetached(cred creds.Credential, sess *Session) {
	_ = t.remoteSignOut(cred, sess)
}

// Reload signs out every live session whose tool was removed or whose credential or
// recipe changed (a SIGHUP after a configuration change), with the credential the
// session was made with.
func (t *Table) Reload() {
	current := t.creds.List()
	t.mu.Lock()
	// A reload is the operator's signal that the account may work again (for example
	// re-enabled with the same password): try the password once more.
	clear(t.rejected)
	if t.closing {
		t.mu.Unlock()
		return
	}
	var stale []*entry
	for _, e := range t.entries {
		if e.state != stateLive {
			continue
		}
		if cur, ok := current[e.tool]; ok && reflect.DeepEqual(cur, e.cred) {
			continue
		}
		e.state = stateSigningOut
		e.timer.Stop()
		stale = append(stale, e)
		t.work.Add(1)
	}
	var idleTools []string
	for _, e := range stale {
		if !t.liveLocked(e.tool) && !slices.Contains(idleTools, e.tool) {
			idleTools = append(idleTools, e.tool)
		}
	}
	t.mu.Unlock()
	for _, tool := range idleTools {
		t.fireIdle(tool, true)
	}
	for _, e := range stale {
		go func(e *entry) {
			defer t.work.Done()
			t.endOrKeep(e)
		}(e)
	}
}

// endOrKeep signs e out and drops it. If the sign-out fails the entry stays recorded as
// lost until its expiry, so the account is not handed to another owner (now or after a
// restart) while the application may still hold the session.
func (t *Table) endOrKeep(e *entry) {
	if t.remoteSignOut(e.cred, e.sess) == nil {
		t.drop(e, true)
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if cur := t.entries[entryKey{e.tool, e.owner}]; cur != e {
		return
	}
	e.state = stateLost
	if !t.closing {
		t.armTimer(e)
	}
	slog.Warn("web session kept until its expiry: sign-out failed", "tool", e.tool, "owner", e.owner, "session_id", e.sessionID)
}

// Shutdown signs out every live session, in parallel, within timeout. Lost entries stay
// in the file so that the next start still refuses other owners.
func (t *Table) Shutdown(timeout time.Duration) {
	t.mu.Lock()
	t.closing = true
	var live []*entry
	for _, e := range t.entries {
		if e.timer != nil {
			e.timer.Stop()
		}
		if e.state == stateLive {
			e.state = stateSigningOut
			live = append(live, e)
		}
	}
	t.mu.Unlock()
	done := make(chan struct{})
	go func() {
		var wg sync.WaitGroup
		for _, e := range live {
			wg.Add(1)
			go func(e *entry) {
				defer wg.Done()
				t.endOrKeep(e)
			}(e)
		}
		wg.Wait()
		t.work.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(timeout):
		slog.Warn("web sign-out at shutdown did not finish in time")
	}
}

// SetIdleHook sets the function called after a tool's last live session stops being live
// (signed out, expired, or ended by a reload). It must not block or call back into the
// table. Set it before the table serves sign-ins.
func (t *Table) SetIdleHook(fn func(tool string)) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.idleHook = fn
}

// HasLiveSession reports whether tool has a live session of a platform owner. The short
// session a test_connection makes does not count.
func (t *Table) HasLiveSession(tool string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.liveLocked(tool)
}

func (t *Table) liveLocked(tool string) bool {
	for _, e := range t.entries {
		if e.tool == tool && e.state == stateLive && e.owner != TestOwner {
			return true
		}
	}
	return false
}

// fireIdle calls the idle hook for tool when idle is set. The caller does not hold mu.
func (t *Table) fireIdle(tool string, idle bool) {
	if !idle {
		return
	}
	t.mu.Lock()
	hook := t.idleHook
	t.mu.Unlock()
	if hook != nil {
		hook(tool)
	}
}

// IsBusy reports whether tool has a session in any state; test_connection does not sign
// in while one exists.
func (t *Table) IsBusy(tool string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, e := range t.entries {
		if e.tool == tool {
			return true
		}
	}
	return false
}

// Test signs in and out once as TestOwner. It returns the token's lifetime when the
// session is a JWT, and any error code.
func (t *Table) Test(ctx context.Context, tool string, deadline time.Time) (time.Duration, *Error) {
	cred, ok := t.creds.Get(tool)
	if !ok || cred.Form == nil {
		return 0, codeErr(CodeToolNotConfigured)
	}
	host := ""
	if o, err := originsFor(cred); err == nil {
		host = o.page.host
	}
	// A short bound: if the sign-out fails (for example a wrong sign-out path), the
	// account is free again soon instead of after the tool's full session time.
	res, err := t.SignIn(ctx, tool, host, TestOwner, testSessionBound, deadline)
	if err != nil {
		return 0, err
	}
	lifetime := res.Session.TokenLifetime
	if serr := t.SignOut(tool, res.SessionID, ""); serr != nil {
		slog.Warn("test_connection sign-out failed", "tool", tool, "code", serr.Code)
		return lifetime, serr
	}
	return lifetime, nil
}

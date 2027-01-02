package gateway

// The HELLO handshake and the connector's own key: which keys a HELLO presents, and what the
// gateway's answer does to the key files.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/cloudflare/circl/sign/mldsa/mldsa65"
	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/memento-knowledge/mkonnect/internal/auth"
	"github.com/memento-knowledge/mkonnect/internal/proto"
	"github.com/memento-knowledge/mkonnect/internal/version"
)

// codeUnauthenticated is the handshake_error code of a gateway that does not accept the keys, or the
// registration token, that a HELLO presented.
const codeUnauthenticated = 4001

// loginMode is how a connector that holds both a current key and a candidate presents them.
//
// It starts with the full HELLO. When that is refused, the gateway may know only one of the two keys
// and have no use for the offer (an older gateway that already stores the candidate refuses the
// current key's signature), so the next connects try a plain login with each key, then the full
// HELLO again. A connector that only has a candidate, because its registration is not confirmed yet,
// takes turns in the same way, without the login it has no key for.
type loginMode int

const (
	loginOffer     loginMode = iota // the current key logs in and offers the candidate
	loginCurrent                    // plain login with the current key
	loginCandidate                  // plain login with the candidate
	loginModes                      // the number of modes
)

// keyPair is what a connect can present. At least one key is set.
type keyPair struct {
	current   *mldsa65.PrivateKey // the key the gateway knows; nil until registration is confirmed
	candidate *mldsa65.PrivateKey // the key to offer; nil when there is none
	// offer allows the candidate to be offered, which can make it the only key the gateway accepts.
	// Without it, the candidate is only tried in a plain login, which changes nothing at the gateway.
	offer bool
	// cannotRegister is why a connector with a registration token must not use it now.
	cannotRegister error
}

// mode returns the login mode to use when want is due: the files may have changed since it was chosen.
func (k keyPair) mode(want loginMode) loginMode {
	if k.candidate == nil {
		return loginOffer // a plain login with the current key
	}
	if want == loginOffer && !k.offer {
		want = loginCurrent
	}
	if want == loginCurrent && k.current == nil {
		want = loginCandidate
	}
	return want
}

// rejectedError is a handshake_error answer.
type rejectedError struct {
	code   int
	reason string
}

func (e *rejectedError) Error() string {
	return fmt.Sprintf("gateway rejected handshake (%d): %s", e.code, e.reason)
}

// loadKeys reads the key files, which another process on the same volume may have changed since the
// last connect, and makes the first candidate for a connector that has yet to register. A candidate
// that cannot be used never stops a connector that has a current key.
func (c *Client) loadKeys() (keyPair, error) {
	if c.unsaved != nil && !c.saveUnsaved() {
		current, _, _ := c.keyStore.Load()
		return keyPair{current: current, candidate: c.unsaved}, nil
	}
	for range 3 {
		keys, err := c.readKeys()
		if !errors.Is(err, auth.ErrKeyChanged) {
			return keys, err
		}
		// Another process registered in the meantime: use its key.
	}
	return keyPair{}, fmt.Errorf("load key: %w", auth.ErrKeyChanged)
}

// saveUnsaved tries again to save the key that install could not.
func (c *Client) saveUnsaved() bool {
	if err := c.keyStore.InstallKey(c.unsaved, c.replaces); err != nil {
		c.reportUnsaved(err)
		return false
	}
	slog.Info("this connector's key is saved now")
	c.unsaved, c.replaces, c.login = nil, nil, loginOffer
	return true
}

// reportUnsaved logs that the unsaved key could not be installed. Only a key that no file holds is at
// risk.
func (c *Client) reportUnsaved(err error) {
	if c.keyStore.Holds(c.unsaved) {
		slog.Warn("this connector's new key is on the volume, but it could not be installed as the current key; trying again", "err", err)
		return
	}
	slog.Error("this connector's key could not be saved, and only this process has it: a restart now would lose it; trying again", "err", err)
}

// saveRetryInterval is how often a connected client tries to save an unsaved key, so that a repaired
// volume gets it without a reconnect. It is a var so that export_test.go can shorten it.
var saveRetryInterval = 30 * time.Second

// keepSaving tries to save an unsaved key until that works or the returned function is called, which
// waits for a try in progress: the next Connect uses the same fields.
func (c *Client) keepSaving() (stop func()) {
	if c.unsaved == nil {
		return func() {}
	}
	ctx, cancel := context.WithCancel(context.Background())
	interval := saveRetryInterval
	var wg sync.WaitGroup
	wg.Go(func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if c.saveUnsaved() {
					return
				}
			}
		}
	})
	return func() {
		cancel()
		wg.Wait()
	}
}

func (c *Client) readKeys() (keyPair, error) {
	files, err := c.keyStore.LoadKeys()
	if err != nil {
		return keyPair{}, fmt.Errorf("load key: %w", err)
	}
	keys := keyPair{current: files.Current, candidate: files.Candidate}
	damaged := errors.Is(files.CandidateErr, auth.ErrDamagedCandidate)

	if keys.candidate != nil {
		err := c.keyStore.ReadyToOffer()
		keys.offer = err == nil
		if err != nil {
			slog.Warn("the new key is not offered to the gateway, because it could not be saved as the current key", "err", err)
			if keys.current == nil && c.cfg.RegistrationToken != "" {
				// The gateway may know the key already, and a plain login with it needs no writing.
				keys.cannotRegister = err
			}
		}
	}
	if keys.current != nil {
		if damaged {
			slog.Warn("replacing a damaged candidate key; connecting with the current key", "path", c.keyStore.CandidatePath(), "err", files.CandidateErr)
			c.makeCandidate(keys.current)
		} else if files.CandidateErr != nil {
			slog.Warn("cannot use the candidate key; connecting with the current key", "path", c.keyStore.CandidatePath(), "err", files.CandidateErr)
		}
		return keys, nil
	}

	if files.CandidateErr != nil && !damaged {
		return keyPair{}, fmt.Errorf("load key: %w", files.CandidateErr)
	}
	if keys.candidate != nil {
		// Without a token, too: the gateway may have accepted this key without the answer reaching the
		// connector.
		return keys, nil
	}
	if c.cfg.RegistrationToken == "" {
		// Checked before dialing: the HELLO would carry nothing the gateway could accept, and a
		// misconfigured connector would redial on every backoff cycle just to be told so.
		return keyPair{}, errors.New("no saved key and REGISTRATION_TOKEN is not set — cannot register or reconnect")
	}
	// Pre-flight, before dialing: an older gateway consumes the one-time token and issues the
	// private key itself, so if we can't persist it we would burn the token and every retry would
	// then fail with "token already consumed".
	if err := c.keyStore.EnsureWritable(); err != nil {
		return keyPair{}, fmt.Errorf("cannot register: %w", err)
	}
	candidate, err := c.keyStore.CreateCandidate(nil)
	if err != nil {
		return keyPair{}, fmt.Errorf("cannot register: %w", err)
	}
	return keyPair{candidate: candidate, offer: true}, nil
}

// makeCandidate makes the key to offer at the next connect. Failing to is not fatal: the connector
// keeps its current key.
func (c *Client) makeCandidate(current *mldsa65.PrivateKey) {
	switch _, err := c.keyStore.CreateCandidate(current); {
	case err == nil:
		slog.Info("made a new key; it is offered to the gateway at the next connect")
	case !errors.Is(err, auth.ErrKeyChanged): // else another process has replaced the key already
		slog.Warn("could not save a new key; continuing with the current key", "err", err)
	}
}

// authenticate sends the HELLO for keys, reads the answer, and updates the key files and the login
// mode of the next connect accordingly.
func (c *Client) authenticate(ctx context.Context, conn *websocket.Conn, keys keyPair, challenge proto.Nonce) error {
	mode := keys.mode(c.login)

	hello := c.buildHello(keys, mode, challenge)
	var err error
	if hello.RegistrationToken == "" {
		err = c.writeMsg(ctx, conn, hello)
	} else {
		// Another process must not install a key between the last look at the files and this write.
		checkErr := c.keyStore.WhileUnregistered(func() {
			writeCtx, cancel := context.WithTimeout(ctx, tokenWriteTimeout)
			defer cancel()
			err = c.writeMsg(writeCtx, conn, hello)
		})
		if checkErr != nil {
			keys = c.withoutToken(keys, checkErr)
			mode = keys.mode(c.login)
			err = c.writeMsg(ctx, conn, c.buildHello(keys, mode, challenge))
		}
	}
	if err != nil {
		return fmt.Errorf("send hello: %w", err)
	}
	ok, err := readHandshakeResult(ctx, conn)
	if err != nil {
		var rejected *rejectedError
		if errors.As(err, &rejected) && rejected.code == codeUnauthenticated && keys.candidate != nil {
			c.login = (mode + 1) % loginModes
			switch {
			case keys.cannotRegister != nil:
				return fmt.Errorf("%w; cannot register: %w", err, keys.cannotRegister)
			case keys.current == nil && c.cfg.RegistrationToken == "":
				return fmt.Errorf("%w (an earlier registration was not confirmed; if this repeats, set a new REGISTRATION_TOKEN)", err)
			}
		}
		return err
	}
	c.login = loginOffer

	if ok.DeprecationNotice != "" {
		slog.Warn("gateway reports this connector's protocol_version is deprecated", "notice", ok.DeprecationNotice)
	}
	// The keys first: one that the gateway issued exists only in memory until it is saved.
	if err := c.settleKeys(keys, mode, ok); err != nil {
		return err
	}
	c.handler.OnHandshake(HandshakeInfo{CriticalPatch: ok.CriticalPatch})
	return nil
}

// tokenWriteTimeout bounds the write that holds the key lock. It is shorter than the time another
// process waits for that lock.
const tokenWriteTimeout = 3 * time.Second

// withoutToken returns what to present instead of keys when the registration token must not be sent:
// the key another process has installed, or else a plain login with the candidate.
func (c *Client) withoutToken(keys keyPair, reason error) keyPair {
	if errors.Is(reason, auth.ErrKeyChanged) {
		if current, found, err := c.keyStore.Load(); err == nil && found {
			return keyPair{current: current}
		}
	}
	slog.Warn("not using the registration token, because the key files could not be checked or a key could not be saved", "err", reason)
	keys.offer, keys.cannotRegister = false, reason
	return keys
}

// buildHello assembles the HELLO that presents keys in the given mode. The registration token is
// included only in an offer without a current key, because the gateway picks its path by the token.
func (c *Client) buildHello(keys keyPair, mode loginMode, challenge proto.Nonce) proto.HelloMsg {
	id := c.cfg.ConnectorID
	hello := proto.HelloMsg{
		Type:             "hello",
		ConnectorID:      id,
		ProtocolVersion:  c.cfg.ProtocolVersion,
		ConnectorVersion: version.Version,
	}
	switch {
	case mode == loginCandidate:
		hello.Signature = auth.Sign(keys.candidate, challenge, id)
	case keys.current == nil:
		hello.RegistrationToken = c.cfg.RegistrationToken
	default:
		hello.Signature = auth.Sign(keys.current, challenge, id)
	}
	if keys.candidate != nil && mode == loginOffer {
		hello.NewPublicKey = auth.PublicKey(keys.candidate)
		hello.NewKeyProof = auth.SignNewKeyProof(keys.candidate, challenge, id)
		if keys.current != nil {
			hello.RotationSignature = auth.SignRotation(keys.current, keys.candidate, challenge, id)
		}
	}
	return hello
}

// settleKeys updates the key files after an accepted handshake. The connection stands even if they
// cannot be written: the gateway has authenticated the connector.
func (c *Client) settleKeys(keys keyPair, mode loginMode, ok proto.HandshakeOkMsg) error {
	switch {
	case keys.candidate != nil && (mode == loginCandidate || mode == loginOffer && ok.KeyAccepted):
		c.install(keys.candidate, keys.current)

	case keys.current == nil:
		// An older gateway, which makes the key itself. The candidate stays, to be offered once the
		// gateway can use it: another process may be offering it already.
		if len(ok.PrivateKey) == 0 {
			return errors.New("gateway accepted the registration but confirmed no key")
		}
		priv, err := auth.UnmarshalPrivateKey(ok.PrivateKey)
		if err != nil {
			return fmt.Errorf("unmarshal private key: %w", err)
		}
		c.install(priv, nil)

	default:
		// The gateway knows the connector by its current key, so no other key needs saving. That key
		// itself may: it can be visible in the file without being flushed to disk.
		if c.unsaved != nil && !auth.SameKey(c.unsaved, keys.current) {
			c.unsaved, c.replaces = nil, nil
		}
		if ok.RotateKey && keys.candidate == nil {
			// Offered at the next connect, whenever that is: reconnecting now would interrupt requests.
			c.makeCandidate(keys.current)
		}
	}
	return nil
}

// install saves key, which the gateway knows this connector by now, as the current key in place of
// previous. If that fails, the client keeps the key and tries again until it is saved.
func (c *Client) install(key, previous *mldsa65.PrivateKey) {
	if c.unsaved != nil && auth.SameKey(c.unsaved, key) {
		// Still the same key: what it replaces was read when the files were last known to be good.
		previous = c.replaces
	}
	if err := c.keyStore.InstallKey(key, previous); err != nil {
		c.unsaved, c.replaces, c.login = key, previous, loginCandidate
		c.reportUnsaved(err)
		return
	}
	c.unsaved, c.replaces = nil, nil
	slog.Info("the gateway accepted this connector's key")
}

// readHandshakeResult reads the gateway's answer to HELLO. A refusal is returned as a *rejectedError.
func readHandshakeResult(ctx context.Context, conn *websocket.Conn) (proto.HandshakeOkMsg, error) {
	var ok proto.HandshakeOkMsg
	var raw json.RawMessage
	if err := wsjson.Read(ctx, conn, &raw); err != nil {
		return ok, fmt.Errorf("read handshake response: %w", err)
	}
	var typed proto.TypedMessage
	if err := json.Unmarshal(raw, &typed); err != nil {
		return ok, fmt.Errorf("parse message type: %w", err)
	}
	switch typed.Type {
	case "handshake_ok":
		if err := json.Unmarshal(raw, &ok); err != nil {
			return ok, fmt.Errorf("parse handshake_ok: %w", err)
		}
		return ok, nil
	case "handshake_error":
		var msg proto.HandshakeErrorMsg
		if err := json.Unmarshal(raw, &msg); err != nil {
			return ok, fmt.Errorf("parse handshake_error: %w", err)
		}
		return ok, &rejectedError{code: msg.Code, reason: msg.Reason}
	default:
		return ok, fmt.Errorf("unexpected message type during handshake: %q", typed.Type)
	}
}

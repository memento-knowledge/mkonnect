package gateway

// The HELLO handshake and the connector's own key: which keys a HELLO presents, and what the
// gateway's answer does to the key files.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"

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

// keyPair is what the key store holds at the start of a connect. At least one is set.
type keyPair struct {
	current   *mldsa65.PrivateKey // the key the gateway knows; nil until registration is confirmed
	candidate *mldsa65.PrivateKey // the key to offer; nil when there is none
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
	current, haveCurrent, err := c.keyStore.Load()
	if err != nil {
		return keyPair{}, fmt.Errorf("load key: %w", err)
	}
	candidate, haveCandidate, err := c.keyStore.LoadCandidate()
	damaged := errors.Is(err, auth.ErrDamagedCandidate)

	if haveCurrent {
		switch {
		case damaged:
			slog.Warn("replacing a damaged candidate key; connecting with the current key", "path", c.keyStore.CandidatePath(), "err", err)
			if _, err := c.keyStore.ReplaceDamagedCandidate(); err != nil {
				slog.Warn("could not replace the damaged candidate key", "err", err)
			}
		case err != nil:
			slog.Warn("cannot use the candidate key; connecting with the current key", "path", c.keyStore.CandidatePath(), "err", err)
		}
		return keyPair{current: current, candidate: candidate}, nil
	}

	if err != nil && !damaged {
		return keyPair{}, fmt.Errorf("load key: %w", err)
	}
	if c.cfg.RegistrationToken == "" {
		if haveCandidate {
			// The gateway may have accepted this key without the answer reaching the connector.
			return keyPair{candidate: candidate}, nil
		}
		// Checked before dialing: the HELLO would carry nothing the gateway could accept, and a
		// misconfigured connector would redial on every backoff cycle just to be told so.
		return keyPair{}, errors.New("no saved key and REGISTRATION_TOKEN is not set — cannot register or reconnect")
	}
	// Pre-flight, before dialing: an older gateway consumes the one-time token and issues the
	// private key itself, so if we can't persist it we would burn the token and every retry would
	// then fail with "token already consumed". Verify the key directory is writable first and fail
	// with a clear, actionable error instead.
	if err := c.keyStore.EnsureWritable(); err != nil {
		return keyPair{}, fmt.Errorf("cannot register: %w", err)
	}
	if !haveCandidate {
		create := c.keyStore.CreateCandidate
		if damaged {
			slog.Warn("replacing a damaged candidate key", "path", c.keyStore.CandidatePath(), "err", err)
			create = c.keyStore.ReplaceDamagedCandidate
		}
		if candidate, err = create(); err != nil {
			return keyPair{}, fmt.Errorf("cannot register: %w", err)
		}
	}
	return keyPair{candidate: candidate}, nil
}

// authenticate sends the HELLO for keys, reads the answer, and updates the key files and the login
// mode of the next connect accordingly.
func (c *Client) authenticate(ctx context.Context, conn *websocket.Conn, keys keyPair, challenge proto.Nonce) error {
	if keys.candidate == nil || keys.current == nil && c.login == loginCurrent {
		// Another process may have changed the files since the mode was chosen.
		c.login = loginOffer
	}
	mode := c.login

	hello := c.buildHello(keys, mode, challenge)
	if err := c.writeMsg(ctx, conn, hello); err != nil {
		return fmt.Errorf("send hello: %w", err)
	}
	ok, err := readHandshakeResult(ctx, conn)
	if err != nil {
		var rejected *rejectedError
		if errors.As(err, &rejected) && rejected.code == codeUnauthenticated && keys.candidate != nil {
			c.login = (mode + 1) % loginModes
			if keys.current == nil && c.login == loginCurrent {
				c.login = loginCandidate
			}
			if keys.current == nil && c.cfg.RegistrationToken == "" {
				return fmt.Errorf("%w (an earlier registration was not confirmed; if this repeats, set a new REGISTRATION_TOKEN)", err)
			}
		}
		return err
	}
	c.login = loginOffer

	if ok.DeprecationNotice != "" {
		slog.Warn("gateway reports this connector's protocol_version is deprecated", "notice", ok.DeprecationNotice)
	}
	c.handler.OnHandshake(HandshakeInfo{CriticalPatch: ok.CriticalPatch})
	return c.settleKeys(keys, mode, ok)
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

// settleKeys updates the key files after an accepted handshake. Once the gateway has authenticated
// the connector, a key file that cannot be written is logged and tried again at the next connect; the
// exception is a key issued by the gateway, which exists nowhere else.
func (c *Client) settleKeys(keys keyPair, mode loginMode, ok proto.HandshakeOkMsg) error {
	accepted := keys.candidate != nil && (mode == loginCandidate || mode == loginOffer && ok.KeyAccepted)
	switch {
	case accepted:
		if err := c.keyStore.PromoteCandidate(keys.candidate); err != nil {
			slog.Error("the gateway accepted this connector's new key, but it could not be saved as the current key; trying again at the next connect", "err", err)
			return nil
		}
		slog.Info("the gateway accepted this connector's own key")

	case keys.current == nil:
		// An older gateway, which makes the key itself.
		if len(ok.PrivateKey) == 0 {
			return errors.New("gateway accepted the registration but confirmed no key")
		}
		priv, err := auth.UnmarshalPrivateKey(ok.PrivateKey)
		if err != nil {
			return fmt.Errorf("unmarshal private key: %w", err)
		}
		if err := c.keyStore.Save(priv); err != nil {
			return fmt.Errorf("save private key: %w", err)
		}
		if err := c.keyStore.RemoveCandidate(keys.candidate); err != nil {
			slog.Warn("could not remove the unused candidate key", "err", err)
		}

	case ok.RotateKey && keys.candidate == nil:
		// Offered at the next connect, whenever that is: reconnecting now would interrupt requests.
		if _, err := c.keyStore.CreateCandidate(); err != nil {
			slog.Warn("the gateway asked for a new key, but it could not be saved; continuing with the current key", "err", err)
			return nil
		}
		slog.Info("made a new key at the gateway's request; it is offered at the next connect")
	}
	return nil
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

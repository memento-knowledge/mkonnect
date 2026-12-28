// Package gateway implements the reusable Bridge Gateway client shared by every
// connector kind: connection, enrollment, the HELLO handshake, heartbeat, reconnect
// with backoff, and dispatch of inbound messages to a pluggable Handler.
//
// The gateway owns the connection and the protocol lifecycle. A Handler owns what a
// particular connector kind does with it. The package has no knowledge of connector
// kinds — the Bridge Gateway enforces the kind server-side from the registration token
// claim.
package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"strings"
	"time"

	"github.com/cloudflare/circl/sign/mldsa/mldsa65"
	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/memento-knowledge/mkonnect/internal/auth"
	"github.com/memento-knowledge/mkonnect/internal/proto"
	"github.com/memento-knowledge/mkonnect/internal/version"
)

// Config holds the enrollment inputs common to every connector kind.
type Config struct {
	// GatewayURL is the ws:// or wss:// URL of the Bridge Gateway endpoint.
	GatewayURL string
	// ConnectorID identifies this connector to the gateway. The connector kind is not
	// carried here; the gateway derives it server-side from the registration token claim.
	ConnectorID string
	// ProtocolVersion is the opaque protocol version string announced in the HELLO.
	ProtocolVersion string
	// RegistrationToken is the one-time enrollment token, used only on first run to
	// register; once a key is saved, reconnects sign the challenge instead.
	RegistrationToken string
	// ReadLimit caps a single inbound message in bytes. Zero selects defaultReadLimit.
	// A connector kind that moves larger payloads can raise it.
	ReadLimit int64
}

// Sender writes a message to the gateway, serialised against the concurrent writes
// coder/websocket does not allow. A Handler is given a Sender and never touches the
// raw connection, so every write on a connection shares one mutex.
//
// A Sender is bound to the single connection that produced it: once that connection
// drops, Send returns an error rather than reaching the replacement connection. It is
// safe for concurrent use by multiple goroutines.
type Sender interface {
	Send(ctx context.Context, v any) error
}

// BinarySender writes a binary WebSocket message under the same mutex as Send. The Sender a
// Handler receives implements it; a Handler that sends binary messages asserts it.
type BinarySender interface {
	SendBinary(ctx context.Context, b []byte) error
}

// BinaryHandler is implemented by a Handler that accepts binary messages. Without it, the
// read loop discards every binary message.
type BinaryHandler interface {
	// HandleBinary receives one inbound binary message as a reader, so the Handler can read
	// and check a header before it reads (or allocates for) the rest. It runs synchronously
	// on the read loop, like HandleMessage; anything it leaves unread is discarded after it
	// returns.
	HandleBinary(ctx context.Context, s Sender, r io.Reader)
}

// HandshakeInfo carries flags from a successful handshake for the Handler to act on.
type HandshakeInfo struct {
	// CriticalPatch is set when the gateway signals that this connector is running a
	// version with a critical patch available and should be upgraded.
	CriticalPatch bool
}

// Handler receives the lifecycle callbacks a connector kind implements.
//
// The gateway never invokes these callbacks concurrently with one another, with one
// exception: OnHeartbeat runs on its own goroutine and so may overlap a HandleMessage
// call. The same Handler is reused across reconnects, so OnHandshake and OnConnected
// fire once per connection, not once per process.
type Handler interface {
	// OnHandshake runs synchronously when the gateway accepts the HELLO (handshake_ok),
	// before OnConnected and the read loop, so the connector can set state (for example a
	// critical-patch gate) before any message is dispatched. On first-run registration it
	// runs before the generated key is persisted, so a later key-save failure still aborts
	// the connection even though OnHandshake already ran.
	OnHandshake(info HandshakeInfo)

	// OnConnected runs once after the handshake, before the heartbeat and read loop.
	// ctx is cancelled when the connection ends, so the Handler may start
	// connection-lifetime goroutines on it; it must bound its own writes. A write failure
	// here is only logged — OnConnected cannot abort the connection.
	OnConnected(ctx context.Context, s Sender)

	// OnHeartbeat runs on each heartbeat tick after the ping and health message have
	// succeeded, on the tick's 10s-bounded ctx. Returning an error closes the
	// connection, exactly as a failed health write does. It runs on its own goroutine and
	// may therefore overlap a HandleMessage call.
	OnHeartbeat(ctx context.Context, s Sender) error

	// HandleMessage dispatches one inbound message the read loop does not consume itself.
	// During the read loop the gateway consumes only going_away; the challenge and
	// handshake_* messages are consumed earlier, during the handshake, and never reach
	// here. It runs synchronously on the read loop, so a slow handler delays later reads —
	// offload long work to a goroutine. ctx is the process-lifetime Connect context, not a
	// connection context: it is not cancelled when the connection drops, so work spawned on
	// it must bound itself or watch for Send errors.
	HandleMessage(ctx context.Context, s Sender, typ string, raw json.RawMessage)

	// OnDraining runs on a going_away message before the connection is torn down. Like
	// HandleMessage it runs synchronously on the read loop and receives the process-lifetime
	// Connect context; the Handler owns any timeout on its drain.
	OnDraining(ctx context.Context)
}

// handshakeTimeout mirrors the gateway's own handshake timeout — the gateway gives up on a
// stalled handshake after 30s, so a connector should too rather than blocking Connect (and
// therefore Run's reconnect backoff) forever on a stuck read.
const handshakeTimeout = 30 * time.Second

// defaultReadLimit caps a single inbound message at 64 MiB when Config.ReadLimit is zero.
// The API connector's largest message is a proxied HTTP response — a 32 MiB body plus the
// ~33% base64/JSON envelope overhead — so a connector kind with larger payloads must raise
// it via Config.ReadLimit.
const defaultReadLimit int64 = 64 << 20

// dialTimeout bounds a single websocket.Dial attempt (TCP connect, TLS, and the HTTP upgrade
// request/response). Without it the dial runs on Run's process-lifetime context, so a dial that
// stalls mid-upgrade — e.g. landing on a not-yet-ready gateway pod during a rolling update, where
// the TCP connection is accepted but the upgrade response never arrives — blocks Connect, and thus
// Run's reconnect backoff, forever with no further log output. Bounding it turns such a stuck dial
// into a normal failure that re-enters the backoff loop. It is a var, not a const, so
// export_test.go can shorten it for tests that need to observe a stuck dial timing out.
var dialTimeout = 30 * time.Second

// DefaultHeartbeatInterval is the platform-wide default cadence at which a connector pushes a
// liveness/status heartbeat. It is exported so a connector can name the same cadence for its own
// periodic reporting (for example the git-sync status resend) rather than hard-coding a bare
// duration, keeping a single source of truth for "the health interval".
const DefaultHeartbeatInterval = 30 * time.Second

// heartbeatInterval is a var, not a const, so export_test.go can shorten it for tests that
// need to observe a heartbeat without waiting 30s of real time.
var heartbeatInterval = DefaultHeartbeatInterval

// Client is the reusable Bridge Gateway connection. A Handler supplies the behaviour of a
// particular connector kind; Client itself is kind-agnostic.
type Client struct {
	cfg      Config
	keyStore *auth.KeyStore
	handler  Handler
	writeMu  *writeLock
}

// NewClient creates a gateway client that enrols with the given key store and dispatches
// to handler.
func NewClient(cfg Config, keyStore *auth.KeyStore, handler Handler) *Client {
	return &Client{cfg: cfg, keyStore: keyStore, handler: handler, writeMu: newWriteLock()}
}

// readLimit returns the configured inbound-message size cap, or defaultReadLimit when
// Config.ReadLimit is unset.
func (c *Client) readLimit() int64 {
	if c.cfg.ReadLimit > 0 {
		return c.cfg.ReadLimit
	}
	return defaultReadLimit
}

// connSender binds a connection to the client's write mutex as a Sender.
type connSender struct {
	c    *Client
	conn *websocket.Conn
}

func (s connSender) Send(ctx context.Context, v any) error { return s.c.writeMsg(ctx, s.conn, v) }

func (s connSender) SendBinary(ctx context.Context, b []byte) error {
	return s.c.writeBinary(ctx, s.conn, b)
}

// writeMsg serialises v as JSON and writes it to conn under the write lock, ahead of any
// waiting binary frame, preventing concurrent writes that coder/websocket does not allow.
func (c *Client) writeMsg(ctx context.Context, conn *websocket.Conn, v any) error {
	c.writeMu.lockHigh()
	defer c.writeMu.unlock()
	return wsjson.Write(ctx, conn, v)
}

// writeBinary writes b as one binary message under the write lock, after any waiting JSON
// message.
func (c *Client) writeBinary(ctx context.Context, conn *websocket.Conn, b []byte) error {
	c.writeMu.lockLow()
	defer c.writeMu.unlock()
	return conn.Write(ctx, websocket.MessageBinary, b)
}

// Run connects to the gateway and maintains the connection with exponential backoff.
// It blocks until ctx is cancelled.
func (c *Client) Run(ctx context.Context) {
	backoff := time.Second
	const maxBackoff = 60 * time.Second

	for {
		if err := c.Connect(ctx); err != nil {
			if ctx.Err() != nil {
				return
			}
			slog.Warn("gateway connection failed", "err", err, "retry_in", backoff)
			select {
			case <-time.After(backoff):
			case <-ctx.Done():
				return
			}
			backoff *= 2
			if backoff > maxBackoff {
				backoff = maxBackoff
			}
			continue
		}
		// Clean disconnect — reset backoff
		backoff = time.Second
		if ctx.Err() != nil {
			return
		}
		// A brief jittered pause before reconnecting avoids immediately bouncing back onto
		// a gateway instance that just told us it's draining (going_away): a draining
		// instance keeps accepting new connections until its own graceful-drain window
		// elapses, so an instant reconnect can land right back on it and get force-closed.
		select {
		case <-time.After(reconnectPause()):
		case <-ctx.Done():
			return
		}
	}
}

// reconnectPause returns a small jittered delay (500ms-2s) applied after a clean
// disconnect before reconnecting.
func reconnectPause() time.Duration {
	return 500*time.Millisecond + rand.N(1500*time.Millisecond)
}

// Connect dials the gateway, performs the handshake, starts the heartbeat, and runs the
// message loop. It returns when the connection closes or ctx is cancelled.
func (c *Client) Connect(ctx context.Context) error {
	priv, found, err := c.keyStore.Load()
	if err != nil {
		return fmt.Errorf("load key: %w", err)
	}
	if !found {
		if c.cfg.RegistrationToken == "" {
			// Checked before dialing: without this, HelloMsg would carry neither a token nor a
			// signature; the gateway would take the reconnect path and reject with "connector
			// not registered" — a confusing error for what's actually a missing
			// REGISTRATION_TOKEN, and one a misconfigured connector would redial the gateway
			// for on every backoff cycle just to receive.
			return fmt.Errorf("no saved key and REGISTRATION_TOKEN is not set — cannot register or reconnect")
		}
		// Pre-flight, before dialing: registration makes the gateway consume the one-time
		// token and issue the private key, so if we can't persist it we would burn the
		// token and every retry would then fail with "token already consumed". Verify the
		// key directory is writable first and fail with a clear, actionable error instead.
		if err := c.keyStore.EnsureWritable(); err != nil {
			return fmt.Errorf("cannot register: %w", err)
		}
	}

	wsURL := strings.TrimRight(c.cfg.GatewayURL, "/")

	// Bound the dial with its own timeout so a stuck upgrade cannot block Run's reconnect
	// loop forever (see dialTimeout). coder/websocket uses this context only for the dial and
	// handshake, not for the returned connection, so it is cancelled as soon as Dial returns.
	dialCtx, cancelDial := context.WithTimeout(ctx, dialTimeout)
	conn, _, err := websocket.Dial(dialCtx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{},
	})
	cancelDial()
	if err != nil {
		return fmt.Errorf("ws dial: %w", err)
	}
	defer conn.CloseNow() //nolint:errcheck
	conn.SetReadLimit(c.readLimit())

	handshakeCtx, cancelHandshake := context.WithTimeout(ctx, handshakeTimeout)
	defer cancelHandshake()

	// The gateway always sends the challenge first, before reading HELLO — for both
	// first-run registration (which ignores it, using the registration token instead)
	// and reconnect (which signs it).
	challenge, err := c.readChallenge(handshakeCtx, conn)
	if err != nil {
		return fmt.Errorf("read challenge: %w", err)
	}

	if !found {
		if err := c.register(handshakeCtx, conn); err != nil {
			return fmt.Errorf("registration: %w", err)
		}
	} else {
		if err := c.reconnect(handshakeCtx, conn, priv, challenge); err != nil {
			return fmt.Errorf("reconnect: %w", err)
		}
	}

	// connCtx is a child of ctx so connection-lifetime goroutines (the heartbeat, and any the
	// Handler starts in OnConnected) cannot outlive this Connect call.
	connCtx, cancelConn := context.WithCancel(ctx)
	defer cancelConn()
	sender := connSender{c: c, conn: conn}

	// Handler's connection-time setup (e.g. the connector's initial connection_status write
	// and its status-push goroutine) runs before the heartbeat and read loop.
	c.handler.OnConnected(connCtx, sender)

	// Heartbeat: a WebSocket-level ping (waits for a pong; this is what actually detects a
	// half-open/zombie TCP connection the gateway has stopped reading from, which an
	// application-level message alone would not notice) AND an application-level health
	// message (the only thing the gateway reads to refresh its last-health timestamp — a
	// ping/pong control frame is invisible to that bookkeeping). After both succeed, the
	// Handler's OnHeartbeat runs on the same tick. Any failure closes the connection.
	hbInterval := heartbeatInterval // snapshot before goroutine; avoids a race with the test seam
	go func() {
		ticker := time.NewTicker(hbInterval)
		defer ticker.Stop()
		for {
			select {
			case <-connCtx.Done():
				return
			case <-ticker.C:
				tickCtx, cancel := context.WithTimeout(connCtx, 10*time.Second)
				pingErr := conn.Ping(tickCtx)
				var healthErr error
				if pingErr == nil {
					healthErr = c.writeMsg(tickCtx, conn, proto.HealthMsg{Type: "health"})
				}
				var handlerErr error
				if pingErr == nil && healthErr == nil {
					handlerErr = c.handler.OnHeartbeat(tickCtx, sender)
				}
				cancel()
				if pingErr != nil || healthErr != nil || handlerErr != nil {
					slog.Warn("heartbeat failed, closing connection",
						"ping_err", pingErr, "health_err", healthErr, "handler_err", handlerErr)
					conn.CloseNow() //nolint:errcheck
					return
				}
			}
		}
	}()

	return c.runLoop(ctx, conn, sender)
}

// readChallenge reads the challenge frame the gateway sends unconditionally as the first
// message on every connection attempt.
func (c *Client) readChallenge(ctx context.Context, conn *websocket.Conn) (proto.Nonce, error) {
	var raw json.RawMessage
	if err := wsjson.Read(ctx, conn, &raw); err != nil {
		return proto.Nonce{}, fmt.Errorf("read: %w", err)
	}
	var tm proto.TypedMessage
	if err := json.Unmarshal(raw, &tm); err != nil {
		return proto.Nonce{}, fmt.Errorf("unmarshal type: %w", err)
	}
	if tm.Type != "challenge" {
		return proto.Nonce{}, fmt.Errorf("expected challenge, got %q", tm.Type)
	}
	var challenge proto.ChallengeMsg
	if err := json.Unmarshal(raw, &challenge); err != nil {
		return proto.Nonce{}, fmt.Errorf("unmarshal challenge: %w", err)
	}
	return challenge.Challenge, nil
}

// register performs the first-run flow: send HelloMsg with the registration token,
// receive handshake_ok, and persist the private key the gateway generated for us.
func (c *Client) register(ctx context.Context, conn *websocket.Conn) error {
	hello := proto.HelloMsg{
		Type:              "hello",
		ConnectorID:       c.cfg.ConnectorID,
		ProtocolVersion:   c.cfg.ProtocolVersion,
		ConnectorVersion:  version.Version,
		RegistrationToken: c.cfg.RegistrationToken,
	}
	if err := c.writeMsg(ctx, conn, hello); err != nil {
		return fmt.Errorf("send hello: %w", err)
	}
	return c.readHandshakeResult(ctx, conn, true)
}

// reconnect performs the challenge-response flow for an already-registered connector,
// signing the challenge the caller already read via readChallenge.
func (c *Client) reconnect(ctx context.Context, conn *websocket.Conn, privKey *mldsa65.PrivateKey, challenge proto.Nonce) error {
	sig := auth.Sign(privKey, challenge, c.cfg.ConnectorID)
	hello := proto.HelloMsg{
		Type:             "hello",
		ConnectorID:      c.cfg.ConnectorID,
		ProtocolVersion:  c.cfg.ProtocolVersion,
		ConnectorVersion: version.Version,
		Signature:        sig,
	}
	if err := c.writeMsg(ctx, conn, hello); err != nil {
		return fmt.Errorf("send signed hello: %w", err)
	}
	return c.readHandshakeResult(ctx, conn, false)
}

// readHandshakeResult reads the gateway's response to HELLO — handshake_ok or
// handshake_error — common to both registration and reconnect. savePrivateKey is true
// only for registration, where the gateway includes a freshly generated private key.
func (c *Client) readHandshakeResult(ctx context.Context, conn *websocket.Conn, savePrivateKey bool) error {
	var raw json.RawMessage
	if err := wsjson.Read(ctx, conn, &raw); err != nil {
		return fmt.Errorf("read handshake response: %w", err)
	}

	var typed proto.TypedMessage
	if err := json.Unmarshal(raw, &typed); err != nil {
		return fmt.Errorf("parse message type: %w", err)
	}

	switch typed.Type {
	case "handshake_ok":
		var msg proto.HandshakeOkMsg
		if err := json.Unmarshal(raw, &msg); err != nil {
			return fmt.Errorf("parse handshake_ok: %w", err)
		}
		if msg.DeprecationNotice != "" {
			slog.Warn("gateway reports this connector's protocol_version is deprecated", "notice", msg.DeprecationNotice)
		}
		c.handler.OnHandshake(HandshakeInfo{CriticalPatch: msg.CriticalPatch})
		if savePrivateKey {
			priv, err := auth.UnmarshalPrivateKey(msg.PrivateKey)
			if err != nil {
				return fmt.Errorf("unmarshal private key: %w", err)
			}
			if err := c.keyStore.Save(priv); err != nil {
				return fmt.Errorf("save private key: %w", err)
			}
		}
		return nil
	case "handshake_error":
		var msg proto.HandshakeErrorMsg
		if err := json.Unmarshal(raw, &msg); err != nil {
			return fmt.Errorf("parse handshake_error: %w", err)
		}
		return fmt.Errorf("gateway rejected handshake (%d): %s", msg.Code, msg.Reason)
	default:
		return fmt.Errorf("unexpected message type during handshake: %q", typed.Type)
	}
}

// runLoop reads inbound gateway messages. It consumes the control messages (going_away),
// hands binary messages to a BinaryHandler, and delegates every other message to the
// Handler.
func (c *Client) runLoop(ctx context.Context, conn *websocket.Conn, sender Sender) error {
	for {
		typ, r, err := conn.Reader(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return nil // clean shutdown; backoff resets in Run
			}
			return fmt.Errorf("read: %w", err)
		}
		if typ == websocket.MessageBinary {
			if bh, ok := c.handler.(BinaryHandler); ok {
				bh.HandleBinary(ctx, sender, r)
			}
			// Drain what the handler left unread (or the whole message, without a
			// BinaryHandler) without buffering it; the read limit bounds the total.
			if _, err := io.Copy(io.Discard, r); err != nil {
				if ctx.Err() != nil {
					return nil
				}
				return fmt.Errorf("read: %w", err)
			}
			continue
		}
		raw, err := io.ReadAll(r)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return fmt.Errorf("read: %w", err)
		}

		var typed proto.TypedMessage
		if err := json.Unmarshal(raw, &typed); err != nil {
			slog.Warn("unreadable message", "err", err)
			continue
		}

		if typed.Type == "going_away" {
			slog.Info("gateway is draining for a rolling update, waiting for in-flight requests before disconnecting")
			c.handler.OnDraining(ctx)
			return nil
		}
		c.handler.HandleMessage(ctx, sender, typed.Type, json.RawMessage(raw))
	}
}

// Package browserreach serves browser-reach streams: it relays a browser's TLS bytes
// between the Bridge Gateway and a host that a form tool lists in its browser hosts, so
// the platform's browser can load an application that only this network can reach.
//
// A stream opens only to port 443 of a listed host, only while the tool has a live
// sign-in session, and only when the TLS server name of the first record equals the
// opened host. The connector never reads or changes the TLS bytes after that record,
// and it never logs them.
package browserreach

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"sync"
	"time"

	"github.com/memento-knowledge/mkonnect/internal/creds"
	"github.com/memento-knowledge/mkonnect/internal/proto"
)

// Defaults of Config. DefaultMaxStreams is also the minimum a connector accepts, so one
// session of the platform (which caps itself at half of it) never takes the whole
// connector.
const (
	DefaultMaxStreams   = 32
	DefaultDialTimeout  = 10 * time.Second
	DefaultHelloTimeout = 10 * time.Second
	DefaultIdleTimeout  = 60 * time.Second
	DefaultMaxDuration  = 900 * time.Second
	DefaultWriteTimeout = 10 * time.Second
	// streamPort is the only port a stream may open.
	streamPort = 443
	// recentlyClosedIDs bounds the stream ids remembered after close, so frames that
	// were in flight when a stream closed are dropped quietly.
	recentlyClosedIDs = 256
)

// Credentials gives a tool's current credential. *creds.Store satisfies it.
type Credentials interface {
	Get(name string) (creds.Credential, bool)
}

// Sessions reports whether a tool has a live sign-in session. *websignin.Table
// satisfies it.
type Sessions interface {
	HasLiveSession(tool string) bool
}

// Sender writes messages to the gateway connection. The gateway's Sender satisfies it.
type Sender interface {
	Send(ctx context.Context, v any) error
	SendBinary(ctx context.Context, b []byte) error
}

// Config tunes the streams. Zero values select the defaults.
type Config struct {
	MaxStreams   int
	DialTimeout  time.Duration
	HelloTimeout time.Duration
	IdleTimeout  time.Duration
	MaxDuration  time.Duration
	WriteTimeout time.Duration
	// Dial opens the TCP connection to a listed host; nil selects a net.Dialer. The
	// name is resolved in this network.
	Dial func(ctx context.Context, network, address string) (net.Conn, error)
}

func (c Config) withDefaults() Config {
	if c.MaxStreams <= 0 {
		c.MaxStreams = DefaultMaxStreams
	}
	if c.DialTimeout <= 0 {
		c.DialTimeout = DefaultDialTimeout
	}
	if c.HelloTimeout <= 0 {
		c.HelloTimeout = DefaultHelloTimeout
	}
	if c.IdleTimeout <= 0 {
		c.IdleTimeout = DefaultIdleTimeout
	}
	if c.MaxDuration <= 0 {
		c.MaxDuration = DefaultMaxDuration
	}
	if c.WriteTimeout <= 0 {
		c.WriteTimeout = DefaultWriteTimeout
	}
	if c.Dial == nil {
		c.Dial = (&net.Dialer{}).DialContext
	}
	return c
}

// Manager holds the connector-wide stream limit and the streams of the current gateway
// connection.
type Manager struct {
	cfg      Config
	creds    Credentials
	sessions Sessions
	blocked  func() bool
	slots    chan struct{}

	mu  sync.Mutex
	mux *Mux
}

// NewManager returns a manager. blocked, when it returns true, refuses new streams (a
// critical patch is pending); nil never blocks.
func NewManager(cfg Config, c Credentials, s Sessions, blocked func() bool) *Manager {
	cfg = cfg.withDefaults()
	if blocked == nil {
		blocked = func() bool { return false }
	}
	return &Manager{cfg: cfg, creds: c, sessions: s, blocked: blocked, slots: make(chan struct{}, cfg.MaxStreams)}
}

// Attach starts serving streams on a new gateway connection. Every stream of the
// connection closes when ctx is done.
func (m *Manager) Attach(ctx context.Context, s Sender) *Mux {
	x := &Mux{m: m, ctx: ctx, s: s, streams: map[uint32]*stream{}, recent: map[uint32]struct{}{}}
	m.mu.Lock()
	m.mux = x
	m.mu.Unlock()
	go func() {
		<-ctx.Done()
		x.closeAll(proto.StreamReasonConnectionEnded)
		m.mu.Lock()
		if m.mux == x {
			m.mux = nil
		}
		m.mu.Unlock()
	}()
	return x
}

// Current returns the streams of the current connection, or nil.
func (m *Manager) Current() *Mux {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.mux
}

// CloseTool closes every stream of tool: its last live session ended. It does not block.
func (m *Manager) CloseTool(tool string) {
	if x := m.Current(); x != nil {
		go x.closeTool(tool)
	}
}

// Mux is the set of streams on one gateway connection.
type Mux struct {
	m   *Manager
	ctx context.Context
	s   Sender

	mu      sync.Mutex
	streams map[uint32]*stream
	recent  map[uint32]struct{}
	order   []uint32
}

// HandleOpen serves a stream_open. It runs on the read loop: checks are synchronous and
// the dial runs on its own goroutine.
func (x *Mux) HandleOpen(raw json.RawMessage) {
	if len(raw) > proto.StreamMaxControlBytes {
		slog.Warn("stream_open dropped: message over bound", "bytes", len(raw))
		return
	}
	var msg proto.StreamOpenMsg
	if err := json.Unmarshal(raw, &msg); err != nil || msg.StreamID == 0 {
		slog.Warn("stream_open dropped: malformed")
		return
	}
	if reason := x.refusal(msg); reason != "" {
		x.refuse(msg, reason)
		return
	}
	select {
	case x.m.slots <- struct{}{}:
	default:
		x.refuse(msg, proto.StreamReasonCapacity)
		return
	}
	st := newStream(x, msg)
	x.mu.Lock()
	if _, dup := x.streams[msg.StreamID]; dup {
		x.mu.Unlock()
		<-x.m.slots
		x.refuse(msg, proto.StreamReasonProtocolError)
		return
	}
	x.streams[msg.StreamID] = st
	x.mu.Unlock()
	go st.dial()
}

// refusal returns why msg must not open, or "".
func (x *Mux) refusal(msg proto.StreamOpenMsg) string {
	if x.m.blocked() {
		return proto.StreamReasonCriticalPatch
	}
	if msg.Port != streamPort {
		return proto.StreamReasonPortNotAllowed
	}
	if msg.StreamWindow == 0 || msg.StreamWindow > proto.StreamMaxWindowBytes {
		return proto.StreamReasonProtocolError
	}
	cred, ok := x.m.creds.Get(msg.Tool)
	if !ok || cred.Form == nil {
		return proto.StreamReasonToolUnknown
	}
	if !cred.Form.HasBrowserHost(msg.Host) {
		return proto.StreamReasonHostNotListed
	}
	if !x.m.sessions.HasLiveSession(msg.Tool) {
		return proto.StreamReasonNotSignedIn
	}
	return ""
}

func (x *Mux) refuse(msg proto.StreamOpenMsg, reason string) {
	slog.Info("browser stream refused", "stream_id", msg.StreamID, "tool", msg.Tool, "host", msg.Host, "port", msg.Port, "reason", reason)
	x.send(proto.StreamRefusedMsg{Type: proto.TypeStreamRefused, StreamID: msg.StreamID, Reason: reason})
}

// HandleClose serves a stream_close from the gateway.
func (x *Mux) HandleClose(raw json.RawMessage) {
	if len(raw) > proto.StreamMaxControlBytes {
		slog.Warn("stream_close dropped: message over bound", "bytes", len(raw))
		return
	}
	var msg proto.StreamCloseMsg
	if err := json.Unmarshal(raw, &msg); err != nil || msg.StreamID == 0 {
		slog.Warn("stream_close dropped: malformed")
		return
	}
	if st := x.lookup(msg.StreamID); st != nil {
		st.close(proto.StreamReasonPeerClosed, false)
	}
}

// HandleBinary serves one binary frame. It reads the header and checks it before it reads
// or allocates the payload.
func (x *Mux) HandleBinary(r io.Reader) {
	h, err := proto.ReadFrameHeader(r)
	var bound *proto.FrameBoundError
	switch {
	case errors.As(err, &bound):
		slog.Warn("browser stream frame over bound", "stream_id", bound.StreamID, "detail", bound.Detail)
		x.protocolError(bound.StreamID)
		return
	case err != nil:
		slog.Warn("browser stream frame dropped", "err", err)
		return
	}
	st := x.lookup(h.StreamID)
	if st == nil {
		x.unknownStream(h.StreamID)
		return
	}
	if h.Type == proto.FrameWindow {
		st.grant(h.Value)
		return
	}
	st.receive(h.Value, r)
}

func (x *Mux) protocolError(id uint32) {
	if st := x.lookup(id); st != nil {
		st.close(proto.StreamReasonProtocolError, true)
		return
	}
	x.unknownStream(id)
}

// unknownStream answers a frame for a stream this connection does not have. A frame for a
// stream that closed a moment ago is expected and dropped quietly.
func (x *Mux) unknownStream(id uint32) {
	x.mu.Lock()
	_, recent := x.recent[id]
	x.mu.Unlock()
	if recent {
		return
	}
	slog.Warn("browser stream frame for an unknown stream", "stream_id", id)
	x.send(proto.StreamCloseMsg{Type: proto.TypeStreamClose, StreamID: id, Reason: proto.StreamReasonProtocolError})
}

func (x *Mux) lookup(id uint32) *stream {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.streams[id]
}

// remove forgets a closed stream and remembers its id for a while.
func (x *Mux) remove(id uint32) {
	x.mu.Lock()
	defer x.mu.Unlock()
	delete(x.streams, id)
	if _, ok := x.recent[id]; ok {
		return
	}
	x.recent[id] = struct{}{}
	x.order = append(x.order, id)
	if len(x.order) > recentlyClosedIDs {
		delete(x.recent, x.order[0])
		x.order = x.order[1:]
	}
}

func (x *Mux) snapshot() []*stream {
	x.mu.Lock()
	defer x.mu.Unlock()
	out := make([]*stream, 0, len(x.streams))
	for _, st := range x.streams {
		out = append(out, st)
	}
	return out
}

func (x *Mux) closeTool(tool string) {
	for _, st := range x.snapshot() {
		if st.tool == tool {
			st.close(proto.StreamReasonSessionEnded, true)
		}
	}
}

func (x *Mux) closeAll(reason string) {
	for _, st := range x.snapshot() {
		st.close(reason, false)
	}
}

// send writes a control message, bounded by the write timeout.
func (x *Mux) send(v any) {
	ctx, cancel := context.WithTimeout(x.ctx, x.m.cfg.WriteTimeout)
	defer cancel()
	if err := x.s.Send(ctx, v); err != nil {
		slog.Debug("browser stream control message not sent", "err", err)
	}
}

// sendBinary writes a frame, bounded by the write timeout.
func (x *Mux) sendBinary(b []byte) error {
	ctx, cancel := context.WithTimeout(x.ctx, x.m.cfg.WriteTimeout)
	defer cancel()
	return x.s.SendBinary(ctx, b)
}

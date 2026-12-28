package browserreach

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/memento-knowledge/mkonnect/internal/creds"
	"github.com/memento-knowledge/mkonnect/internal/proto"
	"github.com/memento-knowledge/mkonnect/internal/testca"
)

const (
	appHost   = "app.example.test"
	otherHost = "other.example.test"
	tool      = "webapp"
	appBody   = "hello from the application"
	// bigBody is the size of the /big answer, larger than any window.
	bigBody = 512 << 10
)

// fakeSender records control messages and binary frames.
type fakeSender struct {
	ctrl   chan any
	frames chan []byte
}

func newFakeSender() *fakeSender {
	return &fakeSender{ctrl: make(chan any, 64), frames: make(chan []byte, 1024)}
}

func (f *fakeSender) Send(_ context.Context, v any) error {
	f.ctrl <- v
	return nil
}

func (f *fakeSender) SendBinary(_ context.Context, b []byte) error {
	f.frames <- append([]byte(nil), b...)
	return nil
}

func (f *fakeSender) nextCtrl(t *testing.T) any {
	t.Helper()
	select {
	case v := <-f.ctrl:
		return v
	case <-time.After(5 * time.Second):
		t.Fatal("no control message sent")
		return nil
	}
}

func (f *fakeSender) noCtrl(t *testing.T) {
	t.Helper()
	select {
	case v := <-f.ctrl:
		t.Fatalf("expected no control message, got %#v", v)
	case <-time.After(200 * time.Millisecond):
	}
}

type fakeCreds map[string]creds.Credential

func (f fakeCreds) Get(name string) (creds.Credential, bool) {
	c, ok := f[name]
	return c, ok
}

type fakeSessions struct{ live atomic.Bool }

func (f *fakeSessions) HasLiveSession(string) bool { return f.live.Load() }

// harness is a manager whose listed host is a local TLS application.
type harness struct {
	t        *testing.T
	m        *Manager
	mux      *Mux
	sender   *fakeSender
	sessions *fakeSessions
	roots    *x509.CertPool
	blocked  atomic.Bool
	cancel   context.CancelFunc
	// dialTo maps host:443 to the local address a dial reaches.
	dialMu sync.Mutex
	dialTo map[string]string
	gate   chan struct{} // when set, a dial waits for it
	// feedMu serialises frames into the mux, as the single gateway read loop does.
	feedMu sync.Mutex
	// dialConn, when set, is returned by every dial in place of a TCP connection.
	dialConn net.Conn
}

// feed hands one binary frame to the mux.
func (h *harness) feed(frame []byte) {
	h.feedMu.Lock()
	defer h.feedMu.Unlock()
	h.mux.HandleBinary(bytes.NewReader(frame))
}

func newHarness(t *testing.T, maxStreams int, opts ...func(*Config)) *harness {
	t.Helper()
	caPEM, leaf, err := testca.GenerateCA(appHost, otherHost)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(caPEM)
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{leaf}})
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/upload":
			n, _ := io.Copy(io.Discard, r.Body)
			_, _ = io.WriteString(w, strconv.FormatInt(n, 10))
		case "/big":
			_, _ = w.Write(bytes.Repeat([]byte("b"), bigBody))
		default:
			_, _ = io.WriteString(w, appBody)
		}
	}), ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })

	h := &harness{t: t, sender: newFakeSender(), sessions: &fakeSessions{}, roots: roots,
		dialTo: map[string]string{net.JoinHostPort(appHost, "443"): ln.Addr().String()}}
	h.sessions.live.Store(true)
	recipe := &creds.FormRecipe{BrowserHosts: []string{appHost, otherHost}}
	c := fakeCreds{
		tool:    {Auth: creds.AuthForm, Form: recipe},
		"plain": {BaseURL: "https://" + appHost},
	}
	cfg := Config{MaxStreams: maxStreams, HelloTimeout: 2 * time.Second, Dial: h.dial}
	for _, o := range opts {
		o(&cfg)
	}
	h.m = NewManager(cfg, c, h.sessions, h.blocked.Load)
	ctx, cancel := context.WithCancel(context.Background())
	h.cancel = cancel
	t.Cleanup(cancel)
	h.mux = h.m.Attach(ctx, h.sender)
	return h
}

func (h *harness) dial(ctx context.Context, network, address string) (net.Conn, error) {
	h.dialMu.Lock()
	target, ok := h.dialTo[address]
	gate := h.gate
	fixed := h.dialConn
	h.dialMu.Unlock()
	if gate != nil {
		<-gate
	}
	if fixed != nil {
		return fixed, nil
	}
	if !ok {
		return nil, errors.New("no route to host")
	}
	return (&net.Dialer{}).DialContext(ctx, network, target)
}

func (h *harness) open(id uint32, toolName, host string, port int, window uint32) {
	raw, _ := json.Marshal(proto.StreamOpenMsg{Type: proto.TypeStreamOpen, StreamID: id, Tool: toolName, Host: host, Port: port, StreamWindow: window})
	h.mux.HandleOpen(raw)
}

func (h *harness) openOK(id uint32, host string) {
	h.t.Helper()
	h.open(id, tool, host, 443, proto.StreamInitialWindowBytes)
	got, ok := h.sender.nextCtrl(h.t).(proto.StreamOpenedMsg)
	if !ok || got.StreamID != id || got.StreamWindow != proto.StreamInitialWindowBytes {
		h.t.Fatalf("expected stream_opened for %d with the first window, got %#v", id, got)
	}
}

func (h *harness) expectRefused(id uint32, reason string) {
	h.t.Helper()
	got, ok := h.sender.nextCtrl(h.t).(proto.StreamRefusedMsg)
	if !ok || got.StreamID != id || got.Reason != reason {
		h.t.Fatalf("expected stream_refused %d %s, got %#v", id, reason, got)
	}
}

func (h *harness) expectClosed(id uint32, reason string) {
	h.t.Helper()
	got, ok := h.sender.nextCtrl(h.t).(proto.StreamCloseMsg)
	if !ok || got.StreamID != id || got.Reason != reason {
		h.t.Fatalf("expected stream_close %d %s, got %#v", id, reason, got)
	}
}

// frameConn is the browser's end of a stream, behaving as a conforming gateway: writes
// become data frames within the window the connector granted, and reads come from the
// connector's data frames. With autoGrant, each data frame read is granted back.
type frameConn struct {
	h         *harness
	id        uint32
	autoGrant bool

	mu         sync.Mutex
	cond       *sync.Cond
	buf        bytes.Buffer
	sendWindow int64 // what the connector granted this side
	received   int64 // data bytes received from the connector
	granted    int64 // window the connector granted after its first
	stop       chan struct{}
}

func (h *harness) newConn(id uint32, autoGrant bool) *frameConn {
	c := &frameConn{h: h, id: id, autoGrant: autoGrant, sendWindow: proto.StreamInitialWindowBytes, stop: make(chan struct{})}
	c.cond = sync.NewCond(&c.mu)
	go c.pump()
	h.t.Cleanup(func() { close(c.stop) })
	return c
}

// pump routes the connector's frames for this stream.
func (c *frameConn) pump() {
	for {
		select {
		case <-c.stop:
			return
		case f := <-c.h.sender.frames:
			r := bytes.NewReader(f)
			hdr, err := proto.ReadFrameHeader(r)
			if err != nil || hdr.StreamID != c.id {
				continue
			}
			c.mu.Lock()
			if hdr.Type == proto.FrameWindow {
				c.sendWindow += int64(hdr.Value)
				c.granted += int64(hdr.Value)
			} else {
				_, _ = io.Copy(&c.buf, r)
				c.received += int64(hdr.Value)
			}
			c.cond.Broadcast()
			c.mu.Unlock()
			if hdr.Type == proto.FrameData && c.autoGrant {
				c.h.feed(proto.WindowFrame(c.id, hdr.Value))
			}
		}
	}
}

// waitFor waits up to five seconds for cond, called with c.mu held.
func (c *frameConn) waitFor(cond func() bool) bool {
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			return false
		}
		c.mu.Unlock()
		time.Sleep(2 * time.Millisecond)
		c.mu.Lock()
	}
	return true
}

func (c *frameConn) Write(p []byte) (int, error) {
	written := 0
	for written < len(p) {
		c.mu.Lock()
		if !c.waitFor(func() bool { return c.sendWindow > 0 }) {
			c.mu.Unlock()
			return written, errors.New("no window granted")
		}
		n := int(min(c.sendWindow, proto.StreamMaxFrameBytes, int64(len(p)-written)))
		c.sendWindow -= int64(n)
		c.mu.Unlock()
		c.h.feed(proto.DataFrame(c.id, p[written:written+n]))
		written += n
	}
	return written, nil
}

func (c *frameConn) Read(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.waitFor(func() bool { return c.buf.Len() > 0 }) {
		return 0, io.EOF
	}
	return c.buf.Read(p)
}

// counts returns the data bytes received and the window granted so far.
func (c *frameConn) counts() (received, granted int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.received, c.granted
}

func (c *frameConn) Close() error                     { return nil }
func (c *frameConn) LocalAddr() net.Addr              { return &net.TCPAddr{} }
func (c *frameConn) RemoteAddr() net.Addr             { return &net.TCPAddr{} }
func (c *frameConn) SetDeadline(time.Time) error      { return nil }
func (c *frameConn) SetReadDeadline(time.Time) error  { return nil }
func (c *frameConn) SetWriteDeadline(time.Time) error { return nil }

func (h *harness) get(id uint32, serverName string) (string, error) {
	return h.request(id, serverName, "GET / HTTP/1.1\r\nHost: "+serverName+"\r\nConnection: close\r\n\r\n")
}

// handshake opens TLS through the stream.
func (h *harness) handshake(fc *frameConn, serverName string) (*tls.Conn, error) {
	conn := tls.Client(fc, &tls.Config{ServerName: serverName, RootCAs: h.roots})
	return conn, conn.Handshake()
}

// request sends a raw HTTP request through the stream and returns the answer's body.
func (h *harness) request(id uint32, serverName, req string) (string, error) {
	conn, err := h.handshake(h.newConn(id, true), serverName)
	if err != nil {
		return "", err
	}
	if _, err := io.WriteString(conn, req); err != nil {
		return "", err
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close() //nolint:errcheck
	body, err := io.ReadAll(resp.Body)
	return string(body), err
}

func TestStreamRelaysTLSToAListedHost(t *testing.T) {
	h := newHarness(t, DefaultMaxStreams)
	h.openOK(1, appHost)
	body, err := h.get(1, appHost)
	if err != nil {
		t.Fatal(err)
	}
	if body != appBody {
		t.Fatalf("body = %q", body)
	}
}

func TestStreamClosesWhenTheSessionEnds(t *testing.T) {
	h := newHarness(t, DefaultMaxStreams)
	h.openOK(1, appHost)
	h.sessions.live.Store(false)
	h.m.CloseTool(tool)
	h.expectClosed(1, proto.StreamReasonSessionEnded)
	h.m.CloseTool("another-tool")
	h.sender.noCtrl(t)
}

func TestStreamRefusals(t *testing.T) {
	for _, tc := range []struct {
		name   string
		setup  func(*harness)
		tool   string
		host   string
		port   int
		window uint32
		reason string
	}{
		{"host not listed", nil, tool, "unlisted.example.test", 443, proto.StreamInitialWindowBytes, proto.StreamReasonHostNotListed},
		{"upper-case host", nil, tool, "APP.example.test", 443, proto.StreamInitialWindowBytes, proto.StreamReasonHostNotListed},
		{"other port", nil, tool, appHost, 80, proto.StreamInitialWindowBytes, proto.StreamReasonPortNotAllowed},
		{"unknown tool", nil, "nope", appHost, 443, proto.StreamInitialWindowBytes, proto.StreamReasonToolUnknown},
		{"tool without a recipe", nil, "plain", appHost, 443, proto.StreamInitialWindowBytes, proto.StreamReasonToolUnknown},
		{"no live session", func(h *harness) { h.sessions.live.Store(false) }, tool, appHost, 443, proto.StreamInitialWindowBytes, proto.StreamReasonNotSignedIn},
		{"critical patch", func(h *harness) { h.blocked.Store(true) }, tool, appHost, 443, proto.StreamInitialWindowBytes, proto.StreamReasonCriticalPatch},
		{"no first window", nil, tool, appHost, 443, 0, proto.StreamReasonProtocolError},
		{"first window over bound", nil, tool, appHost, 443, proto.StreamMaxWindowBytes + 1, proto.StreamReasonProtocolError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, DefaultMaxStreams)
			if tc.setup != nil {
				tc.setup(h)
			}
			h.open(5, tc.tool, tc.host, tc.port, tc.window)
			h.expectRefused(5, tc.reason)
		})
	}
}

func TestStreamDialFailureIsRefused(t *testing.T) {
	h := newHarness(t, DefaultMaxStreams)
	// otherHost is listed but nothing answers for it.
	h.open(2, tool, otherHost, 443, proto.StreamInitialWindowBytes)
	h.expectRefused(2, proto.StreamReasonDialFailed)
}

func TestStreamCapacity(t *testing.T) {
	h := newHarness(t, 1)
	h.openOK(1, appHost)
	h.open(2, tool, appHost, 443, proto.StreamInitialWindowBytes)
	h.expectRefused(2, proto.StreamReasonCapacity)
	raw, _ := json.Marshal(proto.StreamCloseMsg{Type: proto.TypeStreamClose, StreamID: 1})
	h.mux.HandleClose(raw)
	h.openOK(3, appHost)
}

func TestStreamDuplicateIDIsRefused(t *testing.T) {
	h := newHarness(t, DefaultMaxStreams)
	h.openOK(1, appHost)
	h.open(1, tool, appHost, 443, proto.StreamInitialWindowBytes)
	h.expectRefused(1, proto.StreamReasonProtocolError)
}

func TestStreamServerNameMismatchIsClosedBeforeAnyByteReachesTheHost(t *testing.T) {
	h := newHarness(t, DefaultMaxStreams)
	received := make(chan int, 1)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		n, _ := io.Copy(io.Discard, conn)
		received <- int(n)
	}()
	h.dialMu.Lock()
	h.dialTo[net.JoinHostPort(otherHost, "443")] = ln.Addr().String()
	h.dialMu.Unlock()
	h.openOK(1, otherHost)
	if _, err := h.get(1, appHost); err == nil {
		t.Fatal("a TLS hello for another host must not get through")
	}
	h.expectClosed(1, proto.StreamReasonServerName)
	select {
	case n := <-received:
		if n != 0 {
			t.Fatalf("the host received %d bytes", n)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the host connection was not closed")
	}
}

func TestStreamNonTLSFirstBytesAreRefused(t *testing.T) {
	h := newHarness(t, DefaultMaxStreams)
	h.openOK(1, appHost)
	c := h.newConn(1, true)
	_, _ = io.WriteString(c, "GET / HTTP/1.1\r\nHost: "+appHost+"\r\n\r\n")
	h.expectClosed(1, proto.StreamReasonServerName)
}

func TestStreamWindowOverBoundIsAProtocolError(t *testing.T) {
	h := newHarness(t, DefaultMaxStreams)
	h.openOK(1, appHost)
	// The first window was 256 KiB; 1 MiB more would pass the bound.
	h.mux.HandleBinary(bytes.NewReader(proto.WindowFrame(1, proto.StreamMaxWindowBytes)))
	h.expectClosed(1, proto.StreamReasonProtocolError)
}

func TestStreamOversizedFrameIsAProtocolErrorAndIsNotRead(t *testing.T) {
	h := newHarness(t, DefaultMaxStreams)
	h.openOK(1, appHost)
	header := proto.AppendFrameHeader(nil, proto.FrameHeader{Type: proto.FrameData, StreamID: 1, Value: proto.StreamMaxFrameBytes + 1})
	body := &countingReader{}
	h.mux.HandleBinary(io.MultiReader(bytes.NewReader(header), body))
	h.expectClosed(1, proto.StreamReasonProtocolError)
	if body.n != 0 {
		t.Fatalf("the payload of an oversized frame must not be read, read %d bytes", body.n)
	}
}

// countingReader counts the bytes read from it and never ends.
type countingReader struct{ n int }

func (c *countingReader) Read(p []byte) (int, error) {
	c.n += len(p)
	return len(p), nil
}

func TestStreamDataBeforeOpenIsAProtocolError(t *testing.T) {
	h := newHarness(t, DefaultMaxStreams)
	gate := make(chan struct{})
	h.dialMu.Lock()
	h.gate = gate
	h.dialMu.Unlock()
	h.open(1, tool, appHost, 443, proto.StreamInitialWindowBytes)
	// No window is granted to the gateway until stream_opened.
	h.mux.HandleBinary(bytes.NewReader(proto.DataFrame(1, []byte("early"))))
	close(gate)
	h.expectRefused(1, proto.StreamReasonProtocolError)
}

func TestStreamUnknownIDGetsAProtocolErrorClose(t *testing.T) {
	h := newHarness(t, DefaultMaxStreams)
	h.mux.HandleBinary(bytes.NewReader(proto.DataFrame(99, []byte("x"))))
	h.expectClosed(99, proto.StreamReasonProtocolError)

	h.openOK(1, appHost)
	raw, _ := json.Marshal(proto.StreamCloseMsg{Type: proto.TypeStreamClose, StreamID: 1})
	h.mux.HandleClose(raw)
	h.mux.HandleBinary(bytes.NewReader(proto.DataFrame(1, []byte("in flight"))))
	h.sender.noCtrl(t)
}

func TestStreamsCloseWhenTheConnectionEnds(t *testing.T) {
	h := newHarness(t, 1)
	h.openOK(1, appHost)
	h.cancel()
	deadline := time.Now().Add(5 * time.Second)
	for h.m.Current() != nil && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if h.m.Current() != nil {
		t.Fatal("the connection's streams must be dropped")
	}
	// The slot is free again for the next connection.
	h.mux = h.m.Attach(context.Background(), h.sender)
	h.openOK(2, appHost)
}

func TestStreamUploadLargerThanTheWindow(t *testing.T) {
	h := newHarness(t, DefaultMaxStreams)
	h.openOK(1, appHost)
	const size = 1 << 20 // four first windows
	body := strings.Repeat("u", size)
	got, err := h.request(1, appHost, "POST /upload HTTP/1.1\r\nHost: "+appHost+"\r\nContent-Length: "+strconv.Itoa(size)+"\r\nConnection: close\r\n\r\n"+body)
	if err != nil {
		t.Fatal(err)
	}
	if got != strconv.Itoa(size) {
		t.Fatalf("the host received %s bytes, want %d", got, size)
	}
}

func TestStreamStopsAtTheGatewayWindowAndResumesOnGrant(t *testing.T) {
	h := newHarness(t, DefaultMaxStreams)
	const window = 32 << 10
	h.open(1, tool, appHost, 443, window)
	if _, ok := h.sender.nextCtrl(t).(proto.StreamOpenedMsg); !ok {
		t.Fatal("expected stream_opened")
	}
	fc := h.newConn(1, false)
	conn, err := h.handshake(fc, appHost)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(conn, "GET /big HTTP/1.1\r\nHost: "+appHost+"\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	if got, _ := fc.counts(); got != window {
		t.Fatalf("the connector must send exactly the window the gateway granted (%d), sent %d", window, got)
	}
	h.feed(proto.WindowFrame(1, proto.StreamMaxFrameBytes))
	time.Sleep(300 * time.Millisecond)
	if got, _ := fc.counts(); got != window+proto.StreamMaxFrameBytes {
		t.Fatalf("after a grant the connector must send exactly that much more, sent %d", got)
	}
}

func TestStreamGrantsBackWhatItForwards(t *testing.T) {
	h := newHarness(t, DefaultMaxStreams)
	h.openOK(1, appHost)
	fc := h.newConn(1, true)
	conn, err := h.handshake(fc, appHost)
	if err != nil {
		t.Fatal(err)
	}
	const size = 600 << 10
	req := "POST /upload HTTP/1.1\r\nHost: " + appHost + "\r\nContent-Length: " + strconv.Itoa(size) + "\r\n\r\n" + strings.Repeat("u", size)
	if _, err := io.WriteString(conn, req); err != nil {
		t.Fatalf("an upload past the first window needs the connector's grants: %v", err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if _, granted := fc.counts(); granted < size {
		t.Fatalf("the connector granted back %d bytes for an upload of %d", granted, size)
	}
}

func TestStreamDataPastTheWindowOnAnOpenStream(t *testing.T) {
	h := newHarness(t, DefaultMaxStreams)
	// A host that never reads: nothing is forwarded, so nothing is granted back.
	hostEnd, peer := net.Pipe()
	t.Cleanup(func() { _ = peer.Close() })
	h.dialMu.Lock()
	h.dialConn = hostEnd
	h.dialMu.Unlock()
	h.openOK(1, appHost)
	hello := firstRecord(t, appHost)
	h.feed(proto.DataFrame(1, hello))
	left := proto.StreamInitialWindowBytes - len(hello)
	chunk := bytes.Repeat([]byte{0x17}, proto.StreamMaxFrameBytes)
	for left >= len(chunk) {
		h.feed(proto.DataFrame(1, chunk))
		left -= len(chunk)
	}
	h.sender.noCtrl(t)
	h.feed(proto.DataFrame(1, chunk)) // more than what is left of the window
	h.expectClosed(1, proto.StreamReasonProtocolError)
}

func TestStreamHelloTimeoutFreesTheSlot(t *testing.T) {
	h := newHarness(t, 1, func(c *Config) { c.HelloTimeout = 100 * time.Millisecond })
	h.openOK(1, appHost)
	h.expectClosed(1, proto.StreamReasonIdleTimeout)
	h.openOK(2, appHost)
}

func TestStreamIdleTimeout(t *testing.T) {
	h := newHarness(t, 1, func(c *Config) { c.IdleTimeout = 300 * time.Millisecond })
	h.openOK(1, appHost)
	if _, err := h.handshake(h.newConn(1, true), appHost); err != nil {
		t.Fatal(err)
	}
	h.expectClosed(1, proto.StreamReasonIdleTimeout)
	h.openOK(2, appHost)
}

func TestStreamMaxDuration(t *testing.T) {
	h := newHarness(t, 1, func(c *Config) { c.MaxDuration = 300 * time.Millisecond })
	h.openOK(1, appHost)
	if _, err := h.handshake(h.newConn(1, true), appHost); err != nil {
		t.Fatal(err)
	}
	h.expectClosed(1, proto.StreamReasonMaxDuration)
	h.openOK(2, appHost)
}

func TestStreamClosedWhileOpeningIsAnsweredAfterStreamOpened(t *testing.T) {
	h := newHarness(t, 1)
	// The session ends after the dial's own check, just before stream_opened is written:
	// the gateway must see stream_opened, then stream_close.
	blocking := &blockingSender{fakeSender: h.sender, release: make(chan struct{}), held: make(chan struct{})}
	h.mux = h.m.Attach(context.Background(), blocking)
	h.open(1, tool, appHost, 443, proto.StreamInitialWindowBytes)
	<-blocking.held
	h.m.CloseTool(tool)
	time.Sleep(100 * time.Millisecond)
	close(blocking.release)
	if _, ok := h.sender.nextCtrl(t).(proto.StreamOpenedMsg); !ok {
		t.Fatal("expected stream_opened first")
	}
	h.expectClosed(1, proto.StreamReasonSessionEnded)
	h.mux = h.m.Attach(context.Background(), h.sender)
	h.openOK(2, appHost) // the slot was freed
}

// blockingSender holds the first stream_opened until release is closed.
type blockingSender struct {
	*fakeSender
	once    sync.Once
	release chan struct{}
	held    chan struct{}
}

func (b *blockingSender) Send(ctx context.Context, v any) error {
	if _, ok := v.(proto.StreamOpenedMsg); ok {
		b.once.Do(func() {
			close(b.held)
			<-b.release
		})
	}
	return b.fakeSender.Send(ctx, v)
}

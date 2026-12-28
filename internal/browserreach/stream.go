package browserreach

import (
	"context"
	"io"
	"log/slog"
	"net"
	"strconv"
	"sync"
	"time"

	"github.com/memento-knowledge/mkonnect/internal/proto"
)

type streamState int

const (
	stateDialing streamState = iota // connecting to the host
	stateHello                      // open; waiting for the whole first TLS record
	stateOpen                       // server name checked; relaying
)

// stream is one browser-reach stream. Bytes from the gateway (to the host) are queued by
// the read loop and written by the writer goroutine; bytes from the host are read and
// framed by the reader goroutine. Both directions are bounded by the windows: the queue
// never holds more than the window granted to the gateway.
type stream struct {
	x        *Mux
	id       uint32
	tool     string
	host     string
	openedAt time.Time

	mu         sync.Mutex
	cond       *sync.Cond
	state      streamState
	closed     bool
	reason     string // why it closed
	notify     bool   // whether the gateway is to be told it closed
	conn       net.Conn
	sendWindow int64 // bytes this side may still send to the gateway
	recvWindow int64 // bytes the gateway may still send to this side
	inbound    [][]byte
	hello      []byte
	toHost     int64
	fromHost   int64
	timers     []*time.Timer
	idle       *time.Timer
}

func newStream(x *Mux, msg proto.StreamOpenMsg) *stream {
	st := &stream{
		x: x, id: msg.StreamID, tool: msg.Tool, host: msg.Host, openedAt: time.Now(),
		sendWindow: int64(msg.StreamWindow),
	}
	st.cond = sync.NewCond(&st.mu)
	return st
}

// dial connects to the host, then reports the stream open and starts relaying.
func (st *stream) dial() {
	cfg := st.x.m.cfg
	ctx, cancel := context.WithTimeout(st.x.ctx, cfg.DialTimeout)
	conn, err := cfg.Dial(ctx, "tcp", net.JoinHostPort(st.host, strconv.Itoa(streamPort)))
	cancel()
	if err != nil {
		slog.Info("browser stream dial failed", "stream_id", st.id, "tool", st.tool, "host", st.host, "err", err)
		st.refuseAfterDial(proto.StreamReasonDialFailed)
		return
	}
	// The session may have ended while dialing.
	if !st.x.m.sessions.HasLiveSession(st.tool) {
		_ = conn.Close()
		st.refuseAfterDial(proto.StreamReasonNotSignedIn)
		return
	}
	st.mu.Lock()
	if st.closed {
		st.mu.Unlock()
		_ = conn.Close()
		st.refuseAfterDial("")
		return
	}
	// The stream stays in stateDialing until stream_opened is written, so a close that
	// lands meanwhile is answered after it, never before it.
	st.conn = conn
	st.recvWindow = proto.StreamInitialWindowBytes
	st.mu.Unlock()

	st.x.send(proto.StreamOpenedMsg{Type: proto.TypeStreamOpened, StreamID: st.id, StreamWindow: proto.StreamInitialWindowBytes})

	st.mu.Lock()
	if st.closed {
		reason, notify := st.reason, st.notify
		st.mu.Unlock()
		<-st.x.m.slots
		if notify {
			st.x.send(proto.StreamCloseMsg{Type: proto.TypeStreamClose, StreamID: st.id, Reason: reason})
		}
		return
	}
	st.state = stateHello
	st.timers = append(st.timers,
		time.AfterFunc(cfg.HelloTimeout, st.helloTimedOut),
		time.AfterFunc(cfg.MaxDuration, func() { st.close(proto.StreamReasonMaxDuration, true) }))
	st.idle = time.AfterFunc(cfg.IdleTimeout, func() { st.close(proto.StreamReasonIdleTimeout, true) })
	st.mu.Unlock()
	slog.Info("browser stream opened", "stream_id", st.id, "tool", st.tool, "host", st.host)
	go st.writeLoop()
}

// refuseAfterDial ends a stream that never opened and frees its slot. The gateway still
// waits for an answer, so it is refused, with the reason it was closed for if close ran
// while it was dialing.
func (st *stream) refuseAfterDial(reason string) {
	st.mu.Lock()
	if st.closed && st.reason != "" {
		reason = st.reason
	}
	st.closed = true
	st.mu.Unlock()
	st.x.remove(st.id)
	<-st.x.m.slots
	st.x.refuse(proto.StreamOpenMsg{StreamID: st.id, Tool: st.tool, Host: st.host, Port: streamPort}, reason)
}

func (st *stream) helloTimedOut() {
	st.mu.Lock()
	waiting := st.state == stateHello
	st.mu.Unlock()
	if waiting {
		st.close(proto.StreamReasonIdleTimeout, true)
	}
}

// grant adds a window frame's increment to what this side may send.
func (st *stream) grant(inc uint32) {
	st.mu.Lock()
	over := st.sendWindow+int64(inc) > proto.StreamMaxWindowBytes
	if !over {
		st.sendWindow += int64(inc)
		st.cond.Broadcast()
	}
	st.mu.Unlock()
	if over {
		slog.Warn("browser stream window over bound", "stream_id", st.id)
		st.close(proto.StreamReasonProtocolError, true)
	}
}

// receive reads a data frame's payload of n bytes from r and queues it for the host. A
// payload larger than the window granted to the gateway is not read.
func (st *stream) receive(n uint32, r io.Reader) {
	st.mu.Lock()
	if st.closed {
		st.mu.Unlock()
		return
	}
	if int64(n) > st.recvWindow {
		st.mu.Unlock()
		slog.Warn("browser stream data past the granted window", "stream_id", st.id, "bytes", n)
		st.close(proto.StreamReasonProtocolError, true)
		return
	}
	st.recvWindow -= int64(n)
	st.mu.Unlock()

	buf := make([]byte, n)
	if _, err := io.ReadFull(r, buf); err != nil {
		st.close(proto.StreamReasonProtocolError, true)
		return
	}
	st.mu.Lock()
	if !st.closed {
		st.inbound = append(st.inbound, buf)
		st.cond.Broadcast()
	}
	st.mu.Unlock()
}

// writeLoop writes queued bytes to the host. It holds back everything until the first TLS
// record is whole and its server name equals the opened host.
func (st *stream) writeLoop() {
	for {
		chunk, ok := st.nextInbound()
		if !ok {
			return
		}
		forwarded, ok := st.writeChunk(chunk)
		if !ok {
			return
		}
		if forwarded == 0 {
			continue // held in the first record, not yet forwarded: not granted back yet
		}
		// The window is raised before the frame is sent, so data the gateway sends on
		// the grant always finds it.
		st.mu.Lock()
		st.recvWindow += int64(forwarded)
		st.mu.Unlock()
		if err := st.x.sendBinary(proto.WindowFrame(st.id, uint32(forwarded))); err != nil {
			st.sendFailed()
			return
		}
	}
}

// sendFailed closes the stream after a frame could not be written. When the connection
// is still up (the write only timed out), the gateway is told.
func (st *stream) sendFailed() {
	if st.x.ctx.Err() != nil {
		st.close(proto.StreamReasonConnectionEnded, false)
		return
	}
	st.close(proto.StreamReasonSendFailed, true)
}

func (st *stream) nextInbound() ([]byte, bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	for len(st.inbound) == 0 && !st.closed {
		st.cond.Wait()
	}
	if st.closed {
		return nil, false
	}
	chunk := st.inbound[0]
	st.inbound = st.inbound[1:]
	return chunk, true
}

// writeChunk writes chunk to the host, or holds it while the first record is incomplete.
// It returns how many bytes reached the host (held bytes count when the record is
// forwarded), and false once the stream is closed.
func (st *stream) writeChunk(chunk []byte) (int, bool) {
	st.mu.Lock()
	inHello := st.state == stateHello
	st.mu.Unlock()
	out := chunk
	if inHello {
		var done bool
		out, done = st.checkHello(chunk)
		if !done {
			return 0, !st.isClosed()
		}
	}
	st.touch()
	_ = st.conn.SetWriteDeadline(time.Now().Add(st.x.m.cfg.WriteTimeout))
	if _, err := st.conn.Write(out); err != nil {
		st.close(proto.StreamReasonUpstreamClosed, true)
		return 0, false
	}
	st.mu.Lock()
	st.toHost += int64(len(out))
	st.mu.Unlock()
	return len(out), true
}

func (st *stream) isClosed() bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.closed
}

// checkHello adds chunk to the held first record. When the record is whole and its server
// name matches, it returns every held byte and true, and starts the reader. On a mismatch
// it closes the stream and returns nil, false. While incomplete it returns nil, false.
func (st *stream) checkHello(chunk []byte) ([]byte, bool) {
	st.hello = append(st.hello, chunk...)
	n, ok, err := recordLength(st.hello)
	if err != nil {
		st.serverNameRefused("first record is not a ClientHello")
		return nil, false
	}
	if !ok || len(st.hello) < n {
		return nil, false
	}
	name, err := clientHelloServerName(st.hello[:n])
	if err != nil || name != st.host {
		st.serverNameRefused("server name does not match the opened host")
		return nil, false
	}
	out := st.hello
	st.hello = nil
	st.mu.Lock()
	st.state = stateOpen
	st.mu.Unlock()
	go st.readLoop()
	return out, true
}

func (st *stream) serverNameRefused(detail string) {
	slog.Warn("browser stream closed: "+detail, "stream_id", st.id, "tool", st.tool, "host", st.host)
	st.close(proto.StreamReasonServerName, true)
}

// readLoop reads from the host and sends data frames within the window the gateway
// granted.
func (st *stream) readLoop() {
	buf := make([]byte, proto.StreamMaxFrameBytes)
	for {
		n, ok := st.waitSendWindow()
		if !ok {
			return
		}
		read, err := st.conn.Read(buf[:n])
		if read > 0 {
			st.touch()
			st.mu.Lock()
			st.sendWindow -= int64(read)
			st.fromHost += int64(read)
			st.mu.Unlock()
			if serr := st.x.sendBinary(proto.DataFrame(st.id, buf[:read])); serr != nil {
				st.sendFailed()
				return
			}
		}
		if err != nil {
			st.close(proto.StreamReasonUpstreamClosed, true)
			return
		}
	}
}

// waitSendWindow waits until the gateway's window allows sending, and returns how many
// bytes one frame may carry.
func (st *stream) waitSendWindow() (int, bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	for st.sendWindow <= 0 && !st.closed {
		st.cond.Wait()
	}
	if st.closed {
		return 0, false
	}
	return int(min(st.sendWindow, proto.StreamMaxFrameBytes)), true
}

// touch restarts the idle timer.
func (st *stream) touch() {
	st.mu.Lock()
	if st.idle != nil && !st.closed {
		st.idle.Reset(st.x.m.cfg.IdleTimeout)
	}
	st.mu.Unlock()
}

// close ends the stream once: it closes the host connection, frees the slot, logs the
// stream and, when notify is set, tells the gateway.
func (st *stream) close(reason string, notify bool) {
	st.mu.Lock()
	if st.closed {
		st.mu.Unlock()
		return
	}
	st.closed = true
	st.reason = reason
	st.notify = notify
	opened := st.state != stateDialing
	conn := st.conn
	for _, t := range st.timers {
		t.Stop()
	}
	if st.idle != nil {
		st.idle.Stop()
	}
	st.inbound = nil
	toHost, fromHost := st.toHost, st.fromHost
	st.cond.Broadcast()
	st.mu.Unlock()

	if conn != nil {
		_ = conn.Close()
	}
	st.x.remove(st.id)
	if !opened {
		// Still dialing, or stream_opened not yet written: dial's goroutine frees the slot
		// and answers the gateway.
		return
	}
	<-st.x.m.slots
	if notify {
		st.x.send(proto.StreamCloseMsg{Type: proto.TypeStreamClose, StreamID: st.id, Reason: reason})
	}
	closedAt := time.Now()
	slog.Info("browser stream closed", "stream_id", st.id, "tool", st.tool, "host", st.host, "reason", reason,
		"opened_at", st.openedAt.UTC().Format(time.RFC3339), "closed_at", closedAt.UTC().Format(time.RFC3339),
		"bytes_to_host", toHost, "bytes_from_host", fromHost)
}

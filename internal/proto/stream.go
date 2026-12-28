package proto

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

// Browser-reach streams carry a browser's TLS bytes between the Bridge Gateway and a host
// that a form tool lists for browser reach. Control messages are JSON text messages on
// the connector's WebSocket; bytes and flow control are binary WebSocket messages, one
// frame per message. None of them ever goes through the platform's message queues.
//
// A binary frame is a fixed header followed, for a data frame only, by its payload:
//
//	byte 0      frame type (FrameData or FrameWindow)
//	bytes 1-4   stream id, unsigned 32-bit, big endian, never 0
//	bytes 5-8   unsigned 32-bit, big endian: the payload length of a data frame, or the
//	            window increment of a window frame (which has no payload)
//
// Every receiver checks the header before it reads or allocates a payload.
const (
	// FrameData carries stream bytes; its header value is the payload length.
	FrameData byte = 1
	// FrameWindow grants the peer more bytes it may send; its header value is the
	// increment and the frame has no payload.
	FrameWindow byte = 2

	// FrameHeaderBytes is the size of a binary frame header.
	FrameHeaderBytes = 9
	// StreamMaxFrameBytes bounds a data frame's payload.
	StreamMaxFrameBytes = 64 << 10
	// StreamMaxControlBytes bounds a stream control message (JSON text).
	StreamMaxControlBytes = 4 << 10
	// StreamInitialWindowBytes is the first window each side grants per stream.
	StreamInitialWindowBytes = 256 << 10
	// StreamMaxWindowBytes bounds a stream's open window: no grant may raise it above.
	StreamMaxWindowBytes = 1 << 20
)

// Stream message types (JSON text messages).
const (
	TypeStreamOpen    = "stream_open"
	TypeStreamOpened  = "stream_opened"
	TypeStreamRefused = "stream_refused"
	TypeStreamClose   = "stream_close"
)

// Reasons carried by stream_refused and stream_close.
const (
	StreamReasonHostNotListed   = "host_not_listed"
	StreamReasonPortNotAllowed  = "port_not_allowed"
	StreamReasonNotSignedIn     = "not_signed_in"
	StreamReasonToolUnknown     = "tool_not_configured"
	StreamReasonCapacity        = "connector_busy"
	StreamReasonCriticalPatch   = "critical_patch_required"
	StreamReasonDialFailed      = "dial_failed"
	StreamReasonServerName      = "server_name_mismatch"
	StreamReasonProtocolError   = "protocol_error"
	StreamReasonIdleTimeout     = "idle_timeout"
	StreamReasonMaxDuration     = "max_duration"
	StreamReasonSessionEnded    = "session_ended"
	StreamReasonUpstreamClosed  = "upstream_closed"
	StreamReasonSendFailed      = "send_failed"
	StreamReasonPeerClosed      = "peer_closed"
	StreamReasonConnectionEnded = "connection_ended"
)

// StreamOpenMsg asks the connector to open a stream (gateway to connector). StreamWindow
// is the first window the gateway grants the connector for this stream.
type StreamOpenMsg struct {
	Type         string `json:"type"` // "stream_open"
	StreamID     uint32 `json:"stream_id"`
	Tool         string `json:"tool"`
	Host         string `json:"host"`
	Port         int    `json:"port"`
	StreamWindow uint32 `json:"stream_window"`
}

// StreamOpenedMsg reports an open stream (connector to gateway), with the first window the
// connector grants the gateway.
type StreamOpenedMsg struct {
	Type         string `json:"type"` // "stream_opened"
	StreamID     uint32 `json:"stream_id"`
	StreamWindow uint32 `json:"stream_window"`
}

// StreamRefusedMsg reports a stream that was not opened (connector to gateway).
type StreamRefusedMsg struct {
	Type     string `json:"type"` // "stream_refused"
	StreamID uint32 `json:"stream_id"`
	Reason   string `json:"reason"`
}

// StreamCloseMsg ends a stream (either way).
type StreamCloseMsg struct {
	Type     string `json:"type"` // "stream_close"
	StreamID uint32 `json:"stream_id"`
	Reason   string `json:"reason,omitempty"`
}

// FrameHeader is a decoded binary frame header.
type FrameHeader struct {
	Type     byte
	StreamID uint32
	// Value is the payload length of a data frame, or the increment of a window frame.
	Value uint32
}

// ErrFrameHeader is returned for a header that is malformed whatever its stream.
var ErrFrameHeader = errors.New("malformed stream frame header")

// FrameBoundError is a well-formed header whose value is over its bound: the stream it
// names must be closed with protocol_error, and the payload must not be read.
type FrameBoundError struct {
	StreamID uint32
	Detail   string
}

func (e *FrameBoundError) Error() string { return "stream frame over bound: " + e.Detail }

// ReadFrameHeader reads and checks a frame header from r. It never reads a payload.
func ReadFrameHeader(r io.Reader) (FrameHeader, error) {
	var buf [FrameHeaderBytes]byte
	if _, err := io.ReadFull(r, buf[:]); err != nil {
		return FrameHeader{}, ErrFrameHeader
	}
	h := FrameHeader{
		Type:     buf[0],
		StreamID: binary.BigEndian.Uint32(buf[1:5]),
		Value:    binary.BigEndian.Uint32(buf[5:9]),
	}
	if h.StreamID == 0 || (h.Type != FrameData && h.Type != FrameWindow) {
		return FrameHeader{}, ErrFrameHeader
	}
	switch {
	case h.Type == FrameData && (h.Value == 0 || h.Value > StreamMaxFrameBytes):
		return h, &FrameBoundError{StreamID: h.StreamID, Detail: fmt.Sprintf("data length %d", h.Value)}
	case h.Type == FrameWindow && (h.Value == 0 || h.Value > StreamMaxWindowBytes):
		return h, &FrameBoundError{StreamID: h.StreamID, Detail: fmt.Sprintf("window increment %d", h.Value)}
	}
	return h, nil
}

// AppendFrameHeader appends an encoded header to dst.
func AppendFrameHeader(dst []byte, h FrameHeader) []byte {
	dst = append(dst, h.Type)
	dst = binary.BigEndian.AppendUint32(dst, h.StreamID)
	return binary.BigEndian.AppendUint32(dst, h.Value)
}

// DataFrame encodes a data frame. The caller keeps payload within StreamMaxFrameBytes.
func DataFrame(streamID uint32, payload []byte) []byte {
	out := make([]byte, 0, FrameHeaderBytes+len(payload))
	out = AppendFrameHeader(out, FrameHeader{Type: FrameData, StreamID: streamID, Value: uint32(len(payload))})
	return append(out, payload...)
}

// WindowFrame encodes a window frame.
func WindowFrame(streamID, increment uint32) []byte {
	return AppendFrameHeader(make([]byte, 0, FrameHeaderBytes), FrameHeader{Type: FrameWindow, StreamID: streamID, Value: increment})
}

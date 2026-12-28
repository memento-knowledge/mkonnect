package ws

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/memento-knowledge/mkonnect/internal/browserreach"
	"github.com/memento-knowledge/mkonnect/internal/gateway"
	"github.com/memento-knowledge/mkonnect/internal/proto"
)

// browserHostDialTimeout bounds each browser-host dial of a test_connection.
const browserHostDialTimeout = 5 * time.Second

// browserHostPort is the only port a browser host is reached on.
const browserHostPort = 443

// SetBrowserReach provides the manager that serves stream_open, stream_close and the
// binary stream frames. Without it stream_open is refused as tool_not_configured.
func (c *Client) SetBrowserReach(m *browserreach.Manager) {
	c.browserReach = m
}

// CriticalPatchRequired reports whether the gateway asked for a critical update, which
// suspends new tool dispatch and new streams.
func (c *Client) CriticalPatchRequired() bool {
	return c.criticalPatchRequired.Load()
}

// attachBrowserReach starts serving streams on a new connection.
func (c *Client) attachBrowserReach(ctx context.Context, s gateway.Sender) {
	if c.browserReach == nil {
		return
	}
	bs, ok := s.(browserreach.Sender)
	if !ok {
		slog.Warn("gateway sender cannot write binary messages; browser reach is off for this connection")
		return
	}
	c.browserReach.Attach(ctx, bs)
}

// dispatchStreamOpen serves a stream_open, refusing it when browser reach is not set up.
func (c *Client) dispatchStreamOpen(ctx context.Context, s gateway.Sender, raw json.RawMessage) {
	if mux := c.currentMux(); mux != nil {
		mux.HandleOpen(raw)
		return
	}
	var msg proto.StreamOpenMsg
	if len(raw) > proto.StreamMaxControlBytes || json.Unmarshal(raw, &msg) != nil || msg.StreamID == 0 {
		return
	}
	sctx, cancel := context.WithTimeout(ctx, connectionStatusTimeout)
	defer cancel()
	if err := s.Send(sctx, proto.StreamRefusedMsg{Type: proto.TypeStreamRefused, StreamID: msg.StreamID, Reason: proto.StreamReasonToolUnknown}); err != nil {
		slog.Warn("failed to send stream_refused", "err", err)
	}
}

func (c *Client) dispatchStreamClose(raw json.RawMessage) {
	if mux := c.currentMux(); mux != nil {
		mux.HandleClose(raw)
	}
}

// HandleBinary serves the binary stream frames (gateway.BinaryHandler).
func (c *Client) HandleBinary(_ context.Context, _ gateway.Sender, r io.Reader) {
	if mux := c.currentMux(); mux != nil {
		mux.HandleBinary(r)
	}
}

func (c *Client) currentMux() *browserreach.Mux {
	if c.browserReach == nil {
		return nil
	}
	return c.browserReach.Current()
}

// probeBrowserHosts dials each browser host on port 443, in parallel, and reports each one.
// Only a TCP connection is made: no TLS and no request.
func probeBrowserHosts(ctx context.Context, hosts []string) []proto.BrowserHostReach {
	out := make([]proto.BrowserHostReach, len(hosts))
	var wg sync.WaitGroup
	for i, h := range hosts {
		wg.Add(1)
		go func() {
			defer wg.Done()
			out[i] = probeBrowserHost(ctx, h)
		}()
	}
	wg.Wait()
	return out
}

func probeBrowserHost(ctx context.Context, host string) proto.BrowserHostReach {
	dctx, cancel := context.WithTimeout(ctx, browserHostDialTimeout)
	defer cancel()
	conn, err := (&net.Dialer{}).DialContext(dctx, "tcp", net.JoinHostPort(host, strconv.Itoa(browserHostPort)))
	if err != nil {
		status := "unreachable"
		if errors.Is(dctx.Err(), context.DeadlineExceeded) || os.IsTimeout(err) {
			status = "timeout"
		}
		return proto.BrowserHostReach{Host: host, Status: status, Diagnostic: safeDiagnostic(err)}
	}
	_ = conn.Close()
	return proto.BrowserHostReach{Host: host, Status: "reachable"}
}

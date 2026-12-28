package ws

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/memento-knowledge/mkonnect/internal/proto"
)

func TestTestConnectionReportsEachBrowserHost(t *testing.T) {
	f := newWebFixture(t)
	cred, _ := f.client.credsStore.Get("webapp")
	// .invalid never resolves (RFC 6761), so the dial fails without leaving the machine.
	cred.Form.BrowserHosts = []string{"app.example.invalid", "api.example.invalid"}
	if err := f.client.credsStore.Set("webapp", cred); err != nil {
		t.Fatal(err)
	}
	result := f.client.probePlugin(context.Background(), "webapp")
	if result.Status != "connected" {
		t.Fatalf("the sign-in test must still run: %+v", result)
	}
	if len(result.BrowserHosts) != 2 {
		t.Fatalf("each browser host must be reported, got %+v", result.BrowserHosts)
	}
	for i, want := range []string{"app.example.invalid", "api.example.invalid"} {
		got := result.BrowserHosts[i]
		if got.Host != want || got.Status != "unreachable" || got.Diagnostic != "DNS resolution failed" {
			t.Fatalf("browser host %d = %+v", i, got)
		}
	}
}

func TestTestConnectionWithoutBrowserHostsReportsNone(t *testing.T) {
	f := newWebFixture(t)
	result := f.client.probePlugin(context.Background(), "webapp")
	if result.BrowserHosts != nil {
		t.Fatalf("a tool without browser hosts reports none, got %+v", result.BrowserHosts)
	}
}

func TestStreamOpenWithoutBrowserReachIsRefused(t *testing.T) {
	f := newWebFixture(t)
	raw, _ := json.Marshal(proto.StreamOpenMsg{Type: proto.TypeStreamOpen, StreamID: 4, Tool: "webapp", Host: "app.example.test", Port: 443, StreamWindow: proto.StreamInitialWindowBytes})
	f.client.HandleMessage(context.Background(), f.sender, proto.TypeStreamOpen, raw)
	got, ok := f.sender.next(t).(proto.StreamRefusedMsg)
	if !ok || got.StreamID != 4 || got.Reason != proto.StreamReasonToolUnknown {
		t.Fatalf("got %#v", got)
	}
	raw, _ = json.Marshal(proto.StreamCloseMsg{Type: proto.TypeStreamClose, StreamID: 4})
	f.client.HandleMessage(context.Background(), f.sender, proto.TypeStreamClose, raw)
	f.sender.none(t)
}

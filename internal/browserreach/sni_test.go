package browserreach

import (
	"crypto/tls"
	"io"
	"net"
	"testing"
	"time"
)

// firstRecord returns the first TLS record a Go client sends for serverName.
func firstRecord(t *testing.T, serverName string) []byte {
	t.Helper()
	client, server := net.Pipe()
	go func() {
		c := tls.Client(client, &tls.Config{ServerName: serverName, InsecureSkipVerify: serverName == ""}) //nolint:gosec // test: only the hello is read
		_ = c.SetDeadline(time.Now().Add(5 * time.Second))
		_ = c.Handshake()
	}()
	header := make([]byte, tlsRecordHeaderBytes)
	if _, err := io.ReadFull(server, header); err != nil {
		t.Fatal(err)
	}
	n, ok, err := recordLength(header)
	if err != nil || !ok {
		t.Fatalf("record header: %v %v", ok, err)
	}
	rec := make([]byte, n)
	copy(rec, header)
	if _, err := io.ReadFull(server, rec[tlsRecordHeaderBytes:]); err != nil {
		t.Fatal(err)
	}
	_ = server.Close()
	return rec
}

func TestClientHelloServerName(t *testing.T) {
	rec := firstRecord(t, "App.Example.test")
	name, err := clientHelloServerName(rec)
	if err != nil {
		t.Fatal(err)
	}
	if name != "app.example.test" {
		t.Fatalf("server name = %q", name)
	}
}

func TestClientHelloWithoutServerName(t *testing.T) {
	rec := firstRecord(t, "")
	if _, err := clientHelloServerName(rec); err == nil {
		t.Fatal("a hello without a server name must be refused")
	}
}

func TestClientHelloTruncatedOrNotTLS(t *testing.T) {
	rec := firstRecord(t, "app.example.test")
	if _, err := clientHelloServerName(rec[:tlsRecordHeaderBytes+20]); err == nil {
		t.Fatal("a hello cut before its extensions must be refused")
	}
	if _, _, err := recordLength([]byte("GET / HTTP/1.1\r\n")); err == nil {
		t.Fatal("plain HTTP is not a TLS record")
	}
	if _, _, err := recordLength([]byte{tlsContentHandshake, 3, 1, 0x40, 0x01}); err == nil {
		t.Fatal("a record longer than the plaintext limit must be refused")
	}
	if _, ok, err := recordLength([]byte{tlsContentHandshake, 3}); ok || err != nil {
		t.Fatal("an incomplete header waits for more bytes")
	}
}

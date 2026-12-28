package browserreach

import (
	"encoding/binary"
	"errors"
	"strings"
)

const (
	tlsRecordHeaderBytes = 5
	// tlsMaxPlaintextRecord is the largest TLS plaintext record body (RFC 8446 §5.1); a
	// ClientHello is sent in plaintext records.
	tlsMaxPlaintextRecord = 1 << 14
	tlsContentHandshake   = 22
	tlsHandshakeHello     = 1
	tlsExtServerName      = 0
	tlsServerNameHost     = 0
)

var errNotClientHello = errors.New("first record is not a TLS ClientHello")

// recordLength returns the total length (header included) of the TLS record that buf
// starts with, once its header is in buf. ok is false while the header is incomplete.
func recordLength(buf []byte) (n int, ok bool, err error) {
	if len(buf) < tlsRecordHeaderBytes {
		return 0, false, nil
	}
	if buf[0] != tlsContentHandshake {
		return 0, false, errNotClientHello
	}
	body := int(binary.BigEndian.Uint16(buf[3:5]))
	if body == 0 || body > tlsMaxPlaintextRecord {
		return 0, false, errNotClientHello
	}
	return tlsRecordHeaderBytes + body, true, nil
}

// clientHelloServerName returns the host_name of the server_name extension in the
// ClientHello carried by record (one whole TLS record, header included), lower-cased.
// A ClientHello cut short by the record's end is read as far as it goes; a server name
// that is not inside the first record is not found.
func clientHelloServerName(record []byte) (string, error) {
	r := reader(record[tlsRecordHeaderBytes:])
	if t, ok := r.u8(); !ok || t != tlsHandshakeHello {
		return "", errNotClientHello
	}
	if !r.skip(3 + 2 + 32) { // handshake length, legacy_version, random
		return "", errNotClientHello
	}
	if !r.skipVec8() || !r.skipVec16() || !r.skipVec8() { // session id, cipher suites, compression
		return "", errNotClientHello
	}
	exts, ok := r.vec16()
	if !ok {
		return "", errNotClientHello
	}
	for len(exts) > 0 {
		typ, ok1 := exts.u16()
		data, ok2 := exts.vec16()
		if !ok1 || !ok2 {
			return "", errNotClientHello
		}
		if typ == tlsExtServerName {
			return serverNameFromExtension(data)
		}
	}
	return "", errors.New("ClientHello has no server name")
}

func serverNameFromExtension(data reader) (string, error) {
	list, ok := data.vec16()
	if !ok {
		return "", errNotClientHello
	}
	for len(list) > 0 {
		nameType, ok1 := list.u8()
		name, ok2 := list.vec16()
		if !ok1 || !ok2 {
			return "", errNotClientHello
		}
		if nameType == tlsServerNameHost {
			return strings.ToLower(string(name)), nil
		}
	}
	return "", errors.New("ClientHello has no host name")
}

// reader consumes big-endian TLS fields from a byte slice.
type reader []byte

func (r *reader) u8() (byte, bool) {
	if len(*r) < 1 {
		return 0, false
	}
	v := (*r)[0]
	*r = (*r)[1:]
	return v, true
}

func (r *reader) u16() (uint16, bool) {
	if len(*r) < 2 {
		return 0, false
	}
	v := binary.BigEndian.Uint16(*r)
	*r = (*r)[2:]
	return v, true
}

func (r *reader) skip(n int) bool {
	if len(*r) < n {
		return false
	}
	*r = (*r)[n:]
	return true
}

func (r *reader) vec16() (reader, bool) {
	n, ok := r.u16()
	if !ok || len(*r) < int(n) {
		return nil, false
	}
	v := (*r)[:n]
	*r = (*r)[n:]
	return v, true
}

func (r *reader) skipVec8() bool {
	n, ok := r.u8()
	return ok && r.skip(int(n))
}

func (r *reader) skipVec16() bool {
	_, ok := r.vec16()
	return ok
}

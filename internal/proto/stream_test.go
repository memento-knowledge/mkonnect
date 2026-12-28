package proto

import (
	"bytes"
	"errors"
	"testing"
)

func TestFrameHeaderRoundTrip(t *testing.T) {
	frame := DataFrame(7, []byte("hello"))
	r := bytes.NewReader(frame)
	h, err := ReadFrameHeader(r)
	if err != nil {
		t.Fatal(err)
	}
	if h.Type != FrameData || h.StreamID != 7 || h.Value != 5 {
		t.Fatalf("header = %+v", h)
	}
	if rest := frame[FrameHeaderBytes:]; string(rest) != "hello" || r.Len() != 5 {
		t.Fatal("the header read must leave the payload unread")
	}
	h, err = ReadFrameHeader(bytes.NewReader(WindowFrame(9, 1024)))
	if err != nil || h.Type != FrameWindow || h.StreamID != 9 || h.Value != 1024 {
		t.Fatalf("window header = %+v, %v", h, err)
	}
}

func TestFrameHeaderRefusals(t *testing.T) {
	header := func(typ byte, id, value uint32) []byte {
		return AppendFrameHeader(nil, FrameHeader{Type: typ, StreamID: id, Value: value})
	}
	malformed := map[string][]byte{
		"short":        {FrameData, 0, 0},
		"stream id 0":  header(FrameData, 0, 1),
		"unknown type": header(9, 1, 1),
	}
	for name, b := range malformed {
		if _, err := ReadFrameHeader(bytes.NewReader(b)); !errors.Is(err, ErrFrameHeader) {
			t.Errorf("%s: err = %v, want ErrFrameHeader", name, err)
		}
	}
	overBound := map[string][]byte{
		"empty data":       header(FrameData, 3, 0),
		"data over 64 KiB": header(FrameData, 3, StreamMaxFrameBytes+1),
		"zero window":      header(FrameWindow, 3, 0),
		"window over 1MiB": header(FrameWindow, 3, StreamMaxWindowBytes+1),
	}
	for name, b := range overBound {
		_, err := ReadFrameHeader(bytes.NewReader(b))
		var bound *FrameBoundError
		if !errors.As(err, &bound) || bound.StreamID != 3 {
			t.Errorf("%s: err = %v, want a FrameBoundError for stream 3", name, err)
		}
	}
	if _, err := ReadFrameHeader(bytes.NewReader(header(FrameData, 3, StreamMaxFrameBytes))); err != nil {
		t.Fatalf("a frame of exactly the bound is allowed: %v", err)
	}
}

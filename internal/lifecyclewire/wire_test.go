package lifecyclewire

import (
	"bytes"
	"errors"
	"strings"
	"testing"
)

func TestProtocol(t *testing.T) {
	tests := []struct {
		json string
		msg  Message
	}{
		{`{"type":"subscribe"}`, Message{Type: Subscribe}},
		{`{"type":"challenge","nonce":"a1"}`, Message{Type: Challenge, Nonce: "a1"}},
		{`{"type":"confirm","nonce":"a1"}`, Message{Type: Confirm, Nonce: "a1"}},
		{`{"type":"subscribed"}`, Message{Type: Subscribed}},
		{`{"type":"busy"}`, Message{Type: Busy}},
		{`{"type":"quiesce","id":"1"}`, Message{Type: Quiesce, ID: "1"}},
		{`{"type":"quiesced","id":"1"}`, Message{Type: Quiesced, ID: "1"}},
		{`{"type":"resume","id":"1"}`, Message{Type: Resume, ID: "1"}},
		{`{"type":"restore","id":"1"}`, Message{Type: Restore, ID: "1"}},
		{`{"type":"ready","id":"1","event":"resume"}`, Message{Type: Ready, ID: "1", Event: Resume}},
		{`{"type":"error","id":"1","event":"restore","message":"refresh failed"}`, Message{Type: Error, ID: "1", Event: Restore, Message: "refresh failed"}},
	}
	for _, tc := range tests {
		m, err := Decode([]byte(tc.json))
		if err != nil || m != tc.msg {
			t.Fatalf("decode %s = %#v, %v", tc.json, m, err)
		}
		b, err := Encode(tc.msg)
		if err != nil || string(b) != tc.json {
			t.Fatalf("encode %#v = %q, %v", tc.msg, b, err)
		}
	}
}

func TestMalformed(t *testing.T) {
	for _, b := range [][]byte{
		[]byte("{"), []byte(`{"type":"subscribe"}{}`), {0xff},
		[]byte(`{"type":"confirm"}`), []byte(`{"type":"quiesced"}`),
		[]byte(`{"type":"ready","id":"r","event":"quiesce"}`),
		[]byte(`{"type":"error","event":"resume","message":"missing round"}`),
		bytes.Repeat([]byte{' '}, MaxPacket+1),
	} {
		if _, err := Decode(b); !errors.Is(err, ErrProtocol) {
			t.Fatalf("Decode accepted invalid packet: %q", b)
		}
	}
	if _, err := Encode(Message{Type: Error, Message: strings.Repeat("x", MaxPacket)}); !errors.Is(err, ErrProtocol) {
		t.Fatalf("oversized output: %v", err)
	}
}

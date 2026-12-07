// Package lifecyclewire defines the v1 guest-local lifecycle socket protocol.
package lifecyclewire

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"unicode/utf8"
)

const (
	Address   = "@sandbox.lifecycle.v1"
	MaxPacket = 4096

	Subscribe  = "subscribe"
	Challenge  = "challenge"
	Confirm    = "confirm"
	Subscribed = "subscribed"
	Busy       = "busy"
	Quiesce    = "quiesce"
	Quiesced   = "quiesced"
	Resume     = "resume"
	Restore    = "restore"
	Ready      = "ready"
	Error      = "error"
)

var ErrProtocol = errors.New("invalid lifecycle packet")

type Message struct {
	Type    string `json:"type"`
	ID      string `json:"id,omitempty"`
	Nonce   string `json:"nonce,omitempty"`
	Event   string `json:"event,omitempty"`
	Message string `json:"message,omitempty"`
}

func (m Message) valid() bool {
	switch m.Type {
	case Subscribe, Subscribed, Busy:
		return true
	case Challenge, Confirm:
		return m.Nonce != ""
	case Quiesce, Quiesced, Resume, Restore:
		return m.ID != ""
	case Ready:
		return m.ID != "" && (m.Event == Resume || m.Event == Restore)
	case Error:
		if m.ID == "" {
			return m.Event == "" && m.Message != ""
		}
		return m.Message != "" && (m.Event == Quiesce || m.Event == Resume || m.Event == Restore)
	}
	return false
}

func Encode(m Message) ([]byte, error) {
	if !m.valid() {
		return nil, fmt.Errorf("%w: invalid fields for %q", ErrProtocol, m.Type)
	}
	b, err := json.Marshal(m)
	if len(b) > MaxPacket {
		return nil, fmt.Errorf("%w: packet exceeds %d bytes", ErrProtocol, MaxPacket)
	}
	return b, err
}

func Decode(b []byte) (Message, error) {
	var m Message
	if len(b) > MaxPacket || !utf8.Valid(b) {
		return m, ErrProtocol
	}
	if err := json.Unmarshal(b, &m); err != nil || !m.valid() {
		return Message{}, ErrProtocol
	}
	return m, nil
}

// Read consumes exactly one unixpacket record. An extra byte detects oversized
// records even on systems that return a truncated payload.
func Read(conn *net.UnixConn) (Message, error) {
	var packet [MaxPacket + 1]byte
	n, err := conn.Read(packet[:])
	if err != nil {
		return Message{}, err
	}
	return Decode(packet[:n])
}

func Write(conn *net.UnixConn, m Message) error {
	b, err := Encode(m)
	if err != nil {
		return err
	}
	n, err := conn.Write(b)
	if err == nil && n != len(b) {
		return io.ErrShortWrite
	}
	return err
}

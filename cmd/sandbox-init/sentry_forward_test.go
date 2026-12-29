package main

import (
	"bytes"
	"errors"
	"io"
	"net"
	"os"
	"testing"
	"time"

	"github.com/kuasar-sandbox/guest-runtime/pkg/guestabi/fwd"
	yamux "github.com/libp2p/go-yamux/v5"
)

func newForwardClient(t *testing.T) (string, *yamux.Session, *os.File, <-chan error) {
	t.Helper()
	ep, write, read, done := newRelayFixture(t, "--forward")
	var marker [11]byte
	if _, err := io.ReadFull(read, marker[:]); err != nil || string(marker[:]) != "KFORWARD/1\n" {
		t.Fatalf("relay preface %q: %v", marker, err)
	}
	cfg := yamux.DefaultConfig()
	cfg.MaxStreamWindowSize = cfg.InitialStreamWindowSize
	s, err := yamux.Client(&relayPipes{read, write}, cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return ep.guest, s, write, done
}

func forwardOpener(t *testing.T, name string, client *yamux.Session) func() (*yamux.Stream, *net.UnixConn) {
	t.Helper()
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: name, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	deadline := time.Now().Add(3 * time.Second)
	if err := listener.SetDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	return func() (*yamux.Stream, *net.UnixConn) {
		t.Helper()
		c, err := client.OpenStream(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		g, err := listener.AcceptUnix()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Close(); _ = g.Close() })
		if err := g.SetDeadline(deadline); err != nil {
			t.Fatal(err)
		}
		if err := c.SetDeadline(deadline); err != nil {
			t.Fatal(err)
		}
		return c, g
	}
}

// Race the shared session teardown with both directions of an active
// stream. A sibling connection must still finish before retirement.
func TestRaceSentryForward(t *testing.T) {
	name, client, stdin, done := newForwardClient(t)
	open := forwardOpener(t, name, client)
	// Withhold reads on the first stream until it fills its own receive
	// window. A separate open must still reach a fresh Unix connection.
	slow, blocked := open()
	stopped := make(chan error, 2)
	data := make([]byte, 4<<20)
	for _, peer := range []net.Conn{slow, blocked} {
		go func() {
			_, err := peer.Write(data)
			stopped <- err
		}()
	}
	for _, peer := range []net.Conn{slow, blocked} {
		var one [1]byte
		if _, err := io.ReadFull(peer, one[:]); err != nil {
			t.Fatal(err)
		}
	}
	fast, guest := open()
	request := []byte("distinct connection")
	if _, err := fast.Write(request); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, len(request))
	if _, err := io.ReadFull(guest, buf); err != nil || !bytes.Equal(buf, request) {
		t.Fatalf("guest received %q: %v", buf, err)
	}
	if _, err := guest.Write([]byte("reply")); err != nil {
		t.Fatal(err)
	}
	_ = guest.Close()
	if got, err := io.ReadAll(fast); err != nil || string(got) != "reply" {
		t.Fatalf("host received %q: %v", got, err)
	}

	// Host cancellation must also release active streams and Unix writers.
	if err := stdin.Close(); err != nil {
		t.Fatal(err)
	}
	waitForRelay(t, done)
	for range 2 {
		select {
		case err := <-stopped:
			var timeout net.Error
			if err == nil || (errors.As(err, &timeout) && timeout.Timeout()) {
				t.Fatalf("blocked writer: %v", err)
			}
		case <-time.After(time.Second):
			t.Fatal("relay left a writer blocked")
		}
	}
}

// A cancelled pending dial must not delay suspension until the 5s dial
// timeout, even when the listener never starts.
func TestSentryForwardPendingDial(t *testing.T) {
	_, client, stdin, done := newForwardClient(t)
	stream, err := client.OpenStream(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err := stream.SetReadDeadline(time.Now().Add(20 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	var timeout net.Error
	if _, err := stream.Read(make([]byte, 1)); !errors.As(err, &timeout) || !timeout.Timeout() {
		t.Fatalf("stream terminated before listener startup: %v", err)
	}
	if err := stdin.Close(); err != nil {
		t.Fatal(err)
	}
	waitForRelay(t, done)
}

func TestSentryForwardBoundary(t *testing.T) {
	for _, args := range [][]string{
		{"--forward", "/tmp/socket"},
		{"--forward", "@kuasar-id-guest"},
		{"--forward", "0123456789abcdef0123456789abcdef", "extra"},
	} {
		if err := runSentryRelay(args, nil, nil); err == nil {
			t.Fatalf("accepted %q", args)
		}
	}
}

// Race either endpoint disconnecting with two saturated directions. A FIN
// alone cannot wake the remote writer. Conversely, an unconditional reset
// on success would discard the payload queued behind a peer's half-close.
func TestRaceSentryForwardReset(t *testing.T) {
	name, client, stdin, done := newForwardClient(t)
	dial := forwardOpener(t, name, client)
	open := func() (*net.UnixConn, *net.UnixConn, func()) {
		t.Helper()
		stream, guest := dial()
		left, right := socketpairFDs(t)
		wrap := func(fd int) *net.UnixConn {
			file := os.NewFile(uintptr(fd), "local")
			defer file.Close()
			c, err := net.FileConn(file)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { c.Close() })
			return c.(*net.UnixConn)
		}
		local := wrap(left)
		host := fwd.NewRelay(stream, wrap(right))
		stop := make(chan struct{})
		go func() { host.Run(); close(stop) }()
		if err := local.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
			t.Fatal(err)
		}
		return local, guest, func() {
			t.Helper()
			deadline := time.NewTimer(2 * time.Second)
			defer deadline.Stop()
			select {
			case <-stop:
			case <-deadline.C:
				t.Fatal("host relay still active")
			}
			// On remote reset yamux wakes the relay before removing the
			// stream. Wait for both events within the same shutdown budget.
			for n := client.NumStreams(); n != 0; n = client.NumStreams() {
				select {
				case <-deadline.C:
					t.Fatalf("streams still registered: %d", n)
				case <-time.After(time.Millisecond):
				}
			}
		}
	}

	var frame bytes.Buffer
	if err := fwd.WriteFrame(&frame, fwd.Frame{Type: fwd.FrameData, Payload: make([]byte, fwd.DataChunk)}); err != nil {
		t.Fatal(err)
	}
	payload := bytes.Repeat(frame.Bytes(), 128)
	for _, side := range []string{"host", "guest"} {
		local, guest, join := open()
		for _, peer := range []*net.UnixConn{local, guest} {
			// Allow the first window to cross before testing for backpressure.
			if _, err := peer.Write(payload[:256<<10]); err != nil {
				t.Fatal(err)
			}
			if err := peer.SetWriteDeadline(time.Now().Add(100 * time.Millisecond)); err != nil {
				t.Fatal(err)
			}
			if _, err := peer.Write(payload[256<<10:]); !errors.Is(err, os.ErrDeadlineExceeded) {
				t.Fatalf("expected full window, got %v", err)
			}
		}
		failed, other := local, guest
		if side == "guest" {
			failed, other = guest, local
		}
		_ = failed.Close()
		join()
		if err := other.SetWriteDeadline(time.Now().Add(time.Second)); err != nil {
			t.Fatal(err)
		}
		if _, err := other.Write(payload); err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("writer still connected after %s failure: %v", side, err)
		}
	}

	// Reuse the same session but let the peer half-close *first*.
	local, guest, join := open()
	if err := fwd.WriteFrame(guest, fwd.Frame{Type: fwd.FrameEOF}); err != nil {
		t.Fatal(err)
	}
	if _, err := local.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Fatalf("half-close failed: %v", err)
	}
	tail := bytes.Repeat([]byte("S"), 128<<10)
	if _, err := local.Write(tail); err != nil {
		t.Fatal(err)
	}
	if err := local.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	join()
	var recv bytes.Buffer
	for {
		frame, err := fwd.ReadFrame(guest)
		if err != nil {
			t.Fatal(err)
		}
		if frame.Type == fwd.FrameEOF {
			break
		}
		if frame.Type != fwd.FrameData {
			t.Fatalf("unexpected type %d", frame.Type)
		}
		recv.Write(frame.Payload)
	}
	if !bytes.Equal(recv.Bytes(), tail) {
		t.Fatalf("missing tail: got=%d", recv.Len())
	}
	_ = stdin.Close()
	waitForRelay(t, done)
}

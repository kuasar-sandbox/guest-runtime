package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	"sync"
	"time"

	yamux "github.com/libp2p/go-yamux/v5"
	"golang.org/x/sys/unix"
)

// Each stream carries one ordinary connect handshake followed by fwd frames.
// Only the trusted Host can open streams. The endpoint always comes from the
// validated Sentry instance ID, never from untrusted application data.
func runSentryForward(guest string, in, out *os.File) error {
	r, err := pollableRelayPipe(in)
	if err != nil {
		return err
	}
	defer r.Close()
	w, err := pollableRelayPipe(out)
	if err != nil {
		return err
	}
	defer w.Close()
	pipes := &relayPipes{r, w}
	if _, err := io.WriteString(w, "KFORWARD/1\n"); err != nil {
		return err
	}
	cfg := yamux.DefaultConfig()
	cfg.EnableKeepAlive = false
	cfg.LogOutput = io.Discard              // Report terminal failures without protocol data.
	cfg.MaxIncomingStreams = math.MaxUint32 // Admission belongs to the trusted Host.
	cfg.WriteCoalesceDelay = 0
	cfg.MaxStreamWindowSize = cfg.InitialStreamWindowSize
	session, err := yamux.Server(pipes, cfg, nil)
	if err != nil {
		return err
	}

	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	defer func() {
		cancel()
		session.Close()
		wg.Wait()
	}()
	for {
		stream, err := session.AcceptStream()
		if err != nil {
			// The host retires both pipes, possibly in the middle of a
			// frame. In all cases discard the session and every stream.
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
				errors.Is(err, unix.EPIPE) || errors.Is(err, yamux.ErrSessionShutdown) {
				return nil
			}
			return fmt.Errorf("forward session ended (%T)", err)
		}
		wg.Go(func() { bridgeSentryForward(ctx, guest, stream) })
	}
}

// The Sentry listener may still be starting, or its accept queue may fill
// during a burst. Only retry the local dial, before sending any ABI bytes.
func dialSentryForward(ctx context.Context, guest string) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, vsockDialDeadline)
	defer cancel()
	var d net.Dialer
	for delay := vsockDialStart; ; delay = min(delay*2, vsockDialMax) {
		c, err := d.DialContext(ctx, "unix", guest)
		if !errors.Is(err, unix.EAGAIN) && !errors.Is(err, unix.ECONNREFUSED) {
			return c, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(delay):
		}
	}
}

func bridgeSentryForward(ctx context.Context, guest string, stream *yamux.Stream) {
	conn, err := dialSentryForward(ctx, guest)
	if err != nil {
		if ctx.Err() == nil {
			// Log only the failure class, never the instance address or payload.
			var errno unix.Errno
			switch {
			case errors.As(err, &errno):
				logf("sentry-relay: forward dial errno=%d", errno)
			case errors.Is(err, context.DeadlineExceeded):
				logf("sentry-relay: forward dial timeout")
			default:
				logf("sentry-relay: forward dial failed (%T)", err)
			}
		}
		_ = stream.Reset()
		return
	}
	// A blocked Unix write must also unblock when the Host retires the relay.
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	// fwd carries half-close in-band. On a failed copy reset this stream
	// to wake a Host writer blocked on a full window. A clean EOF must
	// still let the remote reader drain its queued frames.
	done := make(chan error, 2)
	pump := func(dst io.Writer, src io.Reader) {
		_, err := io.Copy(dst, src)
		done <- err
	}
	go pump(conn, stream)
	go pump(stream, conn)
	first := <-done
	_ = conn.Close()
	if first != nil {
		_ = stream.Reset()
	} else {
		_ = stream.Close()
	}
	<-done
}

// Inherited stdin/stdout can be blocking files. Give Go's poller ownership
// of a nonblocking duplicate so Close and write deadlines interrupt I/O.
func pollableRelayPipe(f *os.File) (*os.File, error) {
	fd, err := unix.FcntlInt(f.Fd(), unix.F_DUPFD_CLOEXEC, 3)
	if err != nil {
		return nil, err
	}
	if err := unix.SetNonblock(fd, true); err != nil {
		unix.Close(fd)
		return nil, err
	}
	_ = f.Close()
	return os.NewFile(uintptr(fd), f.Name()), nil
}

type relayPipes struct{ in, out *os.File }

func (p *relayPipes) Read(b []byte) (int, error)         { return p.in.Read(b) }
func (p *relayPipes) Write(b []byte) (int, error)        { return p.out.Write(b) }
func (p *relayPipes) Close() error                       { return errors.Join(p.in.Close(), p.out.Close()) }
func (p *relayPipes) LocalAddr() net.Addr                { return &net.UnixAddr{Net: "pipe", Name: "guest"} }
func (p *relayPipes) RemoteAddr() net.Addr               { return &net.UnixAddr{Net: "pipe", Name: "host"} }
func (p *relayPipes) SetReadDeadline(d time.Time) error  { return p.in.SetReadDeadline(d) }
func (p *relayPipes) SetWriteDeadline(d time.Time) error { return p.out.SetWriteDeadline(d) }
func (p *relayPipes) SetDeadline(d time.Time) error {
	return errors.Join(p.SetReadDeadline(d), p.SetWriteDeadline(d))
}

package main

import (
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"time"

	"golang.org/x/sys/unix"
)

// Each --host relay serves a single dial, then gives up its listening name.
// Simultaneous dials can be queued on the retiring listener. Do not send any
// Guest ABI bytes until the relay has accepted this exact connection. The
// private marker is consumed here and never appears on the Host stream.
const relayAccepted = 1

func dialSentryHost(name string, deadline time.Time) (*vsockConn, error) {
	var lastErr error
	for time.Now().Before(deadline) {
		fd, err := unix.Socket(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_NONBLOCK|unix.SOCK_CLOEXEC, 0)
		if err != nil {
			return nil, err
		}
		err = unix.Connect(fd, &unix.SockaddrUnix{Name: name})
		if err == nil {
			err = awaitRelay(fd, deadline)
		}
		if err == nil {
			if err = unix.SetNonblock(fd, false); err == nil {
				return &vsockConn{fd: fd}, nil
			}
		}
		_ = unix.Close(fd)
		if !errors.Is(err, unix.ECONNREFUSED) && !errors.Is(err, unix.ECONNRESET) &&
			!errors.Is(err, unix.EAGAIN) && !errors.Is(err, unix.EINTR) && !errors.Is(err, io.EOF) {
			return nil, err
		}
		lastErr = err
		time.Sleep(min(vsockDialMax, time.Until(deadline)))
	}
	return nil, fmt.Errorf("sentry relay dial deadline exceeded: %v", lastErr)
}

func awaitRelay(fd int, deadline time.Time) error {
	var b [1]byte
	for time.Now().Before(deadline) {
		poll := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
		_, err := unix.Poll(poll, int(max(1, time.Until(deadline).Milliseconds())))
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return err
		}
		n, err := unix.Read(fd, b[:])
		if errors.Is(err, unix.EINTR) || errors.Is(err, unix.EAGAIN) {
			continue
		}
		if err != nil {
			return err
		}
		if n == 0 {
			return io.EOF
		}
		if b[0] != relayAccepted {
			return errors.New("invalid sentry relay acknowledgement")
		}
		return nil
	}
	return os.ErrDeadlineExceeded
}

// The only relay arguments are a direction and an instance ID. runsc exec
// supplies separate stdin/stdout pipes, with diagnostics on stderr. Never
// forward arbitrary paths, inherited application descriptors or SCM_RIGHTS.
func runSentryRelay(args []string, in, out *os.File) error {
	if len(args) != 2 || (args[0] != "--host" && args[0] != "--guest" && args[0] != "--forward") {
		return errors.New("expected --host|--guest|--forward and instance ID")
	}
	endpoints, err := newSentryEndpoints(args[1])
	if err != nil {
		return err
	}
	if args[0] == "--forward" {
		return runSentryForward(endpoints.guest, in, out)
	}
	var conn *net.UnixConn
	if args[0] == "--host" {
		conn, err = acceptSentryRelay(endpoints.host, in)
		if errors.Is(err, io.EOF) {
			return nil // Host cancelled an idle listener before capture.
		}
	} else {
		conn, err = connectSentryRelay(endpoints.guest)
	}
	if err != nil {
		return err
	}
	defer conn.Close()
	if args[0] == "--host" {
		if _, err := conn.Write([]byte{relayAccepted}); err != nil {
			return err
		}
	}
	// Guest EOF ends the one-shot relay even if the host still holds stdin.
	// Host EOF half-closes the request so replies already in flight can drain.
	input := make(chan error, 1)
	output := make(chan error, 1)
	go func() {
		_, err := io.Copy(conn, in)
		if err == nil {
			err = conn.CloseWrite()
		}
		input <- err
	}()
	go func() {
		_, err := io.Copy(out, conn)
		output <- err
	}()
	select {
	case err := <-output:
		return err
	case err := <-input:
		if err != nil {
			return err
		}
		return <-output
	}
}

func connectSentryRelay(name string) (*net.UnixConn, error) {
	deadline := time.Now().Add(vsockDialDeadline)
	for {
		c, err := (&net.Dialer{Deadline: deadline}).Dial("unix", name)
		if err == nil {
			return c.(*net.UnixConn), nil
		}
		if !errors.Is(err, unix.ECONNREFUSED) || !time.Now().Before(deadline) {
			return nil, err
		}
		time.Sleep(vsockDialMax)
	}
}

func acceptSentryRelay(name string, in *os.File) (*net.UnixConn, error) {
	deadline := time.Now().Add(30 * time.Second)
	var listener *net.UnixListener
	for {
		var err error
		listener, err = net.ListenUnix("unix", &net.UnixAddr{Name: name, Net: "unix"})
		if err == nil {
			break
		}
		if !errors.Is(err, unix.EADDRINUSE) || !time.Now().Before(deadline) {
			return nil, err
		}
		time.Sleep(vsockDialMax)
	}
	defer listener.Close()
	for {
		// An idle relay has no bytes to read until the Guest speaks. Watch
		// for cancellation without consuming any Host protocol data.
		p := []unix.PollFd{{Fd: int32(in.Fd()), Events: unix.POLLRDHUP}}
		if _, err := unix.Poll(p, 0); err != nil && !errors.Is(err, unix.EINTR) {
			return nil, err
		}
		if p[0].Revents&(unix.POLLHUP|unix.POLLRDHUP|unix.POLLERR|unix.POLLNVAL) != 0 {
			return nil, io.EOF
		}
		if err := listener.SetDeadline(time.Now().Add(100 * time.Millisecond)); err != nil {
			return nil, err
		}
		conn, err := listener.AcceptUnix()
		if !errors.Is(err, os.ErrDeadlineExceeded) {
			return conn, err
		}
	}
}

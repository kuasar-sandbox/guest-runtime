package main

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"

	"golang.org/x/sys/unix"
)

// Once the inner supervisor is frozen it cannot report the last disconnect or
// Wait4. The outer checks kernel handles pinned to the prepared generation after
// freeze and storage sync, immediately before publishing the capture result.
// All copies belong to this one request and close before the Host receives EOF.
type hookWatch struct {
	send    *os.File
	recv    *net.UnixConn
	done    chan struct{}
	err     error
	members []watchedHook
}

type watchedHook struct {
	round   string
	pid     int32 // diagnostic PID as seen by the inner; never looked up by outer
	process int
	socket  int
}

func (m watchedHook) close() {
	_ = unix.Close(m.process)
	_ = unix.Close(m.socket)
}

func newHookWatch() (*hookWatch, error) {
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_SEQPACKET|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	send := os.NewFile(uintptr(fds[0]), "hook-watch-export")
	f := os.NewFile(uintptr(fds[1]), "hook-watch-receive")
	conn, err := net.FileConn(f)
	_ = f.Close()
	if err != nil {
		send.Close()
		return nil, err
	}
	w := &hookWatch{send: send, recv: conn.(*net.UnixConn), done: make(chan struct{})}
	go func() { defer close(w.done); w.err = w.receive(); _ = w.recv.Close() }()
	return w, nil
}

func (w *hookWatch) receive() error {
	var data [4 + 20]byte // inner PID and decimal uint64 round ID
	control := make([]byte, unix.CmsgSpace(2*4))
	for {
		n, nc, flags, _, err := w.recv.ReadMsgUnix(data[:], control)
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		msgs, err := unix.ParseSocketControlMessage(control[:nc])
		if err != nil {
			return err
		}
		var received []int
		for _, msg := range msgs {
			fds, err := unix.ParseUnixRights(&msg)
			if err != nil {
				break
			}
			received = append(received, fds...)
		}
		if n <= 4 || len(received) != 2 || flags&(unix.MSG_CTRUNC|unix.MSG_TRUNC) != 0 {
			for _, fd := range received {
				_ = unix.Close(fd)
			}
			return errors.New("invalid participant watch descriptors")
		}
		w.members = append(w.members, watchedHook{round: string(data[4:n]), pid: int32(binary.LittleEndian.Uint32(data[:])), process: received[0], socket: received[1]})
	}
}

func (w *hookWatch) close() {
	_ = w.send.Close()
	_ = w.recv.Close()
	<-w.done
	for _, m := range w.members {
		m.close()
	}
}

// Called after the private RPC has returned and relinquished its sending end.
func (w *hookWatch) finish() error {
	_ = w.send.Close()
	<-w.done
	return w.err
}

func (w *hookWatch) verify() error {
	var poll []unix.PollFd
	for _, m := range w.members {
		poll = append(poll, unix.PollFd{Fd: int32(m.process), Events: unix.POLLIN},
			unix.PollFd{Fd: int32(m.socket), Events: unix.POLLRDHUP})
	}
	if len(poll) == 0 {
		return nil
	}
	for {
		_, err := unix.Poll(poll, 0)
		if err == unix.EINTR {
			continue
		}
		if err != nil {
			return err
		}
		break
	}
	for i, p := range poll {
		if p.Revents != 0 {
			return fmt.Errorf("quiesce %s: subscribed pid %d exited or disconnected before capture", w.members[i/2].round, w.members[i/2].pid)
		}
	}
	return nil
}

// Duplicate each member while the reaper cannot recycle its PID. Sending rights
// happens outside the registry lock. The outer never reopens a numeric PID.
func (s *hookServer) pin(r *hookRound, m *hookMember) (watchedHook, error) {
	s.pids.RLock()
	defer s.pids.RUnlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if r.failure != nil {
		return watchedHook{}, r.failure
	}
	a := m.actor
	if s.closed || s.actors[a.pid] != a || a.peer == nil || a.peer != m.peer || !m.prepared {
		return watchedHook{}, fmt.Errorf("quiesce %s: %s pid %d changed after prepare", r.id, a.role, a.pid)
	}
	process, err := unix.PidfdOpen(a.pid, 0)
	if err != nil {
		return watchedHook{}, err
	}
	raw, err := a.peer.SyscallConn()
	var socket int
	if err == nil {
		var dupErr error
		err = raw.Control(func(fd uintptr) { socket, dupErr = unix.FcntlInt(fd, unix.F_DUPFD_CLOEXEC, 0) })
		if err == nil {
			err = dupErr
		}
	}
	if err != nil {
		unix.Close(process)
		return watchedHook{}, err
	}
	return watchedHook{pid: int32(a.pid), process: process, socket: socket}, nil
}

func (h *lifecycleHooks) exportWatch(ctx context.Context, fd int) error {
	if fd < 0 || h == nil || h.round == nil || len(h.round.members) == 0 {
		return nil
	}
	// The executor link owns fd. net.FileConn creates the pollable duplicate
	// used for this transfer; neither the original nor the duplicate escapes.
	dup, err := unix.FcntlInt(uintptr(fd), unix.F_DUPFD_CLOEXEC, 0)
	if err != nil {
		return err
	}
	file := os.NewFile(uintptr(dup), "hook-watch")
	conn, err := net.FileConn(file)
	file.Close()
	if err != nil {
		return err
	}
	c := conn.(*net.UnixConn)
	defer c.Close()
	if deadline, ok := ctx.Deadline(); ok {
		_ = c.SetWriteDeadline(deadline)
	}
	for _, member := range h.round.members {
		m, err := h.server.pin(h.round, member)
		if err != nil {
			return err
		}
		data := make([]byte, 4, 4+len(h.round.id))
		binary.LittleEndian.PutUint32(data, uint32(m.pid))
		data = append(data, h.round.id...)
		_, _, err = c.WriteMsgUnix(data, unix.UnixRights(m.process, m.socket), nil)
		m.close()
		if err != nil {
			return err
		}
	}
	return nil
}

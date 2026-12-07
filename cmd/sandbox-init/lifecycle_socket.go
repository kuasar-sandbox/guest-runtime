package main

import (
	"errors"
	"io"
	"net"
	"syscall"

	wire "github.com/kuasar-sandbox/guest-runtime/internal/lifecyclewire"
	"golang.org/x/sys/unix"
)

func hookPassCred(_, _ string, raw syscall.RawConn) error {
	var sockErr error
	err := raw.Control(func(fd uintptr) {
		sockErr = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_PASSCRED, 1)
	})
	if err != nil {
		return err
	}
	return sockErr
}

func hookPeerPID(c *net.UnixConn) (int, error) {
	raw, err := c.SyscallConn()
	if err != nil {
		return 0, err
	}
	if err = hookPassCred("", "", raw); err != nil {
		return 0, err
	}
	var cred *unix.Ucred
	var sockErr error
	if err = raw.Control(func(fd uintptr) {
		cred, sockErr = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
	}); err != nil {
		return 0, err
	}
	if sockErr != nil {
		return 0, sockErr
	}
	return int(cred.Pid), nil
}

func readHookPacket(c *net.UnixConn, pid int) (wire.Message, error) {
	var packet [wire.MaxPacket]byte
	oob := make([]byte, unix.CmsgSpace(unix.SizeofUcred)+unix.CmsgSpace(253*4))
	n, nc, flags, _, err := c.ReadMsgUnix(packet[:], oob)
	if err != nil {
		return wire.Message{}, err
	}
	messages, err := unix.ParseSocketControlMessage(oob[:nc])
	if err != nil {
		return wire.Message{}, err
	}
	valid, credSeen := flags&unix.MSG_CTRUNC == 0, false
	for _, msg := range messages {
		switch {
		case msg.Header.Level == unix.SOL_SOCKET && msg.Header.Type == unix.SCM_CREDENTIALS:
			cred, err := unix.ParseUnixCredentials(&msg)
			valid = valid && !credSeen && err == nil && int(cred.Pid) == pid
			credSeen = true
		case msg.Header.Level == unix.SOL_SOCKET && msg.Header.Type == unix.SCM_RIGHTS:
			// recvmsg already installed these descriptors. An invalid peer
			// must not be able to leak them into the supervisor.
			fds, _ := unix.ParseUnixRights(&msg)
			for _, fd := range fds {
				_ = unix.Close(fd)
			}
			valid = false
		default:
			valid = false
		}
	}
	if !valid || !credSeen {
		return wire.Message{}, errors.New("invalid lifecycle hook packet or sender credentials")
	}
	if flags&unix.MSG_TRUNC != 0 {
		return wire.Message{}, wire.ErrProtocol
	}
	return wire.Decode(packet[:n])
}

func writeHookNonblocking(c *net.UnixConn, msg wire.Message) error {
	b, err := wire.Encode(msg)
	if err != nil {
		return err
	}
	raw, err := c.SyscallConn()
	if err != nil {
		return err
	}
	var sockErr error
	err = raw.Control(func(fd uintptr) {
		var n int
		n, sockErr = unix.SendmsgN(int(fd), b, nil, nil, unix.MSG_DONTWAIT|unix.MSG_NOSIGNAL)
		if sockErr == nil && n != len(b) {
			sockErr = io.ErrShortWrite
		}
	})
	if err != nil {
		return err
	}
	return sockErr
}

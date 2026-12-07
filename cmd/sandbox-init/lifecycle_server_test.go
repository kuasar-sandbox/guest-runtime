package main

import (
	"context"
	"errors"
	"net"
	"os"
	"os/exec"
	"sync"
	"testing"
	"time"

	wire "github.com/kuasar-sandbox/guest-runtime/internal/lifecyclewire"
	"github.com/kuasar-sandbox/guest-runtime/pkg/guestabi/proto"
	"golang.org/x/sys/unix"
)

func testHookServer(t *testing.T) *hookServer {
	t.Helper()
	s := &hookServer{pids: new(sync.RWMutex), actors: make(map[int]*hookParticipant),
		connections: make(map[*net.UnixConn]struct{}), changed: make(chan struct{})}
	t.Cleanup(s.close)
	return s
}

func hookSocketPair(t *testing.T) (*net.UnixConn, *net.UnixConn) {
	t.Helper()
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_SEQPACKET|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	var ends [2]*net.UnixConn
	for i, fd := range fds {
		f := os.NewFile(uintptr(fd), "hook-test")
		c, err := net.FileConn(f)
		f.Close()
		if err != nil {
			t.Fatal(err)
		}
		ends[i] = c.(*net.UnixConn)
		t.Cleanup(func() { c.Close() })
	}
	ends[1].SetDeadline(time.Now().Add(3 * time.Second))
	return ends[0], ends[1]
}

func sendHook(t *testing.T, c *net.UnixConn, m wire.Message) {
	t.Helper()
	if err := wire.Write(c, m); err != nil {
		t.Fatal(err)
	}
}

func receiveHook(t *testing.T, c *net.UnixConn, typ string) wire.Message {
	t.Helper()
	m, err := wire.Read(c)
	if err != nil || m.Type != typ {
		t.Fatalf("want %s, got %+v (%v)", typ, m, err)
	}
	return m
}

func handshakeHook(t *testing.T, s *hookServer, want string) *net.UnixConn {
	t.Helper()
	server, client := hookSocketPair(t)
	s.admit(server)
	sendHook(t, client, wire.Message{Type: wire.Subscribe})
	challenge := receiveHook(t, client, wire.Challenge)
	sendHook(t, client, wire.Message{Type: wire.Confirm, Nonce: challenge.Nonce})
	receiveHook(t, client, want)
	return client
}

func waitHookState(t *testing.T, s *hookServer, condition func() bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	for {
		s.mu.Lock()
		ok, changed := condition(), s.changed
		s.mu.Unlock()
		if ok {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatal("timed out waiting for lifecycle state")
		case <-changed:
		}
	}
}

func TestHookEntryAndLateEnrollment(t *testing.T) {
	s := testHookServer(t)
	pid := os.Getpid()
	s.registerProcess(pid, false, "primary")
	in, out := hookSocketPair(t)
	s.admit(in)
	if _, err := wire.Read(out); err == nil {
		t.Fatal("undeclared process received handshake")
	}

	s.registerProcess(pid, true, "plugin")
	in, out = hookSocketPair(t)
	s.admit(in)
	sendHook(t, out, wire.Message{Type: wire.Subscribe})
	challenge := receiveHook(t, out, wire.Challenge)
	r, err := s.begin()
	if err != nil || len(r.members) != 0 {
		t.Fatalf("half handshake entered roster: %+v, %v", r, err)
	}
	sendHook(t, out, wire.Message{Type: wire.Confirm, Nonce: challenge.Nonce})
	receiveHook(t, out, wire.Busy)
	s.complete(r)
	client := handshakeHook(t, s, wire.Subscribed)
	handshakeHook(t, s, wire.Busy)
	client.Close()
	waitHookState(t, s, func() bool { return s.actors[pid].peer == nil })
	if _, err := s.begin(); err == nil {
		t.Fatal("disconnected live subscriber disappeared from roster")
	}
	handshakeHook(t, s, wire.Subscribed)
	r, err = s.begin()
	if err != nil || len(r.members) != 1 {
		t.Fatalf("reconnected member missing: %+v %v", r, err)
	}
}

func TestHookSubscriptionWriteFailureLeavesUnenrolled(t *testing.T) {
	s := testHookServer(t)
	pid := os.Getpid()
	s.registerProcess(pid, true, "primary")
	in, out := hookSocketPair(t)
	out.Close()
	if outcome := s.enroll(in, s.actors[pid]); outcome != "" {
		t.Fatalf("unexpected enrollment %q", outcome)
	}
	r, err := s.begin()
	if err != nil || len(r.members) != 0 {
		t.Fatalf("failed handshake changed roster: %+v %v", r, err)
	}
}

func TestHookInheritedDescriptorCannotAcknowledge(t *testing.T) {
	const child = "SANDBOX_HOOK_TEST_INHERITED"
	if os.Getenv(child) == "1" {
		packet, _ := wire.Encode(wire.Message{Type: wire.Quiesced, ID: "1"})
		if _, err := unix.Write(3, packet); err != nil {
			t.Fatal(err)
		}
		return
	}
	s := testHookServer(t)
	s.registerProcess(os.Getpid(), true, "primary")
	client := handshakeHook(t, s, wire.Subscribed)
	r, err := s.begin()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	result := make(chan error, 1)
	go func() { result <- s.exchange(ctx, r, wire.Quiesce) }()
	receiveHook(t, client, wire.Quiesce)
	fd, err := client.File()
	if err != nil {
		t.Fatal(err)
	}
	defer fd.Close()
	cmd := exec.Command(os.Args[0], "-test.run=^TestHookInheritedDescriptorCannotAcknowledge$")
	cmd.Env = append(os.Environ(), child+"=1")
	cmd.ExtraFiles = []*os.File{fd}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("child sender: %s %v", out, err)
	}
	if err := <-result; err == nil || errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("foreign packet did not fail capture promptly: %v", err)
	}
}

func TestHookPrepareRejectionAndMatchingReleaseReceipts(t *testing.T) {
	for _, restored := range []bool{false, true} {
		event := wire.Resume
		if restored {
			event = wire.Restore
		}
		t.Run(event, func(t *testing.T) {
			s := testHookServer(t)
			s.registerProcess(os.Getpid(), true, "primary")
			client := handshakeHook(t, s, wire.Subscribed)
			life, cancel := context.WithCancel(context.Background())
			defer cancel()
			h := &lifecycleHooks{server: s, lifetime: life, stop: cancel}
			ctx, finish := context.WithTimeout(context.Background(), 2*time.Second)
			defer finish()
			result := make(chan error, 1)
			go func() { result <- h.prepare(ctx) }()
			q := receiveHook(t, client, wire.Quiesce)
			sendHook(t, client, wire.Message{Type: wire.Quiesced, ID: "stale"})
			if restored {
				sendHook(t, client, wire.Message{Type: wire.Quiesced, ID: q.ID})
				if err := <-result; err != nil {
					t.Fatal(err)
				}
			} else {
				sendHook(t, client, wire.Message{Type: wire.Error, ID: q.ID, Event: wire.Quiesce, Message: "dirty"})
				if err := <-result; err == nil {
					t.Fatal("hook rejection did not fail capture")
				}
			}
			go func() { result <- h.release(ctx, restored) }()
			end := receiveHook(t, client, event)
			if end.ID != q.ID {
				t.Fatalf("release id %s != %s", end.ID, q.ID)
			}
			sendHook(t, client, wire.Message{Type: wire.Quiesced, ID: q.ID})
			other := wire.Resume
			if !restored {
				other = wire.Restore
			}
			sendHook(t, client, wire.Message{Type: wire.Ready, ID: q.ID, Event: other})
			sendHook(t, client, wire.Message{Type: wire.Error, ID: q.ID, Event: event, Message: "incomplete"})
			if err := <-result; err == nil {
				t.Fatal("stale or wrong-kind ack completed release")
			}
		})
	}
}

func TestHookReconnectReceivesUnconfirmedRelease(t *testing.T) {
	s := testHookServer(t)
	pid := os.Getpid()
	s.registerProcess(pid, true, "primary")
	c := handshakeHook(t, s, wire.Subscribed)
	life, cancel := context.WithCancel(context.Background())
	defer cancel()
	h := &lifecycleHooks{server: s, lifetime: life, stop: cancel}
	ctx, finish := context.WithTimeout(context.Background(), 2*time.Second)
	defer finish()
	result := make(chan error, 1)
	go func() { result <- h.prepare(ctx) }()
	q := receiveHook(t, c, wire.Quiesce)
	sendHook(t, c, wire.Message{Type: wire.Quiesced, ID: q.ID})
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	go func() { result <- h.release(ctx, false) }()
	receiveHook(t, c, wire.Resume)
	c.Close()
	waitHookState(t, s, func() bool { return s.actors[pid].peer == nil })
	c = handshakeHook(t, s, wire.Subscribed)
	resume := receiveHook(t, c, wire.Resume)
	if resume.ID != q.ID {
		t.Fatal("reconnect changed current round")
	}
	sendHook(t, c, wire.Message{Type: wire.Ready, ID: q.ID, Event: wire.Resume})
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	if err := h.release(ctx, false); err != nil {
		t.Fatal(err)
	}
	go func() { result <- h.prepare(ctx) }()
	q2 := receiveHook(t, c, wire.Quiesce)
	if q2.ID == q.ID {
		t.Fatal("round ID reused")
	}
	s.retire(pid)
	s.registerProcess(pid, true, "primary")
	if err := <-result; err == nil {
		t.Fatal("generation retirement did not fail round")
	}
	handshakeHook(t, s, wire.Busy)
	if err := h.release(ctx, false); err == nil {
		t.Fatal("replacement generation discharged old release")
	}
}

func TestHookStartupDefaultAndEndpointCollision(t *testing.T) {
	h, err := openLifecycleHooks(&proto.LaunchSpec{}, new(sync.RWMutex))
	if h != nil || err != nil {
		t.Fatalf("default opens hook endpoint: %v, %v", h, err)
	}
	// Environments permitting bind exercise the real abstract name and both
	// independently configured entry points. The socketpair cases above also
	// run with bind(2) disabled.
	h, err = openLifecycleHooks(&proto.LaunchSpec{Plugins: []proto.PluginSpec{{LifecycleHook: true}}}, new(sync.RWMutex))
	if errors.Is(err, unix.EPERM) {
		t.Skip("environment forbids named unix sockets")
	}
	if err != nil {
		t.Fatal(err)
	}
	defer h.close()
	other, err := openLifecycleHooks(&proto.LaunchSpec{LifecycleHook: true}, new(sync.RWMutex))
	if other != nil {
		other.close()
	}
	if !errors.Is(err, unix.EADDRINUSE) {
		t.Fatalf("duplicate endpoint error = %v", err)
	}
}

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

func TestHookUnacknowledgedPrepareIsReleased(t *testing.T) {
	s := testHookServer(t)
	s.registerProcess(os.Getpid(), true, "primary")
	client := handshakeHook(t, s, wire.Subscribed)
	life, stop := context.WithCancel(context.Background())
	defer stop()
	h := &lifecycleHooks{server: s, lifetime: life, stop: stop}
	prepare, cancel := context.WithTimeout(context.Background(), 75*time.Millisecond)
	defer cancel()
	result := make(chan error, 1)
	go func() { result <- h.prepare(prepare) }()
	q := receiveHook(t, client, wire.Quiesce)
	if err := <-result; !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("missing deadline: %v", err)
	}
	release, finish := context.WithTimeout(context.Background(), time.Second)
	defer finish()
	go func() { result <- h.release(release, false) }()
	end := receiveHook(t, client, wire.Resume)
	if end.ID != q.ID {
		t.Fatal("resume must compensate dispatched but unacknowledged prepare")
	}
	sendHook(t, client, wire.Message{Type: wire.Ready, Event: wire.Resume, ID: q.ID})
	if err := <-result; err != nil {
		t.Fatal(err)
	}
}

func TestHookFanoutWaitsForEveryMember(t *testing.T) {
	s := testHookServer(t)
	// The credential tests exercise the reader. Inject its verified replies
	// here to control ordering of three independent actors and their ACKs.
	var participants []*hookParticipant
	var peers []*net.UnixConn
	for i := 1; i <= 3; i++ {
		server, peer := hookSocketPair(t)
		a := &hookParticipant{pid: i, role: "worker", subscribed: true, peer: server}
		s.actors[i] = a
		participants = append(participants, a)
		peers = append(peers, peer)
	}
	r, err := s.begin()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	result := make(chan error, 1)
	for _, event := range []string{wire.Quiesce, wire.Restore} {
		go func() { result <- s.exchange(ctx, r, event) }()
		// Every socket must receive its event before anyone acknowledges.
		for _, p := range peers {
			m := receiveHook(t, p, event)
			if m.ID != r.id {
				t.Fatalf("bad round %s", m.ID)
			}
		}
		for _, a := range participants {
			select {
			case err := <-result:
				t.Fatalf("completed before last member: %v", err)
			default:
			}
			reply := wire.Message{Type: wire.Quiesced, ID: r.id}
			if event == wire.Restore {
				reply = wire.Message{Type: wire.Ready, ID: r.id, Event: wire.Restore}
			}
			s.mu.Lock()
			s.reply(a, a.peer, reply)
			s.reply(a, a.peer, reply)
			s.mu.Unlock()
		}
		if err := <-result; err != nil {
			t.Fatal(err)
		}
	}
}

// Race coverage: final registration and capture compete to publish the socket
// to the roster. Both the client's receipt and the snapshot must agree.
func TestRaceHookEnrollmentAndCapture(t *testing.T) {
	for range 20 {
		s := testHookServer(t)
		pid := os.Getpid()
		s.registerProcess(pid, true, "primary")
		in, out := hookSocketPair(t)
		s.admit(in)
		sendHook(t, out, wire.Message{Type: wire.Subscribe})
		nonce := receiveHook(t, out, wire.Challenge).Nonce
		start := make(chan struct{})
		roster := make(chan *hookRound, 1)
		go func() { <-start; r, _ := s.begin(); roster <- r }()
		close(start)
		sendHook(t, out, wire.Message{Type: wire.Confirm, Nonce: nonce})
		reply, err := wire.Read(out)
		if err != nil {
			t.Fatal(err)
		}
		r := <-roster
		if r == nil || ((reply.Type != wire.Subscribed || len(r.members) != 1) && (reply.Type != wire.Busy || len(r.members) != 0)) {
			t.Fatalf("registration = %s, roster = %+v", reply.Type, r)
		}
		s.complete(r)
		out.Close()
		s.close()
	}
}

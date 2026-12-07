package main

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"testing"
	"time"

	wire "github.com/kuasar-sandbox/guest-runtime/internal/lifecyclewire"
)

func prepareWatchedHook(t *testing.T, s *hookServer, c *net.UnixConn) (*hookWatch, *lifecycleHooks) {
	t.Helper()
	ctx, stop := context.WithTimeout(context.Background(), 2*time.Second)
	t.Cleanup(stop)
	h := &lifecycleHooks{server: s, lifetime: ctx, stop: stop}
	result := make(chan error, 1)
	go func() { result <- h.prepare(ctx) }()
	q := receiveHook(t, c, wire.Quiesce)
	sendHook(t, c, wire.Message{Type: wire.Quiesced, ID: q.ID})
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	w, err := newHookWatch()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(w.close)
	if err = h.exportWatch(ctx, int(w.send.Fd())); err != nil {
		t.Fatal(err)
	}
	if err = w.finish(); err != nil {
		t.Fatal(err)
	}
	if err = w.verify(); err != nil {
		t.Fatalf("healthy participant failed verification: %v", err)
	}
	return w, h
}

func TestHookOuterWatchDetectsDisconnectAcrossReauthentication(t *testing.T) {
	s := testHookServer(t)
	pid := os.Getpid()
	s.registerProcess(pid, true, "primary")
	c := handshakeHook(t, s, wire.Subscribed)
	w, _ := prepareWatchedHook(t, s, c)
	c.Close()
	// No inner callback or RPC is needed for the outer's final check.
	if err := w.verify(); err == nil {
		t.Fatal("peer HUP after QUIESCED escaped the outer barrier")
	}
	waitHookState(t, s, func() bool { return s.actors[pid].peer == nil })
	handshakeHook(t, s, wire.Subscribed)
	if err := w.verify(); err == nil {
		t.Fatal("new connection satisfied the capture watch for the old socket")
	}
}

func TestHookOuterWatchDoesNotDelayClientEOF(t *testing.T) {
	s := testHookServer(t)
	pid := os.Getpid()
	s.registerProcess(pid, true, "primary")
	c := handshakeHook(t, s, wire.Subscribed)
	w, _ := prepareWatchedHook(t, s, c)
	s.retire(pid)
	if _, err := wire.Read(c); !errors.Is(err, io.EOF) {
		t.Fatalf("revoked peer waiting for outer watch fd: %v", err)
	}
	if err := w.verify(); err == nil {
		t.Fatal("retired generation passed capture")
	}
}

func TestHookOuterWatchDetectsExitWithOpenSocket(t *testing.T) {
	cmd := exec.Command("cat")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		stdin.Close()
		if cmd.ProcessState == nil {
			cmd.Wait()
		}
	}()
	s := testHookServer(t)
	server, _ := hookSocketPair(t)
	pid := cmd.Process.Pid
	a := &hookParticipant{pid: pid, role: "plugin", subscribed: true, peer: server}
	s.actors[pid] = a
	r, err := s.begin()
	if err != nil {
		t.Fatal(err)
	}
	m := r.members[a]
	m.prepared, m.peer = true, server
	h := &lifecycleHooks{server: s, round: r}
	w, err := newHookWatch()
	if err != nil {
		t.Fatal(err)
	}
	defer w.close()
	if err := h.exportWatch(context.Background(), int(w.send.Fd())); err != nil {
		t.Fatal(err)
	}
	if err := w.finish(); err != nil {
		t.Fatal(err)
	}
	if err := w.verify(); err != nil {
		t.Fatal(err)
	}
	stdin.Close()
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	if err := w.verify(); err == nil {
		t.Fatal("open socket masked the participant process exit")
	}
}

func TestHookPrivateQuiesceToAttach(t *testing.T) {
	s := testHookServer(t)
	s.registerProcess(os.Getpid(), true, "primary")
	client := handshakeHook(t, s, wire.Subscribed)
	ctx, stop := context.WithTimeout(context.Background(), 3*time.Second)
	defer stop()
	_, sup, _ := usageReattachFixture(t)
	sup.hooks = &lifecycleHooks{server: s, lifetime: ctx, stop: stop}
	inner := &innerExecutor{supervisor: sup}
	outerLink, innerLink := executorPairForTest(t)
	serveExecutorForTest(t, outerLink, noExecutorRequests)
	serveExecutorForTest(t, innerLink, inner.handle)
	outer := executorClient{link: outerLink}
	w, err := newHookWatch()
	if err != nil {
		t.Fatal(err)
	}
	defer w.close()
	result := make(chan error, 1)
	go func() { result <- outer.quiesceWatching(ctx, int(w.send.Fd())) }()
	q := receiveHook(t, client, wire.Quiesce)
	sendHook(t, client, wire.Message{Type: wire.Quiesced, ID: q.ID})
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	if err := w.finish(); err != nil {
		t.Fatal(err)
	}
	if len(w.members) != 1 || w.members[0].round != q.ID {
		t.Fatalf("missing round watch: %+v", w.members)
	}
	if err := w.verify(); err != nil {
		t.Fatal(err)
	}
	go func() { result <- outer.prepareReattach(ctx, false) }()
	end := receiveHook(t, client, wire.Resume)
	if end.ID != q.ID {
		t.Fatalf("resumed wrong round %s", end.ID)
	}
	sendHook(t, client, wire.Message{Type: wire.Ready, Event: wire.Resume, ID: q.ID})
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	if outer.paused || sup.quiescing.Load() {
		t.Fatal("successful release did not reopen exec gates")
	}
}

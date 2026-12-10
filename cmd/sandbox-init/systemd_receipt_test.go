package main

import (
	"bufio"
	"context"
	"io"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"
	wire "github.com/kuasar-sandbox/guest-runtime/internal/lifecyclewire"
)

// Private, scripted D-Bus peer. The test controls exactly when the receipt
// becomes readable, independently of the application hook and its cancellation.
func captureTestPeer(t *testing.T) (*systemdPeer, net.Conn) {
	t.Helper()
	client, server := net.Pipe()
	t.Cleanup(func() { _ = client.Close(); _ = server.Close() })
	deadline := time.Now().Add(4 * time.Second)
	_ = client.SetDeadline(deadline)
	_ = server.SetDeadline(deadline)
	bus, err := dbus.NewConn(client)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = bus.Close() })
	ready := make(chan error, 1)
	go func() { ready <- bus.Auth([]dbus.Auth{dbus.AuthExternal("0")}) }()
	in := bufio.NewReader(server)
	for _, pair := range [][2]string{
		{"\x00AUTH\r\n", "REJECTED EXTERNAL\r\n"},
		{"AUTH EXTERNAL\r\n", "OK 0123456789abcdef0123456789abcdef\r\n"},
		{"BEGIN\r\n", ""},
	} {
		if line, err := in.ReadString('\n'); err != nil || line != pair[0] {
			t.Fatalf("auth: %q %v", line, err)
		}
		if pair[1] != "" {
			if _, err := io.WriteString(server, pair[1]); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := <-ready; err != nil {
		t.Fatal(err)
	}
	return &systemdPeer{bus: bus}, server
}

func captureTestCall(t *testing.T, c net.Conn, method string) uint32 {
	t.Helper()
	msg, err := dbus.DecodeMessage(c)
	if err != nil || msg.Headers[dbus.FieldMember].Value() != method {
		t.Fatalf("want %s: %v %v", method, msg, err)
	}
	return msg.Serial()
}

func captureTestReply(t *testing.T, c net.Conn, serial uint32, body ...any) {
	t.Helper()
	m := dbus.Message{Type: dbus.TypeMethodReply, Headers: map[dbus.HeaderField]dbus.Variant{dbus.FieldReplySerial: dbus.MakeVariant(serial)}, Body: body}
	if len(body) > 0 {
		m.Headers[dbus.FieldSignature] = dbus.MakeVariant(dbus.SignatureOf(body...))
	}
	b, err := systemdTestBusMessage(m, serial)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = c.Write(b); err != nil {
		t.Fatal(err)
	}
}

func TestHookRejectionDuringSystemdEnqueue(t *testing.T) {
	peer, manager := captureTestPeer(t)
	cleanup, settle := captureTestPeer(t)
	s := testHookServer(t)
	s.registerProcess(os.Getpid(), true, "primary")
	client := handshakeHook(t, s, wire.Subscribed)
	life, stop := context.WithCancel(context.Background())
	defer stop()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	task := make(chan context.Context, 1)
	preparing := true
	h := &lifecycleHooks{server: s, lifetime: life, stop: stop, openManager: func(ctx context.Context) (*systemdPeer, error) {
		if preparing {
			preparing = false
			task <- ctx
			return peer, nil
		}
		return cleanup, nil
	}}
	result := make(chan error, 1)
	go func() { result <- h.prepare(ctx) }()
	q := receiveHook(t, client, wire.Quiesce)
	captureTestReply(t, manager, captureTestCall(t, manager, "Subscribe"))
	enqueue := captureTestCall(t, manager, "EnqueueUnitJob")
	sendHook(t, client, wire.Message{Type: wire.Error, Event: wire.Quiesce, ID: q.ID, Message: "busy"})
	// Wait for the sibling cancellation itself, not an arbitrary delay.
	taskCtx := <-task
	select {
	case <-taskCtx.Done():
	case <-ctx.Done():
		t.Fatal("veto did not cancel sibling")
	}
	related := []captureSystemdJob{
		{ID: 10, Path: "/job/10", Unit: "helper.target", UnitPath: "/unit/helper", Kind: "start"},
	}
	captureTestReply(t, manager, enqueue, uint32(11), dbus.ObjectPath("/job/11"),
		systemdQuiesceTarget, dbus.ObjectPath("/unit/target"), "restart", related)
	if err := <-result; err == nil || !strings.Contains(err.Error(), "busy") {
		t.Fatalf("prepare: %v", err)
	}
	if h.unit.unknown || len(h.unit.jobs) != 2 || h.unit.jobs[0].ID != 10 || h.unit.jobs[1].ID != 11 {
		t.Fatalf("missing job identities: %+v", h.unit)
	}
	go func() { result <- h.release(ctx, false) }()
	end := receiveHook(t, client, wire.Resume)
	sendHook(t, client, wire.Message{Type: wire.Ready, ID: end.ID, Event: wire.Resume})
	captureTestReply(t, settle, captureTestCall(t, settle, "ListJobs"), []captureManagerJob{})
	if err := <-result; err != nil || h.active {
		t.Fatalf("resume: %v active=%v", err, h.active)
	}
}

func TestUncertainSystemdEnqueuePreventsResume(t *testing.T) {
	for _, mode := range []string{"stop", "disconnect", "deadline"} {
		t.Run(mode, func(t *testing.T) {
			peer, manager := captureTestPeer(t)
			life, stop := context.WithCancel(context.Background())
			defer stop()
			h := &lifecycleHooks{lifetime: life, stop: stop, openManager: func(context.Context) (*systemdPeer, error) { return peer, nil }}
			budget := 3 * time.Second
			if mode == "deadline" {
				budget = 300 * time.Millisecond
			}
			ctx, cancel := context.WithTimeout(context.Background(), budget)
			defer cancel()
			result := make(chan error, 1)
			go func() { result <- h.prepare(ctx) }()
			captureTestReply(t, manager, captureTestCall(t, manager, "Subscribe"))
			captureTestCall(t, manager, "EnqueueUnitJob")
			switch mode {
			case "stop":
				stop()
			case "disconnect":
				_ = manager.Close()
			}
			select {
			case err := <-result:
				if err == nil || !h.unit.unknown {
					t.Fatalf("prepare: %v unknown=%v", err, h.unit.unknown)
				}
			case <-time.After(time.Second):
				t.Fatal("pending receipt held the operation open")
			}
			if err := h.unit.Settle(context.Background()); err == nil {
				t.Fatal("lost transaction receipt allowed resume")
			}
		})
	}
}

func TestSystemdPreparationCanceledBeforeEnqueue(t *testing.T) {
	peer, manager := captureTestPeer(t)
	unit := &systemdQuiesceRound{open: func(context.Context) (*systemdPeer, error) { return peer, nil }}
	stage, stop := context.WithTimeout(context.Background(), 3*time.Second)
	defer stop()
	task, cancel := context.WithCancel(stage)
	defer cancel()
	result := make(chan error, 1)
	go func() { result <- unit.Prepare(task, stage) }()
	captureTestCall(t, manager, "Subscribe")
	cancel()
	select {
	case err := <-result:
		if err == nil || unit.unknown || len(unit.jobs) > 0 {
			t.Fatalf("canceled preparation submitted jobs: %v %+v", err, unit)
		}
	case <-time.After(time.Second):
		t.Fatal("unsubmitted preparation did not cancel")
	}
}

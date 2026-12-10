package main

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/kuasar-sandbox/guest-runtime/pkg/guestabi/proto"
)

// Single-connection helpers for tests that exercise one management operation.
func handleReverseConn(c *vsockConn, execution executionControl) bool {
	return handleReverseConnShutdown(c, execution, func() {})
}

func handleReverseConnShutdown(c *vsockConn, execution executionControl, shutdown func()) (handedToMUX bool) {
	l := newManagementListener()
	return l.handle(c, l.next(), execution, shutdown)
}

func handleReverseConnNetwork(c *vsockConn, execution executionControl, shutdown func(), replaceNetwork func(*proto.NetworkSpec) error, thaw func() error) bool {
	l := newManagementListener()
	l.replaceNetwork, l.thaw = replaceNetwork, thaw
	return l.handle(c, l.next(), execution, shutdown)
}

// Pass previously assigned accept numbers in a deliberate processing order.
// The Unix pair uses the same framed management RPC as the vsock listener.
func exchangeManagement(t *testing.T, l *managementListener, seq uint64, kind string, sup *supervisorState) *proto.Message {
	t.Helper()
	guest, host := usageSocketPair(t)
	if err := proto.WriteMessage(host, &proto.Message{Type: kind, Epoch: 1}); err != nil {
		t.Fatal(err)
	}
	if l.handle(guest, seq, sup, func() { t.Error("unexpected shutdown") }) {
		t.Cleanup(func() { closeUsageTestMUX(t, sup.bridge, host) })
	} else {
		_ = guest.Close()
	}
	reply, err := proto.ReadMessage(usageIO{host, time.Now().Add(time.Second)})
	if err != nil {
		t.Fatal(err)
	}
	return reply
}

func TestLateQuiesceCannotUndoAttach(t *testing.T) {
	_, sup, bridge := usageReattachFixture(t)
	l := newManagementListener()
	l.freeze = func() error { t.Error("stale freeze"); return errors.New("unexpected freeze") }
	l.thaw = func() error { return nil }
	old, attach := l.next(), l.next()
	if msg := exchangeManagement(t, l, attach, proto.TypeAttach, sup); msg.Type != proto.TypeAttachAck {
		t.Fatalf("attach: %+v", msg)
	}
	session := bridge.holder.peek()
	if msg := exchangeManagement(t, l, old, proto.TypeQuiesce, sup); msg.Type != proto.TypeError || !strings.Contains(msg.Msg, "stale") {
		t.Fatalf("late quiesce: %+v", msg)
	}
	if sup.quiescing.Load() || guestMemReports.isPaused() || session == nil || bridge.holder.peek() != session {
		t.Fatal("stale request disturbed the resumed workload")
	}
}

func TestLateRecoveryCannotUndoFailedFreeze(t *testing.T) {
	_, sup, _ := usageReattachFixture(t)
	l := newManagementListener()
	l.freeze = func() error { return errors.New("injected timeout") }
	l.replaceNetwork = func(*proto.NetworkSpec) error { t.Error("late restore reset network"); return nil }
	thaws := 0
	l.thaw = func() error { thaws++; return nil }
	oldAttach, oldRestore := l.next(), l.next()
	quiesce, ping := l.next(), l.next()
	// A newer ping must not invalidate an earlier lifecycle request.
	if msg := exchangeManagement(t, l, ping, proto.TypePing, sup); msg.Type != proto.TypePong {
		t.Fatalf("ping: %+v", msg)
	}
	if msg := exchangeManagement(t, l, quiesce, proto.TypeQuiesce, sup); msg.Type != proto.TypeError || msg.Msg != "quiesce freeze: injected timeout" {
		t.Fatalf("freeze: %+v", msg)
	}
	for seq, kind := range map[uint64]string{oldAttach: proto.TypeAttach, oldRestore: proto.TypeRestore} {
		if msg := exchangeManagement(t, l, seq, kind, sup); msg.Type != proto.TypeError || !strings.Contains(msg.Msg, "stale") {
			t.Fatalf("late %s: %+v", kind, msg)
		}
	}
	if thaws != 0 {
		t.Fatal("stale recovery thawed the workload")
	}
	if msg := exchangeManagement(t, l, l.next(), proto.TypeAttach, sup); msg.Type != proto.TypeAttachAck || thaws != 1 || sup.quiescing.Load() {
		t.Fatalf("fresh attach: %+v, thaws=%d", msg, thaws)
	}
}

package main

import (
	"context"
	"errors"
	"testing"

	"github.com/godbus/dbus/v5"
)

func TestCaptureJobSettled(t *testing.T) {
	for _, test := range []struct {
		queued, stopping bool
		state            string
		settled          bool
	}{
		{true, false, "inactive", false}, {true, true, "inactive", false},
		{false, false, "active", true}, {false, true, "active", false},
		{false, true, "deactivating", false}, {false, false, "activating", false},
		{false, true, "inactive", true}, {false, true, "failed", true},
	} {
		if got := captureJobSettled(test.queued, test.stopping, test.state); got != test.settled {
			t.Errorf("queued=%v stopping=%v state=%s: settled=%v", test.queued, test.stopping, test.state, got)
		}
	}
}
func TestQuiesceTargetMatchesOwnJob(t *testing.T) {
	for _, result := range []string{"done", "dependency", "failed", "canceled", "timeout"} {
		signal := func(target, path, result string) *dbus.Signal {
			return &dbus.Signal{Path: "/org/freedesktop/systemd1", Name: "org.freedesktop.systemd1.Manager.JobRemoved", Body: []any{uint32(3), dbus.ObjectPath(path), target, result}}
		}
		c := make(chan *dbus.Signal, 3)
		c <- signal(systemdRestoreTarget, "/job", "failed")
		c <- signal(systemdQuiesceTarget, "/other", "done")
		c <- signal(systemdQuiesceTarget, "/job", result)
		close(c)
		err := waitSystemdTargetJob(context.Background(), c, systemdQuiesceTarget, "/job")
		if (err == nil) != (result == "done") {
			t.Fatalf("%s: %v", result, err)
		}
	}
	if !missingCaptureUnit(dbus.Error{Name: "org.freedesktop.systemd1.NoSuchUnit"}) || missingCaptureUnit(errors.New("unavailable")) {
		t.Fatal("ambiguous manager failure treated as a missing unit")
	}
	if err := (&systemdQuiesceRound{unknown: true}).Settle(context.Background()); err == nil {
		t.Fatal("unknown enqueue outcome allowed resume")
	}
}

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

type captureUnitFixture struct {
	state       string
	partOf      []string
	serviceType string
	processes   []captureServiceProcess
	processErr  error
	enumerated  bool
}

func (f *captureUnitFixture) properties(context.Context, dbus.ObjectPath, string) (map[string]dbus.Variant, error) {
	return map[string]dbus.Variant{"ActiveState": dbus.MakeVariant(f.state), "PartOf": dbus.MakeVariant(f.partOf)}, nil
}

func (f *captureUnitFixture) property(context.Context, dbus.ObjectPath, string, string) (dbus.Variant, error) {
	return dbus.MakeVariant(f.serviceType), nil
}

func (f *captureUnitFixture) captureProcesses(context.Context, string) ([]captureServiceProcess, error) {
	f.enumerated = true
	return f.processes, f.processErr
}

func TestCaptureServiceChecksForegroundCompletion(t *testing.T) {
	for _, state := range []string{"failed", "inactive", "active"} {
		t.Run(state, func(t *testing.T) {
			f := &captureUnitFixture{state: state, serviceType: "oneshot", partOf: []string{systemdQuiesceTarget}}
			job := captureSystemdJob{Unit: "helper.service"}
			check := func(settled bool, wantErr bool) {
				t.Helper()
				f.enumerated = false
				dedicated, got, err := captureServiceStatus(context.Background(), f, job, false, false)
				if !f.enumerated || !dedicated || got != settled || (err != nil) != wantErr {
					t.Fatalf("enumerated=%t dedicated=%t settled=%t err=%v", f.enumerated, dedicated, got, err)
				}
			}
			f.processes = []captureServiceProcess{{Cgroup: "/system.slice/helper.service", PID: 42}}
			check(false, false)
			f.processes = nil
			check(true, false)
			f.processErr = errors.New("manager unavailable")
			check(false, true)
		})
	}
	for _, f := range []*captureUnitFixture{
		{state: "active", serviceType: "oneshot"},
		{state: "active", serviceType: "simple", partOf: []string{systemdQuiesceTarget}},
	} {
		dedicated, settled, err := captureServiceStatus(context.Background(), f, captureSystemdJob{Unit: "ordinary.service"}, false, false)
		if f.enumerated || dedicated || !settled || err != nil {
			t.Fatalf("ordinary service enumerated=%t dedicated=%t settled=%t err=%v", f.enumerated, dedicated, settled, err)
		}
	}
}

func TestCaptureTargetDoneWithOptionalHelperStillRunning(t *testing.T) {
	f := &captureUnitFixture{
		state: "failed", serviceType: "oneshot", partOf: []string{systemdQuiesceTarget},
		processes: []captureServiceProcess{{PID: 42}},
	}
	jobs := []captureSystemdJob{{Unit: "sleep.target"}, {Unit: "optional.service"}}
	if err := verifyCaptureHelpers(context.Background(), f, jobs); err == nil || !f.enumerated {
		t.Fatal("successful target hid an optional helper with a surviving process")
	}
	// The stop job can also finish before the last process disappears.
	if _, settled, err := captureServiceStatus(context.Background(), f, jobs[1], false, true); err != nil || settled {
		t.Fatalf("stop result released a live helper: settled=%t err=%v", settled, err)
	}
	f.processes = nil
	if err := verifyCaptureHelpers(context.Background(), f, jobs); err != nil {
		t.Fatalf("completed optional failure prevented capture: %v", err)
	}
}

package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/godbus/dbus/v5"
)

const (
	systemdManagerAPI = "org.freedesktop.systemd1.Manager."
	systemdUnitAPI    = "org.freedesktop.systemd1.Unit"
)

// EnqueueUnitJob returns a(uosos), one entry for each additional job. Keep
// the transaction identities until an interrupted prepare can be reconciled.
type captureSystemdJob struct {
	ID       uint32
	Path     dbus.ObjectPath
	Unit     string
	UnitPath dbus.ObjectPath
	Kind     string
}

type captureManagerDialer func(context.Context) (*systemdPeer, error)

type systemdQuiesceRound struct {
	open    captureManagerDialer
	unknown bool
	jobs    []captureSystemdJob
}

func openCaptureManager(ctx context.Context) (*systemdPeer, error) {
	fd, err := connectSystemdManager(ctx)
	if err != nil {
		return nil, err
	}
	return openSystemdPeer(ctx, fd, 1)
}

func (r *systemdQuiesceRound) withManager(ctx, lifetime context.Context, f func(*systemdPeer) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	p, err := r.open(ctx)
	if err != nil {
		return err
	}
	defer p.close()
	stop := context.AfterFunc(lifetime, p.close)
	defer stop()
	return f(p)
}

// The application can veto preparation while EnqueueUnitJob is in flight.
// Preserve both its connection and its receipt until the original stage
// deadline or environment stop, so Settle can clean up that exact transaction.
func (r *systemdQuiesceRound) Prepare(ctx, stage context.Context) error {
	return r.withManager(ctx, stage, func(p *systemdPeer) error {
		manager := p.bus.Object("org.freedesktop.systemd1", "/org/freedesktop/systemd1")
		signals := make(chan *dbus.Signal, 32)
		p.bus.Signal(signals)
		defer p.bus.RemoveSignal(signals)
		if err := manager.CallWithContext(ctx, systemdManagerAPI+"Subscribe", 0).Err; err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		// A transport failure after submission may hide the committed job list.
		r.unknown = true
		var anchor captureSystemdJob
		var related []captureSystemdJob
		call := manager.CallWithContext(stage, systemdManagerAPI+"EnqueueUnitJob", 0, systemdQuiesceTarget, "restart", "replace")
		if call.Err != nil {
			var reply dbus.Error
			// A known method rejection did not commit a transaction. A lost
			// reply (including a local timeout) cannot establish that fact.
			if errors.As(call.Err, &reply) && (strings.HasPrefix(reply.Name, "org.freedesktop.systemd1.") ||
				reply.Name == "org.freedesktop.DBus.Error.UnknownMethod" || reply.Name == "org.freedesktop.DBus.Error.InvalidArgs" ||
				reply.Name == "org.freedesktop.DBus.Error.AccessDenied") {
				r.unknown = false
			}
		}
		if err := call.Store(&anchor.ID, &anchor.Path, &anchor.Unit, &anchor.UnitPath, &anchor.Kind, &related); err != nil {
			return fmt.Errorf("enqueue %s: %w", systemdQuiesceTarget, err)
		}
		if anchor.Unit != systemdQuiesceTarget || !anchor.Path.IsValid() || anchor.ID == 0 {
			return fmt.Errorf("invalid anchor job for %s", systemdQuiesceTarget)
		}
		r.jobs = append(related, anchor)
		r.unknown = false
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := waitSystemdTargetJob(ctx, signals, systemdQuiesceTarget, anchor.Path); err != nil {
			return err
		}
		if err := verifyCaptureHelpers(ctx, p, related); err != nil {
			return err
		}
		r.jobs = nil
		return nil
	})
}

func missingCaptureUnit(err error) bool {
	var e dbus.Error
	return errors.As(err, &e) && (e.Name == "org.freedesktop.systemd1.NoSuchUnit" || e.Name == "org.freedesktop.DBus.Error.UnknownObject")
}

type captureManagerJob struct {
	ID       uint32
	Unit     string
	Kind     string
	State    string
	Path     dbus.ObjectPath
	UnitPath dbus.ObjectPath
}

func captureJobSettled(queued, stopping bool, state string) bool {
	if queued {
		return false
	}
	return state == "inactive" || state == "failed" || (!stopping && state == "active")
}

type captureServiceProcess struct {
	Cgroup  string
	PID     uint32
	Command string
}

type captureUnitReader interface {
	properties(context.Context, dbus.ObjectPath, string) (map[string]dbus.Variant, error)
	property(context.Context, dbus.ObjectPath, string, string) (dbus.Variant, error)
	captureProcesses(context.Context, string) ([]captureServiceProcess, error)
}

func (p *systemdPeer) captureProcesses(ctx context.Context, unit string) ([]captureServiceProcess, error) {
	var processes []captureServiceProcess
	manager := p.bus.Object("org.freedesktop.systemd1", "/org/freedesktop/systemd1")
	err := manager.CallWithContext(ctx, systemdManagerAPI+"GetUnitProcesses", 0, unit).Store(&processes)
	return processes, err
}

// systemd can enter failed or inactive with processes still alive after a stop
// timeout. GetUnitProcesses includes descendants and the main/control PIDs.
// Only a dedicated oneshot promises to leave no work running. A missing unit
// is also drained: systemd does not garbage collect units with populated cgroups.
func captureServiceStatus(ctx context.Context, p captureUnitReader, job captureSystemdJob, queued, stopping bool) (dedicated, settled bool, err error) {
	props, err := p.properties(ctx, job.UnitPath, systemdUnitAPI)
	if missingCaptureUnit(err) {
		return false, !queued, nil
	}
	if err != nil {
		return false, false, err
	}
	state, ok := props["ActiveState"].Value().(string)
	if !ok || state == "" {
		return false, false, fmt.Errorf("missing active state for %s", job.Unit)
	}
	settled = captureJobSettled(queued, stopping, state)
	partOf, ok := props["PartOf"].Value().([]string)
	if !ok {
		return false, false, fmt.Errorf("missing PartOf for %s", job.Unit)
	}
	if !slices.Contains(partOf, systemdQuiesceTarget) {
		return false, settled, nil
	}
	value, err := p.property(ctx, job.UnitPath, "org.freedesktop.systemd1.Service", "Type")
	if missingCaptureUnit(err) {
		return false, !queued, nil
	}
	if err != nil {
		return false, false, err
	}
	kind, ok := value.Value().(string)
	if !ok || kind == "" {
		return false, false, fmt.Errorf("missing service type for %s", job.Unit)
	}
	if kind != "oneshot" || !settled {
		return kind == "oneshot", settled, nil
	}
	processes, err := p.captureProcesses(ctx, job.Unit)
	if missingCaptureUnit(err) {
		return true, true, nil
	}
	if err != nil {
		return true, false, fmt.Errorf("enumerate quiesce helper %s processes: %w", job.Unit, err)
	}
	return true, len(processes) == 0, nil
}

// Before=target orders the jobs, but a failed optional service can leave
// processes behind even when the target itself reports success.
func verifyCaptureHelpers(ctx context.Context, p captureUnitReader, jobs []captureSystemdJob) error {
	for _, job := range jobs {
		if !strings.HasSuffix(job.Unit, ".service") {
			continue
		}
		dedicated, settled, err := captureServiceStatus(ctx, p, job, false, false)
		if err != nil {
			return err
		}
		if dedicated && !settled {
			return fmt.Errorf("quiesce helper %s has unfinished work after target completion", job.Unit)
		}
	}
	return nil
}

// The outer lifecycle lock serializes attach with the completion of Prepare.
// Only stop dedicated foreground helpers. An ordinary service pulled in as a
// prerequisite may have work of its own; let its transaction job finish.
func (r *systemdQuiesceRound) Settle(ctx context.Context) error {
	if r.unknown {
		return fmt.Errorf("%s transaction outcome unknown", systemdQuiesceTarget)
	}
	if len(r.jobs) == 0 {
		return nil
	}
	return r.withManager(ctx, ctx, func(p *systemdPeer) error {
		manager := p.bus.Object("org.freedesktop.systemd1", "/org/freedesktop/systemd1")
		stopping := make(map[string]bool)
		tick := time.NewTicker(20 * time.Millisecond)
		defer tick.Stop()
		for {
			var pending []captureManagerJob
			if err := manager.CallWithContext(ctx, systemdManagerAPI+"ListJobs", 0).Store(&pending); err != nil {
				return err
			}
			busy := false
			for _, job := range r.jobs {
				queued := slices.ContainsFunc(pending, func(j captureManagerJob) bool {
					return j.Unit == job.Unit && (j.Path == job.Path || stopping[job.Unit])
				})
				if queued {
					busy = true
				}
				if !strings.HasSuffix(job.Unit, ".service") {
					continue
				}
				dedicated, settled, err := captureServiceStatus(ctx, p, job, queued, stopping[job.Unit])
				if err != nil {
					return err
				}
				if settled {
					continue
				}
				busy = true
				if dedicated && !stopping[job.Unit] {
					if err := manager.CallWithContext(ctx, systemdManagerAPI+"StopUnit", 0, job.Unit, "replace").Err; err != nil {
						return fmt.Errorf("stop quiesce helper %s: %w", job.Unit, err)
					}
					stopping[job.Unit] = true
				}
			}
			if !busy {
				r.jobs = nil
				return ctx.Err()
			}
			select {
			case <-ctx.Done():
				return fmt.Errorf("%s cleanup: %w", systemdQuiesceTarget, ctx.Err())
			case <-tick.C:
			}
		}
	})
}

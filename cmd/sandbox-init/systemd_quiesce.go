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

type systemdQuiesceRound struct {
	unknown bool
	jobs    []captureSystemdJob
}

func newSystemdQuiesceRound() *systemdQuiesceRound { return &systemdQuiesceRound{} }

func withCaptureManager(ctx context.Context, f func(*systemdPeer) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	fd, err := connectSystemdManager(ctx)
	if err != nil {
		return err
	}
	p, err := openSystemdPeer(ctx, fd, 1)
	if err != nil {
		return err
	}
	defer p.close()
	stop := context.AfterFunc(ctx, p.close)
	defer stop()
	return f(p)
}

func (r *systemdQuiesceRound) Prepare(ctx context.Context) error {
	return withCaptureManager(ctx, func(p *systemdPeer) error {
		manager := p.bus.Object("org.freedesktop.systemd1", "/org/freedesktop/systemd1")
		signals := make(chan *dbus.Signal, 32)
		p.bus.Signal(signals)
		defer p.bus.RemoveSignal(signals)
		if err := manager.CallWithContext(ctx, systemdManagerAPI+"Subscribe", 0).Err; err != nil {
			return err
		}
		// A transport failure after submission may hide the committed job list.
		r.unknown = true
		var anchor captureSystemdJob
		var related []captureSystemdJob
		call := manager.CallWithContext(ctx, systemdManagerAPI+"EnqueueUnitJob", 0, systemdQuiesceTarget, "restart", "replace")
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
		if err := waitSystemdTargetJob(ctx, signals, systemdQuiesceTarget, anchor.Path); err != nil {
			return err
		}
		// Before=target orders all participating helpers before anchor success.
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
	return withCaptureManager(ctx, func(p *systemdPeer) error {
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
				props, err := p.properties(ctx, job.UnitPath, systemdUnitAPI)
				if missingCaptureUnit(err) {
					continue
				}
				if err != nil {
					return err
				}
				state, ok := props["ActiveState"].Value().(string)
				if !ok || state == "" {
					return fmt.Errorf("missing active state for %s", job.Unit)
				}
				if captureJobSettled(queued, stopping[job.Unit], state) {
					continue
				}
				busy = true
				partOf, _ := props["PartOf"].Value().([]string)
				if stopping[job.Unit] || !slices.Contains(partOf, systemdQuiesceTarget) {
					continue
				}
				kind, err := p.property(ctx, job.UnitPath, "org.freedesktop.systemd1.Service", "Type")
				if err != nil {
					return err
				}
				if kind.Value() == "oneshot" {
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

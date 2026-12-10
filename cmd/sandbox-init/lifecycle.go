package main

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	wire "github.com/kuasar-sandbox/guest-runtime/internal/lifecyclewire"
	"github.com/kuasar-sandbox/guest-runtime/pkg/guestabi/proto"
)

// The public quiesce and attach deadlines are 8s and 5s. Charge admission,
// drains and thaw to the same local budget and reserve time for freeze, sync,
// MUX and reply. Restore also needs time for its existing systemd target.
const (
	quiesceHookBudget = 3 * time.Second
	resumeHookBudget  = 3 * time.Second
	restoreHookBudget = 5 * time.Second
)

type lifecycleHooks struct {
	server      *hookServer
	openManager captureManagerDialer
	lifetime    context.Context
	stop        context.CancelFunc

	// Only the inner executor's serialized lifecycle RPCs access round state.
	active bool
	round  *hookRound
	unit   *systemdQuiesceRound
}

func usesLifecycleSocket(spec *proto.LaunchSpec) bool {
	if spec == nil {
		return false
	}
	enabled := spec.LifecycleHook
	for _, plugin := range spec.Plugins {
		enabled = enabled || plugin.LifecycleHook
	}
	return enabled
}

func openLifecycleHooks(spec *proto.LaunchSpec, pids *sync.RWMutex) (*lifecycleHooks, error) {
	enabled := usesLifecycleSocket(spec)
	systemd := systemdEnabled(spec)
	if !enabled && !systemd {
		return nil, nil
	}
	h := &lifecycleHooks{}
	if systemd {
		h.openManager = openCaptureManager
	}
	if enabled {
		var err error
		h.server, err = listenHooks(wire.Address, pids)
		if err != nil {
			return nil, err
		}
	}
	h.lifetime, h.stop = context.WithCancel(context.Background())
	return h, nil
}

func (h *lifecycleHooks) close() {
	if h != nil {
		h.stop()
		h.server.close()
	}
}

// Serialize the remaining monotonic budget against the current wall clock.
// True restore may have corrected CLOCK_REALTIME since reading the request.
func hookDeadline(ctx context.Context) int64 {
	if deadline, ok := ctx.Deadline(); ok {
		return time.Now().Add(time.Until(deadline)).UnixNano()
	}
	return 0
}

func (m executorMessage) hookContext(budget time.Duration) (context.Context, context.CancelFunc) {
	if m.HookDeadline != 0 {
		return context.WithDeadline(m.context(), time.Unix(0, m.HookDeadline))
	}
	return context.WithTimeout(m.context(), budget)
}

func reattachHookBudget(restored bool) time.Duration {
	if restored {
		return restoreHookBudget
	}
	return resumeHookBudget
}

// The stop latch can interrupt both application replies and a manager call.
func (h *lifecycleHooks) stageContext(parent context.Context) (context.Context, func()) {
	ctx, cancel := context.WithCancel(parent)
	stop := context.AfterFunc(h.lifetime, cancel)
	if h.lifetime.Err() != nil {
		cancel()
	}
	return ctx, func() { stop(); cancel() }
}

func (h *lifecycleHooks) prepare(ctx context.Context) error {
	if h == nil {
		return nil
	}
	if h.active {
		return errors.New("previous quiesce round still awaits release")
	}
	if err := h.lifetime.Err(); err != nil {
		return err
	}
	var tasks []func(context.Context) error
	if h.server != nil {
		r, err := h.server.begin()
		if err != nil {
			return err
		}
		h.round = r
		tasks = append(tasks, func(ctx context.Context) error { return h.server.exchange(ctx, r, wire.Quiesce) })
	}
	h.active = true
	// Keep the original deadline and stop latch separate from the sibling
	// cancellation used to interrupt the rest of the preparation.
	stage, cancel := h.stageContext(ctx)
	defer cancel()
	if h.openManager != nil {
		h.unit = &systemdQuiesceRound{open: h.openManager}
		tasks = append(tasks, func(ctx context.Context) error {
			if err := h.unit.Prepare(ctx, stage); err != nil {
				return fmt.Errorf("quiesce sandbox-quiesce.target: %w", err)
			}
			return nil
		})
	}
	ctx = stage
	// A member can disappear after its QUIESCED while systemd is still
	// preparing. Cancel the transaction promptly and join its cleanup.
	if h.unit != nil && h.round != nil {
		monitored, stopOnDisconnect := context.WithCancel(ctx)
		ctx = monitored
		defer stopOnDisconnect()
		failed := h.round.failed
		go func() {
			select {
			case <-ctx.Done():
			case <-failed:
				stopOnDisconnect()
			}
		}()
	}
	err := runHookTasks(ctx, true, tasks)
	if h.server != nil {
		if failure := h.server.prepared(h.round); failure != nil {
			return failure
		}
	}
	if err != nil {
		return err
	}
	return h.lifetime.Err()
}

func (h *lifecycleHooks) release(ctx context.Context, restored bool) error {
	if h == nil || !h.active {
		return nil
	}
	event := wire.Resume
	if restored {
		event = wire.Restore
	}
	var tasks []func(context.Context) error
	if h.server != nil {
		tasks = append(tasks, func(ctx context.Context) error { return h.server.exchange(ctx, h.round, event) })
	}
	if h.unit != nil {
		tasks = append(tasks, func(ctx context.Context) error {
			if err := h.unit.Settle(ctx); err != nil {
				return fmt.Errorf("%s sandbox-quiesce.target cleanup: %w", event, err)
			}
			return nil
		})
	}
	ctx, cancel := h.stageContext(ctx)
	defer cancel()
	if err := runHookTasks(ctx, false, tasks); err != nil {
		return err
	}
	if err := h.lifetime.Err(); err != nil {
		return err
	}
	if h.server != nil {
		h.server.complete(h.round)
	}
	h.active, h.round, h.unit = false, nil, nil
	return nil
}

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/kuasar-sandbox/guest-runtime/internal/wireio"
	"github.com/kuasar-sandbox/guest-runtime/pkg/guestabi/proto"
	"golang.org/x/sys/unix"
)

// Vsock dial uses exponential backoff because sandbox boot latency is
// the project's primary metric — every additional millisecond on the
// cold-start path matters. Start tight (microsecond grain) so the first
// ECONNREFUSED is followed almost immediately by a retry, then ramp
// until we hit a 10 ms cap. Total budget bounded by vsockDialDeadline.
const (
	vsockDialStart    = 100 * time.Microsecond
	vsockDialMax      = 10 * time.Millisecond
	vsockDialDeadline = 5 * time.Second
)

// vsockConn wraps an AF_VSOCK SOCK_STREAM fd as io.ReadWriteCloser
// implementing the deadline-aware net.Conn surface that
// proto.{Read,Write}Message needs.
type vsockConn struct {
	fd        int
	closeOnce sync.Once
	closeErr  error
	fdMu      sync.Mutex
	closed    bool
	closedCh  chan struct{}  // created under fdMu only when a retry needs a wakeup
	ioWG      sync.WaitGroup // admitted syscalls; Add is serialized with Close by fdMu
}

type fdIOFunc func(int, []byte) (int, error)

// retryInterruptedIO hides signal delivery from the stream abstraction. PID 1
// receives SIGCHLD while management connections are active, so raw AF_VSOCK
// syscalls can return (-1, EINTR) even though the connection is still healthy.
// Retry EINTR unless the operation reports a positive partial result, which
// must be returned to the caller unchanged.
func retryInterruptedIO(op fdIOFunc, fd int, b []byte) (int, error) {
	for {
		n, err := op(fd, b)
		if n > 0 || !errors.Is(err, syscall.EINTR) {
			return n, err
		}
	}
}

// rawIO pins the descriptor for one syscall. Never hold fdMu across blocking
// I/O: Close must be able to shutdown the socket before waiting for its users.
func (c *vsockConn) rawIO(op fdIOFunc, b []byte) (int, error) {
	c.fdMu.Lock()
	if c.closed {
		c.fdMu.Unlock()
		return 0, net.ErrClosed
	}
	c.ioWG.Add(1)
	c.fdMu.Unlock()
	defer c.ioWG.Done()
	return op(c.fd, b)
}

func (c *vsockConn) io(op fdIOFunc, b []byte) (int, error) {
	return retryMemoryIO(func() (int, error) {
		return retryInterruptedIO(func(_ int, b []byte) (int, error) {
			return c.rawIO(op, b) // recheck ownership after EINTR and ENOMEM
		}, c.fd, b)
	}, c.waitMemoryRetry)
}

// Eight no-progress ENOMEM attempts allow seven waits of 1..64 ms (127 ms
// planned delay). This bounds retry delay, not blocking syscall wall time.
// Positive partial results must be returned unchanged, never replayed.
func retryMemoryIO(op func() (int, error), wait func(time.Duration) error) (int, error) {
	for attempt := 0; ; attempt++ {
		n, err := op()
		if n > 0 || !errors.Is(err, syscall.ENOMEM) || attempt == 7 {
			return n, err
		}
		if err := wait(time.Millisecond << attempt); err != nil {
			return 0, err
		}
	}
}

func (c *vsockConn) waitMemoryRetry(delay time.Duration) error {
	c.fdMu.Lock()
	if c.closed {
		c.fdMu.Unlock()
		return net.ErrClosed
	}
	if c.closedCh == nil {
		c.closedCh = make(chan struct{})
	}
	done := c.closedCh
	c.fdMu.Unlock()
	// rawIO has released ioWG before this wait. Close can shutdown, join
	// admitted syscalls and close the fd without waiting on this retry itself.
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-done:
		return net.ErrClosed
	case <-timer.C:
		return nil
	}
}

// Each adapter owns its syscall retry and deadline policy. Re-enter it for the
// unwritten suffix so Close and the usage request's deadline still take effect.
func writeSocket(b []byte, doIO func(fdIOFunc, []byte) (int, error)) (int, error) {
	if len(b) == 0 {
		// Even an empty write checks the descriptor and the request deadline.
		_, err := doIO(syscall.Write, b)
		return 0, err
	}
	return wireio.WriteFull(func(p []byte) (int, error) { return doIO(syscall.Write, p) }, b)
}

func readSocket(b []byte, doIO func(fdIOFunc, []byte) (int, error)) (int, error) {
	n, err := doIO(syscall.Read, b)
	if n == 0 && err == nil && len(b) != 0 {
		return 0, io.EOF
	}
	// Linux reports -1 on syscall errors. io.Reader reports bytes consumed.
	return max(n, 0), err
}

func (c *vsockConn) Read(b []byte) (int, error) {
	return readSocket(b, c.io)
}

func (c *vsockConn) Write(b []byte) (int, error) {
	return writeSocket(b, c.io)
}

func (c *vsockConn) Close() error { return c.closeDescriptor(true) }

// release is used only when SCM_RIGHTS transfers an idle connection. Closing
// this copy must not shutdown the socket shared with its new owner.
func (c *vsockConn) release() error { return c.closeDescriptor(false) }

func (c *vsockConn) closeDescriptor(shutdown bool) error {
	c.closeOnce.Do(func() {
		c.fdMu.Lock()
		c.closed = true
		if c.closedCh != nil {
			close(c.closedCh)
		}
		if shutdown {
			_ = unix.Shutdown(c.fd, unix.SHUT_RDWR)
		}
		c.fdMu.Unlock()
		c.ioWG.Wait()
		c.closeErr = syscall.Close(c.fd)
	})
	return c.closeErr
}

func (c *vsockConn) shutdown() error {
	c.fdMu.Lock()
	defer c.fdMu.Unlock()
	if c.closed {
		return nil
	}
	return unix.Shutdown(c.fd, unix.SHUT_RDWR)
}

// SetDeadline applies SO_RCVTIMEO + SO_SNDTIMEO. AF_VSOCK supports both
// (kernel >= 5.16). Coarse-grained but adequate for our ms-level
// per-message budgets. A zero t means "no timeout" (block indefinitely)
// — used to clear the handshake deadline before handing a conn to a
// mux.Session, which relies on the conn closing (not a deadline) to
// unblock its read loop.
func (c *vsockConn) SetDeadline(t time.Time) error {
	c.fdMu.Lock()
	defer c.fdMu.Unlock()
	if c.closed {
		return net.ErrClosed
	}
	var tv unix.Timeval // {0,0} = no timeout
	if !t.IsZero() {
		d := time.Until(t)
		if d <= 0 {
			d = 1 * time.Microsecond
		}
		tv = unix.NsecToTimeval(d.Nanoseconds())
	}
	if err := unix.SetsockoptTimeval(c.fd, unix.SOL_SOCKET, unix.SO_RCVTIMEO, &tv); err != nil {
		return fmt.Errorf("SO_RCVTIMEO: %w", err)
	}
	if err := unix.SetsockoptTimeval(c.fd, unix.SOL_SOCKET, unix.SO_SNDTIMEO, &tv); err != nil {
		return fmt.Errorf("SO_SNDTIMEO: %w", err)
	}
	return nil
}

// SetLinger arms SO_LINGER so that Close blocks (up to sec seconds) until
// the connection is fully torn down rather than returning while the
// kernel defers removal. Without it, virtio-vsock keeps a guest-closed
// connection alive for VSOCK_CLOSE_TIMEOUT (8s) waiting for the peer's
// RST — which a snapshot taken in that window captures as a half-closed
// remnant. With it, Close returns only once the peer RST has removed the
// socket (virtio_transport_wait_close), so the MUX teardown is confirmed
// complete before quiesce acks (deterministic steady state, docs/guest-abi.md#quiesce).
func (c *vsockConn) SetLinger(sec int) error {
	c.fdMu.Lock()
	defer c.fdMu.Unlock()
	if c.closed {
		return net.ErrClosed
	}
	return unix.SetsockoptLinger(c.fd, unix.SOL_SOCKET, unix.SO_LINGER, &unix.Linger{Onoff: 1, Linger: int32(sec)})
}

// Apply close-on-exec atomically, including when a workload is forking.
func managementSocket(domain int) (int, error) {
	return unix.Socket(domain, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
}

func acceptManagementSocket(listener int) (int, unix.Sockaddr, error) {
	return unix.Accept4(listener, unix.SOCK_CLOEXEC)
}

// dialVsock opens an AF_VSOCK SOCK_STREAM socket and connects to (cid,
// port). The first attempt fires immediately; on ECONNREFUSED (host
// listener not yet ready) we exponentially back off from vsockDialStart
// up to vsockDialMax until vsockDialDeadline elapses. Returns a
// *vsockConn (a deadline-aware net.Conn-ish surface) so callers can
// SetDeadline both for management exchanges and before handing the conn
// to a mux.Session.
func dialVsock(cid, port uint32) (*vsockConn, error) {
	deadline := time.Now().Add(vsockDialDeadline)
	if sentry != nil {
		return dialSentryHost(sentry.host, deadline)
	}
	delay := vsockDialStart
	var lastErr error
	for {
		fd, err := managementSocket(unix.AF_VSOCK)
		if err != nil {
			return nil, fmt.Errorf("socket: %w", err)
		}
		err = unix.Connect(fd, &unix.SockaddrVM{CID: cid, Port: port})
		if err == nil {
			return &vsockConn{fd: fd}, nil
		}
		_ = unix.Close(fd)
		lastErr = err
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("dial deadline %s exceeded: %w", vsockDialDeadline, lastErr)
		}
		time.Sleep(delay)
		if delay < vsockDialMax {
			delay *= 2
			if delay > vsockDialMax {
				delay = vsockDialMax
			}
		}
	}
}

// bindVsockListener creates an AF_VSOCK SOCK_STREAM socket bound to
// (CID=any, port). Returns the listening fd. Must be called after
// phase 1 chroot (the syscall itself doesn't depend on rootfs but
// keeping a single ordering rule simplifies reasoning).
func bindVsockListener(port uint32) (int, error) {
	if sentry != nil {
		return bindSentryGuest(sentry.guest)
	}
	fd, err := managementSocket(unix.AF_VSOCK)
	if err != nil {
		return -1, fmt.Errorf("socket: %w", err)
	}
	// VMADDR_CID_ANY = 0xffffffff means "accept on any local CID".
	addr := &unix.SockaddrVM{CID: 0xffffffff, Port: port}
	if err := unix.Bind(fd, addr); err != nil {
		unix.Close(fd)
		return -1, fmt.Errorf("bind: %w", err)
	}
	if err := unix.Listen(fd, 16); err != nil {
		unix.Close(fd)
		return -1, fmt.Errorf("listen: %w", err)
	}
	return fd, nil
}

// The Host opens one connection per operation and finishes CONNECT before
// sending a request. The single accept loop assigns the order before dispatch:
// goroutines can read their frames or acquire the lifecycle lock out of order.
// The listener and both counters survive capture and restore with the Guest.
type managementListener struct {
	accepted       uint64 // owned by the accept loop
	latest         uint64 // last lifecycle admission, protected by managementLifecycle
	replaceNetwork func(*proto.NetworkSpec) error
	freeze, thaw   func() error
}

func newManagementListener() *managementListener {
	return &managementListener{replaceNetwork: applyNetworkReplace, freeze: cgroupFreeze, thaw: cgroupThaw}
}

func (l *managementListener) next() uint64 {
	l.accepted++
	return l.accepted
}

// The listener answers ping before Launch and stays open across quiesce.
func serveReverseChannelDynamic(listenFD int, executor *atomic.Pointer[executorClient]) {
	listener := newManagementListener()
	for {
		nfd, _, err := acceptManagementSocket(listenFD)
		if err != nil {
			if errors.Is(err, unix.EINTR) {
				continue
			}
			logf("reverse-channel: accept error %v (continuing)", err)
			time.Sleep(10 * time.Millisecond)
			continue
		}
		go func(fd int, sequence uint64) {
			c := &vsockConn{fd: fd}
			current := executor.Load()
			var execution executionControl
			if current != nil && current.ready.Load() {
				execution = current
			}
			shutdown := func() {
				if current == nil {
					doReboot()
				} else {
					current.shutdown()
				}
			}
			if handed := listener.handle(c, sequence, execution, shutdown); !handed {
				_ = c.Close()
			}
		}(nfd, listener.next())
	}
}

// The stop path shares this lock. Ping and usage never wait for an inner
// executor that may already be frozen.
var managementLifecycle sync.Mutex

// handle returns true when the connection has been handed to the inner.
func (l *managementListener) handle(c *vsockConn, sequence uint64, execution executionControl, shutdown func()) (handedToMUX bool) {
	// Per-conn handshake deadline: tight enough that a stuck host can't
	// pin a goroutine forever, generous enough for quiesce (drop_caches +
	// the MUX-close round-trip can take a few seconds). Cleared before a
	// conn is handed to a mux.Session (which relies on Close, not a
	// deadline, to unblock its read loop).
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))

	req, err := proto.ReadMessage(c)
	if err != nil {
		logf("reverse-channel: read: %v", err)
		return false
	}
	received := time.Now()
	if req.NetworkFiles != nil && req.Type != proto.TypeRestoreNetworkFiles {
		_ = proto.WriteMessage(c, &proto.Message{Type: proto.TypeError, Msg: "network file updates require restore_network_files"})
		return false
	}
	switch req.Type {
	case proto.TypeQuiesce, proto.TypeRestore, proto.TypeRestoreNetworkFiles, proto.TypeAttach:
		managementLifecycle.Lock()
		defer managementLifecycle.Unlock()
		// Advance even on failure: an earlier request must never undo a
		// newer attempt. Epoch is a Host retry counter and can be reused.
		if sequence <= l.latest {
			_ = proto.WriteMessage(c, &proto.Message{Type: proto.TypeError, Msg: "stale lifecycle request"})
			return false
		}
		l.latest = sequence
		if client, ok := execution.(*executorClient); ok && client.stopping.Load() {
			_ = proto.WriteMessage(c, &proto.Message{Type: proto.TypeError, Msg: "sandbox is shutting down"})
			return false
		}
	}
	switch req.Type {
	case proto.TypeShutdown:
		// Accept once before replying. A lost ACK cannot undo a stop that
		// the Host may already be independently fencing against its deadline.
		if client, ok := execution.(*executorClient); !ok || client.systemd == nil {
			initialLaunch.exited(0)
		}
		shutdown()
		_ = proto.WriteMessage(c, &proto.Message{Type: proto.TypeAck})
		return false
	case proto.TypeUsageRequest:
		guestUsage.serve(c, req)
		return false
	case proto.TypePing:
		// Echo id + t_send_ns; host computes RTT.
		// Capture pauses the host ticker and waits for EOF. Linger makes that
		// EOF exchange a bounded transport teardown instead of leaving this
		// management 4-tuple half-closed in snapshot memory.
		if err := c.SetLinger(muxCloseLingerSec); err != nil {
			logf("reverse-channel: ping SO_LINGER: %v (continuing)", err)
		}
		if err := proto.WriteMessage(c, &proto.Message{Type: proto.TypePong, ID: req.ID, TSendNs: req.TSendNs, InitialLaunchState: initialLaunch.snapshot()}); err != nil {
			logf("reverse-channel: write pong: %v", err)
		}
		return false

	case proto.TypeExec, proto.TypeConnect:
		if execution == nil {
			_ = proto.WriteMessage(c, &proto.Message{Type: proto.TypeError, Msg: "workload not launched"})
			return false
		}
		handed, err := execution.runSession(c, req)
		if err != nil {
			logf("reverse-channel: execution handoff: %v", err)
		}
		return handed

	case proto.TypeRestore, proto.TypeRestoreNetworkFiles:
		if sentry != nil {
			if err := validateSentryNetwork(req.Network); err != nil {
				_ = proto.WriteMessage(c, &proto.Message{Type: proto.TypeError, Msg: err.Error()})
				return false
			}
		}
		if execution == nil {
			_ = proto.WriteMessage(c, &proto.Message{Type: proto.TypeError, Msg: "workload not launched"})
			return false
		}
		usageCtx, usageCancel := context.WithTimeout(context.Background(), 2*time.Second)
		usageErr := guestUsage.pause(usageCtx)
		usageCancel()
		if usageErr != nil {
			logf("usage restore barrier: %v", usageErr)
			reportManagementFailure(c, "restore usage", usageErr)
			return false
		}
		logf("reverse-channel: restore epoch=%d — re-establishing stdio MUX", req.Epoch)
		if req.Type == proto.TypeRestoreNetworkFiles {
			if err := execution.refreshNetworkFiles(req.NetworkFiles); err != nil {
				reportManagementFailure(c, "restore network files", err)
				return false
			}
		}
		// Sentry already re-establishes wall time when loading kernel state.
		// CH reloaded the snapshot's CLOCK_REALTIME verbatim, so the
		// guest wall clock is stale by the whole dormant interval. Jump
		// it to the host's now before the post-reattach thaw, so the
		// thawed app never observes the stale clock. Monotonic clocks are
		// unaffected (Go timers, ping RTT, mem_report ticker keep
		// running). Best-effort: a failure just leaves the stale clock.
		if sentry == nil && req.WallclockNs > 0 {
			ts := unix.NsecToTimespec(req.WallclockNs)
			if err := unix.ClockSettime(unix.CLOCK_REALTIME, &ts); err != nil {
				logf("reverse-channel: restore clock_settime: %v", err)
			} else {
				logf("reverse-channel: restore wall clock set to host now (epoch=%d)", req.Epoch)
			}
		}
		if sentry != nil {
			// netstack has already restored the listener set. Never flush its
			// routes or try a virtio-net lookup, including on a nil request.
			if err := applyNetworkHostname(req.Network); err != nil {
				reportManagementFailure(c, "restore hostname", err)
				return false
			}
		} else {
			// A VM restore resets stale neighbor/TCP state even for an
			// unchanged or nil spec. Keep the existing best-effort policy.
			logf("reverse-channel: restore network reset starting (epoch=%d)", req.Epoch)
			if err := l.replaceNetwork(req.Network); err != nil {
				logf("reverse-channel: restore network: %v", err)
			}
		}
		// Establish a new observation epoch and pause sampling before
		// restore_ack. This serializes with an in-flight mem_report exchange, so
		// neither an old-epoch delivery nor a pre-ACK sample can become the first
		// trusted restore observation.
		logf("reverse-channel: restore mem_report epoch transition starting")
		reportEpoch, err := guestMemReports.advanceEpochAndPause()
		if err != nil {
			logf("reverse-channel: restore mem_report epoch: %v", err)
			return false
		}
		logf("reverse-channel: restore mem_report epoch=%d", reportEpoch)
		handed, err := finishReattach(c, execution, req.Epoch, true, received, l.thaw)
		if err != nil {
			logf("reverse-channel: %v", err)
			return handed
		}
		// Restore, like cold boot, sends the first trustworthy observation
		// immediately after its lifecycle barrier instead of waiting up to one
		// periodic interval.
		go guestMemReports.attempt(readMemInfo, notifyMemReport, logf)
		return true

	case proto.TypeAttach:
		if execution == nil {
			_ = proto.WriteMessage(c, &proto.Message{Type: proto.TypeError, Msg: "workload not launched"})
			return false
		}
		logf("reverse-channel: attach epoch=%d — re-establishing stdio MUX", req.Epoch)
		// Clear the platform freeze request even if freeze confirmation failed:
		// cgroup.events:frozen=0 does not imply cgroup.freeze=0. This is
		// idempotent for an ordinary live MUX reconnect as well.
		// Quiesce drains and pauses guest→host memory observations before the
		// VM freeze. Attach resumes the same live epoch; a true restore instead
		// advances the epoch in the TypeRestore branch above.
		handed, err := finishReattach(c, execution, req.Epoch, false, received, l.thaw)
		if err != nil {
			logf("reverse-channel: %v", err)
			return handed
		}
		return true

	case proto.TypeQuiesce:
		if execution == nil {
			_ = proto.WriteMessage(c, &proto.Message{Type: proto.TypeError, Msg: "workload not launched"})
			return false
		}
		// A prior observed storage failure cannot be cleared by retrying a
		// syscall. Reject before changing admission or contacting the inner.
		if err := guestFilesystems.checkCaptureStart(); err != nil {
			_ = proto.WriteMessage(c, &proto.Message{Type: proto.TypeError, Msg: err.Error()})
			return false
		}
		usageCtx, usageCancel := context.WithTimeout(context.Background(), 2*time.Second)
		usageErr := guestUsage.pause(usageCtx)
		usageCancel()
		if usageErr != nil {
			logf("usage quiesce barrier: %v", usageErr)
			reportManagementFailure(c, "quiesce usage", usageErr)
			return false
		}
		logf("reverse-channel: quiesce — drain execution, freeze and prepare storage")
		// All inner-owned sessions and launch admission must settle before its
		// PID 1 is frozen. Nothing after this RPC waits for an inner goroutine.
		hookCtx, cancelHooks := context.WithDeadline(context.Background(), received.Add(quiesceHookBudget))
		defer cancelHooks()
		drain := func() error { return execution.quiesce(hookCtx) }
		var watch *hookWatch
		if client, ok := execution.(*executorClient); ok && usesLifecycleSocket(client.spec) {
			watch, err = newHookWatch()
			if err != nil {
				_ = proto.WriteMessage(c, &proto.Message{Type: proto.TypeError, Msg: err.Error()})
				return false
			}
			defer watch.close()
			drain = func() error {
				if err := client.quiesceWatching(hookCtx, int(watch.send.Fd())); err != nil {
					return err
				}
				return watch.finish()
			}
		}
		if err := quiesceExecutionAndMemoryReports(drain, guestMemReports); err != nil {
			_ = proto.WriteMessage(c, &proto.Message{Type: proto.TypeError, Msg: err.Error()})
			logf("reverse-channel: quiesce execution drain failed: %v", err)
			return false
		}
		if client, ok := execution.(*executorClient); ok && client.stopping.Load() {
			_ = proto.WriteMessage(c, &proto.Message{Type: proto.TypeError, Msg: "environment stopped during quiesce"})
			return false
		}
		// A pending freeze can complete later. Fail capture and let the
		// subsequent attach explicitly withdraw the freeze request.
		if err := l.freeze(); err != nil {
			logf("reverse-channel: quiesce freeze failed: %v", err)
			reportManagementFailure(c, "quiesce freeze", err)
			return false
		}
		// User tasks are stopped; now drain outer autofs assembly/projection
		// writes and keep their admission closed until attach/restore.
		guestSlots.pauseMounts()
		dropCachesResult, err := runQuiesce(req.SkipDropCaches)
		if err != nil {
			logf("reverse-channel: quiesce storage failed: %v", err)
			_ = proto.WriteMessage(c, &proto.Message{Type: proto.TypeError, Msg: err.Error()})
			return false
		}
		// This management connection is the final host→guest vsock flow before
		// /vm.pause. Arm the same bounded linger as MUX/forward connections;
		// the host waits for EOF after quiesced, so Close completes a transport
		// teardown barrier instead of leaving a half-closed 4-tuple in memory S.
		if err := c.SetLinger(muxCloseLingerSec); err != nil {
			logf("reverse-channel: quiesce SO_LINGER: %v (continuing)", err)
		}
		if watch != nil {
			if err := watch.verify(); err != nil {
				_ = proto.WriteMessage(c, &proto.Message{Type: proto.TypeError, Msg: err.Error()})
				return false
			}
		}
		if client, ok := execution.(*executorClient); ok {
			if err := client.commitLifecycleResponse(); err != nil {
				_ = proto.WriteMessage(c, &proto.Message{Type: proto.TypeError, Msg: err.Error()})
				return false
			}
		}
		if err := proto.WriteMessage(c, &proto.Message{
			Type:             proto.TypeQuiesced,
			DropCachesResult: dropCachesResult,
		}); err != nil {
			logf("reverse-channel: write quiesced: %v", err)
		}
		return false

	default:
		logf("reverse-channel: unknown type %q", req.Type)
		_ = proto.WriteMessage(c, &proto.Message{Type: proto.TypeError, Msg: "unknown type"})
		return false
	}
}

func reportManagementFailure(c *vsockConn, stage string, err error) {
	_ = proto.WriteMessage(c, &proto.Message{Type: proto.TypeError, Msg: fmt.Sprintf("%s: %.512s", stage, err.Error())})
}

// finishReattach is the thaw/ACK/MUX boundary. The narrow thaw seam also lets
// socket tests hold this boundary without freezing the test process's cgroup.
func finishReattach(c *vsockConn, execution executionControl, epoch uint32, newHost bool, received time.Time, thaw func() error) (_ bool, err error) {
	ack, operation := proto.TypeAttachAck, "attach"
	if newHost {
		ack, operation = proto.TypeRestoreAck, "restore"
	}
	// The Host starts its immediate usage round as soon as it receives the
	// ACK. Admit raw reads first; unlike exec and mem_report, these neither
	// enter the app cgroup nor drive the resource controller. A true restore
	// resets the old Host's IDs exactly once, before accepting any new ones.
	service := guestUsage
	needsRollback, generation := service.resume(newHost)
	defer func() {
		if err != nil && needsRollback {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			if pauseErr := service.rollbackResume(ctx, generation); pauseErr != nil {
				logf("usage %s rollback: %v", operation, pauseErr)
			}
		}
	}()
	// ACK is the host's readiness barrier. Complete thaw and reopen launch
	// gates before publishing it: the host may deliver exec immediately.
	// Thaw only writes the freezer control file; it does not wait for the
	// app or its output. Console pumps can stay parked until the ACK has
	// been written and this connection can safely carry MUX frames.
	guestSlots.resumeMounts()
	if thaw != nil {
		if err := thaw(); err != nil {
			reportManagementFailure(c, operation+" thaw", err)
			return false, fmt.Errorf("%s thaw: %w", operation, err)
		}
	}
	// Only after thaw can the inner acknowledge its local readiness. This
	// includes opening exec gates before the Host can act on the ACK.
	hookCtx, cancelHooks := context.WithTimeout(context.Background(), reattachHookBudget(newHost)-time.Since(received))
	defer cancelHooks()
	if err := execution.prepareReattach(hookCtx, newHost); err != nil {
		_ = proto.WriteMessage(c, &proto.Message{Type: proto.TypeError, Msg: err.Error()})
		return false, fmt.Errorf("%s readiness: %w", operation, err)
	}
	spec := execution.stdioSpec()
	resp := &proto.Message{Type: ack, Epoch: epoch, Stdio: &spec, AppState: proto.AppStateRunning}
	if client, ok := execution.(*executorClient); ok {
		if err := client.commitLifecycleResponse(); err != nil {
			return false, err
		}
	}
	if err := proto.WriteMessage(c, resp); err != nil {
		return false, fmt.Errorf("write %s_ack: %w", operation, err)
	}
	handed, err := execution.attachSession(c)
	if err != nil {
		return handed, fmt.Errorf("%s MUX handoff: %w", operation, err)
	}
	// Resource observations must still start after ACK/MUX establishment,
	// even though execution is already eligible before the host sees ACK.
	guestMemReports.resumeEpoch()
	service.commitResume(generation)
	return true, nil
}

// resumeAfterThaw reopens every cold-process launch/forward gate only after
// the application cgroup is runnable again. os/exec holds Go's process-wide
// ForkLock while clone3(CLONE_INTO_CGROUP) enters the target cgroup. Reopening
// exec before thaw lets clone3 block in the frozen cgroup while cgroupThaw's
// os.WriteFile waits for the same ForkLock to open cgroup.freeze, producing a
// permanent post-restore deadlock.
func resumeAfterThaw(sup *supervisorState, thaw func() error) error {
	if thaw != nil {
		if err := thaw(); err != nil {
			return err
		}
	}
	sup.execReg.endQuiesce()
	sup.connReg.endQuiesce()
	sup.acceptLn.reopen()
	sup.pluginReg.endQuiesce()
	sup.quiescing.Store(false)
	return nil
}

// quiesceExecutionAndMemoryReports drains inner-owned execution sessions before
// outer-owned observations. A failed execution barrier leaves observations
// running while the Host abandons and recovers the capture.
func quiesceExecutionAndMemoryReports(drain func() error, reports *memReportStream) error {
	if err := drain(); err != nil {
		return err
	}
	// Drain the periodic guest→host memory report before freezing. Its
	// stream mutex covers the whole vsock exchange; capturing it locked would
	// restore a goroutine waiting on an obsolete host connection and
	// permanently block TypeRestore's epoch transition.
	reports.pauseAndDrain()
	return nil
}

// notifyAppStarted dials the host launch UDS and sends a short-conn
// app_started notification. Best-effort: errors are logged but not fatal to
// the guest. The same token-bound initial fact remains available in Pong
// when this notification or its ACK is lost.
func notifyAppStarted(pid int) error {
	if innerEvents != nil {
		_, err := innerEvents.request(executorMessage{Op: "started", PID: pid}, -1)
		return err
	}
	conn, err := dialVsock(proto.VsockHostCID, proto.LaunchPort)
	if err != nil {
		return fmt.Errorf("dial: %w", err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(proto.DeadlineAppNotify))
	if err := proto.WriteMessage(conn, &proto.Message{Type: proto.TypeAppStarted, PID: pid, InitialLaunchState: initialLaunch.snapshot()}); err != nil {
		return fmt.Errorf("write: %w", err)
	}
	resp, err := proto.ReadMessage(conn)
	if err != nil {
		return fmt.Errorf("read: %w", err)
	}
	if resp.Type != proto.TypeAck {
		return fmt.Errorf("unexpected response %q", resp.Type)
	}
	return nil
}

// notifyMemReport pushes one sequenced /proc/meminfo observation. The caller
// retains the same report across a failed exchange and retries it later.
func notifyMemReport(report proto.MemReport) error {
	conn, err := dialVsock(proto.VsockHostCID, proto.LaunchPort)
	if err != nil {
		return fmt.Errorf("dial: %w", err)
	}
	defer conn.Close()
	return exchangeMemReport(conn, report, memReportNotifyDeadline)
}

// exchangeMemReport covers the connected write/ACK exchange. Keeping it
// separate from AF_VSOCK dial makes the pressure-delayed ACK boundary
// deterministic in unit tests. AF_VSOCK implements SetDeadline with socket
// timeouts that restart for each blocking syscall, so the close timer is the
// authoritative wall-clock bound across partial header/payload reads.
func exchangeMemReport(conn interface {
	Read([]byte) (int, error)
	Write([]byte) (int, error)
	SetDeadline(time.Time) error
	Close() error
}, report proto.MemReport, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	timerDone := make(chan struct{})
	timer := time.AfterFunc(time.Until(deadline), func() {
		defer close(timerDone)
		// Closing a file descriptor in another goroutine does not reliably
		// interrupt a blocked Linux socket syscall. Shut down the concrete
		// AF_VSOCK connection first; Close remains the portable fallback for
		// tests and prevents any later operation after the budget expires.
		if c, ok := conn.(*vsockConn); ok {
			_ = c.shutdown()
		}
		_ = conn.Close()
	})
	defer func() {
		if !timer.Stop() {
			<-timerDone
		}
	}()
	_ = conn.SetDeadline(deadline)
	if err := proto.WriteMessage(conn, &proto.Message{
		Type:      proto.TypeMemReport,
		MemReport: &report,
	}); err != nil {
		return fmt.Errorf("write: %w", err)
	}
	resp, err := proto.ReadMessage(conn)
	if err != nil {
		return fmt.Errorf("read: %w", err)
	}
	if resp.Type != proto.TypeMemReportAck {
		return fmt.Errorf("unexpected response %q", resp.Type)
	}
	return nil
}

// notifyAppExited dials the host launch UDS and sends a short-conn
// app_exited notification. sig != 0 means the app was killed by that
// signal (code is then 128+sig per the shell convention). Best-effort —
// the guest reboots regardless of outcome (docs/guest-abi.md#supervision).
func notifyAppExited(code, sig int, reason string) {
	if innerEvents != nil {
		if _, err := innerEvents.request(executorMessage{Op: "exited", Code: code, Signal: sig, Reason: reason}, -1); err != nil {
			logf("primary exit notification: %v", err)
		}
		return
	}
	initialLaunch.exited(code)
	conn, err := dialVsock(proto.VsockHostCID, proto.LaunchPort)
	if err != nil {
		logf("app_exited notify: dial: %v (continuing reboot)", err)
		return
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(proto.DeadlineAppNotify))
	if err := proto.WriteMessage(conn, &proto.Message{Type: proto.TypeAppExited, Code: code, TermSignal: sig, InitialLaunchState: initialLaunch.snapshot()}); err != nil {
		logf("app_exited notify: write: %v", err)
		return
	}
	if _, err := proto.ReadMessage(conn); err != nil {
		logf("app_exited notify: read ack: %v (continuing reboot)", err)
	}
}

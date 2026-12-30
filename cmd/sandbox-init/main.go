// sandbox-init is the guest PID 1 binary inside the sandbox VM.
//
// The outer PID 1 owns boot, storage, Host management and VM shutdown. It
// launches a second instance as PID 1 of the user execution environment; that
// inner init owns one-shot init, the primary, plugins, exec and console sessions.
// The two communicate through a private descriptor-passing Unix connection.
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/kuasar-sandbox/guest-runtime/internal/version"
	"github.com/kuasar-sandbox/guest-runtime/pkg/guestabi/mux"
	"github.com/kuasar-sandbox/guest-runtime/pkg/guestabi/proto"
	"golang.org/x/sys/unix"
)

const (
	devicePollInterval = 50 * time.Millisecond
	devicePollTimeout  = 10 * time.Second
	gracefulShutdown   = 10 * time.Second

	// memReportInterval is the period of the /proc/meminfo sampler that feeds
	// the sandbox-local Budget controller. Cold boot sends once immediately
	// after launch; restore advances the epoch before restore_ack, and later
	// attempts use this same periodic stream.
	memReportInterval = 5 * time.Second

	// memReportNotifyDeadline is deliberately longer than the generic
	// app-lifecycle notification deadline. A memory report traverses the CH
	// vsock worker precisely while the VMM may be throttled by memory.high;
	// 200 ms repeatedly expires in that state even though the guest and host
	// remain healthy. Once connected, keep the exchange bound below the
	// reporting interval so a lost ACK does not consume the next periodic
	// attempt (the connect retry has its own existing budget).
	memReportNotifyDeadline = 4 * time.Second
)

func main() {
	if len(os.Args) >= 2 && os.Args[1] == "sentry-relay" {
		if err := runSentryRelay(os.Args[2:], os.Stdin, os.Stdout); err != nil {
			die("sentry-relay: %v", err)
		}
		return
	}

	if version.PrintIfRequested("sandbox-init") {
		return
	}
	if len(os.Args) == 3 && os.Args[1] == "systemd-bootstrap" {
		runSystemdBootstrap(os.Args[2])
		return
	}
	if len(os.Args) == 5 && os.Args[1] == "systemd-executor" {
		flavor, delegated := strings.CutPrefix(os.Args[4], "sentry-")
		sentryService = delegated
		runSystemdService(os.Args[2], os.Args[3] == "1", flavor == "runtime")
		return
	}
	// One-shot init command forked with its final credential, Dir and Env.
	if len(os.Args) >= 3 && os.Args[1] == "init-command" {
		path, err := initCommandPath(os.Args[2], os.Environ(), ".")
		if err == nil {
			err = syscall.Exec(path, os.Args[2:], os.Environ())
		}
		die("init command %q: %v", os.Args[2], err)
	}
	// Primary helper: [self, exec-child, isolated, placeholder, cred, cwd, exec, args...].
	if len(os.Args) >= 7 && os.Args[1] == "exec-child" {
		runPrimaryExecChild(os.Args[2] == "1", os.Args[3] == "1",
			os.Args[4], os.Args[5], os.Args[6], os.Args[7:])
		return
	}
	// Plugin helper: direct final-cgroup placement in the inner init's inherited
	// environment, followed by the configured identity and final exec.
	if len(os.Args) >= 5 && os.Args[1] == "plugin-child" {
		runPluginExecChild(os.Args[2], os.Args[3], os.Args[4], os.Args[5:])
		return
	}
	// Joined exec command (sandbox-ctl exec): forked into the app PID namespace
	// by exec-join, then joins the app mount namespace itself before resolving
	// its credential and final executable.
	if len(os.Args) >= 5 && os.Args[1] == "exec-child-joined" {
		runJoinedExecChild(os.Args[2], os.Args[3], os.Args[4], os.Args[5:])
		return
	}
	// nsenter helper for sandbox-ctl exec.
	// argv: [self, "exec-join", appPid, tty(0|1), user|-, cwd, argv0, args...]
	if len(os.Args) >= 7 && os.Args[1] == "exec-join" {
		runExecJoin(os.Args[2], os.Args[3], os.Args[4], os.Args[5], os.Args[6], os.Args[7:])
		return
	}
	if len(os.Args) == 4 && os.Args[1] == "inner" {
		runInner(os.Args[2] == "1", os.Args[3] == "1")
		return
	}
	logf("sandbox-init starting (pid=%d)", os.Getpid())
	if os.Getpid() != 1 {
		die("must run as PID 1, got %d", os.Getpid())
	}

	if len(os.Args) >= 2 && os.Args[1] == "sentry" {
		if len(os.Args) != 3 {
			die("sentry requires an instance ID")
		}
		var err error
		sentry, err = newSentryEndpoints(os.Args[2])
		if err != nil {
			die("%v", err)
		}
	}

	// The reverse-channel listener is socket-only (no rootfs dependency) and
	// MUST be bound before hello — the host starts its ping ticker the moment
	// it writes `launch`, so the bound socket has to exist or that ping hits
	// ECONNREFUSED. Bind it first so the launch handshake can run concurrently
	// with overlay assembly. (Loopback comes later — it reads sysfs.)
	revFD, err := bindVsockListener(proto.LaunchPort)
	if err != nil {
		die("management listen: %v", err)
	}

	// Base runtime startup is deliberately workload-independent. Only the
	// sandbox-runtime root and management facilities are initialized here. The
	// host may keep this RuntimeReady state alive before publishing a workload.
	if sentry != nil {
		if err := checkSentryBase(); err != nil {
			die("sentry base runtime: %v", err)
		}
	} else {
		if err := phaseBaseRuntime(); err != nil {
			die("base runtime: %v", err)
		}
		if err := bringUpLoopback(); err != nil {
			die("bring up loopback: %v", err)
		}
	}

	// Start the reverse management channel before runtime_ready. A base runtime
	// must answer ping while it waits for Launch; exec/connect/quiesce remain
	// unavailable until a workload supervisor is installed.
	var executor atomic.Pointer[executorClient]
	go serveReverseChannelDynamic(revFD, &executor)
	stopCh := make(chan os.Signal, 4)
	signal.Notify(stopCh, syscall.SIGTERM, syscall.SIGINT)
	go func() {
		for sig := range stopCh {
			logf("outer received %v", sig)
			if current := executor.Load(); current != nil {
				if current.systemd == nil {
					initialLaunch.exited(0)
				}
				current.shutdown()
			} else {
				doReboot()
			}
		}
	}()

	// runtime_ready is the hello itself. The host may defer its launch reply for
	// an arbitrary assignment interval; that interval is not launch execution.
	spec, conn, err := waitForLaunch()
	if err != nil {
		die("launch handshake: %v", err)
	}
	initialLaunch.begin(spec.InitialLaunchToken)
	logf("runtime ready: launch spec received; assembling workload root")

	if err := phaseWorkloadRoot(spec); err != nil {
		if sentry != nil || systemdEnabled(spec) {
			failSystemdLaunch(conn, fmt.Errorf("workload root: %w", err))
		}
		die("workload root: %v", err)
	}
	if err := applyEnvironment(spec); err != nil {
		if systemdEnabled(spec) {
			failSystemdLaunch(conn, fmt.Errorf("apply environment: %w", err))
		}
		die("apply environment: %v", err)
	}
	client, child, err := startExecutor(spec)
	if err != nil {
		if systemdEnabled(spec) {
			failSystemdLaunch(conn, fmt.Errorf("start systemd environment: %w", err))
		}
		die("start inner init: %v", err)
	}
	executor.Store(client)
	if err := client.launch(conn); err != nil {
		initialLaunch.failed(err)
		logf("inner launch failed: %v", err)
		if client.systemd != nil {
			client.beginEnvironmentStop("Launch failed", stopFailed)
		} else {
			_ = child.Process.Kill()
		}
		<-client.processDone
		client.reportEnvironmentExit()
		doReboot()
	}
	select {
	case <-client.processDone:
		if !client.terminal.Load() {
			logf("environment PID 1 exited without primary exit notification (stopping=%t): %v", client.stopping.Load(), client.processErr)
		}
	case <-client.ended:
		if client.systemd != nil {
			client.beginEnvironmentStop("primary terminal exit", stopNormal)
		} else {
			_ = child.Process.Kill()
		}
		<-client.processDone
	case <-client.link.done:
		logf("inner management connection closed")
		if client.systemd != nil {
			client.beginEnvironmentStop("executor control EOF", stopUnverified)
		} else {
			_ = child.Process.Kill()
		}
		<-client.processDone
	}
	client.reportEnvironmentExit()
	// An unexpected inner exit is a Guest failure, not an invented successful
	// primary exit. Preserve the last published initial-launch fact.
	doReboot()
}

// singleDiskRoot records the disk mode resolved from /proc/cmdline in phase1a
// (single-disk vs two-disk overlay). Read later by applyVolumeMounts to place
// `empty` volume sources correctly. Only the outer init assembles storage.
var singleDiskRoot bool

// singleDiskFromCmdline reports whether the kernel cmdline selects single-disk
// mode (sandbox.root.layout=single, set by the host's CHCommand). /proc must be
// mounted. Absent ⇒ two-disk overlay mode (the default).
func singleDiskFromCmdline() bool {
	b, err := os.ReadFile("/proc/cmdline")
	if err != nil {
		logf("phase1a: read /proc/cmdline: %v (assuming overlay mode)", err)
		return false
	}
	for _, tok := range strings.Fields(string(b)) {
		if tok == "sandbox.root.layout=single" {
			return true
		}
	}
	return false
}

// phaseBaseRuntime mounts only sandbox-runtime facilities needed before a
// workload exists. It deliberately does not probe, read, or mount /dev/vd*.
func phaseBaseRuntime() error {
	for _, m := range []struct {
		source, target, fstype string
		flags                  uintptr
	}{
		{"proc", "/proc", "proc", 0},
		{"sysfs", "/sys", "sysfs", 0},
		{"devtmpfs", "/dev", "devtmpfs", 0},
	} {
		if err := unix.Mount(m.source, m.target, m.fstype, m.flags, ""); err != nil {
			if errors.Is(err, unix.EBUSY) {
				continue
			}
			return fmt.Errorf("mount %s on %s: %w", m.source, m.target, err)
		}
	}

	singleDiskRoot = singleDiskFromCmdline() // /proc is mounted now
	// The native guest owns this devtmpfs and network namespace.
	for _, link := range []struct{ name, target string }{
		{"/dev/fd", "/proc/self/fd"},
		{"/dev/stdin", "/proc/self/fd/0"},
		{"/dev/stdout", "/proc/self/fd/1"},
		{"/dev/stderr", "/proc/self/fd/2"},
	} {
		if err := os.Symlink(link.target, link.name); err != nil && !errors.Is(err, os.ErrExist) {
			return fmt.Errorf("create %s: %w", link.name, err)
		}
	}
	for _, param := range []struct{ path, value string }{
		{"/proc/sys/net/ipv4/ip_unprivileged_port_start", "0"},
		{"/proc/sys/net/ipv4/ping_group_range", "0 2147483647"},
	} {
		if err := os.WriteFile(param.path, []byte(param.value), 0); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("configure %s: %w", param.path, err)
		}
	}
	return raiseOpenFileLimit()
}

func raiseOpenFileLimit() error {
	var limit syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &limit); err != nil {
		return fmt.Errorf("read open file limit: %w", err)
	}
	const target = 1 << 20
	if limit.Max >= target {
		return nil
	}
	raw, err := os.ReadFile("/proc/sys/fs/nr_open")
	if err != nil {
		return fmt.Errorf("read nr_open: %w", err)
	}
	ceiling, err := strconv.ParseUint(strings.TrimSpace(string(raw)), 10, 64)
	if err != nil {
		return fmt.Errorf("parse nr_open: %w", err)
	}
	if maxFiles := min(ceiling, target); limit.Max < maxFiles {
		limit.Max = maxFiles
		if err := syscall.Setrlimit(syscall.RLIMIT_NOFILE, &limit); err != nil {
			return fmt.Errorf("raise open file limit: %w", err)
		}
	}
	return nil
}

// phaseWorkloadRoot begins only after host storage commit. It is the first
// phase that probes or mounts workload block devices.
func phaseWorkloadRoot(spec *proto.LaunchSpec) error {
	if err := pinSystemdPayload(spec); err != nil {
		return err
	}
	ext4Options, err := ext4MountOptions(spec.Ext4Discard)
	if err != nil {
		return err
	}
	if sentry != nil {
		if err := prepareSentryRoot(spec); err != nil {
			return err
		}
	} else if singleDiskRoot {
		logf("phase1a: base mounts done; single-disk mode, waiting for vda")
		if err := waitForDevice("/dev/vda", devicePollTimeout); err != nil {
			return fmt.Errorf("wait /dev/vda: %w", err)
		}
		// The single root disk is a writable ext4 CoW; mount it directly.
		if err := unix.Mount("/dev/vda", "/sysroot", "ext4", 0, ext4Options); err != nil {
			return fmt.Errorf("mount blk0 (ext4 rw) on /sysroot: %w", err)
		}
		logf("phase1a: single-disk root mounted at /sysroot")
	} else {
		logf("phase1a: base mounts done; waiting for vda/vdb")
		if err := waitForDevice("/dev/vda", devicePollTimeout); err != nil {
			return fmt.Errorf("wait /dev/vda: %w", err)
		}
		if err := waitForDevice("/dev/vdb", devicePollTimeout); err != nil {
			return fmt.Errorf("wait /dev/vdb: %w", err)
		}
		logf("phase1a: vda+vdb present")

		if err := unix.Mount("/dev/vda", "/overlay/lower", "erofs", unix.MS_RDONLY, ""); err != nil {
			return fmt.Errorf("mount blk0 (erofs ro) on /overlay/lower: %w", err)
		}
		if err := unix.Mount("/dev/vdb", "/overlay/upper", "ext4", 0, ext4Options); err != nil {
			return fmt.Errorf("mount blk1 (ext4 rw) on /overlay/upper: %w", err)
		}
		if err := os.MkdirAll("/overlay/upper/upperdir", 0o755); err != nil {
			return fmt.Errorf("mkdir upperdir: %w", err)
		}
		if err := os.MkdirAll("/overlay/upper/workdir", 0o755); err != nil {
			return fmt.Errorf("mkdir workdir: %w", err)
		}

		overlayOpts := "lowerdir=/overlay/lower,upperdir=/overlay/upper/upperdir,workdir=/overlay/upper/workdir"
		if err := unix.Mount("overlay", "/sysroot", "overlay", 0, overlayOpts); err != nil {
			return fmt.Errorf("mount overlay on /sysroot: %w", err)
		}
		logf("phase1a: overlay assembled at /sysroot")
	}

	for _, dir := range []string{"/sysroot/proc", "/sysroot/sys", "/sysroot/dev"} {
		_ = os.MkdirAll(dir, 0o755)
	}
	usageRoot := "/overlay/upper"
	if singleDiskRoot || sentry != nil {
		usageRoot = "/sysroot"
	}
	if sentry == nil {
		if err := guestFilesystems.register("root", usageRoot, false); err != nil {
			return fmt.Errorf("register root filesystem: %w", err)
		}
	}
	if err := guestUsage.register("root", usageRoot); err != nil {
		logf("usage root registration: %v", err)
	}

	// Project the guest-side runtime payload (/opt/sandbox-runtime, shipped in
	// the pmem rootfs) into the new root. The source lives on the pmem EROFS,
	// which becomes unreachable after switch-root, so it must be bound into
	// /sysroot HERE — phase1b's MS_MOVE /sysroot → / then carries it into the
	// new / along the same subtree (exactly like the empty-volume binds). The
	// bind keeps the pmem inodes referenced after the original mount is hidden;
	// the source is a read-only EROFS, so the bind is inherently read-only.
	if err := os.MkdirAll("/sysroot/opt/sandbox-runtime", 0o755); err != nil {
		return fmt.Errorf("mkdir sysroot opt/sandbox-runtime: %w", err)
	}
	if err := unix.Mount("/opt/sandbox-runtime", "/sysroot/opt/sandbox-runtime", "", unix.MS_BIND|unix.MS_REC, ""); err != nil {
		return fmt.Errorf("bind /opt/sandbox-runtime into sysroot: %w", err)
	}

	logf("phase1a: /sysroot ready (runtime payload bound)")
	runDir, err := mountRunDirs("/sysroot")
	if err != nil {
		return fmt.Errorf("mount /run: %w", err)
	}
	runMount, err := os.Stat(runDir)
	if err != nil {
		return err
	}
	shmMount, err := os.Stat(runDir + "/shm")
	if err != nil {
		return err
	}
	if err := applyVolumeMounts(spec, ext4Options, runDir); err != nil {
		return fmt.Errorf("apply volume mounts: %w", err)
	}
	if err := phase1bSwitchRoot(spec.CgroupControl || systemdEnabled(spec)); err != nil {
		return fmt.Errorf("switch root: %w", err)
	}
	if err := guestSlots.protectDevices(); err != nil {
		return err
	}
	if err := ensureRunDirs("/", runMount, shmMount); err != nil {
		return err
	}
	if sentry == nil {
		// Bind the final visible tmpfs, after ensureRunDirs has restored it.
		if err := os.MkdirAll("/dev/shm", 0o755); err != nil {
			return fmt.Errorf("mkdir /dev/shm: %w", err)
		}
		if err := unix.Mount("/run/shm", "/dev/shm", "", unix.MS_BIND|unix.MS_REC, ""); err != nil {
			return fmt.Errorf("bind /dev/shm: %w", err)
		}
	}
	return nil
}

// phase1bSwitchRoot MS_MOVEs /proc /sys /dev (and any volume binds already
// placed under /sysroot) into the overlay, switches root into it, then
// mounts the post-switch base filesystems (devpts and cgroup v2).
// Runs after the join, single-threaded — the chroot is a
// process-global path switch so nothing else may touch a path concurrently.
func phase1bSwitchRoot(cgroupControl bool) error {
	for _, src := range []struct{ from, to string }{
		{"/proc", "/sysroot/proc"},
		{"/sys", "/sysroot/sys"},
		{"/dev", "/sysroot/dev"},
	} {
		if sentry != nil {
			if err := unix.Mount(src.from, src.to, "", unix.MS_BIND|unix.MS_REC, ""); err != nil {
				return fmt.Errorf("sentry bind %s: %w", src.from, err)
			}
			continue
		}
		if err := unix.Mount(src.from, src.to, "", unix.MS_MOVE, ""); err != nil {
			logf("warn: MS_MOVE %s -> %s: %v (continuing)", src.from, src.to, err)
		}
	}

	if err := unix.Chdir("/sysroot"); err != nil {
		return fmt.Errorf("chdir sysroot: %w", err)
	}
	if err := unix.Mount(".", "/", "", unix.MS_MOVE, ""); err != nil {
		return fmt.Errorf("MS_MOVE newroot -> /: %w", err)
	}
	if err := unix.Chroot("."); err != nil {
		return fmt.Errorf("chroot .: %w", err)
	}
	if err := unix.Chdir("/"); err != nil {
		return fmt.Errorf("chdir /: %w", err)
	}

	// devpts: tty mode (consoleBridge.openPTY) opens /dev/ptmx, whose
	// open() handler in the kernel resolves to a devpts mount in the
	// caller's namespace — no mount, no pty. Cheap to mount always;
	// pipe mode just doesn't use it. Mounted in the post-chroot root
	// so the MS_MOVE'd /dev stays simple (no child mounts to drag along).
	// ptmxmode=0666 lets a non-root app open /dev/ptmx if needed.
	if err := os.MkdirAll("/dev/pts", 0o755); err != nil {
		return fmt.Errorf("mkdir /dev/pts: %w", err)
	}
	if sentry == nil {
		if err := unix.Mount("devpts", "/dev/pts", "devpts", 0, "newinstance,ptmxmode=0666"); err != nil {
			return fmt.Errorf("mount devpts on /dev/pts: %w", err)
		}
	}

	// cgroup v2: the freeze domain for the user-app process tree
	// (snapshot freeze/thaw, docs/guest-abi.md#quiesce) + resource-controller delegation so
	// envd's in-guest cgroups get cpu/memory/io/pids (cgroup.go).
	// Mounted post-chroot so the path is stable.
	if err := cgroupMount(cgroupControl); err != nil {
		return fmt.Errorf("cgroup setup: %w", err)
	}

	logf("phase1b: switch-root + devpts + cgroup done")
	return nil
}

// Mount both tmpfs parents before the declared volume binds so a volume under
// /run (including image aliases such as /var/run) survives switch-root.
func mountRunDirs(root string) (string, error) {
	run, err := prepareVolumeDir(root, "/run")
	if err != nil {
		return "", fmt.Errorf("mkdir /run: %w", err)
	}
	if err := unix.Mount("tmpfs", run, "tmpfs", unix.MS_NOSUID|unix.MS_NODEV, "mode=0755"); err != nil {
		return "", fmt.Errorf("mount tmpfs /run: %w", err)
	}
	return run, mountRunShm(run)
}

func mountRunShm(run string) error {
	shm := run + "/shm"
	if err := os.MkdirAll(shm, 0o1777); err != nil {
		return fmt.Errorf("mkdir /run/shm: %w", err)
	}
	if err := unix.Mount("tmpfs", shm, "tmpfs", unix.MS_NOSUID|unix.MS_NODEV, "mode=1777"); err != nil {
		return fmt.Errorf("mount tmpfs /run/shm: %w", err)
	}
	return nil
}

// An intervening parent bind or MS_MOVE may have hidden a prepared tmpfs
// (for example, /run -> /var/run with a declared /var data disk). Restore
// the original automatic mount precedence only when the visible inode changed.
func ensureRunDirs(root string, runMount, shmMount os.FileInfo) error {
	run, err := prepareVolumeDir(root, "/run")
	if err != nil {
		return err
	}
	if visible, err := os.Stat(run); err != nil || !os.SameFile(visible, runMount) {
		_, err = mountRunDirs(root)
		return err
	}
	if visible, err := os.Stat(run + "/shm"); err != nil || !os.SameFile(visible, shmMount) {
		return mountRunShm(run)
	}
	return nil
}

// waitForLaunch announces runtime_ready and blocks for the host's one launch.
// The same connection later carries launch_ack and becomes the stdio MUX.
func waitForLaunch() (*proto.LaunchSpec, *vsockConn, error) {
	conn, err := dialVsock(proto.VsockHostCID, proto.LaunchPort)
	if err != nil {
		return nil, nil, fmt.Errorf("management dial host:%d: %w", proto.LaunchPort, err)
	}
	fail := func(err error) (*proto.LaunchSpec, *vsockConn, error) {
		_ = conn.Close()
		return nil, nil, err
	}
	hello := &proto.Message{Type: proto.TypeHello, Phase: "runtime_ready", InitialLaunchStateV1: true, SystemdV1: true}
	// Both executors support subpaths and repeated projections of static disks.
	hello.DiskMountProjectionV1 = true
	if sentry != nil {
		hello.DiskSlotV1 = true
	} else {
		hello.Ext4DiscardV1 = true
		hello.DiskSlotV1 = diskSlotSupported()
	}
	if err := proto.WriteMessage(conn, hello); err != nil {
		return fail(fmt.Errorf("send runtime_ready: %w", err))
	}
	msg, err := proto.ReadMessage(conn)
	if err != nil {
		return fail(fmt.Errorf("read launch: %w", err))
	}
	if msg.Type != proto.TypeLaunch || msg.Launch == nil {
		return fail(fmt.Errorf("expected launch message, got %q", msg.Type))
	}
	if msg.Launch.Exec == "" && !msg.Launch.Placeholder {
		return fail(errors.New("launch spec missing exec"))
	}
	return msg.Launch, conn, nil
}

// applyEnvironment runs in the outer mount namespace so its managed mounts
// remain available to storage/autofs and propagate into the user environment.
func applyEnvironment(spec *proto.LaunchSpec) error {
	// Sentry already set the hostname in prepareSentryRoot. Its network
	// uses no virtio-net device, including in the hostname-only case.
	if sentry == nil {
		// Bind even with nil NetworkSpec, before any user init can rename or
		// create interfaces. A restore must reuse this ownership decision.
		if err := bindPlatformNetwork(spec.Network); err != nil {
			return fmt.Errorf("bind platform network: %w", err)
		}
		if spec.Network != nil {
			if err := applyNetwork(spec.Network); err != nil {
				return fmt.Errorf("apply network: %w", err)
			}
		}
	}
	if err := applyFsMounts(spec.Mounts); err != nil {
		return fmt.Errorf("apply fs mounts: %w", err)
	}
	if err := applyFiles(spec.Files); err != nil {
		return fmt.Errorf("apply files: %w", err)
	}
	return nil
}

// phase2Apply runs only inside the inner init. launch_ack remains after init
// and stdio setup; the Host ACK still precedes primary creation and MUX use.
func phase2Apply(spec *proto.LaunchSpec, conn *vsockConn) (childStdio, *consoleBridge, error) {
	fail := func(err error) (childStdio, *consoleBridge, error) {
		_ = conn.Close()
		return childStdio{}, nil, err
	}

	if err := runInit(spec.Init); err != nil {
		return fail(fmt.Errorf("run init: %w", err))
	}

	cs, bridge, err := setupAppStdio(spec.Stdio)
	if err != nil {
		return fail(fmt.Errorf("setup app stdio: %w", err))
	}
	// v1: the guest honors whatever the host asked for, so the established
	// spec is the requested one verbatim.
	established := spec.Stdio

	if err := proto.WriteMessage(conn, &proto.Message{Type: proto.TypeLaunchAck, Stdio: &established}); err != nil {
		return fail(fmt.Errorf("send launch_ack: %w", err))
	}
	ack, err := proto.ReadMessage(conn)
	if err != nil {
		return fail(fmt.Errorf("read ack: %w", err))
	}
	if ack.Type != proto.TypeAck {
		return fail(fmt.Errorf("expected ack, got %q", ack.Type))
	}

	// Hand the connection to the MUX. Clear any handshake deadline first —
	// mux.Session relies on Close (not a deadline) to unblock its read loop.
	_ = conn.SetDeadline(time.Time{})
	// Arm SO_LINGER so this MUX's close at quiesce blocks until the vsock
	// teardown completes (same rationale as reattach) — quiesce reaches a
	// confirmed steady state before acking.
	if err := conn.SetLinger(muxCloseLingerSec); err != nil {
		logf("launch: SO_LINGER: %v (continuing)", err)
	}
	sess := mux.NewSession(conn, streamSetFor(established), mux.Options{OnSetWinsize: bridge.onSetWinsize})
	bridge.attach(sess)
	bridge.start()
	return cs, bridge, nil
}

// phase2ForkApp launches every primary generation by the same path. The
// inner init has already established the environment namespace and delegation.
// It holds the helper at its pre-exec gate while resolving the outer-visible PID.
func phase2ForkApp(spec *proto.LaunchSpec, cs childStdio, onSpawn func(int) error) (int, int, error) {
	self := "/proc/self/exe"

	// Resolve the run-as identity here (PID 1, post-chroot, /etc/passwd
	// readable) and pass it to the exec-child to drop just before execve —
	// never on the outer clone, which would run the child's `mount /proc`
	// (new PID ns) as non-root and fail.
	credStr := "-"
	if spec.User != "" {
		c, err := resolveCred(spec.User)
		if err != nil {
			closeChildStdio(cs)
			return 0, 0, fmt.Errorf("resolve user %q: %w", spec.User, err)
		}
		credStr = c.encode()
	}
	// Shared primaries inherit the inner init's PID and mount namespaces.
	// A private primary becomes PID 1 in a new PID namespace and needs a new
	// mount namespace for its matching /proc without changing the inner view.
	isolated := !spec.SharePID && !systemdEnabled(spec)
	isoArg := "0"
	if isolated {
		isoArg = "1"
	}
	placeholderArg := "0"
	appPath := spec.Exec
	if spec.Placeholder {
		placeholderArg = "1"
		appPath = "-"
	}
	args := append([]string{self, "exec-child", isoArg, placeholderArg,
		credStr, spec.Workdir, appPath}, spec.Args...)

	var cloneflags uintptr
	if isolated {
		cloneflags = syscall.CLONE_NEWPID | syscall.CLONE_NEWNS
	}
	sysAttr := &syscall.SysProcAttr{Cloneflags: cloneflags}
	if err := cgroupConfigureClone(sysAttr, false); err != nil {
		closeChildStdio(cs)
		return 0, 0, err
	}
	if cs.tty {
		sysAttr.Setpgid = false
		sysAttr.Setsid = true
		sysAttr.Setctty = true // Ctty defaults to 0 = Stdin = the pty slave
	}

	parentSync, childSync, err := newChildSyncPair()
	if err != nil {
		closeChildStdio(cs)
		return 0, 0, fmt.Errorf("child handshake socketpair: %w", err)
	}
	cmd := exec.Cmd{
		Path:        self,
		Args:        args,
		Env:         envSliceFromMap(spec.Env),
		Dir:         "/",
		Stdin:       cs.stdin,
		Stdout:      cs.stdout,
		Stderr:      cs.stderr,
		ExtraFiles:  []*os.File{childSync}, // fd 3 sync
		SysProcAttr: sysAttr,
	}
	outerPID := 0
	onReady := func(pid int) error {
		var err error
		outerPID, err = primaryOuterPID(pid)
		return err
	}
	pid, err := coordinateChild(&cmd, parentSync, childSync, onSpawn, onReady, nil, childSyncExecEOF)
	closeChildStdio(cs)
	return pid, outerPID, err
}

// supervisorState is shared between the signal loop and the reverse
// channel goroutine.
type supervisorState struct {
	sessionMu      sync.Mutex // orders received-FD registration against quiesce
	sessions       sync.WaitGroup
	sessionsPaused bool
	bridge         *consoleBridge    // immutable once inner launch completes
	primaryMu      sync.RWMutex      // pins the current generation through namespace selection
	appPid         atomic.Int64      // current app pid; updated on in-place restart
	spec           *proto.LaunchSpec // app launch spec (incl. Restart) for re-fork on restart
	appBackoff     backoff           // app restart backoff (shared scheme, supervise.go)
	shutdown       atomic.Bool       // set on SIGTERM/SIGINT; gates app restart re-fork
	quiescing      atomic.Bool       // closes restart admission across snapshot quiesce
	restartMu      sync.Mutex        // held from restart admission through fork registration and setup
	stopSignal     syscall.Signal    // signal forwarded to app on host SIGTERM/SIGINT; 0 → SIGTERM
	stopGrace      time.Duration     // grace before SIGKILL; 0 → gracefulShutdown default
	execReg        *execRegistry     // exec-session child reaping + quiesce gating
	connReg        *connRegistry     // port-forward session tracking + quiesce teardown
	acceptLn       *acceptListeners  // accept-mode (`LOCAL::TARGET`) guest listener cache
	hooks          *lifecycleHooks
	pluginReg      *pluginRegistry // companion-process (launch.plugin[]) supervision
}

func (s *supervisorState) registerPrimary(pid int) {
	s.appPid.Store(int64(pid))
	if s.hooks != nil {
		s.hooks.server.registerProcess(pid, s.spec.LifecycleHook, "primary")
	}
}

// phase3Supervise reaps children. The user app's exit applies launch.restart
// (restart in place with backoff, or reboot); plugin exits route to the plugin
// supervisor; exec-session children route to their session; orphans (shared-PID
// apps' descendants) are reaped silently.
func phase3Supervise(s *supervisorState, b *consoleBridge, sigCh chan os.Signal) {
	signal.Notify(sigCh, syscall.SIGCHLD, syscall.SIGTERM, syscall.SIGINT)
	// An adopted init descendant may exit between the phase-local init waiter
	// and this signal subscription. Sweep once even if SIGCHLD was coalesced.
	select {
	case sigCh <- syscall.SIGCHLD:
	default:
	}

	for {
		sig := <-sigCh
		switch sig {
		case syscall.SIGCHLD:
			for {
				s.primaryMu.Lock()
				pid, status, wasExec, err := s.execReg.reapChild()
				if pid > 0 && s.hooks != nil {
					s.hooks.server.retire(pid)
				}
				wasPrimary := pid > 0 && int64(pid) == s.appPid.Load()
				if wasPrimary {
					s.appPid.Store(0)
				}
				// Retire plugin PIDs under the same lock as Wait4. Restore
				// notification must never observe an already-recycled PID.
				if err == nil && pid > 0 && !wasPrimary && !wasExec {
					s.pluginReg.onExit(pid, status)
				}
				s.primaryMu.Unlock()
				if err != nil || pid <= 0 {
					break
				}
				logf("reaped pid=%d exit=%d signal=%v", pid, status.ExitStatus(), status.Signal())
				if wasExec {
					continue
				}
				if wasPrimary {
					if handleAppExit(status, s, b) {
						return // rebooting (doReboot does not return; this is a backstop)
					}
					continue // restarting in place — keep reaping
				}
			}
		case syscall.SIGTERM, syscall.SIGINT:
			s.shutdown.Store(true) // stop any in-flight app restart from re-forking
			s.hooks.close()
			if systemdEnabled(s.spec) {
				notifyEnvironmentStopping("service-signal")
			}
			stopSig := s.stopSignal
			if stopSig == 0 {
				stopSig = syscall.SIGTERM
			}
			grace := s.stopGrace
			if grace <= 0 {
				grace = gracefulShutdown
			}
			s.primaryMu.Lock()
			appPid := int(s.appPid.Load())
			logf("received %v, sending %v to app pid=%d (grace %s)", sig, stopSig, appPid, grace)
			var status syscall.WaitStatus
			var observed bool
			if appPid > 0 {
				_ = syscall.Kill(appPid, stopSig)
				var reapGrace time.Duration
				if systemdEnabled(s.spec) {
					// Leave four seconds of the service's G+5 stop budget for
					// output drainage and publication of the observed exit.
					reapGrace = time.Second
				}
				status, observed = waitOrTimeout(appPid, grace, reapGrace)
			}
			s.appPid.Store(0)
			s.primaryMu.Unlock()
			b.appExited()
			if !systemdEnabled(s.spec) {
				notifyAppExited(0, 0, "service-signal")
			} else if observed {
				code, sig := status.ExitStatus(), 0
				if status.Signaled() {
					sig = int(status.Signal())
					code = 128 + sig
				}
				notifyAppExited(code, sig, "service-signal")
			}
			doReboot()
			return
		}
	}
}

// handleAppExit applies the app's restart policy. It returns true if the
// sandbox is rebooting (so the reaper loop stops), false if the app is being
// restarted in place (the reaper keeps running). The stdio MUX survives an
// in-place restart (consoleBridge.rewireApp); only a reboot tears it down.
func handleAppExit(status syscall.WaitStatus, s *supervisorState, b *consoleBridge) (rebooting bool) {
	var code, sig int
	if status.Signaled() {
		sig = int(status.Signal())
		code = 128 + sig // shell 128+signo convention
	} else {
		code = status.ExitStatus()
	}
	if !s.shutdown.Load() && wantRestart(s.spec.Restart, status) {
		delay := s.appBackoff.next(time.Now())
		logf("app exited code=%d signal=%d (restart=%s) — restarting in %s", code, sig, s.spec.Restart, delay)
		go restartApp(s, b, delay)
		return false
	}
	s.hooks.close()
	logf("app exited code=%d signal=%d (restart=%s) — draining MUX, notifying host, rebooting", code, sig, s.spec.Restart)
	if systemdEnabled(s.spec) {
		notifyEnvironmentStopping("primary-terminal")
	}
	b.appExited() // close app fds, flush guest→host streams (bounded)
	notifyAppExited(code, sig, "primary-terminal")
	doReboot() // does not return
	return true
}

func notifyEnvironmentStopping(reason string) {
	if innerEvents == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	_ = innerEvents.sendContext(ctx, executorMessage{Op: "stopping", Reason: reason}, -1)
}

// restartApp re-forks the user app in place after the backoff delay, re-wiring
// fresh stdio onto the surviving MUX session. Runs on its own goroutine so the
// reaper keeps collecting plugins/exec children during the backoff. Skips the
// re-fork if the sandbox is shutting down; waits out a snapshot quiesce window
// so it never forks an app the freeze missed.
func restartApp(s *supervisorState, b *consoleBridge, delay time.Duration) {
	time.Sleep(delay)
	pid, _, err := s.launchRestart(b)
	if err != nil {
		if s.shutdown.Load() || errors.Is(err, errAppBridgeClosed) {
			return
		}
		if pid > 0 {
			logf("restart: app setup failed pid=%d: %v (reaper will apply restart policy)", pid, err)
			return
		}
		logf("restart: fork app: %v (rebooting)", err)
		notifyAppExited(1, 0, "executor-failed")
		doReboot()
		return
	}
	logf("app restarted pid=%d", pid)
}

// closeRestartAdmission waits for any restart admitted before quiesce to finish
// its child handshake. The cgroup must remain thawed until this returns.
func (s *supervisorState) closeRestartAdmission() {
	s.quiescing.Store(true)
	s.restartMu.Lock()
	s.restartMu.Unlock()
}

func (s *supervisorState) admitRestart() bool {
	for !s.shutdown.Load() {
		s.restartMu.Lock()
		if !s.quiescing.Load() {
			return true // caller holds restartMu through child launch
		}
		s.restartMu.Unlock()
		time.Sleep(50 * time.Millisecond)
	}
	return false
}

func (s *supervisorState) launchRestart(b *consoleBridge) (int, int, error) {
	if !s.admitRestart() {
		return 0, 0, errAppBridgeClosed
	}
	defer s.restartMu.Unlock()
	s.primaryMu.Lock()
	defer s.primaryMu.Unlock()
	cs, err := b.rewireApp(s.spec.Stdio)
	if err != nil {
		return 0, 0, fmt.Errorf("re-wire stdio: %w", err)
	}
	if s.shutdown.Load() {
		closeChildStdio(cs)
		return 0, 0, errAppBridgeClosed
	}
	s.appBackoff.onStart(time.Now())
	pid, outerPID, err := phase2ForkApp(s.spec, cs, func(pid int) error {
		// Register the new primary before the helper leaves its initial start
		// gate, so even a namespace/setup failure is classified by the sole
		// SIGCHLD reaper as this app attempt.
		s.registerPrimary(pid)
		return nil
	})
	if err == nil {
		// Keep restart admission held through publication: quiesce must not
		// freeze an inner event while it still owns a Host notification.
		if notifyErr := notifyAppStarted(outerPID); notifyErr != nil {
			logf("restart: app_started notify failed (continuing): %v", notifyErr)
		}
	}
	return pid, outerPID, err
}

func waitOrTimeout(pid int, timeout, reapGrace time.Duration) (syscall.WaitStatus, bool) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		var status syscall.WaitStatus
		wpid, err := syscall.Wait4(pid, &status, syscall.WNOHANG, nil)
		if err != nil || wpid == pid {
			return status, err == nil && wpid == pid
		}
		time.Sleep(50 * time.Millisecond)
	}
	logf("graceful shutdown timed out, sending SIGKILL")
	_ = syscall.Kill(pid, syscall.SIGKILL)
	// SIGKILL delivery is asynchronous. A systemd executor must observe
	// the child's actual status before it exits and publishes app_exited.
	// Direct mode keeps its existing immediate post-kill check.
	deadline = time.Now().Add(reapGrace)
	for {
		var status syscall.WaitStatus
		wpid, err := syscall.Wait4(pid, &status, syscall.WNOHANG, nil)
		if (err != nil && err != syscall.EINTR) || wpid == pid {
			return status, err == nil && wpid == pid
		}
		if !time.Now().Before(deadline) {
			return status, false
		}
		time.Sleep(min(10*time.Millisecond, time.Until(deadline)))
	}
}

func doReboot() {
	if innerEvents != nil {
		// Exiting PID 1 terminates only the user namespace. The outer observes
		// it and performs the one VM-level poweroff.
		os.Exit(0)
	}
	guestUsage.close()
	if sentry != nil {
		os.Exit(0)
	}
	// POWER_OFF (not RESTART): the sandbox model is one-shot — when
	// the user app exits, the sandbox is done and CH should exit too.
	// LINUX_REBOOT_CMD_RESTART triggers CH's "reboot in place" flow,
	// which tries to reconnect vhost-user-blk backends. Our backends
	// only accept one connection (sandbox = single VM lifetime), so
	// reconnect fails and CH exits non-zero. POWER_OFF cleanly signals
	// vCPU shutdown; CH exits 0.
	if err := unix.Reboot(unix.LINUX_REBOOT_CMD_POWER_OFF); err != nil {
		die("reboot: %v", err)
	}
	for {
		time.Sleep(time.Hour)
	}
}

func waitForDevice(path string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return nil
		}
		time.Sleep(devicePollInterval)
	}
	return fmt.Errorf("device %s did not appear within %s", path, timeout)
}

func envSliceFromMap(m map[string]string) []string {
	if len(m) == 0 {
		return execEnv(nil)
	}
	out := make([]string, 0, len(m))
	for k, v := range m {
		out = append(out, k+"="+v)
	}
	return out
}

type memReportStream struct {
	mu       sync.Mutex
	epoch    uint64
	seq      uint64
	pending  *proto.MemReport
	failures int
	// admission packs the paused gate (high bit) and active attempt count
	// (low bits). One CAS therefore closes admission before pause waits for
	// every owner/waiter of mu, leaving no snapshot-visible lock handoff state.
	admission atomic.Uint64
}

var guestMemReports = &memReportStream{epoch: 1}

const (
	memReportPausedBit  = uint64(1) << 63
	memReportActiveMask = memReportPausedBit - 1
)

func (s *memReportStream) beginAttempt() bool {
	for {
		state := s.admission.Load()
		if state&memReportPausedBit != 0 {
			return false
		}
		if state&memReportActiveMask == memReportActiveMask {
			return false
		}
		if s.admission.CompareAndSwap(state, state+1) {
			return true
		}
	}
}

func (s *memReportStream) endAttempt() {
	for {
		state := s.admission.Load()
		if state&memReportActiveMask == 0 {
			panic("mem_report: attempt count underflow")
		}
		if s.admission.CompareAndSwap(state, state-1) {
			return
		}
	}
}

func (s *memReportStream) isPaused() bool {
	return s.admission.Load()&memReportPausedBit != 0
}

// pauseAndDrain serializes behind any in-flight guest→host exchange and
// prevents the periodic reporter from starting another one. Snapshot memory
// must never capture this stream's mutex while an obsolete vsock connection
// owns it: that connection cannot complete against a different restore host,
// and restore would then block forever while advancing the observation epoch.
func (s *memReportStream) pauseAndDrain() {
	for {
		state := s.admission.Load()
		if state&memReportPausedBit != 0 || s.admission.CompareAndSwap(state, state|memReportPausedBit) {
			break
		}
	}
	// With the paused bit set, beginAttempt cannot increment the low bits.
	// Every non-zero attempt owns or is queued on mu and will decrement only
	// after its whole exchange and state mutation have completed. Sleeping
	// yields the single guest vCPU to that goroutine instead of spinning.
	for s.admission.Load() != memReportPausedBit {
		time.Sleep(time.Millisecond)
	}
}

// advanceEpochAndPause serializes behind any in-flight exchange, discards the
// old epoch's pending observation, and prevents sampling the restored guest
// until restore_ack + MUX establishment have completed.
func (s *memReportStream) advanceEpochAndPause() (uint64, error) {
	s.pauseAndDrain()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.epoch == ^uint64(0) {
		return 0, errors.New("mem_report epoch exhausted")
	}
	s.epoch++
	s.seq = 0
	s.pending = nil
	s.failures = 0
	return s.epoch, nil
}

func (s *memReportStream) resumeEpoch() {
	// Restore reaches this point after pauseAndDrain, but a plain live attach
	// may arrive while a periodic report is already admitted. Clear only the
	// gate bit so that report retains its low-bit ownership until endAttempt;
	// storing zero here would make its deferred release underflow and panic.
	for {
		state := s.admission.Load()
		if state&memReportPausedBit == 0 {
			return
		}
		if s.admission.CompareAndSwap(state, state&^memReportPausedBit) {
			return
		}
	}
}

func (s *memReportStream) currentEpoch() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.epoch
}

// attempt serializes sampling and delivery. A failed notification retains the
// exact report so the next ticker retries the same epoch/seq instead of
// permanently wedging an in-progress state (#106).
func (s *memReportStream) attempt(
	read func() (proto.MemReport, error),
	notify func(proto.MemReport) error,
	logf func(string, ...any),
) {
	if !s.beginAttempt() {
		return
	}
	defer s.endAttempt()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pending == nil {
		report, err := read()
		if err != nil {
			logf("mem_report: read /proc/meminfo: %v", err)
			s.failures++
			return
		}
		if s.seq == ^uint64(0) {
			logf("mem_report: sequence exhausted for epoch=%d", s.epoch)
			s.failures++
			return
		}
		s.seq++
		report.Epoch = s.epoch
		report.Seq = s.seq
		s.pending = &report
	}
	if err := notify(*s.pending); err != nil {
		logf("mem_report: %v", err)
		s.failures++
		return
	}
	s.pending = nil
	if s.failures > 0 {
		logf("mem_report: recovered after %d consecutive failures", s.failures)
		s.failures = 0
	}
}

// runMemReporter sends one report immediately after the launch barrier and
// then on every interval.
func runMemReporter(interval time.Duration) {
	push := func() { guestMemReports.attempt(readMemInfo, notifyMemReport, logf) }
	push()
	t := time.NewTicker(interval)
	defer t.Stop()
	for range t.C {
		push()
	}
}

// readMemInfo parses the demand and diagnostic fields from /proc/meminfo.
func readMemInfo() (proto.MemReport, error) {
	data, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return proto.MemReport{}, err
	}
	return parseMemInfo(data)
}

func parseMemInfo(data []byte) (proto.MemReport, error) {
	var report proto.MemReport
	var totalFound, availableFound bool
	for _, line := range strings.Split(string(data), "\n") {
		key, _, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		var dst *uint64
		switch key {
		case "MemTotal":
			dst, totalFound = &report.MemTotalBytes, true
		case "MemAvailable":
			dst, availableFound = &report.MemAvailableBytes, true
		case "MemFree":
			dst = &report.MemFreeBytes
		case "Cached":
			dst = &report.CachedBytes
		case "AnonPages":
			dst = &report.AnonPagesBytes
		case "SReclaimable":
			dst = &report.SReclaimableBytes
		default:
			continue
		}
		value, err := parseMemInfoBytes(line)
		if err != nil {
			return proto.MemReport{}, fmt.Errorf("%s: %w", key, err)
		}
		*dst = value
	}
	if !totalFound || report.MemTotalBytes == 0 {
		return proto.MemReport{}, errors.New("MemTotal not found or zero")
	}
	if !availableFound {
		return proto.MemReport{}, errors.New("MemAvailable not found")
	}
	return report, nil
}

// parseMemInfoBytes converts Linux's kB field without overflow.
func parseMemInfoBytes(line string) (uint64, error) {
	fields := strings.Fields(line)
	if len(fields) < 3 || fields[2] != "kB" {
		return 0, fmt.Errorf("malformed meminfo line %q", line)
	}
	v, err := strconv.ParseUint(fields[1], 10, 64)
	if err != nil {
		return 0, err
	}
	if v > ^uint64(0)>>10 {
		return 0, errors.New("meminfo byte conversion overflow")
	}
	return v << 10, nil
}

// initStart is the wall clock at sandbox-init main() entry. Used to
// prefix every log line with elapsed milliseconds — visible from the
// host-side guest console capture, gives a millisecond-resolution view
// of guest cold-start phases that complements sandbox-ctl's
// host-side microsecond timestamps.
var initStart = time.Now()

func logf(format string, args ...any) {
	elapsedMs := time.Since(initStart).Milliseconds()
	fmt.Fprintf(os.Stderr, "[sandbox-init][T+%dms] "+format+"\n",
		append([]any{elapsedMs}, args...)...)
}

func die(format string, args ...any) {
	initialLaunch.failed(fmt.Errorf(format, args...))
	logf(format, args...)
	os.Exit(1)
}

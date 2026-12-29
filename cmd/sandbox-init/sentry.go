package main

import (
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	"github.com/kuasar-sandbox/guest-runtime/pkg/guestabi/proto"
	"golang.org/x/sys/unix"
)

// Set once in the trusted outer PID 1, before accepting a LaunchSpec. The
// systemd service only receives the controller profile, never an endpoint.
var sentry *sentryEndpoints
var sentryService bool

type sentryEndpoints struct {
	host, guest string
}

// The instance identifier keeps unrelated listeners apart. Authorization is
// enforced by Sentry's abstract socket policy on the outer PID namespace, not
// by secrecy of argv or the address. Never accept a path from a workload.
func newSentryEndpoints(id string) (*sentryEndpoints, error) {
	if len(id) != 32 || strings.ToLower(id) != id {
		return nil, errors.New("sentry instance ID must be 32 lowercase hex digits")
	}
	if _, err := hex.DecodeString(id); err != nil {
		return nil, fmt.Errorf("sentry instance ID: %w", err)
	}
	prefix := "@kuasar-" + id
	return &sentryEndpoints{host: prefix + "-host", guest: prefix + "-guest"}, nil
}

// The launcher supplies the read-only Runtime and Sentry API mounts. Only
// after runtime_ready and storage commit will the workload root be mounted at /sysroot.
func checkSentryBase() error {
	for _, path := range []string{"/proc/self", "/sys", "/dev/null", "/opt/sandbox-runtime/bin/sandbox-init"} {
		if _, err := os.Stat(path); err != nil {
			return err
		}
	}
	return nil
}

// The Sentry owns packet I/O, address configuration and socket restoration.
// Only the UTS hostname is applied in the trusted outer runtime.
func validateSentryNetwork(n *proto.NetworkSpec) error {
	if n == nil {
		return nil
	}
	if n.Hostname == "" || len(n.Hostname) > 64 || strings.IndexByte(n.Hostname, 0) >= 0 || *n != (proto.NetworkSpec{Hostname: n.Hostname}) {
		return errors.New("sentry accepts only a hostname in the guest network message")
	}
	return nil
}

func validateSentryLaunch(spec *proto.LaunchSpec) error {
	if err := validateSentryNetwork(spec.Network); err != nil {
		return err
	}
	if spec.Ext4Discard != "" {
		return errors.New("sentry does not support ext4 discard policy")
	}
	// Fixed disks are already mounted by the Sentry. DiskDevs still describes
	// the Launch topology and is never used to open a device in this mode.
	var disks uint16
	hasSlots := false
	for _, m := range spec.Mounts {
		if m.DiskSlot || m.DiskSlotDeclared {
			if !m.DiskSlotDeclared || m.Type != "disk" || m.DiskOverlay || strings.IndexByte(m.Subpath, 0) >= 0 {
				return fmt.Errorf("invalid sentry disk %d slot", m.DiskIndex)
			}
			hasSlots = true
		}
		switch m.Type {
		case "disk":
			if !validDiskTopology(m) || m.Source != "" {
				return fmt.Errorf("invalid sentry disk %d projection", m.DiskIndex)
			}
			disks |= 1 << m.DiskIndex
		case "", "empty", "tmpfs":
			if len(m.DiskDevs) != 0 || m.DiskOverlay || m.DiskIndex != 0 {
				return errors.New("unexpected disk metadata on non-disk mount")
			}
		default:
			return fmt.Errorf("unsupported sentry mount type %q", m.Type)
		}
	}
	if spec.DiskMountProjectionV1 && !hasSlots {
		return errors.New("sentry projection guard without a declared slot")
	}
	// Every configured data disk has at least one projection. Mount order
	// is independent of disk order, and an ordinal can appear several times.
	if disks&(disks+1) != 0 {
		return errors.New("missing sentry data disk projection")
	}
	return nil
}

func prepareSentryRoot(spec *proto.LaunchSpec) error {
	if err := validateSentryLaunch(spec); err != nil {
		return err
	}
	if err := applyNetworkHostname(spec.Network); err != nil {
		return err
	}
	// Pin the mount before any writes inside the workload tree. The Sentry
	// Overlay syncfs operation propagates to its writable upper.
	if err := guestFilesystems.register("root", "/sysroot", !spec.SentryRootExt4); err != nil {
		return fmt.Errorf("register sentry root: %w", err)
	}
	if systemdEnabled(spec) {
		return prepareSentryConsole()
	}
	return nil
}

// systemd connects its reserved service to /dev/console. Keep both PTY ends
// alive across service restarts, without passing the master into the inner PID
// namespace or attaching the service to a host terminal.
func prepareSentryConsole() error {
	if _, err := os.Stat("/dev/console"); !errors.Is(err, os.ErrNotExist) {
		return err
	}
	master, slave, err := openPTY()
	if err != nil {
		return err
	}
	if err := os.Symlink(slave.Name(), "/dev/console"); err != nil {
		_ = master.Close()
		_ = slave.Close()
		return err
	}
	go func() {
		defer master.Close()
		defer slave.Close()
		if _, err := io.Copy(os.Stderr, master); err != nil {
			logf("sentry console: %v", err)
		}
	}()
	return nil
}

// Sentry exposes NSpid through the pinned pidfd, not /proc/<pid>/status.
// Expect exactly the outer and service namespaces, and reject a stale peer.
func sentryServicePID(fdinfo string, outer int) (int, error) {
	pid := 0
	for line := range strings.SplitSeq(fdinfo, "\n") {
		ids, ok := strings.CutPrefix(line, "NSpid:")
		if !ok {
			continue
		}
		fields := strings.Fields(ids)
		if pid != 0 || len(fields) != 2 || fields[0] != strconv.Itoa(outer) {
			return 0, errors.New("systemd executor pidfd namespace mismatch")
		}
		n, err := strconv.ParseInt(fields[1], 10, 32)
		if err != nil || n <= 1 {
			return 0, errors.New("invalid systemd executor inner PID")
		}
		pid = int(n)
	}
	if pid == 0 {
		return 0, errors.New("systemd executor pidfd missing NSpid")
	}
	return pid, nil
}

func bindSentryGuest(name string) (int, error) {
	fd, err := managementSocket(unix.AF_UNIX)
	if err != nil {
		return -1, err
	}
	if err = unix.Bind(fd, &unix.SockaddrUnix{Name: name}); err == nil {
		err = unix.Listen(fd, 16)
	}
	if err != nil {
		_ = unix.Close(fd)
		return -1, err
	}
	return fd, nil
}

package main

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/kuasar-sandbox/guest-runtime/pkg/guestabi/proto"
	"golang.org/x/sys/unix"
)

func TestSentryHostname(t *testing.T) {
	for _, name := range []string{"ks-net-test", strings.Repeat("a", 64)} {
		if err := validateSentryLaunch(&proto.LaunchSpec{Network: &proto.NetworkSpec{Hostname: name}}); err != nil {
			t.Fatal(err)
		}
	}
	for _, n := range []proto.NetworkSpec{
		{Hostname: "ks", Interface: "eth0"}, {Hostname: "ks", IPCIDR: "10.0.0.1/24"},
		{Hostname: "ks", MTU: 1400}, {Hostname: "ks", Nexthop: "10.0.0.2"},
		{Hostname: "a\x00b"}, {Hostname: strings.Repeat("a", 65)},
	} {
		if validateSentryNetwork(&n) == nil {
			t.Errorf("accepted %+v", n)
		}
	}
}

func TestSentryBoundaries(t *testing.T) {
	for _, value := range []string{"", "/tmp/socket", "@host", strings.Repeat("0", 31), strings.Repeat("0", 33), strings.Repeat("A", 32), strings.Repeat("x", 32)} {
		if _, err := newSentryEndpoints(value); err == nil {
			t.Errorf("unexpected instance ID %q", value)
		}
	}
	for _, spec := range []*proto.LaunchSpec{
		{Network: &proto.NetworkSpec{}}, {Ext4Discard: proto.DiscardAuto}, {Ext4Discard: proto.DiscardManual},
		{DiskMountProjectionV1: true}, {Mounts: []proto.MountSpec{{Type: "disk"}}}, {Mounts: []proto.MountSpec{{DiskSlotDeclared: true}}},
	} {
		if err := validateSentryLaunch(spec); err == nil {
			t.Errorf("admitted unsupported Launch: %+v", spec)
		}
	}
	if err := validateSentryLaunch(&proto.LaunchSpec{Mounts: []proto.MountSpec{{Type: "tmpfs"}}}); err != nil {
		t.Fatal(err)
	}
}

func TestSentryStaticDataDisks(t *testing.T) {
	single := proto.MountSpec{Type: "disk", Target: "/data", DiskDevs: []string{"/dev/vdc"}}
	overlay := proto.MountSpec{Type: "disk", Target: "/logs", DiskIndex: 1, DiskOverlay: true, DiskDevs: []string{"/dev/vdd", "/dev/vde"}}
	second := single
	second.Target, second.Subpath = "/cache", "var/cache"
	spec := &proto.LaunchSpec{
		Network: &proto.NetworkSpec{Hostname: "ks-disks"},
		Mounts: []proto.MountSpec{
			overlay, {Type: "tmpfs", Target: "/scratch"}, single, second, {Type: "empty", Target: "/work"},
		},
	}
	if err := validateSentryLaunch(spec); err != nil {
		t.Fatal(err)
	}
	if err := validateDiskMounts("/sysroot", "/sysroot/run", spec); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []proto.MountSpec{
		overlay, // ordinal 0 missing
		{Type: "disk", DiskIndex: -1, DiskDevs: single.DiskDevs},
		{Type: "disk", DiskIndex: maxDataDisks, DiskDevs: single.DiskDevs},
		{Type: "disk", DiskOverlay: true, DiskDevs: single.DiskDevs},
		{Type: "disk", DiskDevs: overlay.DiskDevs},
		{Type: "disk", Source: "/dev/vdc", DiskDevs: single.DiskDevs},
		{Type: "disk", DiskSlot: true, DiskDevs: single.DiskDevs},
		{Type: "disk", DiskSlotDeclared: true, DiskOverlay: true, DiskDevs: overlay.DiskDevs},
		{Type: "tmpfs", DiskDevs: single.DiskDevs},
		{Type: "empty", DiskOverlay: true},
		{Type: "empty", DiskIndex: 1},
		{Type: "bind"},
	} {
		if err := validateSentryLaunch(&proto.LaunchSpec{Mounts: []proto.MountSpec{bad}}); err == nil {
			t.Errorf("accepted invalid mount: %+v", bad)
		}
	}
}

func TestSentryManagedFilesystems(t *testing.T) {
	for _, tc := range []struct {
		sentry        bool
		disk, path    string
		typ           uint64
		overlay, want bool
	}{
		{false, "root", "/sysroot", unix.EXT4_SUPER_MAGIC, false, true},
		{false, "root", "/sysroot", unix.OVERLAYFS_SUPER_MAGIC, false, false},
		{false, "disk-0", "/sysdisks/disk-0-upper", unix.EXT4_SUPER_MAGIC, false, true},
		{true, "root", "/sysroot", unix.OVERLAYFS_SUPER_MAGIC, true, true},
		{true, "root", "/sysroot", unix.EXT4_SUPER_MAGIC, false, true},
		{true, "root", "/sysroot", unix.EXT4_SUPER_MAGIC, true, false},
		{true, "root", "/sysroot", unix.OVERLAYFS_SUPER_MAGIC, false, false},
		{true, "root", "/other", unix.EXT4_SUPER_MAGIC, false, false},
		{true, "root", "/sysroot", unix.TMPFS_MAGIC, true, false},
		{true, "data", "/sysroot", unix.OVERLAYFS_SUPER_MAGIC, true, false},
		{true, "root", "/other", unix.OVERLAYFS_SUPER_MAGIC, true, false},
		{true, "disk-0", "/sysdisks/disk-0", unix.EXT4_SUPER_MAGIC, false, true},
		{true, "disk-7", "/sysdisks/disk-7", unix.OVERLAYFS_SUPER_MAGIC, true, true},
		{true, "disk-8", "/sysdisks/disk-8", unix.EXT4_SUPER_MAGIC, false, false},
		{true, "disk-0", "/sysdisks/disk-1", unix.EXT4_SUPER_MAGIC, false, false},
		{true, "disk-0", "/sysdisks/disk-0", 0xe0f5e1e2 /* EROFS */, false, false},
		{true, "disk-0", "/sysdisks/disk-0", unix.EXT4_SUPER_MAGIC, true, false},
		{true, "disk-0", "/sysdisks/disk-0", unix.OVERLAYFS_SUPER_MAGIC, false, false},
	} {
		if supportedManagedFilesystem(tc.sentry, tc.disk, tc.path, tc.typ, tc.overlay) != tc.want {
			t.Errorf("unexpected filesystem acceptance: %+v", tc)
		}
	}
}

func TestSentrySystemdIdentity(t *testing.T) {
	if pid, err := sentryServicePID("Pid:\t12\nNSpid:\t12 3\n", 12); err != nil || pid != 3 {
		t.Fatalf("valid peer rejected: pid %d, err %v", pid, err)
	}
	for _, bad := range []string{"", "Pid: 12", "NSpid: 10 3", "NSpid: 12", "NSpid: 12 1", "NSpid: 12 -3", "NSpid: 12 3 4", "NSpid: 12 3\nNSpid: 12 3"} {
		if _, err := sentryServicePID(bad, 12); err == nil {
			t.Errorf("admitted pidfd %q", bad)
		}
	}
	dir := t.TempDir()
	if err := os.WriteFile(dir+"/cgroup.controllers", []byte("cpu memory pids"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := requireControllers(dir); err == nil {
		t.Fatal("KVM must retain the io requirement")
	}
	sentryService = true
	t.Cleanup(func() { sentryService = false })
	if err := requireControllers(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dir+"/cgroup.controllers", []byte("cpu pids"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := requireControllers(dir); err == nil {
		t.Fatal("Sentry must require memory")
	}
}

func newRelayFixture(t *testing.T, side string) (*sentryEndpoints, *os.File, *os.File, <-chan error) {
	t.Helper()
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err != nil {
		t.Fatal(err)
	}
	id := hex.EncodeToString(buf[:])
	ep, err := newSentryEndpoints(id)
	if err != nil {
		t.Fatal(err)
	}
	stdin, write, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	read, stdout, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range []*os.File{write, read, stdin, stdout} {
		t.Cleanup(func() { _ = f.Close() })
	}
	if err := read.SetReadDeadline(time.Now().Add(4 * time.Second)); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- runSentryRelay([]string{side, id}, stdin, stdout) }()
	return ep, write, read, done
}

func waitForRelay(t *testing.T, done <-chan error) {
	t.Helper()
	select {
	case err := <-done:
		if err != nil && !errors.Is(err, net.ErrClosed) {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("relay did not exit")
	}
}

func TestSentryRelay(t *testing.T) {
	for _, side := range []string{"--host", "--guest"} {
		t.Run(side, func(t *testing.T) {
			ep, write, read, done := newRelayFixture(t, side)
			deadline := time.Now().Add(3 * time.Second)
			var conn *vsockConn
			if side == "--host" {
				var err error
				conn, err = dialSentryHost(ep.host, deadline)
				if err != nil {
					t.Fatal(err)
				}
			} else {
				listener, err := bindSentryGuest(ep.guest)
				if err != nil {
					t.Fatal(err)
				}
				defer unix.Close(listener)
				if n, err := unix.Poll([]unix.PollFd{{Fd: int32(listener), Events: unix.POLLIN}}, 3000); err != nil || n == 0 {
					t.Fatalf("no connection: %v", err)
				}
				fd, _, err := acceptManagementSocket(listener)
				if err != nil {
					t.Fatal(err)
				}
				conn = &vsockConn{fd: fd}
			}
			defer conn.Close()
			if err := conn.SetDeadline(deadline); err != nil {
				t.Fatal(err)
			}
			if err := proto.WriteMessage(conn, &proto.Message{Type: proto.TypePing, ID: 72}); err != nil {
				t.Fatal(err)
			}
			if m, err := proto.ReadMessage(read); err != nil || m.ID != 72 {
				t.Fatalf("corrupt request %v, %v", m, err)
			}
			if err := proto.WriteMessage(write, &proto.Message{Type: proto.TypePong, ID: 72}); err != nil {
				t.Fatal(err)
			}
			if err := write.Close(); err != nil {
				t.Fatal(err)
			}
			if m, err := proto.ReadMessage(conn); err != nil || m.ID != 72 {
				t.Fatalf("corrupt reply %v, %v", m, err)
			}
			if _, err := conn.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
				t.Fatalf("expected EOF, got %v", err)
			}
			_ = conn.Close()
			waitForRelay(t, done)
		})
	}
	t.Run("cancel-idle", func(t *testing.T) {
		_, w, _, done := newRelayFixture(t, "--host")
		_ = w.Close()
		waitForRelay(t, done)
	})
}

package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kuasar-sandbox/guest-runtime/pkg/guestabi/proto"
	"golang.org/x/sys/unix"
)

func TestSentrySlotLaunch(t *testing.T) {
	static := proto.MountSpec{Type: "disk", DiskDevs: []string{"/dev/vdc"}, Target: "/fixed"}
	slot := proto.MountSpec{Type: "disk", DiskSlotDeclared: true, DiskIndex: 1, DiskDevs: []string{"/dev/vdd"}, Target: "/data", Subpath: "a//./b/"}
	for _, empty := range []bool{true, false} {
		slot.DiskSlot = empty
		other := slot
		other.Target, other.Subpath = "/logs", "c,:"
		spec := &proto.LaunchSpec{Mounts: []proto.MountSpec{slot, static, other}, DiskMountProjectionV1: !empty}
		if err := validateSentryLaunch(spec); err != nil {
			t.Fatal(err)
		}
		root := t.TempDir()
		if err := validateDiskMounts(root, filepath.Join(root, "run"), spec); err != nil {
			t.Fatal(err)
		}
		if sentrySlotData(slot) != "1:612f62" || sentrySlotData(other) != "1:632c3a" {
			t.Fatalf("unexpected projection encoding: %q %q", sentrySlotData(slot), sentrySlotData(other))
		}
		spec.Mounts[2].DiskSlot = !empty
		if validateDiskMounts(root, filepath.Join(root, "run"), spec) == nil {
			t.Fatal("inconsistent binding state accepted")
		}
	}
	for _, sub := range []string{"", ".", "./."} {
		slot.Subpath = sub
		if got := sentrySlotData(slot); got != "1:" {
			t.Fatalf("whole-root encoding: %q", got)
		}
	}
	for _, invalid := range []proto.MountSpec{
		{Type: "disk", DiskSlot: true, DiskDevs: static.DiskDevs},
		{Type: "disk", DiskSlotDeclared: true, DiskOverlay: true, DiskDevs: []string{"base", "upper"}},
		{Type: "disk", DiskSlotDeclared: true, DiskDevs: static.DiskDevs, Subpath: "a\x00b"},
		{Type: "tmpfs", DiskSlotDeclared: true},
	} {
		if validateSentryLaunch(&proto.LaunchSpec{Mounts: []proto.MountSpec{invalid}}) == nil {
			t.Fatalf("invalid slot: %+v", invalid)
		}
	}
	if err := mountSentrySlot("", strings.Repeat("x", unix.PathMax)); !errors.Is(err, unix.ENAMETOOLONG) {
		t.Fatalf("would truncate slot registration: %v", err)
	}
}

func openSentryTestDir(t *testing.T, path string) int {
	t.Helper()
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	return fd
}

func TestSentrySlotAccounting(t *testing.T) {
	parent := t.TempDir()
	fd := openSentryTestDir(t, parent)
	defer unix.Close(fd)
	slot := &sentrySlot{disk: "disk-2", parentFD: fd}
	r := &managedFilesystems{sentrySlots: []*sentrySlot{slot}}
	root := addManagedTestFS(t, r, "root", 1)
	s := newUsageService()
	defer s.close()
	s.sources[0].read = func() usageRawResult { return usageMemorySource(true) }
	if err := s.trackSentrySlot(r, slot); err != nil {
		t.Fatal(err)
	}
	req := proto.UsageRequest{ReadBudgetNS: int64(time.Second)}
	if fs, err := slot.observe(r, openSentryTestDir(t, parent), unix.EROFS_SUPER_MAGIC_V1); err != nil || fs != nil || len(r.files) != 1 {
		t.Fatalf("dormant slot entered managed registry: %v, %v", fs, err)
	}
	if _, err := slot.observe(r, openSentryTestDir(t, parent), unix.OVERLAYFS_SUPER_MAGIC); err == nil {
		t.Fatal("accepted an unexpected overlay")
	}
	if err := os.Symlink(parent, filepath.Join(parent, slot.disk)); err != nil {
		t.Fatal(err)
	}
	if resp := s.collect(req, nil); len(resp.Filesystems) != 0 {
		t.Fatalf("reported a disk without a trusted mount: %+v", resp)
	}
	if err := r.syncWith(func(int) error { t.Fatal("synced after invalid probe"); return nil }); err == nil {
		t.Fatal("ignored staging symlink at capture")
	}
	// Simulate Sentry publishing the single ext4 mount. Keep the unusable
	// path in place so any attempt to reopen it after discovery fails.
	fs, err := slot.observe(r, openSentryTestDir(t, parent), unix.EXT4_SUPER_MAGIC)
	if err != nil {
		t.Fatal(err)
	}
	defer fs.file.Close()
	for range 2 {
		resp := s.collect(req, nil)
		if len(resp.Filesystems) != 1 || resp.Filesystems[0].Disk != slot.disk || resp.Filesystems[0].Incarnation != fmt.Sprintf("disk-2/%d", fs.dev) {
			t.Fatalf("unstable usage identity: %+v", resp)
		}
	}
	var calls int
	for range 2 {
		err := r.syncWith(func(fd int) error {
			calls++
			switch fd {
			case int(root.Fd()):
				return nil
			case int(fs.file.Fd()):
				return unix.EIO
			}
			t.Fatalf("unexpected sync fd %d", fd)
			return nil
		})
		if !errors.Is(err, unix.EIO) {
			t.Fatalf("lost sync error: %v", err)
		}
	}
	if calls != 2 {
		t.Fatalf("sticky writeback failure retried: %d sync calls", calls)
	}
}

// Race coverage: late usage discovery and quiesce can open the same newly
// mounted disk concurrently. Only one pinned syncfs cursor may survive.
func TestRaceSentrySlotFirstObservation(t *testing.T) {
	var r managedFilesystems
	slot := &sentrySlot{disk: "disk-1", parentFD: -1}
	const n = 16
	opened := make([]int, n)
	dir := t.TempDir()
	for i := range opened {
		opened[i] = openSentryTestDir(t, dir)
	}
	var wg sync.WaitGroup
	start := make(chan struct{})
	for _, fd := range opened {
		wg.Go(func() {
			<-start
			fs, err := slot.observe(&r, fd, unix.EXT4_SUPER_MAGIC)
			if err != nil || fs != slot.mounted.Load() {
				t.Errorf("conflicting observations: %v", err)
			}
		})
	}
	close(start)
	wg.Wait()
	if len(r.files) != 1 || r.files[0] != slot.mounted.Load() {
		t.Fatalf("expected one retained cursor, got %d", len(r.files))
	}
	defer r.files[0].file.Close()
	for _, fd := range opened {
		if fd != int(r.files[0].file.Fd()) {
			if _, err := unix.FcntlInt(uintptr(fd), unix.F_GETFD, 0); !errors.Is(err, unix.EBADF) {
				t.Errorf("duplicate fd %d was not closed: %v", fd, err)
			}
		}
	}
}

func TestSentrySlotUsageRegistrationLimits(t *testing.T) {
	s := newUsageService()
	defer s.close()
	var r managedFilesystems
	if err := s.register("root", t.TempDir()); err != nil {
		t.Fatal(err)
	}
	for i := range maxDataDisks {
		slot := &sentrySlot{disk: fmt.Sprintf("disk-%d", i), parentFD: -1}
		for range 2 {
			if err := s.trackSentrySlot(&r, slot); err != nil {
				t.Fatal(err)
			}
		}
	}
	if len(s.sources) != proto.MaxUsageFilesystems+1 {
		t.Fatalf("unexpected source count %d", len(s.sources))
	}
	if err := s.trackSentrySlot(&r, &sentrySlot{disk: "overflow"}); err == nil {
		t.Fatal("accepted more than the maximum number of filesystems")
	}
	s.close()
	if err := s.trackSentrySlot(&r, &sentrySlot{disk: "disk-0"}); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("slot registration after close: %v", err)
	}
	if err := s.register("root", ""); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("registration after close: %v", err)
	}
}

// Race coverage: the reverse channel can collect before the launch plan
// finishes registering slots. Shutdown must close every published source.
func TestRaceSentrySlotUsageRegistration(t *testing.T) {
	for _, shutdown := range []bool{false, true} {
		s := newUsageService()
		s.sources[0].read = func() usageRawResult { return usageMemorySource(true) }
		var r managedFilesystems
		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Go(func() {
			<-start
			for range 16 {
				res := s.collect(proto.UsageRequest{ReadBudgetNS: int64(time.Second)}, nil)
				if len(res.Filesystems) != 0 {
					t.Error("unmounted slot returned a usage row")
				}
			}
		})
		for i := range maxDataDisks {
			slot := &sentrySlot{disk: fmt.Sprintf("disk-%d", i), parentFD: -1}
			wg.Go(func() {
				<-start
				if err := s.trackSentrySlot(&r, slot); err != nil && !(shutdown && errors.Is(err, os.ErrClosed)) {
					t.Error(err)
				}
			})
		}
		if shutdown {
			wg.Go(func() { <-start; s.close() })
		}
		close(start)
		wg.Wait()
		if !shutdown && len(s.sources) != maxDataDisks+1 {
			t.Fatalf("lost registration: %d sources", len(s.sources))
		}
		s.close()
		for _, source := range s.sources {
			if source.start(1, make(chan usageRawResult, 1)) {
				t.Fatal("shutdown missed a registered source")
			}
		}
	}
}

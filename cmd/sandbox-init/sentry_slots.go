package main

import (
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"

	"github.com/kuasar-sandbox/guest-runtime/pkg/guestabi/proto"
	"golang.org/x/sys/unix"
)

// validateDiskMounts has already rejected absolute paths, traversal and
// overlapping projections. The Sentry expects a canonical relative path.
func sentrySlotData(m proto.MountSpec) string {
	sub := filepath.Clean(m.Subpath)
	if sub == "." {
		sub = ""
	}
	return fmt.Sprintf("%d:%x", m.DiskIndex, sub)
}

func mountSentrySlot(target, data string) error {
	if len(data) >= unix.PathMax {
		return unix.ENAMETOOLONG
	}
	return unix.Mount("sandbox-disk", target, "kuasar-slot", unix.MS_NOSUID|unix.MS_NODEV, data)
}

// The parent survives switch-root. Only the Sentry can mount on its
// children. None of these hidden directories are activation triggers.
type sentrySlot struct {
	disk     string
	parentFD int
	mounted  atomic.Pointer[managedFilesystem]
}

func (r *managedFilesystems) trackSentrySlot(usage *usageService, index int) error {
	var parent int
	if len(r.sentrySlots) == 0 {
		fd, err := unix.Open("/sysdisks", unix.O_PATH|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if err != nil {
			return err
		}
		parent = fd
	} else {
		parent = r.sentrySlots[0].parentFD
	}
	slot := &sentrySlot{disk: fmt.Sprintf("disk-%d", index), parentFD: parent}
	if err := usage.trackSentrySlot(r, slot); err != nil {
		if len(r.sentrySlots) == 0 {
			unix.Close(parent)
		}
		return err
	}
	r.sentrySlots = append(r.sentrySlots, slot)
	return nil
}

// A usage worker may finish after quiesce admission closes. Both paths
// converge on the same original syncfs cursor without holding a lock over
// openat or fstatfs. An untouched slot still names the runtime EROFS.
func (s *sentrySlot) discover(r *managedFilesystems) (*managedFilesystem, error) {
	if fs := s.mounted.Load(); fs != nil {
		return fs, nil
	}
	fd, err := unix.Openat(s.parentFD, s.disk, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	var kind unix.Statfs_t
	if err := unix.Fstatfs(fd, &kind); err != nil {
		unix.Close(fd)
		return nil, err
	}
	return s.observe(r, fd, uint64(kind.Type))
}

// observe consumes the descriptor regardless of the observed mount state.
func (s *sentrySlot) observe(r *managedFilesystems, fd int, kind uint64) (*managedFilesystem, error) {
	switch kind {
	case unix.EROFS_SUPER_MAGIC_V1:
		unix.Close(fd)
		return nil, nil
	case unix.EXT4_SUPER_MAGIC:
	default:
		unix.Close(fd)
		return nil, fmt.Errorf("unexpected sentry slot filesystem type %#x", kind)
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		unix.Close(fd)
		return nil, err
	}
	fs, err := r.retain(s.disk, os.NewFile(uintptr(fd), "/sysdisks/"+s.disk), uint64(st.Dev))
	if err != nil {
		return nil, err
	}
	if fs.disk != s.disk {
		return nil, fmt.Errorf("sentry slot %s aliases %s", s.disk, fs.disk)
	}
	s.mounted.Store(fs)
	return fs, nil
}

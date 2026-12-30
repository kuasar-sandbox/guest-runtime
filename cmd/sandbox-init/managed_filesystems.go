package main

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"

	"golang.org/x/sys/unix"
)

// managedFilesystem pins the writable filesystem before application access.
// The open file description also owns syncfs's writeback-error cursor, so it
// must survive quiesce retries and memory restore; reopening a path is unsafe.
type managedFilesystem struct {
	disk string
	file *os.File
	dev  uint64
}

type managedFilesystems struct {
	mu          sync.Mutex
	files       []*managedFilesystem
	sentrySlots []*sentrySlot // fixed before switch-root
	// A writeback error may be reported only once. Retain it for this Guest
	// generation: a later zero result does not prove the lost write recovered.
	failure error
}

var guestFilesystems managedFilesystems

func (r *managedFilesystems) register(disk, path string, overlay bool) error {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	f := os.NewFile(uintptr(fd), path)
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		_ = f.Close()
		return err
	}
	var fs unix.Statfs_t
	if err := unix.Fstatfs(fd, &fs); err != nil {
		_ = f.Close()
		return err
	}
	if !supportedManagedFilesystem(sentry != nil, disk, path, uint64(fs.Type), overlay) {
		_ = f.Close()
		return fmt.Errorf("managed disk %s has unexpected filesystem type %#x", disk, fs.Type)
	}
	return r.add(disk, f, uint64(st.Dev))
}

func supportedManagedFilesystem(inSentry bool, disk, path string, kind uint64, overlay bool) bool {
	if !inSentry {
		return !overlay && kind == unix.EXT4_SUPER_MAGIC
	}
	if disk == "root" {
		return path == "/sysroot" && ((overlay && kind == unix.OVERLAYFS_SUPER_MAGIC) ||
			(!overlay && kind == unix.EXT4_SUPER_MAGIC))
	}
	// Only the trusted bundle's fixed staging directories are valid. An
	// unbound directory would otherwise refer to the read-only runtime.
	n, ok := strings.CutPrefix(disk, "disk-")
	index, err := strconv.Atoi(n)
	if !ok || err != nil || index < 0 || index >= maxDataDisks || strconv.Itoa(index) != n || path != "/sysdisks/"+disk {
		return false
	}
	if overlay {
		return kind == unix.OVERLAYFS_SUPER_MAGIC
	}
	return kind == unix.EXT4_SUPER_MAGIC
}

// add consumes file on every path. Managed disks do not change filesystem
// identity during a Guest lifetime; cold launch builds a new registry.
func (r *managedFilesystems) add(disk string, file *os.File, dev uint64) error {
	_, err := r.retain(disk, file, dev)
	return err
}

func (r *managedFilesystems) retain(disk string, file *os.File, dev uint64) (*managedFilesystem, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, old := range r.files {
		if old.disk == disk && old.dev != dev {
			_ = file.Close()
			return nil, fmt.Errorf("managed disk %s changed filesystem identity", disk)
		}
		if old.dev == dev {
			return old, file.Close()
		}
	}
	fs := &managedFilesystem{disk: disk, file: file, dev: dev}
	r.files = append(r.files, fs)
	return fs, nil
}

func (r *managedFilesystems) sync() error { return r.syncWith(unix.Syncfs) }

// Management checks a poisoned generation before contacting the inner or
// changing execution/observation admission. The actual sync repeats this
// check under the same cursor lock.
func (r *managedFilesystems) checkCaptureStart() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.failure
}

func (r *managedFilesystems) syncWith(syncfs func(int) error) error {
	// Workload tasks have frozen. Include slots first touched since the
	// last usage sample, even when observations are disabled entirely.
	for _, slot := range r.sentrySlots {
		if _, err := slot.discover(r); err != nil {
			return fmt.Errorf("quiesce: inspect %s: %w", slot.disk, err)
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.failure != nil {
		return r.failure
	}
	if len(r.files) == 0 {
		return errors.New("quiesce: no managed writable root filesystem registered")
	}
	// Keep the fixed registry and each open-file-description's error cursor
	// serialized until every synchronous syscall has actually returned.
	for _, fs := range r.files {
		if err := syncfs(int(fs.file.Fd())); err != nil {
			err = fmt.Errorf("quiesce: syncfs %s: %w", fs.disk, err)
			if r.failure == nil {
				r.failure = err
			}
			return r.failure
		}
	}
	return nil
}

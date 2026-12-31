package main

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"syscall"
)

const directFileLimit = 1 << 20

// Keep existing limits when the guest cannot increase the hard limit.
// In particular, nr_open can be lower than an already inherited hard limit.
func directNOFILE(current syscall.Rlimit, nrOpen uint64) syscall.Rlimit {
	hard := min(uint64(directFileLimit), nrOpen)
	if hard <= current.Max {
		return current
	}
	return syscall.Rlimit{Cur: min(uint64(1024), hard), Max: hard}
}

// Only the native direct child enters here, before runInner takes ownership
// of the inherited control and handshake descriptors (3 and 4).
func prepareDirectNOFILE() error {
	var current syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &current); err != nil {
		return fmt.Errorf("getrlimit: %w", err)
	}
	if current.Max >= directFileLimit {
		return nil
	}
	raw, err := os.ReadFile("/proc/sys/fs/nr_open")
	if err != nil {
		return err
	}
	nrOpen, err := strconv.ParseUint(strings.TrimSpace(string(raw)), 10, 64)
	if err != nil {
		return fmt.Errorf("parse fs.nr_open: %w", err)
	}
	next := directNOFILE(current, nrOpen)
	if next == current {
		return nil
	}
	return execWithNOFILE(next)
}

// Go raises its own soft limit at startup and remembers the original for
// non-Go children. Setrlimit invalidates that saved value. Re-exec once so
// the supervisor can use the higher limit while its children inherit 1024.
func execWithNOFILE(limit syscall.Rlimit) error {
	if err := syscall.Setrlimit(syscall.RLIMIT_NOFILE, &limit); err != nil {
		return fmt.Errorf("setrlimit %d/%d: %w", limit.Cur, limit.Max, err)
	}
	return syscall.Exec("/proc/self/exe", os.Args, os.Environ())
}

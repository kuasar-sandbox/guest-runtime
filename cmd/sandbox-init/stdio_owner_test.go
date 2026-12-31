package main

import (
	"errors"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/kuasar-sandbox/guest-runtime/pkg/guestabi/proto"
)

func TestDedicatedStdioMask(t *testing.T) {
	for mask := uint8(0); mask < 8; mask++ {
		spec := proto.StdioSpec{Stdin: mask&1 != 0, Stdout: mask&2 != 0, Stderr: mask&4 != 0}
		cs, ends, err := makeAppFds(spec)
		if err != nil {
			t.Fatal(err)
		}
		closeChildStdio(cs)
		closeAppEnds(ends)
		if cs.dedicated != mask {
			t.Fatalf("%+v: dedicated = %03b, want %03b", spec, cs.dedicated, mask)
		}
		joined, err := joinedStdio(strconv.Itoa(int(cs.dedicated)))
		if err != nil || joined.dedicated != mask || joined.stdin != os.Stdin || joined.stdout != os.Stdout || joined.stderr != os.Stderr {
			t.Fatalf("joined mask %03b: %+v, %v", mask, joined, err)
		}
	}
	for _, bad := range []string{"", "-1", "8", "1000:1000", "7/user"} {
		if _, err := joinedStdio(bad); err == nil {
			t.Errorf("accepted invalid mask %q", bad)
		}
	}
}

func TestDedicatedStdioErrors(t *testing.T) {
	// A closed inherited fd must be ignored, while the same error on a
	// dedicated fd must fail the launch and identify the affected stream.
	f, err := os.CreateTemp(t.TempDir(), "inherited")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	cs := childStdio{stderr: f}
	if err := cs.chownDedicated(1000); err != nil {
		t.Fatalf("touched inherited stderr: %v", err)
	}
	cs.dedicated = 1 << 2
	if err := cs.chownDedicated(0); err != nil {
		t.Fatalf("unexpected root chown: %v", err)
	}
	if err := cs.chownDedicated(1000); !errors.Is(err, os.ErrClosed) || !strings.Contains(err.Error(), "fd 2") {
		t.Fatalf("closed dedicated stderr: %v", err)
	}
}

func TestDedicatedStdioReopen(t *testing.T) {
	const uid = 65534
	for _, tc := range []struct {
		name string
		spec proto.StdioSpec
	}{
		{"pipes", proto.StdioSpec{Stdin: true, Stdout: true, Stderr: true}},
		{"pty", proto.StdioSpec{TTY: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cs, ends, err := makeAppFds(tc.spec)
			if err != nil {
				t.Fatal(err)
			}
			defer closeAppEnds(ends)
			defer closeChildStdio(cs)
			if tc.spec.TTY && (cs.dedicated != 1 || cs.stdin != cs.stdout || cs.stdin != cs.stderr) {
				t.Fatal("expected a single dedicated PTY slave")
			}
			if os.Geteuid() != 0 {
				t.Skip("requires root to change ownership and drop credentials")
			}
			before, err := cs.stdout.Stat()
			if err != nil {
				t.Fatal(err)
			}
			if err := cs.chownDedicated(uid); err != nil {
				t.Fatal(err)
			}
			after, err := cs.stdout.Stat()
			if err != nil {
				t.Fatal(err)
			}
			if after.Mode() != before.Mode() || after.Sys().(*syscall.Stat_t).Gid != before.Sys().(*syscall.Stat_t).Gid {
				t.Fatal("changed stdio mode or group")
			}
			// Force the shell to open the actual procfs paths, even on shells
			// which implement /dev/stdout as an internal fd duplication.
			cmd := exec.Command("/bin/sh", "-ec", ": </proc/self/fd/0; : >/proc/self/fd/1; : >/proc/self/fd/2")
			cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: uid, Gid: uid}}
			cmd.Stdin, cmd.Stdout, cmd.Stderr = cs.stdin, cs.stdout, cs.stderr
			if err := cmd.Run(); err != nil {
				t.Fatalf("reopen stdio as uid %d: %v", uid, err)
			}
		})
	}
}

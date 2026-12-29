package main

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/kuasar-sandbox/guest-runtime/pkg/guestabi/proto"
	"golang.org/x/sys/unix"
)

func (*supervisorState) refreshNetworkFiles(n *proto.NetworkFiles) error {
	return guestNetworkFiles.refresh(n, os.Getpid())
}

func testNetworkPins(t *testing.T) networkFilePins {
	t.Helper()
	var pins networkFilePins
	t.Cleanup(func() { pins.close() })
	for _, path := range []string{"/etc/hosts", "/etc/resolv.conf"} {
		src := filepath.Join(t.TempDir(), "file")
		if err := os.WriteFile(src, []byte("original"), 0600); err != nil {
			t.Fatal(err)
		}
		spec := proto.FileSpec{Path: path, Content: "original", ManagedNetwork: true}
		if err := pins.pin(src, spec); err != nil {
			t.Fatal(err)
		}
		if err := pins.pin(src, spec); err == nil {
			t.Fatal("duplicate ownership")
		}
		pins[path].target = src
	}
	return pins
}

func checkNetworkFile(t *testing.T, p *networkFilePin, want string) {
	t.Helper()
	got, err := os.ReadFile(p.target)
	if err != nil || string(got) != want {
		t.Fatalf("managed file = %q, want %q (%v)", got, want, err)
	}
}

func TestManagedNetworkFilesRoundTrip(t *testing.T) {
	pins := testNetworkPins(t)
	if err := pins.pin(pins["/etc/hosts"].target, proto.FileSpec{Path: "/etc/other"}); err == nil {
		t.Fatal("unmanaged file accepted")
	}
	empty, long := "", "long replacement content\n"
	if err := pins.refresh(&proto.NetworkFiles{Hosts: &empty}, os.Getpid()); err != nil {
		t.Fatal(err)
	}
	checkNetworkFile(t, pins["/etc/hosts"], "")
	checkNetworkFile(t, pins["/etc/resolv.conf"], "original")
	if err := pins.refresh(&proto.NetworkFiles{Hosts: &long, ResolvConf: &empty}, os.Getpid()); err != nil {
		t.Fatal(err)
	}
	checkNetworkFile(t, pins["/etc/hosts"], long)
	checkNetworkFile(t, pins["/etc/resolv.conf"], "")
	if err := pins.refresh(&proto.NetworkFiles{Hosts: &long, ResolvConf: &empty}, os.Getpid()); err != nil {
		t.Fatal(err)
	}
}

func TestManagedNetworkFilesRejectConflictAndRollback(t *testing.T) {
	for _, fault := range []string{"unmanaged", "changed", "replaced", "write-error"} {
		t.Run(fault, func(t *testing.T) {
			pins := testNetworkPins(t)
			p := pins["/etc/resolv.conf"]
			want := "original"
			switch fault {
			case "unmanaged":
				delete(pins, "/etc/resolv.conf")
				defer p.file.Close()
			case "changed":
				want = "modified"
				if err := os.WriteFile(p.target, []byte(want), 0600); err != nil {
					t.Fatal(err)
				}
			case "replaced":
				if err := os.Remove(p.target); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(p.target, []byte(want), 0600); err != nil {
					t.Fatal(err)
				}
			case "write-error":
				// Readback still passes, then the second write fails. The
				// first file and its original ownership must survive.
				p.file.Close()
				f, err := os.Open(p.target)
				if err != nil {
					t.Fatal(err)
				}
				p.file = f
			}
			update := "new"
			if err := pins.refresh(&proto.NetworkFiles{Hosts: &update, ResolvConf: &update}, os.Getpid()); err == nil {
				t.Fatal("conflict accepted")
			}
			checkNetworkFile(t, pins["/etc/hosts"], "original")
			checkNetworkFile(t, p, want)
			if err := pins.refresh(&proto.NetworkFiles{Hosts: &update}, os.Getpid()); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestManagedNetworkFilesRestoreBarrier(t *testing.T) {
	for _, test := range []struct {
		name, kind string
		accept     bool
	}{
		{"refresh", proto.TypeRestoreNetworkFiles, true},
		{"old-restore", proto.TypeRestore, false},
		{"attach", proto.TypeAttach, false},
		{"app-edit", proto.TypeRestoreNetworkFiles, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			previous := guestNetworkFiles
			pins := testNetworkPins(t)
			guestNetworkFiles = pins
			t.Cleanup(func() { guestNetworkFiles = previous })
			want := "original"
			if test.name == "app-edit" {
				want = "user"
				if err := os.WriteFile(pins["/etc/hosts"].target, []byte(want), 0600); err != nil {
					t.Fatal(err)
				}
			}
			_, sup, bridge := usageReattachFixture(t)
			guest, host := usageSocketPair(t)
			done := make(chan struct{})
			updated := "new"
			var handed, thawed bool
			go func() {
				defer close(done)
				handed = handleReverseConnNetwork(guest, sup, func() {}, func(*proto.NetworkSpec) error { return nil }, func() error {
					thawed = true
					b, e := os.ReadFile(pins["/etc/hosts"].target)
					if e != nil || string(b) != updated {
						t.Errorf("thaw observed stale bytes %q (%v)", b, e)
					}
					return nil
				})
			}()
			if err := proto.WriteMessage(host, &proto.Message{Type: test.kind, Epoch: 42, NetworkFiles: &proto.NetworkFiles{Hosts: &updated}}); err != nil {
				t.Fatal(err)
			}
			ack, err := proto.ReadMessage(usageIO{host, time.Now().Add(time.Second)})
			waitUsageDone(t, done)
			if handed {
				t.Cleanup(func() { closeUsageTestMUX(t, bridge, host) })
			}
			if err != nil || handed != test.accept || thawed != test.accept {
				t.Fatalf("err=%v handed=%v thawed=%v", err, handed, thawed)
			}
			if test.accept {
				want = updated
				if ack.Type != proto.TypeRestoreAck || ack.Epoch != 42 {
					t.Fatalf("restore ack=%+v", ack)
				}
			} else if ack.Type != proto.TypeError || !sup.quiescing.Load() {
				t.Fatalf("invalid restore failed to preserve freeze: %+v", ack)
			}
			checkNetworkFile(t, pins["/etc/hosts"], want)
		})
	}
}

func TestNetworkFileLimits(t *testing.T) {
	valid, invalid, large, nul := "hosts", string([]byte{0xff}), strings.Repeat("x", proto.MaxMessageBytes), "x\x00"
	for _, n := range []*proto.NetworkFiles{nil, {}, {Hosts: &invalid}, {ResolvConf: &nul}, {Hosts: &valid, ResolvConf: &large}} {
		if err := n.Validate(); err == nil {
			t.Fatal("invalid update accepted")
		}
	}
}

func TestManagedNetworkFilesVerifyFrozenViews(t *testing.T) {
	pins := testNetworkPins(t)
	previous := guestNetworkFiles
	guestNetworkFiles = pins
	t.Cleanup(func() { guestNetworkFiles = previous })
	self, err := os.FindProcess(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	defer self.Release()
	c := &executorClient{process: self}
	update := "new"
	n := &proto.NetworkFiles{Hosts: &update, ResolvConf: &update}
	if err := c.refreshNetworkFiles(n); err == nil {
		t.Fatal("missing primary accepted")
	}
	if err := pins.refresh(n, os.Getpid(), -1); err == nil {
		t.Fatal("unreadable view accepted")
	}
	checkNetworkFile(t, pins["/etc/hosts"], "original")
	pinPrimary := func(pid int) {
		t.Helper()
		fd, err := unix.PidfdOpen(pid, 0)
		if errors.Is(err, unix.ENOSYS) {
			t.Skip(err)
		}
		if err != nil {
			t.Fatal(err)
		}
		msg, err := c.handleEvent(executorMessage{Op: "identity"}, &fd)
		if err != nil || fd != -1 || msg.PID != pid {
			t.Fatalf("identity=%+v fd=%d err=%v", msg, fd, err)
		}
	}
	pinPrimary(os.Getpid())
	defer func() { c.primaryPIDFD.Close() }()
	c.systemd = &systemdEnvironment{executorPIDFD: -1}
	if err := c.refreshNetworkFiles(n); err == nil {
		t.Fatal("missing systemd service accepted")
	}
	c.systemd = nil
	checkNetworkFile(t, pins["/etc/hosts"], "original")
	if err := c.refreshNetworkFiles(n); err != nil {
		t.Fatal(err)
	}

	t.Run("private-overmount", func(t *testing.T) {
		// The child's private mount is invisible in the outer namespace.
		// An absolute image symlink must also resolve under the child's root.
		p := pins["/etc/resolv.conf"]
		target := p.target
		p.target += ".link"
		if err := os.Symlink(target, p.target); err != nil {
			t.Fatal(err)
		}
		other := filepath.Join(t.TempDir(), "other")
		if err := os.WriteFile(other, []byte(update), 0600); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("/bin/sh", "-ec", "mount --make-rprivate /; mount --bind \"$1\" \"$2\"; printf x; read done", "mount-test", other, target)
		cmd.SysProcAttr = &syscall.SysProcAttr{Cloneflags: unix.CLONE_NEWNS}
		cmd.Stderr = os.Stderr
		in, err := cmd.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		out, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err = cmd.Start(); errors.Is(err, unix.EPERM) {
			t.Skip("requires a private mount namespace")
		} else if err != nil {
			t.Fatal(err)
		}
		defer func() { in.Close(); _ = cmd.Wait() }()
		if _, err := io.ReadFull(out, make([]byte, 1)); err != nil {
			t.Fatal(err)
		}
		pinPrimary(cmd.Process.Pid)
		update = "next"
		if err := c.refreshNetworkFiles(n); err == nil || !strings.Contains(err.Error(), "managed binding changed") {
			t.Fatalf("private overmount = %v", err)
		}
		checkNetworkFile(t, pins["/etc/hosts"], "new")
		checkNetworkFile(t, p, "new")
		pinPrimary(os.Getpid())
		if err := c.refreshNetworkFiles(n); err != nil {
			t.Fatalf("refresh after primary replacement: %v", err)
		}
	})
}

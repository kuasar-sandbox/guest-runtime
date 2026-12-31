package main

import (
	"os"
	"os/exec"
	"syscall"
	"testing"
)

func TestDirectNOFILE(t *testing.T) {
	for _, tc := range []struct {
		name    string
		current syscall.Rlimit
		nrOpen  uint64
		want    syscall.Rlimit
	}{
		{"native", syscall.Rlimit{Cur: 4095, Max: 4096}, 1 << 21, syscall.Rlimit{Cur: 1024, Max: 1 << 20}},
		{"capped", syscall.Rlimit{Cur: 4095, Max: 4096}, 8192, syscall.Rlimit{Cur: 1024, Max: 8192}},
		{"low", syscall.Rlimit{Cur: 255, Max: 256}, 512, syscall.Rlimit{Cur: 512, Max: 512}},
		{"lowered sysctl", syscall.Rlimit{Cur: 4095, Max: 4096}, 2048, syscall.Rlimit{Cur: 4095, Max: 4096}},
		{"higher inherited", syscall.Rlimit{Cur: 1024, Max: 1 << 21}, 1 << 21, syscall.Rlimit{Cur: 1024, Max: 1 << 21}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := directNOFILE(tc.current, tc.nrOpen); got != tc.want {
				t.Fatalf("got %+v, want %+v", got, tc.want)
			}
		})
	}
}

// Exercise the actual Go -> Go -> shell inheritance without raising the test
// runner's limits or requiring privileges. Only the subprocess sets limits.
func TestDirectNOFILEInheritance(t *testing.T) {
	const stage = "SANDBOX_INIT_TEST_NOFILE"
	switch os.Getenv(stage) {
	case "bootstrap":
		t.Setenv(stage, "inner")
		t.Fatal(execWithNOFILE(syscall.Rlimit{Cur: 1024, Max: 4096}))
	case "inner":
		var lim syscall.Rlimit
		if err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &lim); err != nil {
			t.Fatal(err)
		}
		if lim.Cur <= 1024 || lim.Max != 4096 {
			t.Fatalf("inner supervisor limits: %+v", lim)
		}
		out, err := exec.Command("/bin/sh", "-c", "ulimit -Sn; ulimit -Hn").CombinedOutput()
		if err != nil || string(out) != "1024\n4096\n" {
			t.Fatalf("application limits: %q, %v", out, err)
		}
	default:
		var lim syscall.Rlimit
		if err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &lim); err != nil {
			t.Fatal(err)
		}
		if lim.Max < 4096 {
			t.Skip("requires a hard NOFILE limit of at least 4096")
		}
		cmd := exec.Command(os.Args[0], "-test.run=^TestDirectNOFILEInheritance$")
		cmd.Env = append(os.Environ(), stage+"=bootstrap")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("direct bootstrap: %v\n%s", err, out)
		}
	}
}

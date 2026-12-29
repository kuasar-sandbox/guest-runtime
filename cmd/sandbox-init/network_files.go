package main

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"

	"github.com/kuasar-sandbox/guest-runtime/pkg/guestabi/proto"
	"golang.org/x/sys/unix"
)

// The outer init owns these descriptors. They are opened on the staging
// mount, never through an application path. A read-only bind stays read-only
// to the application. The original tmpfs mount can be lazily detached.
type networkFilePin struct {
	file   *os.File
	target string
	digest [sha256.Size]byte
}

type networkFilePins map[string]*networkFilePin

// Written before executor publication. Later requests are serialized by
// managementLifecycle, with the workload still frozen.
var guestNetworkFiles networkFilePins

func (pins *networkFilePins) pin(source string, spec proto.FileSpec) error {
	if !proto.IsNetworkFile(spec.Path) || (*pins)[spec.Path] != nil {
		return errors.New("invalid or duplicate managed network file")
	}
	f, err := os.OpenFile(source, os.O_RDWR, 0)
	if err != nil {
		return fmt.Errorf("pin managed %s: %w", spec.Path, err)
	}
	if *pins == nil {
		*pins = make(networkFilePins)
	}
	(*pins)[spec.Path] = &networkFilePin{file: f, target: spec.Path, digest: sha256.Sum256([]byte(spec.Content))}
	return nil
}

func (pins networkFilePins) close() {
	for _, p := range pins {
		_ = p.file.Close()
	}
}

// Inspect the frozen inner executor and the actual primary. Its mount
// namespace can differ even from the inner executor's. The systemd manager
// is not the executor service. Never fall back to the outer view on error.
func (c *executorClient) refreshNetworkFiles(n *proto.NetworkFiles) error {
	c.primaryMu.Lock()
	defer c.primaryMu.Unlock()
	if c.primaryPIDFD == nil || c.process == nil {
		return errors.New("missing managed network file process identity")
	}
	primary, err := outerPIDFromFD(int(c.primaryPIDFD.Fd()))
	if err != nil {
		return fmt.Errorf("resolve primary network file view: %w", err)
	}
	inner := c.process.Pid
	if c.systemd != nil {
		inner, err = outerPIDFromFD(c.systemd.executorPIDFD)
		if err != nil {
			return fmt.Errorf("resolve systemd executor network file view: %w", err)
		}
	}
	return guestNetworkFiles.refresh(n, inner, primary)
}

// A plain stat of /proc/PID/root/path would follow absolute image symlinks
// back into the outer namespace. Resolve such links inside the target root.
// Only compare metadata here. All writes still use the original staging FD.
func checkNetworkFileView(pid int, path string, pinned os.FileInfo) error {
	root, err := unix.Open(fmt.Sprintf("/proc/%d/root", pid), unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer unix.Close(root)
	fd, err := unix.Openat2(root, path, &unix.OpenHow{
		Flags:   unix.O_PATH | unix.O_CLOEXEC,
		Resolve: unix.RESOLVE_IN_ROOT | unix.RESOLVE_NO_MAGICLINKS,
	})
	if err != nil {
		return err
	}
	f := os.NewFile(uintptr(fd), path)
	defer f.Close()
	view, err := f.Stat()
	if err != nil {
		return err
	}
	if !os.SameFile(pinned, view) {
		return errors.New("managed binding changed")
	}
	return nil
}

func (p *networkFilePin) original(pids []int) ([]byte, error) {
	st, err := p.file.Stat()
	if err != nil {
		return nil, err
	}
	target, err := os.Stat(p.target)
	if err != nil {
		return nil, err
	}
	// Check both sides in this generation. Device numbers need not be
	// identical to their values on the original node.
	if !os.SameFile(st, target) || !st.Mode().IsRegular() {
		return nil, errors.New("managed binding changed")
	}
	for _, pid := range pids {
		if err := checkNetworkFileView(pid, p.target, st); err != nil {
			return nil, fmt.Errorf("check PID %d network file view: %w", pid, err)
		}
	}
	if st.Size() < 0 || st.Size() > proto.MaxMessageBytes {
		return nil, errors.New("managed file exceeds message budget")
	}
	data := make([]byte, st.Size())
	if len(data) > 0 {
		if _, err := p.file.ReadAt(data, 0); err != nil {
			return nil, err
		}
	}
	if sha256.Sum256(data) != p.digest {
		return nil, errors.New("managed content changed")
	}
	return data, nil
}

func (p *networkFilePin) replace(data []byte) error {
	if len(data) > 0 {
		if _, err := p.file.WriteAt(data, 0); err != nil {
			return err
		}
	}
	return p.file.Truncate(int64(len(data)))
}

func (pins networkFilePins) refresh(n *proto.NetworkFiles, pids ...int) error {
	if len(pids) == 0 {
		return errors.New("missing network file view")
	}
	if err := n.Validate(); err != nil {
		return err
	}
	type update struct {
		pin       *networkFilePin
		old, next []byte
	}
	var changes []update
	for _, item := range []struct {
		path    string
		content *string
	}{{"/etc/hosts", n.Hosts}, {"/etc/resolv.conf", n.ResolvConf}} {
		if item.content == nil {
			continue
		}
		p := pins[item.path]
		if p == nil {
			return fmt.Errorf("%s was not injected as a managed network file", item.path)
		}
		old, err := p.original(pids)
		if err != nil {
			return fmt.Errorf("validate %s: %w", item.path, err)
		}
		next := []byte(*item.content)
		if !bytes.Equal(old, next) {
			changes = append(changes, update{p, old, next})
		}
	}
	// Validate the entire set before changing either file. A write can be
	// partial, so rollback includes the failed update. Even a successful
	// rollback still fails Restore and keeps this target frozen.
	for i, c := range changes {
		if err := c.pin.replace(c.next); err != nil {
			result := fmt.Errorf("refresh %s: %w", c.pin.target, err)
			for j := i; j >= 0; j-- {
				prev := changes[j]
				if e := prev.pin.replace(prev.old); e != nil {
					result = errors.Join(result, fmt.Errorf("rollback %s: %w", prev.pin.target, e))
				}
			}
			return result
		}
	}
	for _, c := range changes {
		c.pin.digest = sha256.Sum256(c.next)
	}
	return nil
}

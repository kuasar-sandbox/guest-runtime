package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/kuasar-sandbox/guest-runtime/pkg/guestabi/proto"
	"golang.org/x/sys/unix"
)

func TestUsageSentryOverlayNegotiation(t *testing.T) {
	s := newUsageService()
	s.sources[0].read = func() usageRawResult { return usageMemorySource(true) }
	t.Cleanup(s.close)
	for i, typ := range []uint64{unix.OVERLAYFS_SUPER_MAGIC, unix.EXT4_SUPER_MAGIC} {
		disk := []string{"root", "disk-0"}[i]
		s.sources = append(s.sources, &usageSource{disk: disk, read: func() usageRawResult {
			return usageRawResult{filesystem: proto.UsageFilesystem{
				Disk: disk, Incarnation: disk + "/3", Type: usageUint(typ), Blocks: usageUint(30), BFree: usageUint(10),
				FragmentSize: usageUint(0), BlockSize: usageUint(4096),
				UsageReadState: proto.UsageReadState{Status: proto.UsageOK},
			}}
		}})
	}
	for i, opt := range []bool{false, true, false} {
		req := proto.UsageRequest{RunEpoch: "run", RequestID: uint64(i + 1), ReadBudgetNS: int64(time.Second), ManagedOverlayV1: opt}
		wire, err := json.Marshal(req)
		if err != nil || strings.Contains(string(wire), "managed_overlay_v1") != opt {
			t.Fatalf("request %s: %v", wire, err)
		}
		resp := s.collect(req, nil)
		fs := resp.Filesystems[0]
		if resp.Memory.Status != proto.UsageUnsupported || resp.Filesystems[1].Status != proto.UsageOK || fs.Disk != "root" || fs.Incarnation != "root/3" {
			t.Fatalf("unexpected response: %+v", resp)
		}
		if opt {
			if fs.Status != proto.UsageOK || fs.Type == nil || *fs.Type != unix.OVERLAYFS_SUPER_MAGIC || fs.BFree == nil || *fs.BFree != 10 {
				t.Fatalf("managed overlay: %+v", fs)
			}
		} else if fs.Status != proto.UsageUnsupported || fs.Type != nil || fs.Blocks != nil || fs.BFree != nil || fs.FragmentSize != nil || fs.BlockSize != nil {
			t.Fatalf("legacy host received an unnegotiated source: %+v", fs)
		}
	}
}

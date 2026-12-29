package proto

import (
	"errors"
	"strings"
	"unicode/utf8"
)

// TypeRestoreNetworkFiles uses the regular restore_ack. A distinct request
// ensures an older guest cannot ignore the payload and thaw the workload.
const TypeRestoreNetworkFiles = "restore_network_files"

// NetworkFiles contains replacement text for the two managed network files.
// Omitted fields keep their captured bytes. An explicit empty string clears
// the file while preserving the original mount.
type NetworkFiles struct {
	Hosts      *string `json:"hosts,omitempty"`
	ResolvConf *string `json:"resolv_conf,omitempty"`
}

// Validate checks direct callers too. WriteMessage separately bounds the
// complete encoded envelope, including JSON escaping and network metadata.
func (n *NetworkFiles) Validate() error {
	if n == nil || (n.Hosts == nil && n.ResolvConf == nil) {
		return errors.New("restore.network_files requires hosts or resolv_conf")
	}
	remaining := MaxMessageBytes
	for _, s := range []*string{n.Hosts, n.ResolvConf} {
		if s == nil {
			continue
		}
		if len(*s) > remaining {
			return errors.New("restore.network_files exceeds message budget")
		}
		remaining -= len(*s)
		if !utf8.ValidString(*s) || strings.IndexByte(*s, 0) >= 0 {
			return errors.New("restore.network_files requires UTF-8 text without NUL")
		}
	}
	return nil
}

// IsNetworkFile restricts the cold-launch marker to exact platform paths.
func IsNetworkFile(path string) bool {
	return path == "/etc/hosts" || path == "/etc/resolv.conf"
}

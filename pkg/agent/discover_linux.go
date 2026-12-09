//go:build linux

package agent

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
)

func discoverClusterCIDRFromProc() string {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return ""
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		name := e.Name()
		if len(name) == 0 || name[0] < '0' || name[0] > '9' {
			continue
		}
		raw, err := os.ReadFile(filepath.Join("/proc", name, "cmdline"))
		if err != nil || len(raw) == 0 {
			continue
		}
		if !bytes.Contains(raw, []byte("kube-proxy")) {
			continue
		}
		parts := strings.Split(string(raw), "\x00")
		if cidr := ParseClusterCIDRFromCmdline(parts); cidr != "" {
			return cidr
		}
	}
	return ""
}

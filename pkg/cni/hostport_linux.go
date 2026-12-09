//go:build linux

package cni

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"strings"
)

type linuxHostPortApplier struct{}

func newDefaultHostPortApplier() HostPortApplier {
	return &linuxHostPortApplier{}
}

func (a *linuxHostPortApplier) ApplyHostPortRuleset(ruleset string, enableRouteLocalnet bool) error {
	if enableRouteLocalnet {
		_ = os.WriteFile("/proc/sys/net/ipv4/conf/all/route_localnet", []byte("1"), 0o644)
	}
	if _, err := exec.LookPath("nft"); err != nil {
		return fmt.Errorf("nft binary required for native hostPort support: %w", err)
	}
	cmd := exec.Command("nft", "-f", "-")
	cmd.Stdin = strings.NewReader(ruleset)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("nft apply basewire_hostport failed: %w (%s)", err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

//go:build linux

package netpol

import (
	"bytes"
	"fmt"
	"os/exec"
	"strings"
)

type linuxApplier struct{}

func newDefaultApplier() Applier {
	return &linuxApplier{}
}

func (a *linuxApplier) ApplyNetPolRuleset(ruleset string) error {
	if _, err := exec.LookPath("nft"); err != nil {
		return fmt.Errorf("nft binary required for NetworkPolicy enforcement: %w", err)
	}
	cmd := exec.Command("nft", "-f", "-")
	cmd.Stdin = strings.NewReader(ruleset)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("nft apply basewire_netpol failed: %w (%s)", err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

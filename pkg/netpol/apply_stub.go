//go:build !linux

package netpol

import "fmt"

type stubApplier struct{}

func newDefaultApplier() Applier {
	return &stubApplier{}
}

func (a *stubApplier) ApplyNetPolRuleset(ruleset string) error {
	return fmt.Errorf("nftables NetworkPolicy enforcement is only supported on Linux")
}

//go:build !linux

package cni

import "fmt"

type stubHostPortApplier struct{}

func newDefaultHostPortApplier() HostPortApplier {
	return &stubHostPortApplier{}
}

func (a *stubHostPortApplier) ApplyHostPortRuleset(ruleset string, enableRouteLocalnet bool) error {
	return fmt.Errorf("nftables hostPort is only supported on Linux")
}

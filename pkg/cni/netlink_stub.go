//go:build !linux

package cni

import (
	"fmt"
	"net"
)

type stubNetlinkOps struct{}

func NewDefaultNetlinkOps() NetlinkOps {
	return &stubNetlinkOps{}
}

func (s *stubNetlinkOps) SetupVeth(netnsPath, containerIfName, hostIfName string, podIP net.IP, mtu int) (*VethResult, error) {
	return nil, fmt.Errorf("netlink veth setup is only supported on Linux")
}

func (s *stubNetlinkOps) TeardownVeth(netnsPath, containerIfName, hostIfName string, podIP net.IP) error {
	return fmt.Errorf("netlink veth teardown is only supported on Linux")
}

func (s *stubNetlinkOps) CheckVeth(netnsPath, containerIfName, hostIfName string, podIP net.IP) error {
	return fmt.Errorf("netlink veth check is only supported on Linux")
}

func (s *stubNetlinkOps) CheckOverlayLink(ifName string) error {
	return fmt.Errorf("overlay link check is only supported on Linux")
}

func (s *stubNetlinkOps) HostVethExists(hostIfName string) bool {
	return false
}

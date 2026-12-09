//go:build !linux

package agent

import (
	"fmt"
	"net"
)

type stubDataplane struct{}

func NewDataplane() Dataplane {
	return &stubDataplane{}
}

func (s *stubDataplane) EnsureOverlay(podCIDR, clusterCIDR string, nonMasqCIDRs []string, vxlanIface string, vxlanID, vxlanPort int) (*LocalDataplaneInfo, error) {
	return nil, fmt.Errorf("VXLAN overlay dataplane is only supported on Linux")
}

func (s *stubDataplane) EnsurePeer(peer PeerNode) error {
	return fmt.Errorf("VXLAN peer setup is only supported on Linux")
}

func (s *stubDataplane) RemovePeer(peer PeerNode) error {
	return fmt.Errorf("VXLAN peer removal is only supported on Linux")
}

func (s *stubDataplane) ScanLocalPodState(podCIDR string) (map[string]bool, map[string]string, error) {
	return nil, nil, fmt.Errorf("local pod route scan is only supported on Linux")
}

func (s *stubDataplane) DeleteOrphanPodRoute(podIP net.IP) error {
	return fmt.Errorf("orphan route deletion is only supported on Linux")
}

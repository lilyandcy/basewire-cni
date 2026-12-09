//go:build linux

package agent

import (
	"bytes"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/vishvananda/netlink"
)

const vxlanOverheadBytes = 50

type linuxDataplane struct {
	vxlanIndex int
}

func NewDataplane() Dataplane {
	return &linuxDataplane{}
}

func detectDefaultInterface() (netlink.Link, net.IP, error) {
	routes, err := netlink.RouteList(nil, netlink.FAMILY_V4)
	if err != nil {
		return nil, nil, fmt.Errorf("list IPv4 routes: %w", err)
	}
	var defaultIdx int
	for _, r := range routes {
		if r.Dst == nil || (r.Dst.IP.Equal(net.IPv4zero) && r.Dst.Mask != nil) {
			ones, _ := r.Dst.Mask.Size()
			if r.Dst == nil || ones == 0 {
				defaultIdx = r.LinkIndex
				break
			}
		}
	}
	if defaultIdx == 0 {
		return nil, nil, fmt.Errorf("could not find default IPv4 route interface")
	}

	link, err := netlink.LinkByIndex(defaultIdx)
	if err != nil {
		return nil, nil, fmt.Errorf("LinkByIndex %d: %w", defaultIdx, err)
	}
	addrs, err := netlink.AddrList(link, netlink.FAMILY_V4)
	if err != nil {
		return nil, nil, fmt.Errorf("AddrList %s: %w", link.Attrs().Name, err)
	}
	for _, a := range addrs {
		if ip4 := a.IP.To4(); ip4 != nil && !ip4.IsLoopback() {
			return link, ip4, nil
		}
	}
	return nil, nil, fmt.Errorf("no IPv4 address found on default interface %s", link.Attrs().Name)
}

func setSysctl(path, value string) error {
	return os.WriteFile(path, []byte(value), 0o644)
}

func (d *linuxDataplane) EnsureOverlay(podCIDR, clusterCIDR string, nonMasqCIDRs []string, vxlanIface string, vxlanID, vxlanPort int) (*LocalDataplaneInfo, error) {
	parentLink, nodeIP, err := detectDefaultInterface()
	if err != nil {
		return nil, err
	}

	parentMTU := parentLink.Attrs().MTU
	if parentMTU <= vxlanOverheadBytes {
		parentMTU = 1500
	}
	podMTU := parentMTU - vxlanOverheadBytes

	vxlanIP, err := VxlanIPForCIDR(podCIDR)
	if err != nil {
		return nil, err
	}

	// Derive a deterministic locally-administered MAC from vxlanIP so systemd-udevd
	// sees NET_ADDR_SET and never overwrites the VXLAN MAC asynchronously.
	v4 := vxlanIP.To4()
	wantMAC := net.HardwareAddr{0x02, 0x42, v4[0], v4[1], v4[2], v4[3]}

	// Reuse existing VXLAN interface if it already matches VNI/port/parent/MAC so agent restarts
	// do not interrupt existing pod connections.
	var vlink netlink.Link
	existing, err := netlink.LinkByName(vxlanIface)
	if err == nil {
		if vx, ok := existing.(*netlink.Vxlan); ok &&
			vx.VxlanId == vxlanID &&
			vx.Port == vxlanPort &&
			vx.VtepDevIndex == parentLink.Attrs().Index {
			vlink = existing
		} else {
			_ = netlink.LinkDel(existing)
		}
	}

	if vlink == nil {
		vx := &netlink.Vxlan{
			LinkAttrs: netlink.LinkAttrs{
				Name:         vxlanIface,
				MTU:          podMTU,
				HardwareAddr: wantMAC,
			},
			VxlanId:      vxlanID,
			VtepDevIndex: parentLink.Attrs().Index,
			SrcAddr:      nodeIP,
			Port:         vxlanPort,
			Learning:     false,
			NoAge:        true,
		}
		if err := netlink.LinkAdd(vx); err != nil {
			return nil, fmt.Errorf("LinkAdd vxlan %s: %w", vxlanIface, err)
		}
		vlink, err = netlink.LinkByName(vxlanIface)
		if err != nil {
			return nil, fmt.Errorf("LinkByName %s: %w", vxlanIface, err)
		}
	}

	if vlink.Attrs().HardwareAddr.String() != wantMAC.String() {
		if err := netlink.LinkSetHardwareAddr(vlink, wantMAC); err != nil {
			return nil, fmt.Errorf("LinkSetHardwareAddr %s: %w", vxlanIface, err)
		}
	}

	if vlink.Attrs().MTU != podMTU {
		if err := netlink.LinkSetMTU(vlink, podMTU); err != nil {
			return nil, fmt.Errorf("LinkSetMTU %s: %w", vxlanIface, err)
		}
	}

	// Ensure <podCIDR>.1/32 is assigned to vxlan0 without clobbering on restart.
	wantAddr := &netlink.Addr{
		IPNet: &net.IPNet{
			IP:   vxlanIP,
			Mask: net.CIDRMask(32, 32),
		},
	}
	curAddrs, _ := netlink.AddrList(vlink, netlink.FAMILY_V4)
	hasAddr := false
	for _, a := range curAddrs {
		if a.IP.Equal(vxlanIP) {
			hasAddr = true
		} else {
			_ = netlink.AddrDel(vlink, &a)
		}
	}
	if !hasAddr {
		if err := netlink.AddrAdd(vlink, wantAddr); err != nil {
			return nil, fmt.Errorf("AddrAdd %s on %s: %w", vxlanIP, vxlanIface, err)
		}
	}

	if err := netlink.LinkSetUp(vlink); err != nil {
		return nil, fmt.Errorf("LinkSetUp %s: %w", vxlanIface, err)
	}

	// Refresh link attributes to capture final hardware MAC address.
	vlink, err = netlink.LinkByName(vxlanIface)
	if err != nil {
		return nil, fmt.Errorf("refresh LinkByName %s: %w", vxlanIface, err)
	}
	d.vxlanIndex = vlink.Attrs().Index

	// Configure kernel IPv4 forwarding and loose rp_filter for overlay & asymmetric LB return paths.
	if err := setSysctl("/proc/sys/net/ipv4/ip_forward", "1"); err != nil {
		return nil, fmt.Errorf("enable ip_forward: %w", err)
	}
	_ = setSysctl(filepath.Join("/proc/sys/net/ipv4/conf", vxlanIface, "rp_filter"), "0")
	_ = setSysctl("/proc/sys/net/ipv4/conf/default/rp_filter", "0")
	// Effective rp_filter is max(all, dev); lower strict all.rp_filter=1 to loose=2.
	if cur, err := os.ReadFile("/proc/sys/net/ipv4/conf/all/rp_filter"); err == nil && strings.TrimSpace(string(cur)) == "1" {
		_ = setSysctl("/proc/sys/net/ipv4/conf/all/rp_filter", "2")
	}

	snatBackend, err := ensureSNATAndForward(clusterCIDR, nonMasqCIDRs)
	if err != nil {
		return nil, fmt.Errorf("configure SNAT/forward: %w", err)
	}

	return &LocalDataplaneInfo{
		ParentIfName: parentLink.Attrs().Name,
		ParentMTU:    parentMTU,
		NodeIP:       nodeIP,
		VxlanIfName:  vxlanIface,
		VxlanMAC:     vlink.Attrs().HardwareAddr,
		VxlanIP:      vxlanIP,
		PodMTU:       podMTU,
		SNATBackend:  snatBackend,
	}, nil
}

// ensureSNATAndForward installs atomic, idempotent IPv4 SNAT/MASQUERADE and FORWARD rules
// for pod egress to external/VNet/API-server destinations while preserving pod source IPs for
// pod-to-pod traffic and any configured nonMasqCIDRs.
func ensureSNATAndForward(clusterCIDR string, nonMasqCIDRs []string) (string, error) {
	if _, err := exec.LookPath("nft"); err == nil {
		script := RenderSNATScript(clusterCIDR, nonMasqCIDRs)
		cmd := exec.Command("nft", "-f", "-")
		cmd.Stdin = strings.NewReader(script)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			return "", fmt.Errorf("nft apply failed: %w (%s)", err, strings.TrimSpace(stderr.String()))
		}
		// If iptables FORWARD policy happens to be DROP, also ensure pod CIDR is accepted there.
		ensureIptablesForwardIfDrop(clusterCIDR)
		return "nftables", nil
	}

	// Fallback to iptables when nft is not present.
	if _, err := exec.LookPath("iptables"); err != nil {
		return "", fmt.Errorf("neither nft nor iptables binary found in PATH")
	}
	// Dedicated chain BASEWIRE-POSTROUTING so nonMasqCIDRs updates are atomic & clean.
	_ = exec.Command("iptables", "-t", "nat", "-N", "BASEWIRE-POSTROUTING").Run()
	_ = exec.Command("iptables", "-t", "nat", "-F", "BASEWIRE-POSTROUTING").Run()
	exempt := append([]string{clusterCIDR, "224.0.0.0/4"}, nonMasqCIDRs...)
	for _, c := range exempt {
		if c == "" {
			continue
		}
		if out, err := exec.Command("iptables", "-t", "nat", "-A", "BASEWIRE-POSTROUTING", "-d", c, "-j", "RETURN").CombinedOutput(); err != nil {
			return "", fmt.Errorf("iptables nat RETURN %s failed: %w (%s)", c, err, strings.TrimSpace(string(out)))
		}
	}
	if out, err := exec.Command("iptables", "-t", "nat", "-A", "BASEWIRE-POSTROUTING", "-j", "MASQUERADE").CombinedOutput(); err != nil {
		return "", fmt.Errorf("iptables nat MASQUERADE failed: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	rules := [][]string{
		{"-t", "nat", "-C", "POSTROUTING", "-s", clusterCIDR, "-j", "BASEWIRE-POSTROUTING"},
		{"-t", "filter", "-C", "FORWARD", "-s", clusterCIDR, "-j", "ACCEPT"},
		{"-t", "filter", "-C", "FORWARD", "-d", clusterCIDR, "-j", "ACCEPT"},
	}
	for _, checkArgs := range rules {
		if err := exec.Command("iptables", checkArgs...).Run(); err != nil {
			addArgs := make([]string, len(checkArgs))
			copy(addArgs, checkArgs)
			addArgs[2] = "-A"
			if out, err := exec.Command("iptables", addArgs...).CombinedOutput(); err != nil {
				return "", fmt.Errorf("iptables %v failed: %w (%s)", addArgs, err, strings.TrimSpace(string(out)))
			}
		}
	}
	return "iptables", nil
}

func ensureIptablesForwardIfDrop(clusterCIDR string) {
	if _, err := exec.LookPath("iptables"); err != nil {
		return
	}
	out, err := exec.Command("iptables", "-S", "FORWARD").Output()
	if err != nil {
		return
	}
	if !strings.Contains(string(out), "-P FORWARD DROP") {
		return
	}
	for _, flag := range []string{"-s", "-d"} {
		if exec.Command("iptables", "-C", "FORWARD", flag, clusterCIDR, "-j", "ACCEPT").Run() != nil {
			_ = exec.Command("iptables", "-I", "FORWARD", "1", flag, clusterCIDR, "-j", "ACCEPT").Run()
		}
	}
}

func (d *linuxDataplane) EnsurePeer(peer PeerNode) error {
	if d.vxlanIndex == 0 {
		return fmt.Errorf("vxlan interface not initialized")
	}

	// 1. Permanent VXLAN FDB entry: remote VXLAN MAC -> remote node VNet IP.
	fdb := &netlink.Neigh{
		LinkIndex:    d.vxlanIndex,
		Family:       syscall.AF_BRIDGE,
		State:        netlink.NUD_PERMANENT,
		Flags:        netlink.NTF_SELF,
		IP:           peer.NodeIP.To4(),
		HardwareAddr: peer.VxlanMAC,
	}
	if err := netlink.NeighSet(fdb); err != nil {
		return fmt.Errorf("set FDB for %s (%s -> %s): %w", peer.Name, peer.VxlanMAC, peer.NodeIP, err)
	}

	// 2. Permanent ARP entry: remote VXLAN IP (<peerPodCIDR>.1) -> remote VXLAN MAC.
	arp := &netlink.Neigh{
		LinkIndex:    d.vxlanIndex,
		Family:       netlink.FAMILY_V4,
		State:        netlink.NUD_PERMANENT,
		IP:           peer.VxlanIP.To4(),
		HardwareAddr: peer.VxlanMAC,
	}
	if err := netlink.NeighSet(arp); err != nil {
		return fmt.Errorf("set ARP for %s (%s -> %s): %w", peer.Name, peer.VxlanIP, peer.VxlanMAC, err)
	}

	// 3. On-link route for remote node's /24 via remote VXLAN IP over vxlan0.
	route := &netlink.Route{
		LinkIndex: d.vxlanIndex,
		Dst:       peer.PodCIDR,
		Gw:        peer.VxlanIP.To4(),
		Flags:     int(netlink.FLAG_ONLINK),
	}
	if err := netlink.RouteReplace(route); err != nil {
		return fmt.Errorf("RouteReplace %s via %s: %w", peer.PodCIDR, peer.VxlanIP, err)
	}
	return nil
}

func (d *linuxDataplane) RemovePeer(peer PeerNode) error {
	if d.vxlanIndex == 0 {
		return nil
	}
	_ = netlink.RouteDel(&netlink.Route{
		LinkIndex: d.vxlanIndex,
		Dst:       peer.PodCIDR,
		Gw:        peer.VxlanIP.To4(),
		Flags:     int(netlink.FLAG_ONLINK),
	})
	_ = netlink.NeighDel(&netlink.Neigh{
		LinkIndex:    d.vxlanIndex,
		Family:       netlink.FAMILY_V4,
		IP:           peer.VxlanIP.To4(),
		HardwareAddr: peer.VxlanMAC,
	})
	_ = netlink.NeighDel(&netlink.Neigh{
		LinkIndex:    d.vxlanIndex,
		Family:       syscall.AF_BRIDGE,
		Flags:        netlink.NTF_SELF,
		IP:           peer.NodeIP.To4(),
		HardwareAddr: peer.VxlanMAC,
	})
	return nil
}

// ScanLocalPodState inspects live Linux bw* host veth interfaces and /32 pod routes inside podCIDR.
func (d *linuxDataplane) ScanLocalPodState(podCIDR string) (map[string]bool, map[string]string, error) {
	_, podNet, err := net.ParseCIDR(podCIDR)
	if err != nil {
		return nil, nil, fmt.Errorf("parse podCIDR %s: %w", podCIDR, err)
	}
	vxlanIP, _ := VxlanIPForCIDR(podCIDR)

	links, err := netlink.LinkList()
	if err != nil {
		return nil, nil, fmt.Errorf("LinkList: %w", err)
	}
	liveVeths := make(map[string]bool)
	idxToName := make(map[int]string)
	for _, l := range links {
		name := l.Attrs().Name
		if strings.HasPrefix(name, "bw") {
			liveVeths[name] = true
			idxToName[l.Attrs().Index] = name
		}
	}

	routes, err := netlink.RouteList(nil, netlink.FAMILY_V4)
	if err != nil {
		return nil, nil, fmt.Errorf("RouteList: %w", err)
	}
	livePodRoutes := make(map[string]string)
	for _, r := range routes {
		if r.Dst == nil || r.Dst.IP == nil {
			continue
		}
		ones, bits := r.Dst.Mask.Size()
		if ones != 32 || bits != 32 {
			continue
		}
		ip4 := r.Dst.IP.To4()
		if ip4 == nil || !podNet.Contains(ip4) {
			continue
		}
		if vxlanIP != nil && ip4.Equal(vxlanIP) {
			continue
		}
		if ifName, ok := idxToName[r.LinkIndex]; ok {
			livePodRoutes[ip4.String()] = ifName
		}
	}
	return liveVeths, livePodRoutes, nil
}

// DeleteOrphanPodRoute removes a stale /32 host route for a reclaimed pod IP.
func (d *linuxDataplane) DeleteOrphanPodRoute(podIP net.IP) error {
	ip4 := podIP.To4()
	if ip4 == nil {
		return nil
	}
	err := netlink.RouteDel(&netlink.Route{
		Dst: &net.IPNet{
			IP:   ip4,
			Mask: net.CIDRMask(32, 32),
		},
	})
	if err != nil && err != syscall.ESRCH {
		return err
	}
	return nil
}

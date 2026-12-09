//go:build linux

package cni

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"syscall"

	"github.com/containernetworking/plugins/pkg/ns"
	"github.com/vishvananda/netlink"
)

type linuxNetlinkOps struct{}

func NewDefaultNetlinkOps() NetlinkOps {
	return &linuxNetlinkOps{}
}

func writeSysctl(path, value string) error {
	return os.WriteFile(path, []byte(value), 0o644)
}

func (l *linuxNetlinkOps) SetupVeth(netnsPath, containerIfName, hostIfName string, podIP net.IP, mtu int) (*VethResult, error) {
	if netnsPath == "" {
		return nil, fmt.Errorf("empty netnsPath")
	}
	podNS, err := ns.GetNS(netnsPath)
	if err != nil {
		return nil, fmt.Errorf("open netns %s: %w", netnsPath, err)
	}
	defer podNS.Close()

	// Clean up any stale host veth with the same deterministic name.
	if stale, err := netlink.LinkByName(hostIfName); err == nil {
		_ = netlink.LinkDel(stale)
	}

	var hostMAC, containerMAC net.HardwareAddr

	// Create veth inside the container netns and move the host peer back to the host netns.
	hostNS, err := ns.GetCurrentNS()
	if err != nil {
		return nil, fmt.Errorf("get host netns: %w", err)
	}
	defer hostNS.Close()

	err = podNS.Do(func(_ ns.NetNS) error {
		veth := &netlink.Veth{
			LinkAttrs: netlink.LinkAttrs{
				Name: containerIfName,
				MTU:  mtu,
			},
			PeerName: hostIfName,
		}
		if err := netlink.LinkAdd(veth); err != nil {
			return fmt.Errorf("LinkAdd veth %s/%s: %w", containerIfName, hostIfName, err)
		}

		contLink, err := netlink.LinkByName(containerIfName)
		if err != nil {
			return fmt.Errorf("LinkByName %s: %w", containerIfName, err)
		}
		hostLink, err := netlink.LinkByName(hostIfName)
		if err != nil {
			return fmt.Errorf("LinkByName %s: %w", hostIfName, err)
		}

		if err := netlink.LinkSetMTU(hostLink, mtu); err != nil {
			return fmt.Errorf("set host veth MTU: %w", err)
		}

		containerMAC = contLink.Attrs().HardwareAddr
		hostMAC = hostLink.Attrs().HardwareAddr

		// Move host end into host network namespace.
		if err := netlink.LinkSetNsFd(hostLink, int(hostNS.Fd())); err != nil {
			return fmt.Errorf("move %s to host netns: %w", hostIfName, err)
		}

		// Configure container interface: <podIP>/32 + link-local gateway 169.254.1.1 + permanent ARP.
		addr := &netlink.Addr{
			IPNet: &net.IPNet{
				IP:   podIP.To4(),
				Mask: net.CIDRMask(32, 32),
			},
		}
		if err := netlink.AddrAdd(contLink, addr); err != nil {
			return fmt.Errorf("AddrAdd %s on %s: %w", podIP, containerIfName, err)
		}
		if err := netlink.LinkSetUp(contLink); err != nil {
			return fmt.Errorf("LinkSetUp %s: %w", containerIfName, err)
		}

		// On-link host route to 169.254.1.1/32, then default via 169.254.1.1.
		gwRoute := &netlink.Route{
			LinkIndex: contLink.Attrs().Index,
			Scope:     netlink.SCOPE_LINK,
			Dst: &net.IPNet{
				IP:   LinkLocalGateway,
				Mask: net.CIDRMask(32, 32),
			},
		}
		if err := netlink.RouteAdd(gwRoute); err != nil {
			return fmt.Errorf("add link-local gw route: %w", err)
		}
		defRoute := &netlink.Route{
			LinkIndex: contLink.Attrs().Index,
			Gw:        LinkLocalGateway,
		}
		if err := netlink.RouteAdd(defRoute); err != nil {
			return fmt.Errorf("add default route via %s: %w", LinkLocalGateway, err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	// Host side setup: bring veth UP, enable proxy_arp (answers pod ARP for 169.254.1.1 even if
	// systemd-udevd reassigns the host veth MAC after netns move), and install host /32 route.
	hostLink, err := netlink.LinkByName(hostIfName)
	if err != nil {
		return nil, fmt.Errorf("host LinkByName %s: %w", hostIfName, err)
	}
	if err := netlink.LinkSetMTU(hostLink, mtu); err != nil {
		return nil, fmt.Errorf("host LinkSetMTU %s: %w", hostIfName, err)
	}
	if err := netlink.LinkSetUp(hostLink); err != nil {
		return nil, fmt.Errorf("host LinkSetUp %s: %w", hostIfName, err)
	}
	hostMAC = hostLink.Attrs().HardwareAddr

	// Per-interface sysctls required for L3-routed veth with link-local gateway 169.254.1.1.
	_ = writeSysctl(filepath.Join("/proc/sys/net/ipv4/conf", hostIfName, "rp_filter"), "0")
	_ = writeSysctl(filepath.Join("/proc/sys/net/ipv4/conf", hostIfName, "forwarding"), "1")
	_ = writeSysctl(filepath.Join("/proc/sys/net/ipv4/conf", hostIfName, "proxy_arp"), "1")
	_ = writeSysctl(filepath.Join("/proc/sys/net/ipv4/neigh", hostIfName, "proxy_delay"), "0")

	podRoute := &netlink.Route{
		LinkIndex: hostLink.Attrs().Index,
		Scope:     netlink.SCOPE_LINK,
		Dst: &net.IPNet{
			IP:   podIP.To4(),
			Mask: net.CIDRMask(32, 32),
		},
	}
	if err := netlink.RouteReplace(podRoute); err != nil {
		_ = netlink.LinkDel(hostLink)
		return nil, fmt.Errorf("host RouteReplace %s/32: %w", podIP, err)
	}

	return &VethResult{
		HostIfName:      hostIfName,
		HostMAC:         hostMAC.String(),
		ContainerIfName: containerIfName,
		ContainerMAC:    containerMAC.String(),
		ContainerNetns:  netnsPath,
	}, nil
}

func (l *linuxNetlinkOps) TeardownVeth(netnsPath, containerIfName, hostIfName string, podIP net.IP) error {
	// Remove host /32 route if podIP is known (deleting host veth also cleans routes, but be explicit).
	if podIP != nil {
		_ = netlink.RouteDel(&netlink.Route{
			Scope: netlink.SCOPE_LINK,
			Dst: &net.IPNet{
				IP:   podIP.To4(),
				Mask: net.CIDRMask(32, 32),
			},
		})
	}

	// Deleting host veth deletes both ends of the pair.
	if hostLink, err := netlink.LinkByName(hostIfName); err == nil {
		if err := netlink.LinkDel(hostLink); err != nil && !errors.Is(err, syscall.ENOENT) {
			return fmt.Errorf("LinkDel %s: %w", hostIfName, err)
		}
		return nil
	}

	// Fallback: if netns still exists, remove container interface inside netns.
	if netnsPath != "" {
		if podNS, err := ns.GetNS(netnsPath); err == nil {
			defer podNS.Close()
			_ = podNS.Do(func(_ ns.NetNS) error {
				if contLink, err := netlink.LinkByName(containerIfName); err == nil {
					_ = netlink.LinkDel(contLink)
				}
				return nil
			})
		}
	}
	return nil
}

func (l *linuxNetlinkOps) CheckVeth(netnsPath, containerIfName, hostIfName string, podIP net.IP) error {
	hostLink, err := netlink.LinkByName(hostIfName)
	if err != nil {
		return fmt.Errorf("host veth %s missing: %w", hostIfName, err)
	}

	routes, err := netlink.RouteListFiltered(netlink.FAMILY_V4, &netlink.Route{
		LinkIndex: hostLink.Attrs().Index,
		Dst: &net.IPNet{
			IP:   podIP.To4(),
			Mask: net.CIDRMask(32, 32),
		},
	}, netlink.RT_FILTER_OIF|netlink.RT_FILTER_DST)
	if err != nil || len(routes) == 0 {
		return fmt.Errorf("host /32 route for %s on %s missing", podIP, hostIfName)
	}

	podNS, err := ns.GetNS(netnsPath)
	if err != nil {
		return fmt.Errorf("open netns %s: %w", netnsPath, err)
	}
	defer podNS.Close()

	return podNS.Do(func(_ ns.NetNS) error {
		contLink, err := netlink.LinkByName(containerIfName)
		if err != nil {
			return fmt.Errorf("container iface %s missing: %w", containerIfName, err)
		}
		addrs, err := netlink.AddrList(contLink, netlink.FAMILY_V4)
		if err != nil {
			return fmt.Errorf("AddrList %s: %w", containerIfName, err)
		}
		for _, a := range addrs {
			if a.IP.Equal(podIP) {
				return nil
			}
		}
		return fmt.Errorf("expected IP %s not found on %s", podIP, containerIfName)
	})
}

func (l *linuxNetlinkOps) CheckOverlayLink(ifName string) error {
	if ifName == "" {
		ifName = "vxlan0"
	}
	link, err := netlink.LinkByName(ifName)
	if err != nil {
		return fmt.Errorf("overlay link %s not found: %w", ifName, err)
	}
	if link.Attrs().Flags&net.FlagUp == 0 {
		return fmt.Errorf("overlay link %s is DOWN (flags=%s)", ifName, link.Attrs().Flags)
	}
	return nil
}

func (l *linuxNetlinkOps) HostVethExists(hostIfName string) bool {
	if hostIfName == "" {
		return false
	}
	_, err := netlink.LinkByName(hostIfName)
	return err == nil
}

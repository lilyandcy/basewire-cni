package cni

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/seguler/basewire-cni/pkg/config"
	"github.com/seguler/basewire-cni/pkg/ipam"
	"github.com/containernetworking/cni/pkg/skel"
	"github.com/containernetworking/cni/pkg/types"
	current "github.com/containernetworking/cni/pkg/types/100"
	"github.com/containernetworking/cni/pkg/version"
)

// ErrCodeStatusUnavailable is CNI 1.1.0 well-known error code 50: plugin is not available
// to serve ADD requests (e.g., overlay interface missing/down or local IPAM exhausted).
const ErrCodeStatusUnavailable uint = 50

// SupportedVersionInfo returns the CNI spec versions supported by BaseWire.
func SupportedVersionInfo() version.PluginInfo {
	return version.PluginSupports("0.4.0", "1.0.0", "1.1.0")
}

// LinkLocalGateway is the standard L3-routed veth link-local next-hop inside pods.
var LinkLocalGateway = net.IPv4(169, 254, 1, 1)

// VethResult describes created host and container veth interfaces.
type VethResult struct {
	HostIfName      string
	HostMAC         string
	ContainerIfName string
	ContainerMAC    string
	ContainerNetns  string
}

// NetlinkOps abstracts Linux netlink/netns operations for unit testability.
type NetlinkOps interface {
	SetupVeth(netnsPath, containerIfName, hostIfName string, podIP net.IP, mtu int) (*VethResult, error)
	TeardownVeth(netnsPath, containerIfName, hostIfName string, podIP net.IP) error
	CheckVeth(netnsPath, containerIfName, hostIfName string, podIP net.IP) error
	CheckOverlayLink(ifName string) error
	HostVethExists(hostIfName string) bool
}

// LatencyEvent is written as NDJSON for each CNI operation to verify ADD latency and zero remote calls.
type LatencyEvent struct {
	Timestamp   string  `json:"ts"`
	Command     string  `json:"cmd"`
	ContainerID string  `json:"container_id"`
	PodName     string  `json:"pod_name,omitempty"`
	PodNS       string  `json:"pod_namespace,omitempty"`
	IfName      string  `json:"ifname"`
	HostVeth    string  `json:"host_veth"`
	PodIP       string  `json:"pod_ip,omitempty"`
	MTU         int     `json:"mtu,omitempty"`
	DurationUS  int64   `json:"duration_us"`
	DurationMS  float64 `json:"duration_ms"`
	RemoteCalls int     `json:"remote_calls"`
	Error       string  `json:"error,omitempty"`
}

// Plugin executes CNI ADD, DEL, and CHECK using strictly local IPAM, netlink, and native nftables hostPort.
type Plugin struct {
	Netlink         NetlinkOps
	HostPortApplier HostPortApplier // optional override for testing
}

// NewPlugin returns a Plugin wired to the platform NetlinkOps.
func NewPlugin() *Plugin {
	return &Plugin{Netlink: NewDefaultNetlinkOps()}
}

func (p *Plugin) hostPortManager(dataDir string) *HostPortManager {
	if p.HostPortApplier != nil {
		return NewHostPortManagerWithApplier(dataDir, p.HostPortApplier)
	}
	return NewHostPortManager(dataDir)
}

// HostVethName deterministically derives a <=15-char Linux interface name for (containerID, ifName).
func HostVethName(containerID, ifName string) string {
	sum := sha256.Sum256([]byte(containerID + "|" + ifName))
	return "bw" + hex.EncodeToString(sum[:])[:11]
}

func parseK8sArgs(raw string) (podName, podNS string) {
	for _, part := range strings.Split(raw, ";") {
		kv := strings.SplitN(part, "=", 2)
		if len(kv) != 2 {
			continue
		}
		switch kv[0] {
		case "K8S_POD_NAME":
			podName = kv[1]
		case "K8S_POD_NAMESPACE":
			podNS = kv[1]
		}
	}
	return podName, podNS
}

// recordLatency appends one NDJSON event to logPath with exclusive-lock size-based rotation
// (rotating to logPath+".1" once size would exceed maxBytes). Disabled when logPath == "".
func recordLatency(logPath string, maxBytes int64, ev LatencyEvent) {
	if logPath == "" {
		return
	}
	if maxBytes <= 0 {
		maxBytes = config.DefaultMetricsLogMaxBytes
	}
	if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
		return
	}
	line, err := json.Marshal(ev)
	if err != nil {
		return
	}
	line = append(line, '\n')

	lock, err := ipam.AcquireFileLock(logPath + ".lock")
	if err != nil {
		return
	}
	defer lock.Release()

	if fi, err := os.Stat(logPath); err == nil && fi.Size() > 0 && fi.Size()+int64(len(line)) > maxBytes {
		backup := logPath + ".1"
		_ = os.Remove(backup)
		_ = os.Rename(logPath, backup)
	}

	f, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.Write(line)
}

// CmdAdd handles CNI ADD: allocates a local IPv4 address from the node's /24 and wires the veth + /32 route.
func (p *Plugin) CmdAdd(args *skel.CmdArgs) (*current.Result, error) {
	start := time.Now()
	conf, err := config.ParseNetConf(args.StdinData)
	if err != nil {
		return nil, err
	}

	podName, podNS := parseK8sArgs(args.Args)
	hostVeth := HostVethName(args.ContainerID, args.IfName)

	var podIP net.IP
	var retErr error
	defer func() {
		dur := time.Since(start)
		ev := LatencyEvent{
			Timestamp:   time.Now().UTC().Format(time.RFC3339Nano),
			Command:     "ADD",
			ContainerID: args.ContainerID,
			PodName:     podName,
			PodNS:       podNS,
			IfName:      args.IfName,
			HostVeth:    hostVeth,
			MTU:         conf.MTU,
			DurationUS:  dur.Microseconds(),
			DurationMS:  float64(dur.Microseconds()) / 1000.0,
			RemoteCalls: 0,
		}
		if podIP != nil {
			ev.PodIP = podIP.String()
		}
		if retErr != nil {
			ev.Error = retErr.Error()
		}
		recordLatency(conf.MetricsLog, conf.MetricsLogMaxBytes, ev)
	}()

	store, err := ipam.NewStore(conf.DataDir, conf.PodCIDR)
	if err != nil {
		retErr = err
		return nil, err
	}

	podIP, err = store.AllocateWithMeta(args.ContainerID, args.IfName, hostVeth)
	if err != nil {
		retErr = fmt.Errorf("local IPAM allocate: %w", err)
		return nil, retErr
	}

	veth, err := p.Netlink.SetupVeth(args.Netns, args.IfName, hostVeth, podIP, conf.MTU)
	if err != nil {
		// Roll back IPAM allocation on dataplane failure so IPs are never leaked.
		_, _ = store.Release(args.ContainerID, args.IfName)
		store.RecordOpError("ADD")
		retErr = fmt.Errorf("setup veth: %w", err)
		return nil, retErr
	}

	if conf.RuntimeConfig != nil && len(conf.RuntimeConfig.PortMappings) > 0 {
		hpm := p.hostPortManager(conf.DataDir)
		if err := hpm.Add(args.ContainerID, args.IfName, podIP, conf.RuntimeConfig.PortMappings); err != nil {
			_ = p.Netlink.TeardownVeth(args.Netns, args.IfName, hostVeth, podIP)
			_, _ = store.Release(args.ContainerID, args.IfName)
			store.RecordOpError("ADD")
			retErr = fmt.Errorf("setup hostPort: %w", err)
			return nil, retErr
		}
	}

	result := &current.Result{
		CNIVersion: conf.CNIVersion,
		Interfaces: []*current.Interface{
			{
				Name: veth.HostIfName,
				Mac:  veth.HostMAC,
			},
			{
				Name:    veth.ContainerIfName,
				Mac:     veth.ContainerMAC,
				Sandbox: veth.ContainerNetns,
			},
		},
		IPs: []*current.IPConfig{
			{
				Interface: current.Int(1),
				Address: net.IPNet{
					IP:   podIP,
					Mask: net.CIDRMask(32, 32),
				},
				Gateway: LinkLocalGateway,
			},
		},
		Routes: []*types.Route{
			{
				Dst: net.IPNet{
					IP:   net.IPv4zero,
					Mask: net.CIDRMask(0, 32),
				},
				GW: LinkLocalGateway,
			},
		},
	}
	return result, nil
}

// CmdDel handles CNI DEL idempotently: removes hostPort rules, veth/route, and releases the local IPAM address.
func (p *Plugin) CmdDel(args *skel.CmdArgs) error {
	start := time.Now()
	conf, err := config.ParseNetConf(args.StdinData)
	if err != nil {
		return err
	}

	podName, podNS := parseK8sArgs(args.Args)
	hostVeth := HostVethName(args.ContainerID, args.IfName)

	var freedIP net.IP
	var retErr error
	defer func() {
		dur := time.Since(start)
		ev := LatencyEvent{
			Timestamp:   time.Now().UTC().Format(time.RFC3339Nano),
			Command:     "DEL",
			ContainerID: args.ContainerID,
			PodName:     podName,
			PodNS:       podNS,
			IfName:      args.IfName,
			HostVeth:    hostVeth,
			DurationUS:  dur.Microseconds(),
			DurationMS:  float64(dur.Microseconds()) / 1000.0,
			RemoteCalls: 0,
		}
		if freedIP != nil {
			ev.PodIP = freedIP.String()
		}
		if retErr != nil {
			ev.Error = retErr.Error()
		}
		recordLatency(conf.MetricsLog, conf.MetricsLogMaxBytes, ev)
	}()

	hpm := p.hostPortManager(conf.DataDir)
	_ = hpm.Delete(args.ContainerID, args.IfName)

	store, err := ipam.NewStore(conf.DataDir, conf.PodCIDR)
	if err != nil {
		retErr = err
		return err
	}

	freedIP, err = store.Release(args.ContainerID, args.IfName)
	if err != nil {
		store.RecordOpError("DEL")
		retErr = fmt.Errorf("local IPAM release: %w", err)
		return retErr
	}

	if err := p.Netlink.TeardownVeth(args.Netns, args.IfName, hostVeth, freedIP); err != nil {
		store.RecordOpError("DEL")
		retErr = fmt.Errorf("teardown veth: %w", err)
		return retErr
	}
	return nil
}

// CmdCheck handles CNI CHECK: verifies IPAM allocation, veth presence, IP, and host /32 route.
func (p *Plugin) CmdCheck(args *skel.CmdArgs) error {
	conf, err := config.ParseNetConf(args.StdinData)
	if err != nil {
		return err
	}
	store, err := ipam.NewStore(conf.DataDir, conf.PodCIDR)
	if err != nil {
		return err
	}
	podIP, err := store.Check(args.ContainerID, args.IfName)
	if err != nil {
		return fmt.Errorf("local IPAM check: %w", err)
	}
	hostVeth := HostVethName(args.ContainerID, args.IfName)
	return p.Netlink.CheckVeth(args.Netns, args.IfName, hostVeth, podIP)
}

// CmdStatus handles CNI 1.1.0 STATUS: performs strictly local, sub-millisecond readiness checks
// on the overlay interface (vxlan0 UP) and local IPAM store (readable with >= 1 free IP).
// Returns CNI error code 50 (STATUS_UNAVAILABLE) if the node cannot serve ADD requests.
func (p *Plugin) CmdStatus(args *skel.CmdArgs) error {
	conf, err := config.ParseNetConf(args.StdinData)
	if err != nil {
		return types.NewError(types.ErrInvalidNetworkConfig, "invalid network config", err.Error())
	}

	if err := p.Netlink.CheckOverlayLink(conf.VxlanIface); err != nil {
		return types.NewError(
			ErrCodeStatusUnavailable,
			fmt.Sprintf("overlay interface %s unavailable", conf.VxlanIface),
			err.Error(),
		)
	}

	store, err := ipam.NewStore(conf.DataDir, conf.PodCIDR)
	if err != nil {
		return types.NewError(ErrCodeStatusUnavailable, "local IPAM store unavailable", err.Error())
	}
	allocated, capacity, free, err := store.Status()
	if err != nil {
		return types.NewError(ErrCodeStatusUnavailable, "local IPAM store unreadable", err.Error())
	}
	if free <= 0 {
		return types.NewError(
			ErrCodeStatusUnavailable,
			"local IPAM pool exhausted",
			fmt.Sprintf("podCIDR %s has 0 free IPs (%d/%d allocated)", conf.PodCIDR, allocated, capacity),
		)
	}
	return nil
}

// CmdGC handles CNI 1.1.0 GC: deterministically releases any local IPAM allocations,
// dangling host bw* veths, /32 routes, and hostPort nftables entries not present in
// cni.dev/valid-attachments. Idempotent and concurrency-safe under flock.
func (p *Plugin) CmdGC(args *skel.CmdArgs) error {
	start := time.Now()
	conf, err := config.ParseNetConf(args.StdinData)
	if err != nil {
		return types.NewError(types.ErrInvalidNetworkConfig, "invalid network config", err.Error())
	}

	valid := make(map[string]bool, len(conf.ValidAttachments))
	for _, att := range conf.ValidAttachments {
		if att.ContainerID == "" || att.IfName == "" {
			continue
		}
		valid[att.ContainerID+"|"+att.IfName] = true
	}

	store, err := ipam.NewStore(conf.DataDir, conf.PodCIDR)
	if err != nil {
		return err
	}

	released, err := store.GC(valid, p.Netlink.HostVethExists)
	if err != nil {
		return fmt.Errorf("local IPAM GC: %w", err)
	}

	for _, rel := range released {
		hostVeth := rel.HostVeth
		if hostVeth == "" && rel.ContainerID != "" && rel.IfName != "" {
			hostVeth = HostVethName(rel.ContainerID, rel.IfName)
		}
		_ = p.Netlink.TeardownVeth("", rel.IfName, hostVeth, rel.IP)
	}

	hpm := p.hostPortManager(conf.DataDir)
	hpRemoved, err := hpm.GC(valid)
	if err != nil {
		return fmt.Errorf("hostPort GC: %w", err)
	}

	if len(released) > 0 || hpRemoved > 0 {
		dur := time.Since(start)
		recordLatency(conf.MetricsLog, conf.MetricsLogMaxBytes, LatencyEvent{
			Timestamp:   time.Now().UTC().Format(time.RFC3339Nano),
			Command:     "GC",
			ContainerID: fmt.Sprintf("reclaimed=%d,hostports=%d", len(released), hpRemoved),
			DurationUS:  dur.Microseconds(),
			DurationMS:  float64(dur.Microseconds()) / 1000.0,
			RemoteCalls: 0,
		})
	}
	return nil
}

// CNIFuncs returns the skel.CNIFuncs callback table for ADD, DEL, CHECK, GC, and STATUS.
func (p *Plugin) CNIFuncs() skel.CNIFuncs {
	return skel.CNIFuncs{
		Add: func(args *skel.CmdArgs) error {
			res, err := p.CmdAdd(args)
			if err != nil {
				return err
			}
			return types.PrintResult(res, res.CNIVersion)
		},
		Del:    p.CmdDel,
		Check:  p.CmdCheck,
		GC:     p.CmdGC,
		Status: p.CmdStatus,
	}
}

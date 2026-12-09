package cni

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/seguler/basewire-cni/pkg/config"
	"github.com/seguler/basewire-cni/pkg/ipam"
)

// HostPortEntry persists active hostPort mappings for one container interface.
type HostPortEntry struct {
	ContainerID string               `json:"containerId"`
	IfName      string               `json:"ifName"`
	PodIP       string               `json:"podIP"`
	Mappings    []config.PortMapping `json:"mappings"`
}

type hostPortState struct {
	Entries map[string]HostPortEntry `json:"entries"`
}

// HostPortApplier applies a rendered nftables ruleset for table ip basewire_hostport.
type HostPortApplier interface {
	ApplyHostPortRuleset(ruleset string, enableRouteLocalnet bool) error
}

// HostPortManager manages native nftables DNAT + hairpin NAT for CNI portMappings.
type HostPortManager struct {
	dataDir   string
	statePath string
	lockPath  string
	applier   HostPortApplier
}

// NewHostPortManager returns a HostPortManager backed by dataDir using the platform nft applier.
func NewHostPortManager(dataDir string) *HostPortManager {
	return NewHostPortManagerWithApplier(dataDir, newDefaultHostPortApplier())
}

// NewHostPortManagerWithApplier creates a HostPortManager with a custom applier (used in unit tests).
func NewHostPortManagerWithApplier(dataDir string, applier HostPortApplier) *HostPortManager {
	return &HostPortManager{
		dataDir:   dataDir,
		statePath: filepath.Join(dataDir, "hostports.json"),
		lockPath:  filepath.Join(dataDir, "hostports.lock"),
		applier:   applier,
	}
}

func hostPortKey(containerID, ifName string) string {
	return containerID + "|" + ifName
}

func normalizePortMappings(raw []config.PortMapping) ([]config.PortMapping, error) {
	var out []config.PortMapping
	for _, pm := range raw {
		if pm.HostPort <= 0 || pm.ContainerPort <= 0 {
			continue
		}
		if pm.HostPort > 65535 || pm.ContainerPort > 65535 {
			return nil, fmt.Errorf("port mapping out of range: hostPort=%d containerPort=%d", pm.HostPort, pm.ContainerPort)
		}
		proto := strings.ToLower(strings.TrimSpace(pm.Protocol))
		if proto == "" {
			proto = "tcp"
		}
		if proto != "tcp" && proto != "udp" && proto != "sctp" {
			return nil, fmt.Errorf("unsupported hostPort protocol %q", pm.Protocol)
		}
		hostIP := strings.TrimSpace(pm.HostIP)
		if hostIP == "0.0.0.0" {
			hostIP = ""
		}
		if hostIP != "" {
			ip := net.ParseIP(hostIP)
			if ip == nil || ip.To4() == nil {
				// Ignore IPv6 hostIP on IPv4-only dataplane rather than failing unrelated IPv4 mappings.
				continue
			}
			hostIP = ip.To4().String()
		}
		out = append(out, config.PortMapping{
			HostPort:      pm.HostPort,
			ContainerPort: pm.ContainerPort,
			Protocol:      proto,
			HostIP:        hostIP,
		})
	}
	return out, nil
}

// Add registers portMappings for (containerID, ifName, podIP) and atomically updates nftables.
// Zero work (and zero nft calls) is done if mappings is empty.
func (m *HostPortManager) Add(containerID, ifName string, podIP net.IP, mappings []config.PortMapping) error {
	clean, err := normalizePortMappings(mappings)
	if err != nil {
		return err
	}
	if len(clean) == 0 {
		return nil
	}

	lock, err := ipam.AcquireFileLock(m.lockPath)
	if err != nil {
		return err
	}
	defer lock.Release()

	st, err := m.loadState()
	if err != nil {
		return err
	}

	key := hostPortKey(containerID, ifName)
	st.Entries[key] = HostPortEntry{
		ContainerID: containerID,
		IfName:      ifName,
		PodIP:       podIP.To4().String(),
		Mappings:    clean,
	}

	ruleset, needLocalnet := RenderHostPortRuleset(st.Entries)
	if err := m.applier.ApplyHostPortRuleset(ruleset, needLocalnet); err != nil {
		return err
	}
	return m.saveState(st)
}

// Delete removes any portMappings owned by (containerID, ifName).
// Zero nft calls are made if the container had no hostPort mappings.
func (m *HostPortManager) Delete(containerID, ifName string) error {
	// Fast path: if state file doesn't exist, no hostPorts are configured on this node.
	if _, err := os.Stat(m.statePath); os.IsNotExist(err) {
		return nil
	}

	lock, err := ipam.AcquireFileLock(m.lockPath)
	if err != nil {
		return err
	}
	defer lock.Release()

	st, err := m.loadState()
	if err != nil {
		return err
	}

	key := hostPortKey(containerID, ifName)
	if _, exists := st.Entries[key]; !exists {
		return nil
	}
	delete(st.Entries, key)

	ruleset, needLocalnet := RenderHostPortRuleset(st.Entries)
	if err := m.applier.ApplyHostPortRuleset(ruleset, needLocalnet); err != nil {
		return err
	}
	return m.saveState(st)
}

// PruneOrphans removes hostPort entries whose PodIP is no longer in activePodIPs and
// re-applies nftables if any stale entry was removed (or on startup if entries exist).
func (m *HostPortManager) PruneOrphans(activePodIPs map[string]bool, forceApply bool) (removed int, err error) {
	if _, statErr := os.Stat(m.statePath); os.IsNotExist(statErr) {
		if forceApply {
			ruleset, _ := RenderHostPortRuleset(nil)
			return 0, m.applier.ApplyHostPortRuleset(ruleset, false)
		}
		return 0, nil
	}

	lock, err := ipam.AcquireFileLock(m.lockPath)
	if err != nil {
		return 0, err
	}
	defer lock.Release()

	st, err := m.loadState()
	if err != nil {
		return 0, err
	}

	for key, entry := range st.Entries {
		if !activePodIPs[entry.PodIP] {
			delete(st.Entries, key)
			removed++
		}
	}

	if removed > 0 || forceApply {
		ruleset, needLocalnet := RenderHostPortRuleset(st.Entries)
		if err := m.applier.ApplyHostPortRuleset(ruleset, needLocalnet); err != nil {
			return removed, err
		}
		if removed > 0 {
			if err := m.saveState(st); err != nil {
				return removed, err
			}
		}
	}
	return removed, nil
}

// GC removes all hostPort entries whose "containerID|ifName" attachment is absent from
// validAttachments (per CNI 1.1.0 GC). Zero nft calls are issued if nothing is stale.
func (m *HostPortManager) GC(validAttachments map[string]bool) (removed int, err error) {
	if _, statErr := os.Stat(m.statePath); os.IsNotExist(statErr) {
		return 0, nil
	}

	lock, err := ipam.AcquireFileLock(m.lockPath)
	if err != nil {
		return 0, err
	}
	defer lock.Release()

	st, err := m.loadState()
	if err != nil {
		return 0, err
	}

	for key := range st.Entries {
		if !validAttachments[key] {
			delete(st.Entries, key)
			removed++
		}
	}
	if removed == 0 {
		return 0, nil
	}

	ruleset, needLocalnet := RenderHostPortRuleset(st.Entries)
	if err := m.applier.ApplyHostPortRuleset(ruleset, needLocalnet); err != nil {
		return removed, err
	}
	if err := m.saveState(st); err != nil {
		return removed, err
	}
	return removed, nil
}

// RenderHostPortRuleset generates a deterministic atomic nftables script for table ip basewire_hostport.
func RenderHostPortRuleset(entries map[string]HostPortEntry) (string, bool) {
	if len(entries) == 0 {
		return "table ip basewire_hostport\ndelete table ip basewire_hostport\n", false
	}

	keys := make([]string, 0, len(entries))
	for k := range entries {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var dnatRules []string
	podIPSet := make(map[string]bool)
	needLocalnet := false

	for _, k := range keys {
		e := entries[k]
		if e.PodIP == "" {
			continue
		}
		for _, pm := range e.Mappings {
			podIPSet[e.PodIP] = true
			matchAddr := "fib daddr type local"
			if pm.HostIP != "" {
				matchAddr = fmt.Sprintf("ip daddr %s", pm.HostIP)
				if strings.HasPrefix(pm.HostIP, "127.") {
					needLocalnet = true
				}
			} else {
				needLocalnet = true
			}
			rule := fmt.Sprintf("\t\t%s %s dport %d dnat to %s:%d",
				matchAddr, pm.Protocol, pm.HostPort, e.PodIP, pm.ContainerPort)
			dnatRules = append(dnatRules, rule)
		}
	}

	if len(dnatRules) == 0 {
		return "table ip basewire_hostport\ndelete table ip basewire_hostport\n", false
	}

	podIPs := make([]string, 0, len(podIPSet))
	for ip := range podIPSet {
		podIPs = append(podIPs, ip)
	}
	sort.Strings(podIPs)

	var sb strings.Builder
	sb.WriteString("table ip basewire_hostport\n")
	sb.WriteString("delete table ip basewire_hostport\n")
	sb.WriteString("table ip basewire_hostport {\n")
	sb.WriteString("\tchain prerouting {\n")
	sb.WriteString("\t\ttype nat hook prerouting priority dstnat - 5; policy accept;\n")
	for _, r := range dnatRules {
		sb.WriteString(r)
		sb.WriteByte('\n')
	}
	sb.WriteString("\t}\n")
	sb.WriteString("\tchain output {\n")
	sb.WriteString("\t\ttype nat hook output priority dstnat - 5; policy accept;\n")
	for _, r := range dnatRules {
		sb.WriteString(r)
		sb.WriteByte('\n')
	}
	sb.WriteString("\t}\n")
	sb.WriteString("\tchain postrouting {\n")
	sb.WriteString("\t\ttype nat hook postrouting priority srcnat + 5; policy accept;\n")
	for _, ip := range podIPs {
		// Hairpin NAT (pod connecting to its own hostPort) + localhost-to-hostPort NAT.
		sb.WriteString(fmt.Sprintf("\t\tip saddr %s ip daddr %s masquerade\n", ip, ip))
		sb.WriteString(fmt.Sprintf("\t\tip saddr 127.0.0.0/8 ip daddr %s masquerade\n", ip))
	}
	sb.WriteString("\t}\n")
	sb.WriteString("}\n")
	return sb.String(), needLocalnet
}

func (m *HostPortManager) loadState() (*hostPortState, error) {
	raw, err := os.ReadFile(m.statePath)
	if err != nil {
		if os.IsNotExist(err) {
			return &hostPortState{Entries: map[string]HostPortEntry{}}, nil
		}
		return nil, fmt.Errorf("read hostport state: %w", err)
	}
	var st hostPortState
	if err := json.Unmarshal(raw, &st); err != nil {
		return nil, fmt.Errorf("unmarshal hostport state: %w", err)
	}
	if st.Entries == nil {
		st.Entries = map[string]HostPortEntry{}
	}
	return &st, nil
}

func (m *HostPortManager) saveState(st *hostPortState) error {
	if err := os.MkdirAll(m.dataDir, 0o755); err != nil {
		return err
	}
	data, err := json.Marshal(st)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(m.dataDir, ".hostports-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, m.statePath); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}

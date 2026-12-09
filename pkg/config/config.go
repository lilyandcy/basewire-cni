package config

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"

	"github.com/containernetworking/cni/pkg/types"
)

const (
	DefaultCNIVersion         = "1.1.0"
	DefaultPluginType         = "basewire"
	DefaultNetworkName        = "basewire"
	DefaultDataDir            = "/var/lib/basewire"
	DefaultMetricsLog         = "/var/log/basewire-cni.log"
	DefaultMetricsLogMaxBytes = int64(10 * 1024 * 1024) // 10 MiB
	DefaultConflistPath       = "/etc/cni/net.d/10-basewire.conflist"
	DefaultVxlanIface         = "vxlan0"
	DefaultMTU                = 1450
)

// DefaultCNIVersions lists the CNI spec versions advertised in 10-basewire.conflist
// for CNI 1.1.0 multi-version compatibility.
var DefaultCNIVersions = []string{"0.4.0", "1.0.0", "1.1.0"}

// PortMapping mirrors the standard Kubernetes/CRI CNI portMappings runtimeConfig entry.
type PortMapping struct {
	HostPort      int    `json:"hostPort"`
	ContainerPort int    `json:"containerPort"`
	Protocol      string `json:"protocol"`
	HostIP        string `json:"hostIP,omitempty"`
}

// RuntimeConfig carries dynamic per-pod CNI runtime capabilities injected by containerd.
type RuntimeConfig struct {
	PortMappings []PortMapping `json:"portMappings,omitempty"`
}

// NetConf represents the CNI plugin configuration passed via stdin from containerd.
type NetConf struct {
	CNIVersion         string               `json:"cniVersion"`
	Name               string               `json:"name"`
	Type               string               `json:"type"`
	PodCIDR            string               `json:"podCIDR"`
	ClusterCIDR        string               `json:"clusterCIDR,omitempty"`
	VxlanIface         string               `json:"vxlanIface,omitempty"`
	MTU                int                  `json:"mtu,omitempty"`
	DataDir            string               `json:"dataDir,omitempty"`
	MetricsLog         string               `json:"metricsLog"`
	MetricsLogMaxBytes int64                `json:"metricsLogMaxBytes,omitempty"`
	Capabilities       map[string]bool      `json:"capabilities,omitempty"`
	RuntimeConfig      *RuntimeConfig       `json:"runtimeConfig,omitempty"`
	ValidAttachments   []types.GCAttachment `json:"cni.dev/valid-attachments,omitempty"`
}

// Conflist represents a CNI conflist file written to /etc/cni/net.d/.
type Conflist struct {
	CNIVersion  string        `json:"cniVersion"`
	CNIVersions []string      `json:"cniVersions,omitempty"`
	Name        string        `json:"name"`
	Plugins     []interface{} `json:"plugins"`
}

// NodeCIDRBinding represents an optional static/provision-time CIDR binding file
// written during VHD boot / cloud-init (e.g. /etc/basewire/node-cidr.json).
type NodeCIDRBinding struct {
	ClusterCIDR string `json:"clusterCIDR"`
	PodCIDR     string `json:"podCIDR"`
	NodeName    string `json:"nodeName,omitempty"`
}

// ParseNetConf parses and validates the CNI plugin configuration JSON.
func ParseNetConf(data []byte) (*NetConf, error) {
	var rawFields map[string]json.RawMessage
	if err := json.Unmarshal(data, &rawFields); err != nil {
		return nil, fmt.Errorf("failed to parse netconf: %w", err)
	}
	var conf NetConf
	if err := json.Unmarshal(data, &conf); err != nil {
		return nil, fmt.Errorf("failed to parse netconf: %w", err)
	}
	if conf.CNIVersion == "" {
		conf.CNIVersion = DefaultCNIVersion
	}
	if conf.PodCIDR == "" {
		return nil, fmt.Errorf("netconf missing required field podCIDR")
	}
	ip, ipNet, err := net.ParseCIDR(conf.PodCIDR)
	if err != nil {
		return nil, fmt.Errorf("invalid podCIDR %q: %w", conf.PodCIDR, err)
	}
	if ip.To4() == nil {
		return nil, fmt.Errorf("podCIDR %q must be IPv4", conf.PodCIDR)
	}
	ones, bits := ipNet.Mask.Size()
	if bits != 32 || ones < 16 || ones > 30 {
		return nil, fmt.Errorf("podCIDR %q prefix length /%d out of supported range [16..30]", conf.PodCIDR, ones)
	}
	if conf.MTU <= 0 {
		conf.MTU = DefaultMTU
	}
	if conf.VxlanIface == "" {
		conf.VxlanIface = DefaultVxlanIface
	}
	if conf.DataDir == "" {
		conf.DataDir = DefaultDataDir
	}
	// Preserve explicit `"metricsLog": ""` as disabled; only apply default if omitted.
	if _, hasMetricsLog := rawFields["metricsLog"]; !hasMetricsLog {
		conf.MetricsLog = DefaultMetricsLog
	}
	if conf.MetricsLogMaxBytes <= 0 {
		conf.MetricsLogMaxBytes = DefaultMetricsLogMaxBytes
	}
	return &conf, nil
}

// LoadNodeCIDRBinding reads a static provision-time CIDR binding file.
func LoadNodeCIDRBinding(path string) (*NodeCIDRBinding, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var b NodeCIDRBinding
	if err := json.Unmarshal(raw, &b); err != nil {
		return nil, fmt.Errorf("failed to parse node CIDR binding %s: %w", path, err)
	}
	if b.PodCIDR == "" {
		return nil, fmt.Errorf("node CIDR binding %s missing podCIDR", path)
	}
	if _, _, err := net.ParseCIDR(b.PodCIDR); err != nil {
		return nil, fmt.Errorf("invalid podCIDR %q in %s: %w", b.PodCIDR, path, err)
	}
	if b.ClusterCIDR != "" {
		if _, _, err := net.ParseCIDR(b.ClusterCIDR); err != nil {
			return nil, fmt.Errorf("invalid clusterCIDR %q in %s: %w", b.ClusterCIDR, path, err)
		}
	}
	return &b, nil
}

// WriteConflistAtomically renders and atomically writes the CNI conflist to disk.
// Native nftables portMappings capability is advertised directly on basewire so no
// external portmap CNI binary is required.
func WriteConflistAtomically(path string, conf NetConf) error {
	if conf.CNIVersion == "" {
		conf.CNIVersion = DefaultCNIVersion
	}
	if conf.Name == "" {
		conf.Name = DefaultNetworkName
	}
	if conf.Type == "" {
		conf.Type = DefaultPluginType
	}
	if conf.MTU <= 0 {
		conf.MTU = DefaultMTU
	}
	if conf.VxlanIface == "" {
		conf.VxlanIface = DefaultVxlanIface
	}
	if conf.DataDir == "" {
		conf.DataDir = DefaultDataDir
	}
	if conf.MetricsLogMaxBytes <= 0 {
		conf.MetricsLogMaxBytes = DefaultMetricsLogMaxBytes
	}
	if conf.Capabilities == nil {
		conf.Capabilities = map[string]bool{
			"portMappings": true,
		}
	}

	cl := Conflist{
		CNIVersion:  conf.CNIVersion,
		CNIVersions: append([]string(nil), DefaultCNIVersions...),
		Name:        conf.Name,
		Plugins: []interface{}{
			conf,
		},
	}

	data, err := json.MarshalIndent(cl, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal conflist: %w", err)
	}
	data = append(data, '\n')

	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("mkdir %s: %w", dir, err)
	}

	tmp, err := os.CreateTemp(dir, ".basewire-conflist-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp conflist: %w", err)
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return fmt.Errorf("write temp conflist: %w", err)
	}
	if err := tmp.Chmod(0o644); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return fmt.Errorf("chmod temp conflist: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return fmt.Errorf("sync temp conflist: %w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("close temp conflist: %w", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("rename conflist to %s: %w", path, err)
	}
	return nil
}

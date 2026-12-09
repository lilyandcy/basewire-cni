package agent

import (
	"context"
	"fmt"
	"net"
	"os"
	"sort"
	"strings"

	"github.com/seguler/basewire-cni/pkg/k8s"
)

const (
	DefaultClusterCIDR          = "10.244.0.0/16"
	DefaultClusterCIDRFile      = "/etc/basewire/cluster-cidr"
	DefaultNonMasqCIDRsFile     = "/etc/basewire/non-masq-cidrs"
	DefaultConfigMapName        = "basewire-config"
	DefaultIPAMConfigMapName    = "basewire-ipam-state"
	DefaultNodeCIDRMaskSize     = 24
)

// ConfigMapReader is the minimal interface needed for ClusterCIDR auto-discovery.
type ConfigMapReader interface {
	GetConfigMap(ctx context.Context, namespace, name string) (*k8s.ConfigMap, error)
}

// DiscoverClusterCIDR resolves the cluster pod CIDR in priority order:
//  1. Explicit --cluster-cidr flag (when not "" or "auto")
//  2. BASEWIRE_CLUSTER_CIDR environment variable
//  3. Local file (default /etc/basewire/cluster-cidr)
//  4. kube-system/basewire-config ConfigMap (clusterCIDR / cluster-cidr)
//  5. kube-system/kube-proxy ConfigMap (clusterCIDR in config.conf or data)
//  6. Running local kube-proxy process /proc/*/cmdline (--cluster-cidr)
//  7. Default fallback (10.244.0.0/16)
func DiscoverClusterCIDR(ctx context.Context, cmReader ConfigMapReader, flagVal, filePath, configMapName string) (cidr, source string, err error) {
	v := strings.TrimSpace(flagVal)
	if v != "" && !strings.EqualFold(v, "auto") {
		norm, err := normalizeIPv4CIDR(v)
		if err != nil {
			return "", "", fmt.Errorf("invalid --cluster-cidr %q: %w", flagVal, err)
		}
		return norm, "flag", nil
	}

	if envVal := strings.TrimSpace(os.Getenv("BASEWIRE_CLUSTER_CIDR")); envVal != "" && !strings.EqualFold(envVal, "auto") {
		if norm, err := normalizeIPv4CIDR(envVal); err == nil {
			return norm, "env", nil
		}
	}

	if filePath != "" {
		if raw, err := os.ReadFile(filePath); err == nil {
			for _, line := range strings.Split(string(raw), "\n") {
				line = strings.TrimSpace(strings.SplitN(line, "#", 2)[0])
				if line == "" {
					continue
				}
				if norm, err := normalizeIPv4CIDR(line); err == nil {
					return norm, "file:" + filePath, nil
				}
			}
		}
	}

	if cmReader != nil {
		if configMapName == "" {
			configMapName = DefaultConfigMapName
		}
		if cm, err := cmReader.GetConfigMap(ctx, LeaseNamespace, configMapName); err == nil && cm != nil {
			for _, key := range []string{"clusterCIDR", "cluster-cidr", "podCIDR"} {
				if val := strings.TrimSpace(cm.Data[key]); val != "" {
					if norm, err := normalizeIPv4CIDR(val); err == nil {
						return norm, "configmap:" + configMapName, nil
					}
				}
			}
		}

		if cm, err := cmReader.GetConfigMap(ctx, LeaseNamespace, "kube-proxy"); err == nil && cm != nil {
			if found := extractClusterCIDRFromKubeProxyCM(cm.Data); found != "" {
				return found, "configmap:kube-proxy", nil
			}
		}
	}

	if procCIDR := discoverClusterCIDRFromProc(); procCIDR != "" {
		if norm, err := normalizeIPv4CIDR(procCIDR); err == nil {
			return norm, "proc:kube-proxy", nil
		}
	}

	return DefaultClusterCIDR, "default", nil
}

func extractClusterCIDRFromKubeProxyCM(data map[string]string) string {
	for _, key := range []string{"clusterCIDR", "cluster-cidr"} {
		if norm, err := normalizeIPv4CIDR(strings.TrimSpace(data[key])); err == nil {
			return norm
		}
	}
	for _, key := range []string{"config.conf", "kube-proxy.conf"} {
		body := data[key]
		if body == "" {
			continue
		}
		for _, line := range strings.Split(body, "\n") {
			trimmed := strings.TrimSpace(line)
			if strings.HasPrefix(trimmed, "#") {
				continue
			}
			if idx := strings.Index(trimmed, "clusterCIDR:"); idx >= 0 {
				val := strings.TrimSpace(trimmed[idx+len("clusterCIDR:"):])
				val = strings.Trim(val, `"' `)
				// Support dual-stack comma-separated clusterCIDR in kube-proxy config (pick IPv4).
				for _, part := range strings.Split(val, ",") {
					if norm, err := normalizeIPv4CIDR(strings.TrimSpace(part)); err == nil {
						return norm
					}
				}
			}
		}
	}
	return ""
}

// ParseClusterCIDRFromCmdline parses --cluster-cidr=<val> or --cluster-cidr <val> from argv tokens.
func ParseClusterCIDRFromCmdline(args []string) string {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		var val string
		if strings.HasPrefix(arg, "--cluster-cidr=") {
			val = strings.TrimPrefix(arg, "--cluster-cidr=")
		} else if arg == "--cluster-cidr" && i+1 < len(args) {
			val = args[i+1]
		}
		if val == "" {
			continue
		}
		for _, part := range strings.Split(val, ",") {
			if norm, err := normalizeIPv4CIDR(strings.TrimSpace(part)); err == nil {
				return norm
			}
		}
	}
	return ""
}

// LoadNonMasqueradeCIDRs parses comma-separated CIDRs from flagVal and optional newline/comma-separated filePath.
func LoadNonMasqueradeCIDRs(flagVal, filePath string) ([]string, error) {
	seen := make(map[string]bool)
	var out []string

	addToken := func(tok string) error {
		tok = strings.TrimSpace(tok)
		if tok == "" {
			return nil
		}
		norm, err := normalizeIPv4CIDR(tok)
		if err != nil {
			return fmt.Errorf("invalid non-masquerade CIDR %q: %w", tok, err)
		}
		if !seen[norm] {
			seen[norm] = true
			out = append(out, norm)
		}
		return nil
	}

	if flagVal != "" {
		for _, part := range strings.Split(flagVal, ",") {
			if err := addToken(part); err != nil {
				return nil, err
			}
		}
	}

	if filePath != "" {
		raw, err := os.ReadFile(filePath)
		if err != nil {
			if !os.IsNotExist(err) {
				return nil, fmt.Errorf("read non-masquerade CIDRs file %s: %w", filePath, err)
			}
		} else {
			for _, line := range strings.Split(string(raw), "\n") {
				line = strings.TrimSpace(strings.SplitN(line, "#", 2)[0])
				if line == "" {
					continue
				}
				for _, part := range strings.Split(line, ",") {
					if err := addToken(part); err != nil {
						return nil, err
					}
				}
			}
		}
	}

	sort.Strings(out)
	return out, nil
}

func normalizeIPv4CIDR(raw string) (string, error) {
	if raw == "" {
		return "", fmt.Errorf("empty CIDR")
	}
	_, ipNet, err := net.ParseCIDR(raw)
	if err != nil {
		return "", err
	}
	if ipNet.IP.To4() == nil {
		return "", fmt.Errorf("not an IPv4 CIDR: %s", raw)
	}
	return ipNet.String(), nil
}

// RenderSNATScript generates a deterministic atomic nftables script for table ip basewire
// with SNAT masquerade exemptions for clusterCIDR, multicast (224.0.0.0/4), and any nonMasqCIDRs.
func RenderSNATScript(clusterCIDR string, nonMasqCIDRs []string) string {
	var sb strings.Builder
	sb.WriteString("table ip basewire\n")
	sb.WriteString("delete table ip basewire\n")
	sb.WriteString("table ip basewire {\n")
	sb.WriteString("\tchain forward {\n")
	sb.WriteString("\t\ttype filter hook forward priority filter - 10; policy accept;\n")
	sb.WriteString(fmt.Sprintf("\t\tip saddr %s accept\n", clusterCIDR))
	sb.WriteString(fmt.Sprintf("\t\tip daddr %s accept\n", clusterCIDR))
	sb.WriteString("\t}\n")
	sb.WriteString("\tchain postrouting {\n")
	sb.WriteString("\t\ttype nat hook postrouting priority srcnat + 10; policy accept;\n")
	sb.WriteString(fmt.Sprintf("\t\tip saddr != %s return\n", clusterCIDR))
	sb.WriteString(fmt.Sprintf("\t\tip daddr %s return\n", clusterCIDR))
	sb.WriteString("\t\tip daddr 224.0.0.0/4 return\n")
	for _, c := range nonMasqCIDRs {
		if c == "" || c == clusterCIDR || c == "224.0.0.0/4" {
			continue
		}
		sb.WriteString(fmt.Sprintf("\t\tip daddr %s return\n", c))
	}
	sb.WriteString("\t\tmasquerade\n")
	sb.WriteString("\t}\n")
	sb.WriteString("}\n")
	return sb.String()
}

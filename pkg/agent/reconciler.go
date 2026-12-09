package agent

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/fnv"
	"math/rand"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/seguler/basewire-cni/pkg/config"
	"github.com/seguler/basewire-cni/pkg/k8s"
)

const (
	AnnotationPodCIDR  = "basewire.io/pod-cidr"
	AnnotationVxlanMAC = "basewire.io/vxlan-mac"
	AnnotationVxlanIP  = "basewire.io/vxlan-ip"
	AnnotationNodeIP   = "basewire.io/node-ip"

	LeaseNamespace      = "kube-system"
	LeaseNamePrefix     = "basewire-cidr-"
	NodeLeaseNamePrefix = "basewire-node-"
)

// PeerNode represents the overlay dataplane attributes of a remote cluster node.
type PeerNode struct {
	Name     string
	NodeIP   net.IP
	PodCIDR  *net.IPNet
	VxlanIP  net.IP
	VxlanMAC net.HardwareAddr
}

func (p PeerNode) Equal(other PeerNode) bool {
	return p.Name == other.Name &&
		p.NodeIP.Equal(other.NodeIP) &&
		p.PodCIDR.String() == other.PodCIDR.String() &&
		p.VxlanIP.Equal(other.VxlanIP) &&
		p.VxlanMAC.String() == other.VxlanMAC.String()
}

// LocalDataplaneInfo describes the initialized local VXLAN VTEP.
type LocalDataplaneInfo struct {
	ParentIfName string
	ParentMTU    int
	NodeIP       net.IP
	VxlanIfName  string
	VxlanMAC     net.HardwareAddr
	VxlanIP      net.IP
	PodMTU       int
	SNATBackend  string
}

// Dataplane abstracts Linux VXLAN, route/FDB/neigh, SNAT, and local pod route inspection for unit testability.
type Dataplane interface {
	EnsureOverlay(podCIDR, clusterCIDR string, nonMasqCIDRs []string, vxlanIface string, vxlanID, vxlanPort int) (*LocalDataplaneInfo, error)
	EnsurePeer(peer PeerNode) error
	RemovePeer(peer PeerNode) error
	ScanLocalPodState(podCIDR string) (liveVeths map[string]bool, livePodRoutes map[string]string, err error)
	DeleteOrphanPodRoute(podIP net.IP) error
}

// K8sStore abstracts the minimal Kubernetes API operations used by the agent.
type K8sStore interface {
	GetNode(ctx context.Context, name string) (*k8s.Node, error)
	ListNodes(ctx context.Context) (*k8s.NodeList, error)
	PatchNodeAnnotations(ctx context.Context, name string, annotations map[string]string) error
	ListLeases(ctx context.Context, namespace string) (*k8s.LeaseList, error)
	CreateLease(ctx context.Context, namespace string, lease *k8s.Lease) (*k8s.Lease, error)
	PatchLeaseAnnotations(ctx context.Context, namespace, name, holderIdentity string, annotations map[string]string) error
	GetConfigMap(ctx context.Context, namespace, name string) (*k8s.ConfigMap, error)
	CreateConfigMap(ctx context.Context, namespace string, cm *k8s.ConfigMap) (*k8s.ConfigMap, error)
	UpdateConfigMap(ctx context.Context, namespace string, cm *k8s.ConfigMap) (*k8s.ConfigMap, error)
}

// CIDRAllocatorOptions configures ResolveNodeCIDRWithOptions.
type CIDRAllocatorOptions struct {
	NodeName         string
	ClusterCIDR      string
	NodeCIDRMaskSize int
	ExplicitPodCIDR  string
	NodeCIDRFile     string
	IPAMConfigMap    string
}

// CIDRResolution captures the resolved /24 pod CIDR and where it came from.
type CIDRResolution struct {
	PodCIDR     string
	ClusterCIDR string
	Source      string
	LeaseName   string
}

// VxlanIPForCIDR returns the .1 IPv4 address inside a node's /24 CIDR for the local VXLAN VTEP.
func VxlanIPForCIDR(podCIDR string) (net.IP, error) {
	_, ipNet, err := net.ParseCIDR(podCIDR)
	if err != nil {
		return nil, err
	}
	base := ipNet.IP.To4()
	if base == nil {
		return nil, fmt.Errorf("non-IPv4 CIDR %s", podCIDR)
	}
	v := binary.BigEndian.Uint32(base) + 1
	ip := make(net.IP, 4)
	binary.BigEndian.PutUint32(ip, v)
	return ip, nil
}

// ResolveNodeCIDR is a convenience wrapper around ResolveNodeCIDRWithOptions using /24 subnets.
func ResolveNodeCIDR(ctx context.Context, store K8sStore, nodeName, clusterCIDR, explicitPodCIDR, nodeCIDRFile string) (*CIDRResolution, error) {
	return ResolveNodeCIDRWithOptions(ctx, store, CIDRAllocatorOptions{
		NodeName:         nodeName,
		ClusterCIDR:      clusterCIDR,
		NodeCIDRMaskSize: DefaultNodeCIDRMaskSize,
		ExplicitPodCIDR:  explicitPodCIDR,
		NodeCIDRFile:     nodeCIDRFile,
		IPAMConfigMap:    DefaultIPAMConfigMapName,
	})
}

// ResolveNodeCIDRWithOptions determines the node's pod CIDR in strict priority order:
//  1. Explicit static --pod-cidr flag
//  2. Provision-time static binding file (VHD boot mode, zero API server dependency)
//  3. Node.spec.podCIDR (if populated by AKS control plane)
//  4. Existing Node annotation basewire.io/pod-cidr (validated within clusterCIDR)
//  5. Atomic ConfigMap CAS allocator (kube-system/basewire-ipam-state, multi-subnet, stale-node GC)
//  6. Atomic kube-system Lease allocator (only if ConfigMap returns 403 Forbidden)
//  7. Deterministic node-IP-derived fallback (only if both ConfigMap and Lease return 403 Forbidden)
func ResolveNodeCIDRWithOptions(ctx context.Context, store K8sStore, opts CIDRAllocatorOptions) (*CIDRResolution, error) {
	clusterCIDR := opts.ClusterCIDR
	if clusterCIDR == "" {
		clusterCIDR = DefaultClusterCIDR
	}
	maskSize := opts.NodeCIDRMaskSize
	if maskSize <= 0 {
		maskSize = DefaultNodeCIDRMaskSize
	}
	ipamCM := opts.IPAMConfigMap
	if ipamCM == "" {
		ipamCM = DefaultIPAMConfigMapName
	}

	if opts.ExplicitPodCIDR != "" {
		if _, _, err := net.ParseCIDR(opts.ExplicitPodCIDR); err != nil {
			return nil, fmt.Errorf("invalid explicit podCIDR %q: %w", opts.ExplicitPodCIDR, err)
		}
		return &CIDRResolution{PodCIDR: opts.ExplicitPodCIDR, ClusterCIDR: clusterCIDR, Source: "static-flag"}, nil
	}

	if opts.NodeCIDRFile != "" {
		binding, err := config.LoadNodeCIDRBinding(opts.NodeCIDRFile)
		if err == nil {
			cc := clusterCIDR
			if binding.ClusterCIDR != "" {
				cc = binding.ClusterCIDR
			}
			return &CIDRResolution{PodCIDR: binding.PodCIDR, ClusterCIDR: cc, Source: "static-file"}, nil
		}
		if !errors.Is(err, context.Canceled) && !isNotExist(err) {
			return nil, err
		}
	}

	if store == nil {
		return nil, fmt.Errorf("no static podCIDR provided and no Kubernetes client available")
	}

	_, clusterNet, err := net.ParseCIDR(clusterCIDR)
	if err != nil {
		return nil, fmt.Errorf("invalid clusterCIDR %q: %w", clusterCIDR, err)
	}

	node, err := store.GetNode(ctx, opts.NodeName)
	if err != nil && !errors.Is(err, k8s.ErrNotFound) {
		return nil, fmt.Errorf("get node %s: %w", opts.NodeName, err)
	}

	if node != nil {
		if node.Spec.PodCIDR != "" {
			return &CIDRResolution{PodCIDR: node.Spec.PodCIDR, ClusterCIDR: clusterCIDR, Source: "node-spec-podcidr"}, nil
		}

		if ann := node.Metadata.Annotations[AnnotationPodCIDR]; ann != "" {
			if cidrWithinCluster(ann, clusterNet) {
				return &CIDRResolution{PodCIDR: ann, ClusterCIDR: clusterCIDR, Source: "node-annotation"}, nil
			}
		}
	}

	// Priority 5: Atomic ConfigMap CAS allocator (supports >254 nodes, /12-/16 clusterCIDRs, stale-node GC).
	cidr, source, err := claimSubnetViaConfigMap(ctx, store, opts.NodeName, clusterCIDR, maskSize, ipamCM)
	if err == nil {
		return &CIDRResolution{PodCIDR: cidr, ClusterCIDR: clusterCIDR, Source: source}, nil
	}
	if !errors.Is(err, k8s.ErrForbidden) {
		return nil, err
	}

	// Priority 6: Atomic Lease allocator if ConfigMap returned 403 Forbidden.
	cidr, leaseName, source, err := claimSubnetViaLease(ctx, store, opts.NodeName, clusterCIDR, maskSize)
	if err == nil {
		return &CIDRResolution{PodCIDR: cidr, ClusterCIDR: clusterCIDR, Source: source, LeaseName: leaseName}, nil
	}
	if !errors.Is(err, k8s.ErrForbidden) {
		return nil, err
	}

	// Priority 7: Final fallback ONLY when both ConfigMap and Lease return 403 Forbidden.
	cidr, source, nerr := allocateSubnetFromNodeIP(ctx, store, node, opts.NodeName, clusterCIDR, maskSize)
	if nerr != nil {
		return nil, nerr
	}
	return &CIDRResolution{PodCIDR: cidr, ClusterCIDR: clusterCIDR, Source: source}, nil
}

func cidrWithinCluster(candidate string, clusterNet *net.IPNet) bool {
	if clusterNet == nil {
		return false
	}
	_, subNet, err := net.ParseCIDR(candidate)
	if err != nil || subNet.IP.To4() == nil {
		return false
	}
	cOnes, _ := clusterNet.Mask.Size()
	sOnes, _ := subNet.Mask.Size()
	return sOnes >= cOnes && clusterNet.Contains(subNet.IP)
}

func subnetGeometry(clusterCIDR string, maskSize int) (base uint32, maxBlocks int, blockSize uint32, clusterNet *net.IPNet, err error) {
	_, clusterNet, err = net.ParseCIDR(clusterCIDR)
	if err != nil {
		return 0, 0, 0, nil, fmt.Errorf("invalid clusterCIDR %q: %w", clusterCIDR, err)
	}
	ones, bits := clusterNet.Mask.Size()
	if bits != 32 || clusterNet.IP.To4() == nil {
		return 0, 0, 0, nil, fmt.Errorf("clusterCIDR %q must be IPv4", clusterCIDR)
	}
	if maskSize < ones || maskSize > 30 {
		return 0, 0, 0, nil, fmt.Errorf("nodeCIDRMaskSize /%d invalid for clusterCIDR %s (must be in [%d, 30])", maskSize, clusterCIDR, ones)
	}
	shift := uint(maskSize - ones)
	if shift > 20 {
		return 0, 0, 0, nil, fmt.Errorf("clusterCIDR %s with /%d exceeds supported block count", clusterCIDR, maskSize)
	}
	maxBlocks = 1 << shift
	blockSize = uint32(1) << uint(32-maskSize)
	base = binary.BigEndian.Uint32(clusterNet.IP.To4())
	return base, maxBlocks, blockSize, clusterNet, nil
}

func formatBlockCIDR(base uint32, idx int, blockSize uint32, maskSize int) string {
	blockIP := make(net.IP, 4)
	binary.BigEndian.PutUint32(blockIP, base+uint32(idx)*blockSize)
	return fmt.Sprintf("%s/%d", blockIP.String(), maskSize)
}

func sleepWithJitter(ctx context.Context, baseDelay time.Duration) error {
	jitter := time.Duration(rand.Int63n(int64(baseDelay) + 1))
	t := time.NewTimer(baseDelay + jitter)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// DefaultConfigMapGCGrace protects freshly-allocated ConfigMap CIDR entries
// written by nodes booting Before=kubelet.service (whose Node object is not yet
// registered in the API server) from being prematurely garbage-collected by
// peers booting concurrently.
const DefaultConfigMapGCGrace = 3 * time.Minute

func formatConfigMapEntry(cidr string, ts time.Time) string {
	return cidr + " " + ts.UTC().Format(time.RFC3339)
}

func parseConfigMapEntry(val string) (cidr string, allocatedAt time.Time, hasTS bool) {
	fields := strings.Fields(strings.TrimSpace(val))
	if len(fields) == 0 {
		return "", time.Time{}, false
	}
	cidr = fields[0]
	if len(fields) >= 2 {
		if t, err := time.Parse(time.RFC3339, fields[1]); err == nil {
			return cidr, t, true
		}
	}
	return cidr, time.Time{}, false
}

func claimSubnetViaConfigMap(ctx context.Context, store K8sStore, nodeName, clusterCIDR string, maskSize int, cmName string) (string, string, error) {
	base, maxBlocks, blockSize, clusterNet, err := subnetGeometry(clusterCIDR, maskSize)
	if err != nil {
		return "", "", err
	}

	const maxAttempts = 24
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if attempt > 0 {
			delay := time.Duration(15+attempt*5) * time.Millisecond
			if delay > 100*time.Millisecond {
				delay = 100 * time.Millisecond
			}
			if err := sleepWithJitter(ctx, delay); err != nil {
				return "", "", err
			}
		}

		cm, err := store.GetConfigMap(ctx, LeaseNamespace, cmName)
		createNew := false
		if errors.Is(err, k8s.ErrNotFound) {
			createNew = true
			cm = &k8s.ConfigMap{
				Metadata: k8s.ObjectMeta{
					Name:      cmName,
					Namespace: LeaseNamespace,
				},
				Data: map[string]string{},
			}
		} else if err != nil {
			return "", "", fmt.Errorf("get ipam configmap %s: %w", cmName, err)
		}
		if cm.Data == nil {
			cm.Data = map[string]string{}
		}

		nodes, err := store.ListNodes(ctx)
		if err != nil {
			return "", "", fmt.Errorf("list nodes for configmap CIDR allocation: %w", err)
		}
		liveNodes := make(map[string]bool, len(nodes.Items)+1)
		liveNodes[nodeName] = true
		taken := make(map[string]bool, len(nodes.Items)+len(cm.Data))

		for _, n := range nodes.Items {
			liveNodes[n.Metadata.Name] = true
			if n.Metadata.Name == nodeName {
				continue
			}
			c := n.Spec.PodCIDR
			if c == "" {
				c = n.Metadata.Annotations[AnnotationPodCIDR]
			}
			if c != "" {
				taken[c] = true
			}
		}

		// Garbage-collect stale ConfigMap entries for deleted nodes, respecting
		// DefaultConfigMapGCGrace so peers booting concurrently before kubelet
		// registers their Node object never lose their newly-claimed subnet.
		now := time.Now().UTC()
		gcCount := 0
		for owner, rawVal := range cm.Data {
			assigned, allocTS, hasTS := parseConfigMapEntry(rawVal)
			if !liveNodes[owner] {
				if !hasTS || now.Sub(allocTS) >= DefaultConfigMapGCGrace {
					delete(cm.Data, owner)
					gcCount++
					continue
				}
			}
			if owner != nodeName && assigned != "" {
				taken[assigned] = true
			}
		}

		// Reuse existing valid non-colliding allocation for this node.
		if existing, _, _ := parseConfigMapEntry(cm.Data[nodeName]); existing != "" && cidrWithinCluster(existing, clusterNet) && !taken[existing] {
			if gcCount > 0 && !createNew {
				// Best-effort persist stale-node GC; ignore conflicts since our own entry is already safe.
				_, _ = store.UpdateConfigMap(ctx, LeaseNamespace, cm)
			}
			return existing, "k8s-configmap-existing", nil
		}

		var chosen string
		for idx := 0; idx < maxBlocks; idx++ {
			candidate := formatBlockCIDR(base, idx, blockSize, maskSize)
			if !taken[candidate] {
				chosen = candidate
				break
			}
		}
		if chosen == "" {
			return "", "", fmt.Errorf("exhausted all %d /%d pod CIDR blocks in %s", maxBlocks, maskSize, clusterCIDR)
		}

		cm.Data[nodeName] = formatConfigMapEntry(chosen, now)

		if createNew {
			_, err = store.CreateConfigMap(ctx, LeaseNamespace, cm)
			if err == nil {
				return chosen, "k8s-configmap-allocated", nil
			}
			if errors.Is(err, k8s.ErrAlreadyExists) || errors.Is(err, k8s.ErrConflict) {
				continue
			}
			return "", "", fmt.Errorf("create ipam configmap %s: %w", cmName, err)
		}

		_, err = store.UpdateConfigMap(ctx, LeaseNamespace, cm)
		if err == nil {
			return chosen, "k8s-configmap-allocated", nil
		}
		if errors.Is(err, k8s.ErrConflict) || errors.Is(err, k8s.ErrAlreadyExists) {
			continue
		}
		return "", "", fmt.Errorf("update ipam configmap %s: %w", cmName, err)
	}

	return "", "", fmt.Errorf("exceeded %d CAS retries updating ipam configmap %s", maxAttempts, cmName)
}

func hashNodeIPToSlot(nodeIP net.IP, maxBlocks int) int {
	h := fnv.New32a()
	_, _ = h.Write(nodeIP.To4())
	return int(h.Sum32() % uint32(maxBlocks))
}

func allocateSubnetFromNodeIP(ctx context.Context, store K8sStore, selfNode *k8s.Node, nodeName, clusterCIDR string, maskSize int) (string, string, error) {
	if selfNode == nil {
		return "", "", fmt.Errorf("node %s not yet registered by kubelet (waiting for InternalIP)", nodeName)
	}
	base, maxBlocks, blockSize, _, err := subnetGeometry(clusterCIDR, maskSize)
	if err != nil {
		return "", "", err
	}

	var nodeIP net.IP
	for _, a := range selfNode.Status.Addresses {
		if a.Type == "InternalIP" {
			if ip := net.ParseIP(a.Address).To4(); ip != nil {
				nodeIP = ip
				break
			}
		}
	}
	if nodeIP == nil {
		return "", "", fmt.Errorf("node %s has no IPv4 InternalIP yet", nodeName)
	}

	// Hash all 4 bytes of the node's IPv4 address (not just nodeIP[2:4]) to prevent
	// multi-subnet slot collisions, then verify uniqueness with mandatory retries.
	startIdx := hashNodeIPToSlot(nodeIP, maxBlocks)

	for attempt := 0; attempt < 5; attempt++ {
		if attempt > 0 {
			if err := sleepWithJitter(ctx, 25*time.Millisecond); err != nil {
				return "", "", err
			}
		}
		nodes, err := store.ListNodes(ctx)
		if err != nil {
			return "", "", fmt.Errorf("list nodes for node-ip CIDR allocation: %w", err)
		}
		taken := make(map[string]string)
		for _, n := range nodes.Items {
			if n.Metadata.Name == nodeName {
				continue
			}
			c := n.Spec.PodCIDR
			if c == "" {
				c = n.Metadata.Annotations[AnnotationPodCIDR]
			}
			if c != "" {
				taken[c] = n.Metadata.Name
			}
		}

		var chosen string
		for offset := 0; offset < maxBlocks; offset++ {
			idx := (startIdx + offset) % maxBlocks
			candidate := formatBlockCIDR(base, idx, blockSize, maskSize)
			if _, used := taken[candidate]; !used {
				chosen = candidate
				break
			}
		}
		if chosen == "" {
			return "", "", fmt.Errorf("exhausted all %d /%d pod CIDR blocks in %s", maxBlocks, maskSize, clusterCIDR)
		}

		if err := store.PatchNodeAnnotations(ctx, nodeName, map[string]string{
			AnnotationPodCIDR: chosen,
		}); err != nil {
			return "", "", fmt.Errorf("patch own node %s pod-cidr annotation: %w", nodeName, err)
		}

		// Mandatory uniqueness verification with retries — NEVER silently ignore ListNodes errors.
		var verifyNodes *k8s.NodeList
		var verifyErr error
		for vAttempt := 0; vAttempt < 3; vAttempt++ {
			if vAttempt > 0 {
				if err := sleepWithJitter(ctx, 25*time.Millisecond); err != nil {
					return "", "", err
				}
			}
			verifyNodes, verifyErr = store.ListNodes(ctx)
			if verifyErr == nil {
				break
			}
		}
		if verifyErr != nil {
			return "", "", fmt.Errorf("verify unique node-ip CIDR %s for %s failed: %w", chosen, nodeName, verifyErr)
		}

		conflict := false
		for _, n := range verifyNodes.Items {
			if n.Metadata.Name == nodeName {
				continue
			}
			c := n.Spec.PodCIDR
			if c == "" {
				c = n.Metadata.Annotations[AnnotationPodCIDR]
			}
			if c == chosen && n.Metadata.Name < nodeName {
				conflict = true
				startIdx = (startIdx + 1) % maxBlocks
				break
			}
		}
		if !conflict {
			return chosen, "node-ip-derived", nil
		}
	}

	return "", "", fmt.Errorf("failed to settle unique /%d CIDR for %s after retries", maskSize, nodeName)
}

func isNotExist(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(err.Error(), "no such file") ||
		strings.Contains(err.Error(), "cannot find the file") ||
		strings.Contains(err.Error(), "cannot find the path")
}

func claimSubnetViaLease(ctx context.Context, store K8sStore, nodeName, clusterCIDR string, maskSize int) (string, string, string, error) {
	base, maxBlocks, blockSize, clusterNet, err := subnetGeometry(clusterCIDR, maskSize)
	if err != nil {
		return "", "", "", err
	}

	leases, err := store.ListLeases(ctx, LeaseNamespace)
	if err != nil {
		return "", "", "", fmt.Errorf("list leases: %w", err)
	}

	taken := make(map[string]bool)
	for _, l := range leases.Items {
		if !strings.HasPrefix(l.Metadata.Name, LeaseNamePrefix) {
			continue
		}
		if l.Spec.HolderIdentity == nodeName {
			if existing := l.Metadata.Annotations[AnnotationPodCIDR]; existing != "" && cidrWithinCluster(existing, clusterNet) {
				return existing, l.Metadata.Name, "k8s-lease-existing", nil
			}
		}
		taken[l.Metadata.Name] = true
		if c := l.Metadata.Annotations[AnnotationPodCIDR]; c != "" {
			taken[c] = true
		}
	}

	if nodes, err := store.ListNodes(ctx); err == nil {
		for _, n := range nodes.Items {
			c := n.Spec.PodCIDR
			if c == "" {
				c = n.Metadata.Annotations[AnnotationPodCIDR]
			}
			if c != "" {
				taken[c] = true
			}
		}
	}

	for idx := 0; idx < maxBlocks; idx++ {
		leaseName := fmt.Sprintf("%s%d", LeaseNamePrefix, idx)
		blockCIDR := formatBlockCIDR(base, idx, blockSize, maskSize)

		if taken[leaseName] || taken[blockCIDR] {
			continue
		}

		_, err := store.CreateLease(ctx, LeaseNamespace, &k8s.Lease{
			Metadata: k8s.ObjectMeta{
				Name:      leaseName,
				Namespace: LeaseNamespace,
				Annotations: map[string]string{
					AnnotationPodCIDR: blockCIDR,
				},
			},
			Spec: k8s.LeaseSpec{
				HolderIdentity: nodeName,
			},
		})
		if err == nil {
			return blockCIDR, leaseName, "k8s-lease-allocated", nil
		}
		if errors.Is(err, k8s.ErrAlreadyExists) {
			continue
		}
		return "", "", "", fmt.Errorf("create lease %s: %w", leaseName, err)
	}

	return "", "", "", fmt.Errorf("exhausted all %d /%d pod CIDR blocks in %s", maxBlocks, maskSize, clusterCIDR)
}

// PublishOverlayMetadata publishes the node's overlay peer metadata.
// When leaseName is non-empty (ServiceAccount / Lease mode), it updates both the kube-system Lease
// and Node annotations. When leaseName is empty (NodeRestriction / VHD static-file / node-ip mode),
// it publishes directly to this node's own Node annotations (which NodeRestriction allows natively).
// Returns the effective publish mode ("lease+node", "lease-only", or "node-only").
func PublishOverlayMetadata(ctx context.Context, store K8sStore, nodeName, leaseName, podCIDR string, info *LocalDataplaneInfo) (mode string, nodeErr error, err error) {
	annotations := map[string]string{
		AnnotationPodCIDR:  podCIDR,
		AnnotationVxlanMAC: info.VxlanMAC.String(),
		AnnotationVxlanIP:  info.VxlanIP.String(),
		AnnotationNodeIP:   info.NodeIP.String(),
	}

	nodeErr = store.PatchNodeAnnotations(ctx, nodeName, annotations)

	if leaseName == "" && nodeErr == nil {
		return "node-only", nil, nil
	}

	targetLease := leaseName
	if targetLease == "" {
		targetLease = NodeLeaseNamePrefix + nodeName
	}

	leaseErr := store.PatchLeaseAnnotations(ctx, LeaseNamespace, targetLease, nodeName, annotations)
	if errors.Is(leaseErr, k8s.ErrNotFound) {
		_, createErr := store.CreateLease(ctx, LeaseNamespace, &k8s.Lease{
			Metadata: k8s.ObjectMeta{
				Name:        targetLease,
				Namespace:   LeaseNamespace,
				Annotations: annotations,
			},
			Spec: k8s.LeaseSpec{
				HolderIdentity: nodeName,
			},
		})
		if errors.Is(createErr, k8s.ErrAlreadyExists) {
			leaseErr = store.PatchLeaseAnnotations(ctx, LeaseNamespace, targetLease, nodeName, annotations)
		} else {
			leaseErr = createErr
		}
	}

	switch {
	case leaseErr == nil && nodeErr == nil:
		return "lease+node", nil, nil
	case leaseErr == nil && nodeErr != nil:
		return "lease-only", nodeErr, nil
	case leaseErr != nil && nodeErr == nil:
		return "node-only", nil, nil
	default:
		return "", nodeErr, fmt.Errorf("lease publish (%v) and node publish (%v) both failed", leaseErr, nodeErr)
	}
}

// ParsePeerFromLease extracts PeerNode metadata from a kube-system basewire Lease.
func ParsePeerFromLease(lease k8s.Lease) (PeerNode, bool) {
	if !strings.HasPrefix(lease.Metadata.Name, LeaseNamePrefix) &&
		!strings.HasPrefix(lease.Metadata.Name, NodeLeaseNamePrefix) {
		return PeerNode{}, false
	}
	name := lease.Spec.HolderIdentity
	if name == "" {
		return PeerNode{}, false
	}
	podCIDRStr := lease.Metadata.Annotations[AnnotationPodCIDR]
	macStr := lease.Metadata.Annotations[AnnotationVxlanMAC]
	nodeIPStr := lease.Metadata.Annotations[AnnotationNodeIP]
	if podCIDRStr == "" || macStr == "" || nodeIPStr == "" {
		return PeerNode{}, false
	}

	_, podCIDR, err := net.ParseCIDR(podCIDRStr)
	if err != nil {
		return PeerNode{}, false
	}
	mac, err := net.ParseMAC(macStr)
	if err != nil {
		return PeerNode{}, false
	}
	nodeIP := net.ParseIP(nodeIPStr).To4()
	if nodeIP == nil {
		return PeerNode{}, false
	}

	var vxlanIP net.IP
	if vipStr := lease.Metadata.Annotations[AnnotationVxlanIP]; vipStr != "" {
		vxlanIP = net.ParseIP(vipStr).To4()
	}
	if vxlanIP == nil {
		vxlanIP, err = VxlanIPForCIDR(podCIDRStr)
		if err != nil {
			return PeerNode{}, false
		}
	}

	return PeerNode{
		Name:     name,
		NodeIP:   nodeIP,
		PodCIDR:  podCIDR,
		VxlanIP:  vxlanIP,
		VxlanMAC: mac,
	}, true
}

// ParsePeerFromNode extracts PeerNode metadata from a Kubernetes Node object.
func ParsePeerFromNode(node k8s.Node) (PeerNode, bool) {
	podCIDRStr := node.Metadata.Annotations[AnnotationPodCIDR]
	if podCIDRStr == "" {
		podCIDRStr = node.Spec.PodCIDR
	}
	macStr := node.Metadata.Annotations[AnnotationVxlanMAC]
	if podCIDRStr == "" || macStr == "" {
		return PeerNode{}, false
	}

	_, podCIDR, err := net.ParseCIDR(podCIDRStr)
	if err != nil {
		return PeerNode{}, false
	}
	mac, err := net.ParseMAC(macStr)
	if err != nil {
		return PeerNode{}, false
	}

	var nodeIP net.IP
	if ipStr := node.Metadata.Annotations[AnnotationNodeIP]; ipStr != "" {
		nodeIP = net.ParseIP(ipStr).To4()
	}
	if nodeIP == nil {
		for _, a := range node.Status.Addresses {
			if a.Type == "InternalIP" {
				if parsed := net.ParseIP(a.Address).To4(); parsed != nil {
					nodeIP = parsed
					break
				}
			}
		}
	}
	if nodeIP == nil {
		return PeerNode{}, false
	}

	var vxlanIP net.IP
	if vipStr := node.Metadata.Annotations[AnnotationVxlanIP]; vipStr != "" {
		vxlanIP = net.ParseIP(vipStr).To4()
	}
	if vxlanIP == nil {
		vxlanIP, err = VxlanIPForCIDR(podCIDRStr)
		if err != nil {
			return PeerNode{}, false
		}
	}

	return PeerNode{
		Name:     node.Metadata.Name,
		NodeIP:   nodeIP,
		PodCIDR:  podCIDR,
		VxlanIP:  vxlanIP,
		VxlanMAC: mac,
	}, true
}

// Reconciler diffs desired remote peers against currently programmed kernel state
// and applies minimal idempotent netlink updates.
type Reconciler struct {
	selfName string
	dp       Dataplane

	mu    sync.Mutex
	peers map[string]PeerNode
}

func NewReconciler(selfName string, dp Dataplane) *Reconciler {
	return &Reconciler{
		selfName: selfName,
		dp:       dp,
		peers:    map[string]PeerNode{},
	}
}

// Sync reconciles the full set of cluster nodes (wrapper around SyncPeers).
func (r *Reconciler) Sync(nodes []k8s.Node) (added, updated, removed int, errs []error) {
	return r.SyncPeers(nodes, nil)
}

// SyncPeers reconciles remote peers from both Node annotations and kube-system Leases.
// When nodes is non-empty, leases whose holderIdentity no longer corresponds to a live Node are ignored.
func (r *Reconciler) SyncPeers(nodes []k8s.Node, leases []k8s.Lease) (added, updated, removed int, errs []error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	activeNodes := make(map[string]bool, len(nodes))
	desired := make(map[string]PeerNode, len(nodes)+len(leases))
	for _, n := range nodes {
		activeNodes[n.Metadata.Name] = true
		if n.Metadata.Name == r.selfName {
			continue
		}
		peer, ok := ParsePeerFromNode(n)
		if !ok {
			continue
		}
		desired[peer.Name] = peer
	}

	for _, l := range leases {
		peer, ok := ParsePeerFromLease(l)
		if !ok || peer.Name == r.selfName {
			continue
		}
		if len(activeNodes) > 0 && !activeNodes[peer.Name] {
			continue
		}
		// Lease is authoritative when NodeRestriction prevents custom Node annotations.
		desired[peer.Name] = peer
	}

	// Remove peers that no longer exist.
	for name, cur := range r.peers {
		if _, exists := desired[name]; !exists {
			if err := r.dp.RemovePeer(cur); err != nil {
				errs = append(errs, fmt.Errorf("remove peer %s: %w", name, err))
				continue
			}
			delete(r.peers, name)
			removed++
		}
	}

	// Add or update peers.
	for name, want := range desired {
		cur, exists := r.peers[name]
		if exists && cur.Equal(want) {
			continue
		}
		if exists && cur.PodCIDR.String() != want.PodCIDR.String() {
			_ = r.dp.RemovePeer(cur)
		}
		if err := r.dp.EnsurePeer(want); err != nil {
			errs = append(errs, fmt.Errorf("ensure peer %s: %w", name, err))
			continue
		}
		r.peers[name] = want
		if exists {
			updated++
		} else {
			added++
		}
	}

	return added, updated, removed, errs
}

// UpsertNode applies a single Node watch ADDED/MODIFIED event.
func (r *Reconciler) UpsertNode(node k8s.Node) error {
	if node.Metadata.Name == r.selfName {
		return nil
	}
	peer, ok := ParsePeerFromNode(node)
	if !ok {
		return nil
	}
	return r.upsertPeer(peer)
}

// UpsertLease applies a single Lease watch ADDED/MODIFIED event.
func (r *Reconciler) UpsertLease(lease k8s.Lease) error {
	peer, ok := ParsePeerFromLease(lease)
	if !ok || peer.Name == r.selfName {
		return nil
	}
	return r.upsertPeer(peer)
}

// DeleteLease applies a single Lease watch DELETED event.
func (r *Reconciler) DeleteLease(lease k8s.Lease) error {
	if lease.Spec.HolderIdentity == "" || lease.Spec.HolderIdentity == r.selfName {
		return nil
	}
	return r.DeleteNode(lease.Spec.HolderIdentity)
}

func (r *Reconciler) upsertPeer(peer PeerNode) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if cur, exists := r.peers[peer.Name]; exists {
		if cur.Equal(peer) {
			return nil
		}
		if cur.PodCIDR.String() != peer.PodCIDR.String() {
			_ = r.dp.RemovePeer(cur)
		}
	}
	if err := r.dp.EnsurePeer(peer); err != nil {
		return err
	}
	r.peers[peer.Name] = peer
	return nil
}

// DeleteNode applies a single Node watch DELETED event.
func (r *Reconciler) DeleteNode(name string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	cur, exists := r.peers[name]
	if !exists {
		return nil
	}
	if err := r.dp.RemovePeer(cur); err != nil {
		return err
	}
	delete(r.peers, name)
	return nil
}

// PeerCount returns the number of currently programmed remote peers.
func (r *Reconciler) PeerCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.peers)
}

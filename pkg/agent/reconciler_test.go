package agent

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/seguler/basewire-cni/pkg/k8s"
)

type fakeDataplane struct {
	peers   map[string]PeerNode
	ensured int
	removed int
}

func newFakeDataplane() *fakeDataplane {
	return &fakeDataplane{peers: map[string]PeerNode{}}
}

func (f *fakeDataplane) EnsureOverlay(podCIDR, clusterCIDR string, nonMasqCIDRs []string, vxlanIface string, vxlanID, vxlanPort int) (*LocalDataplaneInfo, error) {
	vip, _ := VxlanIPForCIDR(podCIDR)
	mac, _ := net.ParseMAC("02:42:0a:f4:00:01")
	return &LocalDataplaneInfo{
		ParentIfName: "eth0",
		ParentMTU:    1500,
		NodeIP:       net.ParseIP("10.224.0.4").To4(),
		VxlanIfName:  vxlanIface,
		VxlanMAC:     mac,
		VxlanIP:      vip,
		PodMTU:       1450,
		SNATBackend:  "nftables",
	}, nil
}

func (f *fakeDataplane) EnsurePeer(peer PeerNode) error {
	f.ensured++
	f.peers[peer.Name] = peer
	return nil
}

func (f *fakeDataplane) RemovePeer(peer PeerNode) error {
	f.removed++
	delete(f.peers, peer.Name)
	return nil
}

func (f *fakeDataplane) ScanLocalPodState(podCIDR string) (map[string]bool, map[string]string, error) {
	return map[string]bool{}, map[string]string{}, nil
}

func (f *fakeDataplane) DeleteOrphanPodRoute(podIP net.IP) error {
	return nil
}

type fakeK8sStore struct {
	mu             sync.Mutex
	nodes          map[string]k8s.Node
	leases         map[string]k8s.Lease
	configMaps     map[string]k8s.ConfigMap
	cmRV           int
	conflictOn     map[string]bool
	denyNodePatch  bool
	denyLeases     bool
	denyConfigMaps bool
	failListAfter  int
	listCalls      int
	patchCalls     int
	leasePatchCall int
	cmConflicts    int
}

func newFakeK8sStore() *fakeK8sStore {
	return &fakeK8sStore{
		nodes:      map[string]k8s.Node{},
		leases:     map[string]k8s.Lease{},
		configMaps: map[string]k8s.ConfigMap{},
		conflictOn: map[string]bool{},
	}
}

func cloneCM(cm k8s.ConfigMap) *k8s.ConfigMap {
	cp := cm
	cp.Data = make(map[string]string, len(cm.Data))
	for k, v := range cm.Data {
		cp.Data[k] = v
	}
	return &cp
}

func (s *fakeK8sStore) GetNode(ctx context.Context, name string) (*k8s.Node, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n, ok := s.nodes[name]
	if !ok {
		return nil, k8s.ErrNotFound
	}
	return &n, nil
}

func (s *fakeK8sStore) ListNodes(ctx context.Context) (*k8s.NodeList, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.listCalls++
	if s.failListAfter > 0 && s.listCalls > s.failListAfter {
		return nil, errors.New("simulated apiserver timeout")
	}
	out := &k8s.NodeList{}
	for _, n := range s.nodes {
		out.Items = append(out.Items, n)
	}
	return out, nil
}

func (s *fakeK8sStore) PatchNodeAnnotations(ctx context.Context, name string, annotations map[string]string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.patchCalls++
	if s.denyNodePatch {
		return os.ErrPermission
	}
	n := s.nodes[name]
	if n.Metadata.Annotations == nil {
		n.Metadata.Annotations = map[string]string{}
	}
	for k, v := range annotations {
		n.Metadata.Annotations[k] = v
	}
	s.nodes[name] = n
	return nil
}

func (s *fakeK8sStore) ListLeases(ctx context.Context, namespace string) (*k8s.LeaseList, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.denyLeases {
		return nil, k8s.ErrForbidden
	}
	out := &k8s.LeaseList{}
	for _, l := range s.leases {
		out.Items = append(out.Items, l)
	}
	return out, nil
}

func (s *fakeK8sStore) CreateLease(ctx context.Context, namespace string, lease *k8s.Lease) (*k8s.Lease, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.denyLeases {
		return nil, k8s.ErrForbidden
	}
	if s.conflictOn[lease.Metadata.Name] {
		return nil, k8s.ErrAlreadyExists
	}
	if _, exists := s.leases[lease.Metadata.Name]; exists {
		return nil, k8s.ErrAlreadyExists
	}
	s.leases[lease.Metadata.Name] = *lease
	return lease, nil
}

func (s *fakeK8sStore) PatchLeaseAnnotations(ctx context.Context, namespace, name, holderIdentity string, annotations map[string]string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.denyLeases {
		return k8s.ErrForbidden
	}
	s.leasePatchCall++
	l, exists := s.leases[name]
	if !exists {
		return k8s.ErrNotFound
	}
	if l.Metadata.Annotations == nil {
		l.Metadata.Annotations = map[string]string{}
	}
	for k, v := range annotations {
		l.Metadata.Annotations[k] = v
	}
	if holderIdentity != "" {
		l.Spec.HolderIdentity = holderIdentity
	}
	s.leases[name] = l
	return nil
}

func (s *fakeK8sStore) GetConfigMap(ctx context.Context, namespace, name string) (*k8s.ConfigMap, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.denyConfigMaps {
		return nil, k8s.ErrForbidden
	}
	cm, ok := s.configMaps[name]
	if !ok {
		return nil, k8s.ErrNotFound
	}
	return cloneCM(cm), nil
}

func (s *fakeK8sStore) CreateConfigMap(ctx context.Context, namespace string, cm *k8s.ConfigMap) (*k8s.ConfigMap, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.denyConfigMaps {
		return nil, k8s.ErrForbidden
	}
	if _, exists := s.configMaps[cm.Metadata.Name]; exists {
		s.cmConflicts++
		return nil, k8s.ErrAlreadyExists
	}
	s.cmRV++
	stored := *cloneCM(*cm)
	stored.Metadata.ResourceVersion = strconv.Itoa(s.cmRV)
	s.configMaps[cm.Metadata.Name] = stored
	return cloneCM(stored), nil
}

func (s *fakeK8sStore) UpdateConfigMap(ctx context.Context, namespace string, cm *k8s.ConfigMap) (*k8s.ConfigMap, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.denyConfigMaps {
		return nil, k8s.ErrForbidden
	}
	cur, exists := s.configMaps[cm.Metadata.Name]
	if !exists {
		return nil, k8s.ErrNotFound
	}
	if cm.Metadata.ResourceVersion != cur.Metadata.ResourceVersion {
		s.cmConflicts++
		return nil, k8s.ErrConflict
	}
	if curRV, err := strconv.Atoi(cur.Metadata.ResourceVersion); err == nil && curRV > s.cmRV {
		s.cmRV = curRV
	}
	s.cmRV++
	stored := *cloneCM(*cm)
	stored.Metadata.ResourceVersion = strconv.Itoa(s.cmRV)
	s.configMaps[cm.Metadata.Name] = stored
	return cloneCM(stored), nil
}

func TestResolveNodeCIDRPriorityAndConfigMapCASRaces(t *testing.T) {
	ctx := context.Background()

	// 1. Static provision-time file wins without needing K8s client.
	dir := t.TempDir()
	bindingPath := filepath.Join(dir, "node-cidr.json")
	if err := os.WriteFile(bindingPath, []byte(`{"clusterCIDR":"10.244.0.0/16","podCIDR":"10.244.9.0/24"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := ResolveNodeCIDR(ctx, nil, "node-a", "10.244.0.0/16", "", bindingPath)
	if err != nil || res.PodCIDR != "10.244.9.0/24" || res.Source != "static-file" {
		t.Fatalf("expected static-file 10.244.9.0/24, got (%+v, %v)", res, err)
	}

	// 2. Node.spec.podCIDR wins when populated.
	store := newFakeK8sStore()
	store.nodes["node-spec"] = k8s.Node{
		Metadata: k8s.ObjectMeta{Name: "node-spec"},
		Spec:     k8s.NodeSpec{PodCIDR: "10.244.5.0/24"},
	}
	res, err = ResolveNodeCIDR(ctx, store, "node-spec", "10.244.0.0/16", "", "")
	if err != nil || res.PodCIDR != "10.244.5.0/24" || res.Source != "node-spec-podcidr" {
		t.Fatalf("expected node-spec-podcidr 10.244.5.0/24, got (%+v, %v)", res, err)
	}

	// 3. Concurrent 12-node CAS race on kube-system/basewire-ipam-state ConfigMap.
	const concurrentNodes = 12
	for i := 0; i < concurrentNodes; i++ {
		name := fmt.Sprintf("worker-%02d", i)
		store.nodes[name] = k8s.Node{Metadata: k8s.ObjectMeta{Name: name}}
	}
	var wg sync.WaitGroup
	var resMu sync.Mutex
	assigned := make(map[string]string)
	errs := make(chan error, concurrentNodes)
	for i := 0; i < concurrentNodes; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			name := fmt.Sprintf("worker-%02d", id)
			r, err := ResolveNodeCIDR(ctx, store, name, "10.244.0.0/16", "", "")
			if err != nil {
				errs <- fmt.Errorf("%s: %w", name, err)
				return
			}
			resMu.Lock()
			if prev, dup := assigned[r.PodCIDR]; dup {
				errs <- fmt.Errorf("duplicate CIDR %s assigned to %s and %s", r.PodCIDR, prev, name)
			}
			assigned[r.PodCIDR] = name
			resMu.Unlock()
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if len(assigned) != concurrentNodes {
		t.Fatalf("expected %d unique CIDRs, got %d", concurrentNodes, len(assigned))
	}
	if _, collides := assigned["10.244.5.0/24"]; collides {
		t.Fatalf("ConfigMap allocator collided with node-spec's 10.244.5.0/24")
	}

	// 4. Restarting worker-00 reuses its persisted ConfigMap entry without reallocating.
	rAgain, err := ResolveNodeCIDR(ctx, store, "worker-00", "10.244.0.0/16", "", "")
	if err != nil || rAgain.Source != "k8s-configmap-existing" {
		t.Fatalf("expected k8s-configmap-existing on restart, got (%+v, %v)", rAgain, err)
	}
}

func TestConfigMapStaleNodeGCAndLargeSlash12ClusterCIDR(t *testing.T) {
	ctx := context.Background()
	store := newFakeK8sStore()

	// Pre-populate ConfigMap with a deleted node holding block 0 (10.16.0.0/24)
	// plus 300 live nodes to prove /12 scales well past the 256-node cliff.
	cmData := map[string]string{
		"deleted-node-0": "10.16.0.0/24",
	}
	for i := 1; i <= 300; i++ {
		name := fmt.Sprintf("live-%03d", i)
		oct2 := 16 + (i / 256)
		oct3 := i % 256
		cidr := fmt.Sprintf("10.%d.%d.0/24", oct2, oct3)
		store.nodes[name] = k8s.Node{Metadata: k8s.ObjectMeta{Name: name}}
		cmData[name] = cidr
	}
	store.configMaps[DefaultIPAMConfigMapName] = k8s.ConfigMap{
		Metadata: k8s.ObjectMeta{Name: DefaultIPAMConfigMapName, Namespace: LeaseNamespace, ResourceVersion: "1"},
		Data:     cmData,
	}

	// New live-301 should reclaim deleted-node-0's 10.16.0.0/24 AND delete deleted-node-0 from ConfigMap.
	store.nodes["live-301"] = k8s.Node{Metadata: k8s.ObjectMeta{Name: "live-301"}}
	r1, err := ResolveNodeCIDRWithOptions(ctx, store, CIDRAllocatorOptions{
		NodeName:         "live-301",
		ClusterCIDR:      "10.16.0.0/12",
		NodeCIDRMaskSize: 24,
	})
	if err != nil || r1.PodCIDR != "10.16.0.0/24" {
		t.Fatalf("expected live-301 to reclaim 10.16.0.0/24 from deleted-node-0, got (%+v, %v)", r1, err)
	}
	if _, stillPresent := store.configMaps[DefaultIPAMConfigMapName].Data["deleted-node-0"]; stillPresent {
		t.Fatalf("expected deleted-node-0 to be garbage collected from ConfigMap")
	}

	// Next node live-302 gets block 301 = 10.17.45.0/24 (beyond 256 nodes).
	store.nodes["live-302"] = k8s.Node{Metadata: k8s.ObjectMeta{Name: "live-302"}}
	r2, err := ResolveNodeCIDRWithOptions(ctx, store, CIDRAllocatorOptions{
		NodeName:         "live-302",
		ClusterCIDR:      "10.16.0.0/12",
		NodeCIDRMaskSize: 24,
	})
	if err != nil || r2.PodCIDR != "10.17.45.0/24" {
		t.Fatalf("expected live-302 to allocate 10.17.45.0/24 in /12 cluster, got (%+v, %v)", r2, err)
	}
}

func TestConfigMapPreKubeletBootRacePreservesUnregisteredNodes(t *testing.T) {
	ctx := context.Background()
	store := newFakeK8sStore()

	// Seed an expired deleted-node entry (> DefaultConfigMapGCGrace) and a fresh
	// booting-node entry (< DefaultConfigMapGCGrace) neither of which exists in store.nodes.
	expiredTS := time.Now().UTC().Add(-(DefaultConfigMapGCGrace + time.Minute))
	freshTS := time.Now().UTC().Add(-5 * time.Second)
	store.configMaps[DefaultIPAMConfigMapName] = k8s.ConfigMap{
		Metadata: k8s.ObjectMeta{Name: DefaultIPAMConfigMapName, Namespace: LeaseNamespace, ResourceVersion: "1"},
		Data: map[string]string{
			"expired-deleted": formatConfigMapEntry("10.244.0.0/24", expiredTS),
			"booting-peer":    formatConfigMapEntry("10.244.1.0/24", freshTS),
		},
	}

	// Simulate 8 nodes booting concurrently BEFORE kubelet registers any of their Node objects.
	const bootingNodes = 8
	var wg sync.WaitGroup
	var mu sync.Mutex
	assigned := map[string]string{"10.244.1.0/24": "booting-peer"}
	errs := make(chan error, bootingNodes)
	for i := 0; i < bootingNodes; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			name := fmt.Sprintf("prekubelet-%02d", id)
			r, err := ResolveNodeCIDR(ctx, store, name, "10.244.0.0/16", "", "")
			if err != nil {
				errs <- fmt.Errorf("%s: %w", name, err)
				return
			}
			mu.Lock()
			if prev, dup := assigned[r.PodCIDR]; dup {
				errs <- fmt.Errorf("duplicate CIDR %s assigned to %s and %s", r.PodCIDR, prev, name)
			}
			assigned[r.PodCIDR] = name
			mu.Unlock()
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}

	cm := store.configMaps[DefaultIPAMConfigMapName]
	if _, stillExpired := cm.Data["expired-deleted"]; stillExpired {
		t.Fatalf("expected expired-deleted entry to be garbage collected")
	}
	if _, preserved := cm.Data["booting-peer"]; !preserved {
		t.Fatalf("expected fresh booting-peer entry to be preserved during boot grace window")
	}
	if len(assigned) != bootingNodes+1 {
		t.Fatalf("expected %d unique CIDRs (8 booting + booting-peer), got %d", bootingNodes+1, len(assigned))
	}
}

func TestLeaseFallbackWhenConfigMapForbidden(t *testing.T) {
	ctx := context.Background()
	store := newFakeK8sStore()
	store.denyConfigMaps = true
	store.nodes["node-1"] = k8s.Node{Metadata: k8s.ObjectMeta{Name: "node-1"}}
	store.conflictOn["basewire-cidr-0"] = true

	res, err := ResolveNodeCIDR(ctx, store, "node-1", "10.244.0.0/16", "", "")
	if err != nil || res.PodCIDR != "10.244.1.0/24" || res.Source != "k8s-lease-allocated" {
		t.Fatalf("expected lease fallback 10.244.1.0/24, got (%+v, %v)", res, err)
	}
}

func TestNodeIPFallbackMultiSubnetHashAndMandatoryVerification(t *testing.T) {
	ctx := context.Background()
	store := newFakeK8sStore()
	store.denyConfigMaps = true
	store.denyLeases = true

	// Two nodes in different VNet subnets with identical last 2 octets (.0.5) must hash to different slots.
	slotA := hashNodeIPToSlot(net.ParseIP("10.224.0.5").To4(), 256)
	slotB := hashNodeIPToSlot(net.ParseIP("10.225.0.5").To4(), 256)
	if slotA == slotB {
		t.Fatalf("expected full 4-byte IP hash to separate 10.224.0.5 and 10.225.0.5 (both got %d)", slotA)
	}

	store.nodes["node-0"] = k8s.Node{
		Metadata: k8s.ObjectMeta{Name: "node-0"},
		Status:   k8s.NodeStatus{Addresses: []k8s.NodeAddress{{Type: "InternalIP", Address: "10.224.0.5"}}},
	}
	res0, err := ResolveNodeCIDR(ctx, store, "node-0", "10.244.0.0/16", "", "")
	if err != nil || res0.Source != "node-ip-derived" {
		t.Fatalf("expected node-ip-derived for node-0, got (%+v, %v)", res0, err)
	}

	// Verify that failing post-write verification ListNodes returns an explicit error.
	storeFail := newFakeK8sStore()
	storeFail.denyConfigMaps = true
	storeFail.denyLeases = true
	storeFail.failListAfter = 1
	storeFail.nodes["node-err"] = k8s.Node{
		Metadata: k8s.ObjectMeta{Name: "node-err"},
		Status:   k8s.NodeStatus{Addresses: []k8s.NodeAddress{{Type: "InternalIP", Address: "10.224.0.9"}}},
	}
	if _, err := ResolveNodeCIDR(ctx, storeFail, "node-err", "10.244.0.0/16", "", ""); err == nil {
		t.Fatalf("expected explicit error when node-ip verification ListNodes fails")
	}
}

func TestDiscoverClusterCIDRAndNonMasqueradeSNAT(t *testing.T) {
	ctx := context.Background()
	store := newFakeK8sStore()

	// 1. Explicit flag wins.
	cidr, src, err := DiscoverClusterCIDR(ctx, store, "10.240.0.0/14", "", "")
	if err != nil || cidr != "10.240.0.0/14" || src != "flag" {
		t.Fatalf("explicit flag got (%s,%s,%v)", cidr, src, err)
	}

	// 2. File wins over ConfigMaps when flag is "auto".
	dir := t.TempDir()
	cidrFile := filepath.Join(dir, "cluster-cidr")
	if err := os.WriteFile(cidrFile, []byte("# cluster pod CIDR\n10.200.0.0/16\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cidr, src, err = DiscoverClusterCIDR(ctx, store, "auto", cidrFile, "")
	if err != nil || cidr != "10.200.0.0/16" || !strings.HasPrefix(src, "file:") {
		t.Fatalf("file discovery got (%s,%s,%v)", cidr, src, err)
	}

	// 3. kube-proxy ConfigMap config.conf YAML discovery.
	store.configMaps["kube-proxy"] = k8s.ConfigMap{
		Metadata: k8s.ObjectMeta{Name: "kube-proxy", Namespace: LeaseNamespace},
		Data: map[string]string{
			"config.conf": "apiVersion: kubeproxy.config.k8s.io/v1alpha1\nclusterCIDR: \"10.244.0.0/14\"\nmode: nftables\n",
		},
	}
	cidr, src, err = DiscoverClusterCIDR(ctx, store, "auto", filepath.Join(dir, "missing"), "")
	if err != nil || cidr != "10.244.0.0/14" || src != "configmap:kube-proxy" {
		t.Fatalf("kube-proxy CM discovery got (%s,%s,%v)", cidr, src, err)
	}

	// 4. basewire-config ConfigMap takes precedence over kube-proxy ConfigMap.
	store.configMaps[DefaultConfigMapName] = k8s.ConfigMap{
		Metadata: k8s.ObjectMeta{Name: DefaultConfigMapName, Namespace: LeaseNamespace},
		Data:     map[string]string{"clusterCIDR": "10.128.0.0/14"},
	}
	cidr, src, err = DiscoverClusterCIDR(ctx, store, "auto", "", "")
	if err != nil || cidr != "10.128.0.0/14" || src != "configmap:basewire-config" {
		t.Fatalf("basewire-config CM discovery got (%s,%s,%v)", cidr, src, err)
	}

	// 5. Cmdline parser handles both --cluster-cidr= and space-separated forms.
	if got := ParseClusterCIDRFromCmdline([]string{"/usr/local/bin/kube-proxy", "--cluster-cidr=10.96.0.0/12"}); got != "10.96.0.0/12" {
		t.Fatalf("cmdline = form got %q", got)
	}
	if got := ParseClusterCIDRFromCmdline([]string{"kube-proxy", "--cluster-cidr", "10.88.0.0/14,fd00::/56"}); got != "10.88.0.0/14" {
		t.Fatalf("cmdline space dual-stack form got %q", got)
	}

	// 6. Non-masquerade CIDRs + SNAT nftables script rendering.
	nonMasqFile := filepath.Join(dir, "non-masq-cidrs")
	if err := os.WriteFile(nonMasqFile, []byte("# on-prem VPN\n172.16.0.0/12\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cidrs, err := LoadNonMasqueradeCIDRs("10.0.0.0/8, 192.168.0.0/16", nonMasqFile)
	if err != nil || len(cidrs) != 3 {
		t.Fatalf("LoadNonMasqueradeCIDRs got (%v, %v)", cidrs, err)
	}
	script := RenderSNATScript("10.244.0.0/16", cidrs)
	for _, want := range []string{
		"ip saddr != 10.244.0.0/16 return",
		"ip daddr 10.244.0.0/16 return",
		"ip daddr 224.0.0.0/4 return",
		"ip daddr 10.0.0.0/8 return",
		"ip daddr 172.16.0.0/12 return",
		"ip daddr 192.168.0.0/16 return",
		"\t\tmasquerade",
	} {
		if !strings.Contains(script, want) {
			t.Fatalf("missing %q in SNAT script:\n%s", want, script)
		}
	}
}

func TestReconcilerSyncAddUpdateRemoveAndIdempotency(t *testing.T) {
	dp := newFakeDataplane()
	rec := NewReconciler("node-a", dp)

	makeNode := func(name, nodeIP, podCIDR, mac string) k8s.Node {
		return k8s.Node{
			Metadata: k8s.ObjectMeta{
				Name: name,
				Annotations: map[string]string{
					AnnotationPodCIDR:  podCIDR,
					AnnotationVxlanMAC: mac,
					AnnotationNodeIP:   nodeIP,
				},
			},
		}
	}

	added, updated, removed, errs := rec.Sync([]k8s.Node{
		makeNode("node-a", "10.224.0.4", "10.244.0.0/24", "02:00:00:00:00:0a"),
		makeNode("node-b", "10.224.0.5", "10.244.1.0/24", "02:00:00:00:00:0b"),
		makeNode("node-c", "10.224.0.6", "10.244.2.0/24", "02:00:00:00:00:0c"),
	})
	if len(errs) != 0 || added != 2 || updated != 0 || removed != 0 || rec.PeerCount() != 2 {
		t.Fatalf("initial sync got (%d,%d,%d,%v) count=%d", added, updated, removed, errs, rec.PeerCount())
	}

	prevEnsured := dp.ensured
	added, updated, removed, errs = rec.Sync([]k8s.Node{
		makeNode("node-a", "10.224.0.4", "10.244.0.0/24", "02:00:00:00:00:0a"),
		makeNode("node-b", "10.224.0.5", "10.244.1.0/24", "02:00:00:00:00:0b"),
		makeNode("node-c", "10.224.0.6", "10.244.2.0/24", "02:00:00:00:00:0c"),
	})
	if len(errs) != 0 || added != 0 || updated != 0 || removed != 0 || dp.ensured != prevEnsured {
		t.Fatalf("idempotent resync unexpectedly touched dataplane")
	}

	added, updated, removed, errs = rec.Sync([]k8s.Node{
		makeNode("node-a", "10.224.0.4", "10.244.0.0/24", "02:00:00:00:00:0a"),
		makeNode("node-b", "10.224.0.5", "10.244.1.0/24", "02:00:00:00:00:bb"),
	})
	if len(errs) != 0 || added != 0 || updated != 1 || removed != 1 || rec.PeerCount() != 1 {
		t.Fatalf("update/remove sync got (%d,%d,%d,%v) count=%d", added, updated, removed, errs, rec.PeerCount())
	}
	if dp.peers["node-b"].VxlanMAC.String() != "02:00:00:00:00:bb" {
		t.Fatalf("expected updated MAC on node-b, got %s", dp.peers["node-b"].VxlanMAC)
	}
}

func TestNodeRestrictionSafeLeasePublishAndPeerDiscovery(t *testing.T) {
	ctx := context.Background()
	store := newFakeK8sStore()
	store.denyConfigMaps = true
	store.denyNodePatch = true

	res, err := ResolveNodeCIDR(ctx, store, "node-a", "10.244.0.0/16", "", "")
	if err != nil || res.PodCIDR != "10.244.0.0/24" || res.LeaseName != "basewire-cidr-0" {
		t.Fatalf("expected lease claim before Node registration, got (%+v, %v)", res, err)
	}

	macA, _ := net.ParseMAC("02:42:0a:f4:00:01")
	infoA := &LocalDataplaneInfo{
		NodeIP:   net.ParseIP("10.224.0.4").To4(),
		VxlanIP:  net.ParseIP("10.244.0.1").To4(),
		VxlanMAC: macA,
	}
	mode, nodeErr, err := PublishOverlayMetadata(ctx, store, "node-a", res.LeaseName, res.PodCIDR, infoA)
	if err != nil || mode != "lease-only" || nodeErr == nil {
		t.Fatalf("expected lease-only mode under NodeRestriction, got mode=%q nodeErr=%v err=%v", mode, nodeErr, err)
	}

	dp := newFakeDataplane()
	rec := NewReconciler("node-b", dp)
	nodes := []k8s.Node{
		{Metadata: k8s.ObjectMeta{Name: "node-a"}},
		{Metadata: k8s.ObjectMeta{Name: "node-b"}},
	}
	leases := []k8s.Lease{store.leases["basewire-cidr-0"]}
	added, _, _, errs := rec.SyncPeers(nodes, leases)
	if len(errs) != 0 || added != 1 || rec.PeerCount() != 1 {
		t.Fatalf("expected peer discovery from Lease, got added=%d count=%d errs=%v", added, rec.PeerCount(), errs)
	}

	_, _, removed, errs := rec.SyncPeers([]k8s.Node{{Metadata: k8s.ObjectMeta{Name: "node-b"}}}, leases)
	if len(errs) != 0 || removed != 1 || rec.PeerCount() != 0 {
		t.Fatalf("expected stale Lease pruning on Node removal, got removed=%d count=%d errs=%v", removed, rec.PeerCount(), errs)
	}
}

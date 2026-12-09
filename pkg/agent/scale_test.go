package agent

import (
	"fmt"
	"testing"
	"time"

	"github.com/seguler/basewire-cni/pkg/k8s"
)

func buildSimulatedNodes(count int) []k8s.Node {
	nodes := make([]k8s.Node, count)
	for i := 0; i < count; i++ {
		thirdOctet := i / 256
		fourthOctet := i % 256
		// Distinct /24 per node inside 100.64.0.0/14 (1,024 /24 blocks).
		podCIDR := fmt.Sprintf("100.%d.%d.0/24", 64+thirdOctet, fourthOctet)
		vxlanIP := fmt.Sprintf("100.%d.%d.1", 64+thirdOctet, fourthOctet)
		nodeIP := fmt.Sprintf("10.224.%d.%d", thirdOctet, (fourthOctet%250)+4)
		mac := fmt.Sprintf("02:42:64:%02x:%02x:01", 64+thirdOctet, fourthOctet)

		nodes[i] = k8s.Node{
			Metadata: k8s.ObjectMeta{
				Name: fmt.Sprintf("node-%04d", i),
				Annotations: map[string]string{
					AnnotationPodCIDR:  podCIDR,
					AnnotationVxlanIP:  vxlanIP,
					AnnotationVxlanMAC: mac,
					AnnotationNodeIP:   nodeIP,
				},
			},
			Status: k8s.NodeStatus{
				Addresses: []k8s.NodeAddress{{Type: "InternalIP", Address: nodeIP}},
			},
		}
	}
	return nodes
}

func TestScale1000PeerSyncAndIncrementalEvents(t *testing.T) {
	const totalNodes = 1000
	nodes := buildSimulatedNodes(totalNodes)
	dp := newFakeDataplane()
	rec := NewReconciler("node-0000", dp)

	// 1. Initial SyncPeers for 1,000 nodes (999 remote peers).
	start := time.Now()
	added, updated, removed, errs := rec.SyncPeers(nodes, nil)
	initialDur := time.Since(start)
	if len(errs) != 0 {
		t.Fatalf("unexpected errors on initial 1000-peer SyncPeers: %v", errs)
	}
	if added != totalNodes-1 || updated != 0 || removed != 0 {
		t.Fatalf("initial SyncPeers got (%d, %d, %d), want (%d, 0, 0)", added, updated, removed, totalNodes-1)
	}
	if rec.PeerCount() != totalNodes-1 {
		t.Fatalf("PeerCount() = %d, want %d", rec.PeerCount(), totalNodes-1)
	}
	if initialDur > 500*time.Millisecond {
		t.Fatalf("initial 1000-peer SyncPeers too slow: %v (want <500ms)", initialDur)
	}

	// 2. Steady-state resync must be a zero-write no-op.
	ensuredBefore := dp.ensured
	start = time.Now()
	added, updated, removed, errs = rec.SyncPeers(nodes, nil)
	steadyDur := time.Since(start)
	if len(errs) != 0 || added != 0 || updated != 0 || removed != 0 || dp.ensured != ensuredBefore {
		t.Fatalf("steady-state SyncPeers did unexpected work: (%d,%d,%d) errs=%v ensured=%d",
			added, updated, removed, errs, dp.ensured-ensuredBefore)
	}
	if steadyDur > 250*time.Millisecond {
		t.Fatalf("steady-state 1000-peer SyncPeers too slow: %v (want <250ms)", steadyDur)
	}

	// 3. Incremental single-node UpsertNode (new peer, MAC rotation update, no-op) + DeleteNode.
	newNode := buildSimulatedNodes(totalNodes + 1)[totalNodes]
	start = time.Now()
	if err := rec.UpsertNode(newNode); err != nil {
		t.Fatalf("incremental UpsertNode failed: %v", err)
	}
	upsertDur := time.Since(start)
	if rec.PeerCount() != totalNodes {
		t.Fatalf("PeerCount after UpsertNode = %d, want %d", rec.PeerCount(), totalNodes)
	}
	if upsertDur > 10*time.Millisecond {
		t.Fatalf("incremental UpsertNode too slow: %v (want <10ms)", upsertDur)
	}

	// Update MAC in place.
	newNode.Metadata.Annotations[AnnotationVxlanMAC] = "02:42:64:ff:fe:01"
	if err := rec.UpsertNode(newNode); err != nil {
		t.Fatalf("incremental UpsertNode update failed: %v", err)
	}

	start = time.Now()
	if err := rec.DeleteNode(newNode.Metadata.Name); err != nil {
		t.Fatalf("incremental DeleteNode failed: %v", err)
	}
	deleteDur := time.Since(start)
	if rec.PeerCount() != totalNodes-1 {
		t.Fatalf("PeerCount after DeleteNode = %d, want %d", rec.PeerCount(), totalNodes-1)
	}
	if deleteDur > 10*time.Millisecond {
		t.Fatalf("incremental DeleteNode too slow: %v (want <10ms)", deleteDur)
	}
}

func BenchmarkSyncPeers1000Initial(b *testing.B) {
	nodes := buildSimulatedNodes(1000)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		dp := newFakeDataplane()
		rec := NewReconciler("node-0000", dp)
		added, _, _, errs := rec.SyncPeers(nodes, nil)
		if len(errs) != 0 || added != 999 {
			b.Fatalf("unexpected SyncPeers result: added=%d errs=%v", added, errs)
		}
	}
}

func BenchmarkSyncPeers1000SteadyState(b *testing.B) {
	nodes := buildSimulatedNodes(1000)
	dp := newFakeDataplane()
	rec := NewReconciler("node-0000", dp)
	rec.SyncPeers(nodes, nil)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		added, updated, removed, errs := rec.SyncPeers(nodes, nil)
		if len(errs) != 0 || added != 0 || updated != 0 || removed != 0 {
			b.Fatalf("unexpected steady-state diff: (%d,%d,%d) errs=%v", added, updated, removed, errs)
		}
	}
}

func BenchmarkIncrementalUpsertDeletePeer1000(b *testing.B) {
	nodes := buildSimulatedNodes(1001)
	dp := newFakeDataplane()
	rec := NewReconciler("node-0000", dp)
	rec.SyncPeers(nodes[:1000], nil)
	extra := nodes[1000]

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := rec.UpsertNode(extra); err != nil {
			b.Fatalf("UpsertNode: %v", err)
		}
		if err := rec.DeleteNode(extra.Metadata.Name); err != nil {
			b.Fatalf("DeleteNode: %v", err)
		}
	}
}

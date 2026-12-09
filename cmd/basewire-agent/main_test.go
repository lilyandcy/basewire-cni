package main

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/seguler/basewire-cni/pkg/agent"
	"github.com/seguler/basewire-cni/pkg/config"
	"github.com/seguler/basewire-cni/pkg/k8s"
)

type orderingDataplane struct {
	conflistPath       string
	conflistExistsAtOp bool
	peers              map[string]agent.PeerNode
}

func (d *orderingDataplane) EnsureOverlay(string, string, []string, string, int, int) (*agent.LocalDataplaneInfo, error) {
	return nil, nil
}
func (d *orderingDataplane) EnsurePeer(peer agent.PeerNode) error {
	if _, err := os.Stat(d.conflistPath); err == nil {
		d.conflistExistsAtOp = true
	}
	d.peers[peer.Name] = peer
	return nil
}
func (d *orderingDataplane) RemovePeer(peer agent.PeerNode) error {
	delete(d.peers, peer.Name)
	return nil
}
func (d *orderingDataplane) ScanLocalPodState(string) (map[string]bool, map[string]string, error) {
	return nil, nil, nil
}
func (d *orderingDataplane) DeleteOrphanPodRoute(net.IP) error { return nil }

type orderingStore struct {
	nodes      []k8s.Node
	blockUntil time.Duration
}

func (s *orderingStore) GetNode(context.Context, string) (*k8s.Node, error) { return nil, k8s.ErrNotFound }
func (s *orderingStore) ListNodes(ctx context.Context) (*k8s.NodeList, error) {
	if s.blockUntil > 0 {
		select {
		case <-time.After(s.blockUntil):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return &k8s.NodeList{
		Metadata: k8s.ListMeta{ResourceVersion: "42"},
		Items:    s.nodes,
	}, nil
}
func (s *orderingStore) PatchNodeAnnotations(context.Context, string, map[string]string) error { return nil }
func (s *orderingStore) ListLeases(context.Context, string) (*k8s.LeaseList, error) {
	return nil, k8s.ErrForbidden
}
func (s *orderingStore) CreateLease(context.Context, string, *k8s.Lease) (*k8s.Lease, error) {
	return nil, k8s.ErrForbidden
}
func (s *orderingStore) PatchLeaseAnnotations(context.Context, string, string, string, map[string]string) error {
	return k8s.ErrForbidden
}
func (s *orderingStore) GetConfigMap(context.Context, string, string) (*k8s.ConfigMap, error) {
	return nil, k8s.ErrNotFound
}
func (s *orderingStore) CreateConfigMap(context.Context, string, *k8s.ConfigMap) (*k8s.ConfigMap, error) {
	return nil, k8s.ErrForbidden
}
func (s *orderingStore) UpdateConfigMap(context.Context, string, *k8s.ConfigMap) (*k8s.ConfigMap, error) {
	return nil, k8s.ErrForbidden
}

func TestInitialPeerSyncPrecedesConflistWriteAndRespectsTimeout(t *testing.T) {
	dir := t.TempDir()
	conflistPath := filepath.Join(dir, "10-basewire.conflist")
	dp := &orderingDataplane{conflistPath: conflistPath, peers: map[string]agent.PeerNode{}}
	rec := agent.NewReconciler("node-self", dp)

	store := &orderingStore{
		nodes: []k8s.Node{{
			Metadata: k8s.ObjectMeta{
				Name: "node-peer-1",
				Annotations: map[string]string{
					agent.AnnotationPodCIDR:  "10.244.1.0/24",
					agent.AnnotationVxlanMAC: "02:42:0a:f4:01:01",
					agent.AnnotationNodeIP:   "10.224.0.5",
				},
			},
		}},
	}

	rv, _, leasesForbidden, syncErr, writeErr := initialPeerSyncAndWriteConflist(
		context.Background(), store, rec, conflistPath,
		config.NetConf{PodCIDR: "10.244.0.0/24", ClusterCIDR: "10.244.0.0/16", DataDir: dir, MetricsLog: ""},
		2*time.Second,
	)
	if syncErr != nil || writeErr != nil {
		t.Fatalf("unexpected errors: syncErr=%v writeErr=%v", syncErr, writeErr)
	}
	if rv != "42" || !leasesForbidden {
		t.Fatalf("expected rv=42 leasesForbidden=true, got rv=%q forbidden=%v", rv, leasesForbidden)
	}
	if rec.PeerCount() != 1 {
		t.Fatalf("expected peer programmed before conflist write, got %d", rec.PeerCount())
	}
	if dp.conflistExistsAtOp {
		t.Fatalf("conflist already existed when EnsurePeer ran — startup ordering violated!")
	}
	raw, err := os.ReadFile(conflistPath)
	if err != nil {
		t.Fatalf("read written conflist: %v", err)
	}
	if !strings.Contains(string(raw), `"portMappings": true`) {
		t.Fatalf("expected native portMappings capability in conflist:\n%s", string(raw))
	}

	// Slow API server must NOT block conflist write beyond initialSyncTimeout.
	conflistPath2 := filepath.Join(dir, "10-basewire-timeout.conflist")
	slowStore := &orderingStore{blockUntil: 5 * time.Second}
	start := time.Now()
	_, _, _, syncErr, writeErr = initialPeerSyncAndWriteConflist(
		context.Background(), slowStore, rec, conflistPath2,
		config.NetConf{PodCIDR: "10.244.0.0/24", ClusterCIDR: "10.244.0.0/16", DataDir: dir, MetricsLog: ""},
		80*time.Millisecond,
	)
	elapsed := time.Since(start)
	if syncErr == nil || writeErr != nil {
		t.Fatalf("expected bounded sync timeout + successful conflist write, got syncErr=%v writeErr=%v", syncErr, writeErr)
	}
	if elapsed > 1*time.Second {
		t.Fatalf("initial sync timeout was not bounded: took %v", elapsed)
	}
}

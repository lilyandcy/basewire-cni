package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/seguler/basewire-cni/pkg/agent"
	"github.com/seguler/basewire-cni/pkg/cni"
	"github.com/seguler/basewire-cni/pkg/config"
	"github.com/seguler/basewire-cni/pkg/ipam"
	"github.com/seguler/basewire-cni/pkg/k8s"
	"github.com/seguler/basewire-cni/pkg/metrics"
	"github.com/seguler/basewire-cni/pkg/netpol"
)

type bootMetrics struct {
	Timestamp         string   `json:"ts"`
	NodeName          string   `json:"node_name"`
	PodCIDR           string   `json:"pod_cidr"`
	ClusterCIDR       string   `json:"cluster_cidr"`
	ClusterCIDRSource string   `json:"cluster_cidr_source,omitempty"`
	CIDRSource        string   `json:"cidr_source"`
	LeaseName         string   `json:"lease_name,omitempty"`
	KubeconfigSource  string   `json:"kubeconfig_source,omitempty"`
	PeerPublishMode   string   `json:"peer_publish_mode,omitempty"`
	NonMasqCIDRs      []string `json:"non_masq_cidrs,omitempty"`
	VxlanIface        string   `json:"vxlan_iface"`
	VxlanIP           string   `json:"vxlan_ip"`
	VxlanMAC          string   `json:"vxlan_mac"`
	NodeIP            string   `json:"node_ip"`
	PodMTU            int      `json:"pod_mtu"`
	SNATBackend       string   `json:"snat_backend"`
	InitialPeers      int      `json:"initial_peers"`
	NetworkPolicy     bool     `json:"network_policy"`
	MetricsAddr       string   `json:"metrics_addr,omitempty"`
	KubeconfigReadyMS float64  `json:"kubeconfig_ready_ms"`
	CIDRBoundMS       float64  `json:"cidr_bound_ms"`
	DataplaneMS       float64  `json:"dataplane_ready_ms"`
	InitialSyncMS     float64  `json:"initial_sync_ms"`
	ConflistReadyMS   float64  `json:"conflist_ready_ms"`
	PeerPublishedMS   float64  `json:"peer_published_ms,omitempty"`
}

// initialPeerSyncAndWriteConflist guarantees peer routes are populated from the cluster
// BEFORE writing 10-basewire.conflist (CNI READY), bounded by syncTimeout so boot
// never blocks indefinitely on a slow API server.
func initialPeerSyncAndWriteConflist(
	ctx context.Context,
	store agent.K8sStore,
	rec *agent.Reconciler,
	conflistPath string,
	netConf config.NetConf,
	syncTimeout time.Duration,
) (nodeRV string, leaseRV string, leasesForbidden bool, syncErr error, writeErr error) {
	if store != nil && rec != nil {
		if syncTimeout <= 0 {
			syncTimeout = 3 * time.Second
		}
		syncCtx, cancel := context.WithTimeout(ctx, syncTimeout)
		defer cancel()

		var nodes []k8s.Node
		if nl, err := store.ListNodes(syncCtx); err == nil {
			nodes = nl.Items
			nodeRV = nl.Metadata.ResourceVersion
		} else {
			syncErr = err
		}

		var leases []k8s.Lease
		if ll, err := store.ListLeases(syncCtx, agent.LeaseNamespace); err == nil {
			leases = ll.Items
			leaseRV = ll.Metadata.ResourceVersion
		} else if errors.Is(err, k8s.ErrForbidden) {
			leasesForbidden = true
		}

		if len(nodes) > 0 || len(leases) > 0 {
			rec.SyncPeers(nodes, leases)
		}
	}

	writeErr = config.WriteConflistAtomically(conflistPath, netConf)
	return nodeRV, leaseRV, leasesForbidden, syncErr, writeErr
}

func main() {
	bootStart := time.Now()

	var (
		nodeName              = flag.String("node-name", envOr("NODE_NAME", ""), "Kubernetes node name (defaults to hostname)")
		clusterCIDRFlag       = flag.String("cluster-cidr", envOr("CLUSTER_CIDR", "auto"), "Cluster-wide IPv4 pod CIDR or 'auto' for auto-discovery")
		clusterCIDRFile       = flag.String("cluster-cidr-file", envOr("CLUSTER_CIDR_FILE", agent.DefaultClusterCIDRFile), "Optional file containing cluster pod CIDR for auto-discovery")
		podCIDR               = flag.String("pod-cidr", envOr("POD_CIDR", ""), "Optional explicit static node pod CIDR")
		nodeCIDRFile          = flag.String("node-cidr-file", envOr("NODE_CIDR_FILE", "/etc/basewire/node-cidr.json"), "Optional provision-time static CIDR binding JSON file")
		nodeCIDRMaskSize      = flag.Int("node-cidr-mask-size", agent.DefaultNodeCIDRMaskSize, "Per-node pod subnet prefix length (e.g. 24)")
		ipamConfigMap         = flag.String("ipam-configmap", envOr("IPAM_CONFIGMAP", agent.DefaultIPAMConfigMapName), "kube-system ConfigMap name for atomic CAS node CIDR allocation")
		nonMasqCIDRsFlag      = flag.String("non-masquerade-cidrs", envOr("NON_MASQUERADE_CIDRS", ""), "Comma-separated IPv4 CIDRs exempted from outbound SNAT masquerade")
		nonMasqCIDRsFile      = flag.String("non-masquerade-cidrs-file", envOr("NON_MASQUERADE_CIDRS_FILE", agent.DefaultNonMasqCIDRsFile), "Optional file listing IPv4 CIDRs exempted from outbound SNAT masquerade")
		kubeconfig            = flag.String("kubeconfig", envOr("KUBECONFIG", "/etc/basewire/kubeconfig,/etc/kubernetes/kubelet.conf,/var/lib/kubelet/kubeconfig"), "Comma-separated kubeconfig candidate paths (empty uses in-cluster SA)")
		conflistPath          = flag.String("conflist-path", envOr("CNI_CONFLIST_PATH", config.DefaultConflistPath), "Path to write CNI conflist once ready")
		dataDir               = flag.String("data-dir", envOr("CNI_DATA_DIR", config.DefaultDataDir), "Persistent local IPAM and hostPort state directory")
		metricsLog            = flag.String("metrics-log", envOr("CNI_METRICS_LOG", config.DefaultMetricsLog), "NDJSON latency log written by CNI plugin (empty disables)")
		metricsLogMaxBytes    = flag.Int64("metrics-log-max-bytes", config.DefaultMetricsLogMaxBytes, "Max bytes for CNI latency log before rotating to .1")
		readyFile             = flag.String("ready-file", envOr("AGENT_READY_FILE", "/run/basewire/agent-ready.json"), "Path to write structured agent boot-readiness JSON")
		vxlanIface            = flag.String("vxlan-iface", envOr("VXLAN_IFACE", "vxlan0"), "VXLAN interface name")
		vxlanID               = flag.Int("vxlan-id", 4096, "VXLAN VNI")
		vxlanPort             = flag.Int("vxlan-port", 8472, "VXLAN UDP port (8472 avoids Azure/Hyper-V 4789 conflict)")
		resyncInterval        = flag.Duration("resync-interval", 12*time.Minute, "Jittered safety full-resync interval for Watch reflectors")
		initialSyncTimeout    = flag.Duration("initial-sync-timeout", 3*time.Second, "Max time to wait for initial peer sync before writing CNI conflist")
		ipamReconcileInterval = flag.Duration("ipam-reconcile-interval", 5*time.Minute, "Interval for local IPAM & hostPort kernel orphan reconciliation")
		ipamOrphanGrace       = flag.Duration("ipam-orphan-grace", 60*time.Second, "Grace window before reclaiming an IPAM entry missing a host veth")
		enableNetPol          = flag.Bool("enable-network-policy", true, "Enable native nftables L3/L4 Kubernetes NetworkPolicy enforcement")
		metricsAddr           = flag.String("metrics-addr", envOr("METRICS_ADDR", "127.0.0.1:9490"), "HTTP listen address for /healthz, /readyz, /metrics (empty disables)")
	)
	flag.Parse()

	log.SetFlags(log.LstdFlags | log.Lmicroseconds)

	if *nodeName == "" {
		h, err := os.Hostname()
		if err != nil {
			log.Fatalf("determine hostname: %v", err)
		}
		*nodeName = strings.ToLower(strings.TrimSpace(h))
	}

	nonMasqCIDRs, err := agent.LoadNonMasqueradeCIDRs(*nonMasqCIDRsFlag, *nonMasqCIDRsFile)
	if err != nil {
		log.Fatalf("parse non-masquerade CIDRs: %v", err)
	}

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer cancel()

	// Telemetry state wired into /healthz, /readyz, /metrics from process start.
	var (
		readyFlag          atomic.Bool
		orphansReclaimed   atomic.Uint64
		watchReconnects    atomic.Uint64
		telemetryMu        sync.RWMutex
		telemetryK8s       *k8s.Client
		telemetryRec       *agent.Reconciler
		telemetryIPAM      *ipam.Store
		telemetryNetPol    *netpol.Controller
	)

	if *metricsAddr != "" {
		srv := metrics.NewServer(*metricsAddr, func() metrics.Snapshot {
			telemetryMu.RLock()
			kc := telemetryK8s
			rec := telemetryRec
			istore := telemetryIPAM
			np := telemetryNetPol
			telemetryMu.RUnlock()

			snap := metrics.Snapshot{
				Ready:                     readyFlag.Load(),
				IPAMOrphansReclaimedTotal: orphansReclaimed.Load(),
				WatchReconnectsTotal:      watchReconnects.Load(),
			}
			if rec != nil {
				snap.PeersTotal = rec.PeerCount()
			}
			if kc != nil {
				snap.K8sCertReloadsTotal = kc.CredReloadCount()
			}
			if istore != nil {
				if st, err := istore.Stats(); err == nil {
					snap.IPAMAllocated = st.Allocated
					snap.IPAMCapacity = st.Capacity
					snap.CNIAddOK = st.Ops.AddOK
					snap.CNIAddErr = st.Ops.AddErr
					snap.CNIDelOK = st.Ops.DelOK
					snap.CNIDelErr = st.Ops.DelErr
				}
			}
			if np != nil {
				ns := np.Stats()
				snap.NetPolPoliciesTotal = ns.PoliciesTotal
				snap.NetPolLocalPodsEnforced = ns.LocalPodsEnforced
				snap.NetPolReconcileDurationSec = ns.LastReconcileDuration.Seconds()
			}
			return snap
		})
		if boundAddr, err := srv.Start(ctx); err != nil {
			log.Printf("warn: metrics server failed to bind %s: %v", *metricsAddr, err)
		} else {
			log.Printf("observability server listening on http://%s (/healthz, /readyz, /metrics)", boundAddr)
		}
	}

	// Initialize hot-reloading Kubernetes client if available (non-fatal at boot if static CIDR
	// binding is present or if kubelet has not yet written /var/lib/kubelet/kubeconfig).
	var (
		k8sClient         *k8s.Client
		kubeconfigReadyMS float64
		kubeconfigSource  string
	)
	setK8sClient := func(c *k8s.Client) {
		k8sClient = c
		kubeconfigSource = c.Source()
		kubeconfigReadyMS = float64(time.Since(bootStart).Microseconds()) / 1000.0
		telemetryMu.Lock()
		telemetryK8s = c
		telemetryMu.Unlock()
	}
	if c, err := k8s.NewClient(*kubeconfig); err == nil {
		setK8sClient(c)
		log.Printf("k8s client initialized from %s in %.2fms", kubeconfigSource, kubeconfigReadyMS)
	} else {
		log.Printf("k8s client not immediately available (%v); checking static CIDR binding / retrying", err)
	}

	// Step 1: Discover ClusterCIDR (fast, bounded, supports 'auto') and resolve node pod CIDR.
	var (
		resolvedClusterCIDR string
		clusterCIDRSource   string
		cidrRes             *agent.CIDRResolution
		lastLog             time.Time
	)
	discoverClusterCIDROnce := func() (string, string, error) {
		dCtx, dCancel := context.WithTimeout(ctx, 1500*time.Millisecond)
		defer dCancel()
		var reader agent.ConfigMapReader
		if k8sClient != nil {
			reader = k8sClient
		}
		return agent.DiscoverClusterCIDR(dCtx, reader, *clusterCIDRFlag, *clusterCIDRFile, agent.DefaultConfigMapName)
	}

	for {
		cc, ccSrc, derr := discoverClusterCIDROnce()
		if derr != nil {
			log.Fatalf("invalid cluster CIDR configuration: %v", derr)
		}
		resolvedClusterCIDR, clusterCIDRSource = cc, ccSrc

		var store agent.K8sStore
		if k8sClient != nil {
			store = k8sClient
		}
		res, err := agent.ResolveNodeCIDRWithOptions(ctx, store, agent.CIDRAllocatorOptions{
			NodeName:         *nodeName,
			ClusterCIDR:      resolvedClusterCIDR,
			NodeCIDRMaskSize: *nodeCIDRMaskSize,
			ExplicitPodCIDR:  *podCIDR,
			NodeCIDRFile:     *nodeCIDRFile,
			IPAMConfigMap:    *ipamConfigMap,
		})
		if err == nil {
			cidrRes = res
			if res.ClusterCIDR != "" {
				resolvedClusterCIDR = res.ClusterCIDR
			}
			break
		}
		if ctx.Err() != nil {
			os.Exit(0)
		}
		if time.Since(lastLog) >= 3*time.Second {
			log.Printf("waiting to resolve node CIDR (cluster_cidr=%s via %s): %v", resolvedClusterCIDR, clusterCIDRSource, err)
			lastLog = time.Now()
		}
		time.Sleep(250 * time.Millisecond)
		if k8sClient == nil {
			if c, cerr := k8s.NewClient(*kubeconfig); cerr == nil {
				setK8sClient(c)
				log.Printf("k8s client became ready from %s at %.2fms", kubeconfigSource, kubeconfigReadyMS)
			}
		}
	}
	cidrBoundMS := float64(time.Since(bootStart).Microseconds()) / 1000.0
	log.Printf("node=%s cidr=%s cluster_cidr=%s(%s) source=%s lease=%s bound_ms=%.2f",
		*nodeName, cidrRes.PodCIDR, resolvedClusterCIDR, clusterCIDRSource, cidrRes.Source, cidrRes.LeaseName, cidrBoundMS)

	// Step 2: Set up local VXLAN VTEP, sysctls, and IPv4 SNAT/FORWARD rules (with nonMasqCIDRs).
	dp := agent.NewDataplane()
	localInfo, err := dp.EnsureOverlay(cidrRes.PodCIDR, resolvedClusterCIDR, nonMasqCIDRs, *vxlanIface, *vxlanID, *vxlanPort)
	if err != nil {
		log.Fatalf("EnsureOverlay failed: %v", err)
	}
	dataplaneMS := float64(time.Since(bootStart).Microseconds()) / 1000.0
	log.Printf("dataplane ready parent=%s(%d) node_ip=%s vxlan=%s ip=%s mac=%s pod_mtu=%d snat=%s non_masq=%v elapsed_ms=%.2f",
		localInfo.ParentIfName, localInfo.ParentMTU, localInfo.NodeIP, localInfo.VxlanIfName,
		localInfo.VxlanIP, localInfo.VxlanMAC, localInfo.PodMTU, localInfo.SNATBackend, nonMasqCIDRs, dataplaneMS)

	// Step 3: Initialize persistent IPAM store & run startup kernel orphan GC / live-veth rehydration.
	ipamStore, err := ipam.NewStore(*dataDir, cidrRes.PodCIDR)
	if err != nil {
		log.Fatalf("init IPAM store %s: %v", *dataDir, err)
	}
	telemetryMu.Lock()
	telemetryIPAM = ipamStore
	telemetryMu.Unlock()

	hostPortMgr := cni.NewHostPortManager(*dataDir)
	reconcileLocalIPAM := func(startup bool) {
		liveVeths, liveRoutes, err := dp.ScanLocalPodState(cidrRes.PodCIDR)
		if err != nil {
			log.Printf("warn: scan local kernel pod state failed: %v", err)
			return
		}
		grace := *ipamOrphanGrace
		res, err := ipamStore.Reconcile(liveVeths, liveRoutes, time.Now(), grace)
		if err != nil {
			log.Printf("warn: IPAM reconcile failed: %v", err)
			return
		}
		for _, ip := range res.ReclaimedIPs {
			_ = dp.DeleteOrphanPodRoute(ip)
		}
		if len(res.ReclaimedIPs) > 0 {
			orphansReclaimed.Add(uint64(len(res.ReclaimedIPs)))
		}
		if len(res.ReclaimedIPs) > 0 || len(res.RehydratedIPs) > 0 {
			log.Printf("ipam reconcile: allocated=%d/%d reclaimed=%d rehydrated=%d",
				res.Allocated, ipamStore.Capacity(), len(res.ReclaimedIPs), len(res.RehydratedIPs))
		}
		activePodIPs := make(map[string]bool, len(liveRoutes))
		for ipStr := range liveRoutes {
			activePodIPs[ipStr] = true
		}
		if pruned, perr := hostPortMgr.PruneOrphans(activePodIPs, startup); perr != nil {
			log.Printf("warn: hostPort orphan prune failed: %v", perr)
		} else if pruned > 0 {
			log.Printf("hostPort reconcile: pruned %d stale portMappings", pruned)
		}
	}
	reconcileLocalIPAM(true)

	// Step 4: Initialize peer reconciler, run bounded initial ListNodes + SyncPeers BEFORE
	// writing 10-basewire.conflist so early pods never drop cross-node traffic.
	rec := agent.NewReconciler(*nodeName, dp)
	telemetryMu.Lock()
	telemetryRec = rec
	telemetryMu.Unlock()

	netConf := config.NetConf{
		CNIVersion:         config.DefaultCNIVersion,
		Name:               config.DefaultNetworkName,
		Type:               config.DefaultPluginType,
		PodCIDR:            cidrRes.PodCIDR,
		ClusterCIDR:        resolvedClusterCIDR,
		VxlanIface:         *vxlanIface,
		MTU:                localInfo.PodMTU,
		DataDir:            *dataDir,
		MetricsLog:         *metricsLog,
		MetricsLogMaxBytes: *metricsLogMaxBytes,
	}

	var storeForInit agent.K8sStore
	if k8sClient != nil {
		storeForInit = k8sClient
	}
	initNodeRV, initLeaseRV, initLeasesForbidden, syncErr, writeErr := initialPeerSyncAndWriteConflist(
		ctx, storeForInit, rec, *conflistPath, netConf, *initialSyncTimeout,
	)
	if syncErr != nil {
		log.Printf("warn: bounded initial peer sync before conflist: %v (will complete via watch)", syncErr)
	}
	if writeErr != nil {
		log.Fatalf("WriteConflistAtomically %s: %v", *conflistPath, writeErr)
	}
	initialSyncMS := float64(time.Since(bootStart).Microseconds()) / 1000.0
	conflistReadyMS := initialSyncMS
	readyFlag.Store(true)

	bm := bootMetrics{
		Timestamp:         time.Now().UTC().Format(time.RFC3339Nano),
		NodeName:          *nodeName,
		PodCIDR:           cidrRes.PodCIDR,
		ClusterCIDR:       resolvedClusterCIDR,
		ClusterCIDRSource: clusterCIDRSource,
		CIDRSource:        cidrRes.Source,
		LeaseName:         cidrRes.LeaseName,
		KubeconfigSource:  kubeconfigSource,
		NonMasqCIDRs:      nonMasqCIDRs,
		VxlanIface:        localInfo.VxlanIfName,
		VxlanIP:           localInfo.VxlanIP.String(),
		VxlanMAC:          localInfo.VxlanMAC.String(),
		NodeIP:            localInfo.NodeIP.String(),
		PodMTU:            localInfo.PodMTU,
		SNATBackend:       localInfo.SNATBackend,
		InitialPeers:      rec.PeerCount(),
		NetworkPolicy:     *enableNetPol,
		MetricsAddr:       *metricsAddr,
		KubeconfigReadyMS: kubeconfigReadyMS,
		CIDRBoundMS:       cidrBoundMS,
		DataplaneMS:       dataplaneMS,
		InitialSyncMS:     initialSyncMS,
		ConflistReadyMS:   conflistReadyMS,
	}
	if err := writeReadyFile(*readyFile, bm); err != nil {
		log.Printf("warn: write ready file %s: %v", *readyFile, err)
	}
	bmJSON, _ := json.Marshal(bm)
	log.Printf("CNI READY: %s", string(bmJSON))

	// Periodic local IPAM + hostPort kernel reconciliation (default every 5m).
	if *ipamReconcileInterval > 0 {
		go func() {
			t := time.NewTicker(*ipamReconcileInterval)
			defer t.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-t.C:
					reconcileLocalIPAM(false)
				}
			}
		}()
	}

	// Ensure k8sClient becomes available if we booted in pure static-file VHD mode.
	for k8sClient == nil {
		if ctx.Err() != nil {
			return
		}
		if c, err := k8s.NewClient(*kubeconfig); err == nil {
			setK8sClient(c)
			bm.KubeconfigSource = kubeconfigSource
			bm.KubeconfigReadyMS = kubeconfigReadyMS
			break
		}
		time.Sleep(500 * time.Millisecond)
	}

	// Step 5: Publish own overlay metadata so remote peers can reach this node.
	var loggedNodeRestriction bool
	publishSelf := func() (string, error) {
		mode, nodeErr, err := agent.PublishOverlayMetadata(ctx, k8sClient, *nodeName, cidrRes.LeaseName, cidrRes.PodCIDR, localInfo)
		if err != nil {
			return "", err
		}
		if nodeErr != nil && !loggedNodeRestriction {
			log.Printf("node annotation patch skipped/restricted (%v); overlay metadata published via kube-system Lease (mode=%s)", nodeErr, mode)
			loggedNodeRestriction = true
		}
		return mode, nil
	}

	for {
		mode, err := publishSelf()
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			log.Printf("publish overlay metadata failed: %v (retrying in 2s)", err)
			time.Sleep(2 * time.Second)
			continue
		}
		bm.PeerPublishMode = mode
		bm.PeerPublishedMS = float64(time.Since(bootStart).Microseconds()) / 1000.0
		_ = writeReadyFile(*readyFile, bm)
		log.Printf("published overlay metadata for %s (mode=%s elapsed_ms=%.2f)", *nodeName, mode, bm.PeerPublishedMS)
		break
	}

	// Step 6: Start scalable Watch reflectors (Node, optional Lease, and NetworkPolicy Pods/NS/Policies).
	var wg sync.WaitGroup
	onReconnect := func() { watchReconnects.Add(1) }

	// Maintain latest snapshots of nodes & leases so safety resyncs reconcile cleanly without clobbering.
	var (
		peerCacheMu sync.Mutex
		cachedNodes []k8s.Node
		cachedLease []k8s.Lease
	)

	resyncMin := *resyncInterval
	resyncMax := *resyncInterval + (*resyncInterval / 3)

	nodeReflector := &k8s.Reflector[k8s.Node]{
		Name:        "nodes",
		ResyncMin:   resyncMin,
		ResyncMax:   resyncMax,
		OnReconnect: onReconnect,
		List: func(rctx context.Context) ([]k8s.Node, string, error) {
			nl, err := k8sClient.ListNodes(rctx)
			if err != nil {
				return nil, "", err
			}
			return nl.Items, nl.Metadata.ResourceVersion, nil
		},
		Watch: func(rctx context.Context, rv string, cb func(string, k8s.Node)) error {
			return k8sClient.WatchNodes(rctx, rv, func(ev string, n *k8s.Node) { cb(ev, *n) })
		},
		GetRV: func(n k8s.Node) string { return n.Metadata.ResourceVersion },
		OnReplace: func(items []k8s.Node) {
			// Refresh own metadata on safety resyncs (~10-15 min) in case annotations were cleared.
			_, _ = publishSelf()
			peerCacheMu.Lock()
			cachedNodes = items
			leasesCopy := append([]k8s.Lease(nil), cachedLease...)
			peerCacheMu.Unlock()
			added, updated, removed, errs := rec.SyncPeers(items, leasesCopy)
			if added > 0 || updated > 0 || removed > 0 || len(errs) > 0 {
				log.Printf("peer sync (nodes): total=%d added=%d updated=%d removed=%d errs=%d",
					rec.PeerCount(), added, updated, removed, len(errs))
			}
			for _, e := range errs {
				log.Printf("peer sync err: %v", e)
			}
		},
		OnEvent: func(evType string, n k8s.Node) {
			switch evType {
			case "ADDED", "MODIFIED":
				if err := rec.UpsertNode(n); err != nil {
					log.Printf("watch node upsert %s failed: %v", n.Metadata.Name, err)
				}
			case "DELETED":
				if err := rec.DeleteNode(n.Metadata.Name); err != nil {
					log.Printf("watch node delete %s failed: %v", n.Metadata.Name, err)
				}
			}
		},
	}
	_ = initNodeRV
	_ = initLeaseRV

	wg.Add(1)
	go func() {
		defer wg.Done()
		nodeReflector.Run(ctx)
	}()

	if !initLeasesForbidden {
		leaseReflector := &k8s.Reflector[k8s.Lease]{
			Name:            "leases",
			ResyncMin:       resyncMin,
			ResyncMax:       resyncMax,
			StopOnForbidden: true,
			OnReconnect:     onReconnect,
			List: func(rctx context.Context) ([]k8s.Lease, string, error) {
				ll, err := k8sClient.ListLeases(rctx, agent.LeaseNamespace)
				if err != nil {
					return nil, "", err
				}
				return ll.Items, ll.Metadata.ResourceVersion, nil
			},
			Watch: func(rctx context.Context, rv string, cb func(string, k8s.Lease)) error {
				return k8sClient.WatchLeases(rctx, agent.LeaseNamespace, rv, func(ev string, l *k8s.Lease) { cb(ev, *l) })
			},
			GetRV: func(l k8s.Lease) string { return l.Metadata.ResourceVersion },
			OnReplace: func(items []k8s.Lease) {
				peerCacheMu.Lock()
				cachedLease = items
				nodesCopy := append([]k8s.Node(nil), cachedNodes...)
				peerCacheMu.Unlock()
				added, updated, removed, errs := rec.SyncPeers(nodesCopy, items)
				if added > 0 || updated > 0 || removed > 0 || len(errs) > 0 {
					log.Printf("peer sync (leases): total=%d added=%d updated=%d removed=%d errs=%d",
						rec.PeerCount(), added, updated, removed, len(errs))
				}
			},
			OnEvent: func(evType string, l k8s.Lease) {
				switch evType {
				case "ADDED", "MODIFIED":
					if err := rec.UpsertLease(l); err != nil {
						log.Printf("watch lease upsert %s failed: %v", l.Metadata.Name, err)
					}
				case "DELETED":
					if err := rec.DeleteLease(l); err != nil {
						log.Printf("watch lease delete %s failed: %v", l.Metadata.Name, err)
					}
				}
			},
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			leaseReflector.Run(ctx)
		}()
	}

	if *enableNetPol {
		npCtrl := netpol.NewController(
			*nodeName,
			[]string{localInfo.NodeIP.String(), localInfo.VxlanIP.String()},
			nil,
			75*time.Millisecond,
		)
		telemetryMu.Lock()
		telemetryNetPol = npCtrl
		telemetryMu.Unlock()

		wg.Add(1)
		go func() {
			defer wg.Done()
			npCtrl.Run(ctx)
		}()

		podReflector := &k8s.Reflector[k8s.Pod]{
			Name:        "pods",
			ResyncMin:   resyncMin,
			ResyncMax:   resyncMax,
			OnReconnect: onReconnect,
			List: func(rctx context.Context) ([]k8s.Pod, string, error) {
				pl, err := k8sClient.ListPods(rctx)
				if err != nil {
					return nil, "", err
				}
				return pl.Items, pl.Metadata.ResourceVersion, nil
			},
			Watch: func(rctx context.Context, rv string, cb func(string, k8s.Pod)) error {
				return k8sClient.WatchPods(rctx, rv, func(ev string, p *k8s.Pod) { cb(ev, *p) })
			},
			GetRV:     func(p k8s.Pod) string { return p.Metadata.ResourceVersion },
			OnReplace: npCtrl.SyncPods,
			OnEvent: func(evType string, p k8s.Pod) {
				switch evType {
				case "ADDED", "MODIFIED":
					npCtrl.UpsertPod(p)
				case "DELETED":
					npCtrl.DeletePod(p)
				}
			},
		}
		nsReflector := &k8s.Reflector[k8s.Namespace]{
			Name:        "namespaces",
			ResyncMin:   resyncMin,
			ResyncMax:   resyncMax,
			OnReconnect: onReconnect,
			List: func(rctx context.Context) ([]k8s.Namespace, string, error) {
				nl, err := k8sClient.ListNamespaces(rctx)
				if err != nil {
					return nil, "", err
				}
				return nl.Items, nl.Metadata.ResourceVersion, nil
			},
			Watch: func(rctx context.Context, rv string, cb func(string, k8s.Namespace)) error {
				return k8sClient.WatchNamespaces(rctx, rv, func(ev string, ns *k8s.Namespace) { cb(ev, *ns) })
			},
			GetRV:     func(ns k8s.Namespace) string { return ns.Metadata.ResourceVersion },
			OnReplace: npCtrl.SyncNamespaces,
			OnEvent: func(evType string, ns k8s.Namespace) {
				switch evType {
				case "ADDED", "MODIFIED":
					npCtrl.UpsertNamespace(ns)
				case "DELETED":
					npCtrl.DeleteNamespace(ns)
				}
			},
		}
		npReflector := &k8s.Reflector[k8s.NetworkPolicy]{
			Name:        "networkpolicies",
			ResyncMin:   resyncMin,
			ResyncMax:   resyncMax,
			OnReconnect: onReconnect,
			List: func(rctx context.Context) ([]k8s.NetworkPolicy, string, error) {
				npl, err := k8sClient.ListNetworkPolicies(rctx)
				if err != nil {
					return nil, "", err
				}
				return npl.Items, npl.Metadata.ResourceVersion, nil
			},
			Watch: func(rctx context.Context, rv string, cb func(string, k8s.NetworkPolicy)) error {
				return k8sClient.WatchNetworkPolicies(rctx, rv, func(ev string, pol *k8s.NetworkPolicy) { cb(ev, *pol) })
			},
			GetRV:     func(pol k8s.NetworkPolicy) string { return pol.Metadata.ResourceVersion },
			OnReplace: npCtrl.SyncPolicies,
			OnEvent: func(evType string, pol k8s.NetworkPolicy) {
				switch evType {
				case "ADDED", "MODIFIED":
					npCtrl.UpsertPolicy(pol)
				case "DELETED":
					npCtrl.DeletePolicy(pol)
				}
			},
		}

		for _, runFn := range []func(){
			func() { podReflector.Run(ctx) },
			func() { nsReflector.Run(ctx) },
			func() { npReflector.Run(ctx) },
		} {
			fn := runFn
			wg.Add(1)
			go func() {
				defer wg.Done()
				fn()
			}()
		}
	}

	<-ctx.Done()
	wg.Wait()
	log.Printf("basewire-agent shutting down cleanly (existing pod dataplane preserved)")
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func writeReadyFile(path string, bm bootMetrics) error {
	if path == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(bm, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

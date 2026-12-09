# BaseWire Feature Parity & Upstream SIG-Network Roadmap

**BaseWire** (`basewire`) starts from a proven, minimal foundation: **image-baked zero-DaemonSet boot (`0–1 s` post-registration)**, **~13–15 MB agent RSS**, **zero underlay pod IPs**, and **`7×–55×` faster `CNI ADD`** compared to stock AKS Azure CNI Overlay (see [`docs/BENCHMARK-VS-AZURE-OVERLAY.md`](BENCHMARK-VS-AZURE-OVERLAY.md) and [`docs/BENCHMARK-VS-CILIUM.md`](BENCHMARK-VS-CILIUM.md)).

Before recommending BaseWire for broad production Kubernetes workloads, our goal is to **close both the enterprise AKS/Cilium parity gap and upstream Kubernetes SIG-Network / CNI specification evolution** without giving back the fast-boot, low-memory, zero-JIT-IPAM advantages.

---

## 1. Feature Parity Matrix (BaseWire Today vs. Target GA vs. AKS Cilium Overlay)

| Category | Capability | BaseWire Today (Preview) | BaseWire Target GA | Stock AKS Azure CNI Overlay + Cilium |
|---|---|---|---|---|
| **Boot & Provisioning** | Image-baked zero-DaemonSet node boot | **Yes** (`0 s` post-registration via PIS) | **Yes** (PIS + Packer/AgentBaker VHD) | No (`+46–51 s`, `632.5 MB` boot pull) |
| **CNI Spec** | CNI `1.1.0` (`STATUS` + `GC` commands) | **Yes — Implemented & Unit-Verified** (`0.4.0` / `1.0.0` / `1.1.0`, `STATUS` error `50` + `GC` `cni.dev/valid-attachments`) | **Yes** (Milestone 1 — `STATUS` + `GC`) | `0.3.1` / `1.0.0` |
| **IPAM & Underlay** | Zero underlay IPv4 exhaustion (private overlay) | **Yes** (`/24` per node, 0 pod underlay IPs) | **Yes** | **Yes** (`NodeNetworkConfig` `/24` per node) |
| **IPAM & Underlay** | Zero runtime daemon/control-plane RPC on `CNI ADD` | **Yes** (`remote_calls: 0`, local `flock` bitmap) | **Yes** | Local RPC (`azure-ipam` → `azure-cns` → `cilium-agent`) |
| **IPAM & Underlay** | Multi-subnet / >254-node collision-free CIDR allocation | **Yes — Live AKS Validated** (Atomic `ConfigMap` CAS + stale-node GC + `/12` support) | **Yes** (Milestone 1) | **Yes** (AKS control plane + CNS) |
| **Dataplane** | Pod-to-Pod (same-node & cross-node) | **Yes** (VXLAN UDP/8472, `mtu 1450`) | **Yes** (VXLAN + optional native route mode) | **Yes** (Azure SDN native overlay, `mtu 1500`) |
| **Dataplane** | `ClusterIP` / `NodePort` / `LoadBalancer` / `hostPort` & `kube-proxy` `nftables` GA Service KEPs | **Yes — Live AKS Validated** (`kube-proxy` `nftables` + native `nftables` `hostPort`) | **Yes** (Milestone 1 — KEP-3866/5343/6032, KEP-1880, KEP-4444 verified) | **Yes** (eBPF `kube-proxy` replacement) |
| **Dataplane** | Non-masquerade CIDRs (`ip-masq-agent` parity) & `--cluster-cidr=auto` | **Yes — Live AKS Validated** (`--non-masquerade-cidrs`, `--cluster-cidr=auto`) | **Yes** | **Yes** |
| **Dataplane** | Dual-Stack IPv4 + IPv6 | No | **Yes** (Milestone 2) | **Yes** |
| **AI / GPU Networking** | `DRANET` secondary RDMA/InfiniBand coexistence & Hermetic Pods (KEP-6313) | Untested | **Yes** (Milestone 2 — explicit coexistence + AKS guide) | Partial / custom config |
| **Security & Policy** | Kubernetes `NetworkPolicy` (L3/L4) | **Upstream Conformance Validated** (`ip basewire_netpol` native `nftables`, `47/47` executable `Netpol` + `29/29` E2E) | **Yes** (Milestone 1 — `nftables` controller) | **Yes** (eBPF) |
| **Security & Policy** | Upstream `ClusterNetworkPolicy` (`v1alpha2`, unified `Admin` + `Baseline` tiers) | No | **Yes** (Milestone 2 — `ip basewire_netpol`) | Partial (`CiliumClusterwideNetworkPolicy`) |
| **Security & Policy** | L7 / FQDN Policy (`CiliumNetworkPolicy`) | No | Out of scope (defer to service mesh / Cilium) | **Yes** |
| **Security & Policy** | Optional Wire Encryption | No | **Yes** (Milestone 2 — WireGuard) | **Yes** (WireGuard / IPsec) |
| **Scale & Reliability** | 1,000+ node Watch reflector, incremental delta netlink & cert hot-reload | **Yes — Live AKS Validated** (`Reflector[T]`, `410 Gone` relist, dynamic TLS/token reload, pre-conflist sync) | **Yes** (Milestone 1 — Informer + delta netlink) | **Yes** |
| **Scale & Reliability** | Persistent IPAM, crash/reboot orphan veth/route/hostPort GC & rotated logs | **Yes — Live AKS Validated** (`/var/lib/basewire`, 60 s grace orphan GC, live-veth rehydration, `10 MiB` rotated log) | **Yes** (Milestone 1 — startup reconciler + CNI `1.1.0` `GC`) | **Yes** |
| **Scale & Reliability** | Binary failure remediation, hang watchdog, drift self-healing & A/B rollback | Crash restart only (`Restart=always`, zero-drop kernel state) | **Yes** (Milestone 2 — `systemd` `Type=notify`/`WatchdogSec=30s`, drift repair + NPD/Auto-Repair, A/B `current`/`previous` rollback, emergency hotfix) | DaemonSet pod restart + liveness probe + image rollout |
| **Enterprise & Distros** | `kubeadm`, AKS (Private, Custom VNet/NSG, UDR/Firewall, Proxy, Custom DNS), EKS | AKS default VNet + SNAT + `--non-masquerade-cidrs`; distro-agnostic kubeconfig paths | **Yes** (Milestone 2 — full matrix tested) | **Yes** (AKS) |
| **Enterprise & Distros** | Multi-OS & Multi-Arch (Ubuntu 24.04, Azure Linux 3.0, `amd64` + `arm64`) | Ubuntu 24.04 `amd64` validated; `arm64` static builds in CI | **Yes** (Milestone 2) | **Yes** |
| **Observability** | Prometheus `/metrics`, `/healthz`, `/readyz`, drop/flow diagnostics | **Yes — Live AKS Validated** (`127.0.0.1:9490` `/healthz`, `/readyz`, `/metrics` + rotated NDJSON) | **Yes** (Milestone 1 & 2) | **Yes** (Hubble + Prometheus/Geneva) |
| **Quality Bar** | Kubernetes `sig-network` conformance & scale soak suite | **`47/47` `[sig-network] [Conformance]` + `47/47` executable `Netpol`** ([`docs/CONFORMANCE.md`](CONFORMANCE.md)); scale soak pending | **Yes** (Milestone 3) | **Yes** |

---

## 2. Prioritized Engineering Milestones

### Milestone 1 — Core Production Reliability, CNI `1.1.0` & `kube-proxy` `nftables` Parity *(Core 7 Items Complete & Live AKS E2E Validated; CNI `1.1.0` & Service KEP Verification Tracked)*

**Goal**: Make BaseWire rock-solid on large clusters (1,000+ nodes), enforce standard Kubernetes L3/L4 `NetworkPolicy`, adopt CNI Spec `1.1.0` lifecycle hooks, verify upstream `kube-proxy` `nftables` GA Service features, and expose first-class operational telemetry.

1. **[Done] Kubernetes `NetworkPolicy` (L3/L4) via Lightweight `nftables` Controller (`pkg/netpol/`)**
   - Watches `NetworkPolicy`, `Namespace`, and `Pod` objects via scalable `Reflector[T]` watches and compiles ingress/egress rules for local pods into atomic `table ip basewire_netpol` replacements (`forward`/`input` priority `filter + 10`, debounced 75 ms + SHA-256 hash dedup).
   - Supports `policyTypes` defaulting, `podSelector`, `namespaceSelector`, combined AND/OR peer matching, `ipBlock` + `except`, `endPort` ranges, named ports resolved per target pod, empty-rule default-deny, multi-policy union, and always-allowed node host traffic for kubelet probes.
2. **[Done] Scalable Watch Reflector, Kubelet TLS Cert Hot-Reload & `CNI READY` Ordering (`pkg/k8s/`, `cmd/basewire-agent/`)**
   - Dynamic `tls.Config.GetClientCertificate`, mtime-checked kubeconfig/cert/key/token/CA hot-reloading, and single retry on HTTP `401 Unauthorized` so automatic kubelet cert rotation (`kubelet-client-current.pem`) never interrupts watches.
   - `ResourceVersion`-tracked `Watch` reflectors with incremental `Upsert`/`Delete` netlink updates, automatic `410 Gone` relist, exponential backoff with jitter, jittered ~12 min safety resync, and bounded pre-conflist initial `ListNodes + SyncPeers`.
3. **[Done] Multi-Subnet & >254-Node Collision-Free CIDR Allocation (`pkg/agent/reconciler.go`)**
   - Atomic `ConfigMap` CAS allocator (`kube-system/basewire-ipam-state`) using `metadata.resourceVersion` optimistic concurrency, stale-node GC against live `NodeList`, and configurable `--node-cidr-mask-size` across `/12`–`/16` cluster CIDRs (with `Lease` fallback on `403` and hardened full-4-byte FNV-1a node-IP fallback with mandatory uniqueness verification).
4. **[Done] Persistent IPAM, Kernel Orphan GC, Native `hostPort` & Rotated CNI Metrics Log (`pkg/ipam/`, `pkg/cni/`)**
   - Persists IPAM & `hostPort` state in `/var/lib/basewire` across agent restarts; startup + periodic (5 min) reconciler reclaims orphan IPAM entries older than 60 s, deletes orphaned `/32` routes, rehydrates live `bw*` pod IPs to prevent duplicates, and prunes orphaned `ip basewire_hostport` rules.
   - Native `nftables` `portMappings` capability advertised directly in `10-basewire.conflist`; `/var/log/basewire-cni.log` rotated safely at `10 MiB` (`.1` backup).
5. **[Done] `--cluster-cidr=auto`, `--non-masquerade-cidrs` & Prometheus `/metrics` + `/healthz` + `/readyz` (`pkg/agent/discover.go`, `pkg/metrics/`)**
   - Auto-discovers cluster pod CIDR via flag/env (`BASEWIRE_CLUSTER_CIDR`)/file -> `kube-system/basewire-config` -> `kube-system/kube-proxy` -> running `kube-proxy` `/proc/*/cmdline` -> default `10.244.0.0/16`.
   - Exempts `--non-masquerade-cidrs` / `/etc/basewire/non-masq-cidrs` from SNAT masquerade.
   - Serves `/healthz`, `/readyz`, and Prometheus text `/metrics` on `127.0.0.1:9490` (`basewire_ready`, `basewire_peers_total`, `basewire_ipam_allocated`, `basewire_ipam_capacity`, `basewire_ipam_orphans_reclaimed_total`, `basewire_netpol_policies_total`, `basewire_netpol_local_pods_enforced`, `basewire_netpol_reconcile_duration_seconds`, `basewire_watch_reconnects_total`, `basewire_k8s_cert_reloads_total`, `basewire_cni_ops_total`).
6. **[Done] CNI Spec `1.1.0` (`STATUS` + `GC` commands) (`cmd/basewire/`, `pkg/cni/`, `pkg/ipam/`, `pkg/config/`)**
   - Bumped `10-basewire.conflist` to `cniVersion: "1.1.0"` with `cniVersions: ["0.4.0", "1.0.0", "1.1.0"]` and wired `skel.PluginMainFuncs` + `version.PluginSupports("0.4.0", "1.0.0", "1.1.0")`.
   - Implemented sub-millisecond local `CmdStatus` (`CNI_COMMAND=STATUS`): verifies `vxlan0` (or configured `vxlanIface`) is `UP` and local IPAM is readable with `>= 1` free IP, returning compliant CNI JSON error code `50` (`STATUS_UNAVAILABLE`) on stdout when unavailable so `containerd`/`kubelet` immediately surface an accurate `NetworkPluginNotReady` reason.
   - Implemented deterministic, idempotent `CmdGC` (`CNI_COMMAND=GC`): parses `cni.dev/valid-attachments`, releases stale IPAM allocations under `flock` (preserving live kernel-rehydrated `rehydrated-*` veths), cleans up dangling `bw*` veths and `/32` host routes, and prunes orphaned `ip basewire_hostport` rules with zero `nft` calls on no-op runs.
7. **[Done — Simulated 1,000-Node Scale Benchmarks] Peer Reconcile & `NetworkPolicy` Scale Suite (`pkg/agent/scale_test.go`, `pkg/netpol/scale_test.go`)**
   - Indexed `pkg/netpol/evaluator.go` by namespace (`podsByNS`) with per-policy rule peer caching to eliminate `O(LocalPods × Policies × AllPods)` scans.
   - Measured with `go test -run=^$ -bench=. -benchmem ./pkg/agent ./pkg/netpol` (Intel Core Ultra 7 165H):
     - `BenchmarkSyncPeers1000Initial`: **`1.60 ms/op`** (`1.41 MB/op`, `7,049 allocs/op`) for 1,000 nodes (999 remote peers)
     - `BenchmarkSyncPeers1000SteadyState`: **`1.19 ms/op`** (`476 KB/op`, `10,999 allocs/op`, 0 netlink writes)
     - `BenchmarkIncrementalUpsertDeletePeer1000`: **`668.7 ns/op`** (`112 B/op`, `7 allocs/op`, `O(1)` incremental Watch event)
     - `BenchmarkNetPolEvaluate50Local200Pol1000Pods`: **`19.3 ms/op`** (`8.18 MB/op`, `49,919 allocs/op`)
     - `BenchmarkNetPolEvaluateAndRender50Local200Pol1000Pods`: **`22.2 ms/op`** (`9.60 MB/op`, `59,322 allocs/op`)
8. **[Partially Done] `kube-proxy` `nftables` & GA Service Feature Verification**
   - Explicitly validate BaseWire alongside upstream `kube-proxy` `nftables` (KEP-3866 / KEP-5343 / KEP-6032), **Multiple Service CIDRs** (`ServiceCIDR` / `IPAddress`, KEP-1880), and **Traffic Distribution** (`PreferClose` / `PreferSameZone` / `PreferSameNode`, KEP-4444) under `sig-network` conformance.

**Milestone 1 Exit Criteria**:
- [x] Live AKS E2E validation of Kubernetes `NetworkPolicy` (`47/47` executable upstream `Netpol` specs + `29/29` E2E checks: ingress/egress, `ipBlock`+`except`, namespace/pod selectors AND/OR, `endPort`, named ports, kubelet probes), `hostPort`, `ConfigMap` CAS multi-node allocation + stale-node GC, `--cluster-cidr=auto`, `--non-masquerade-cidrs`, persistent IPAM orphan GC + live-veth rehydration, live kubelet cert symlink hot-reload, bounded 10 MiB log rotation, and `/metrics` (see [`docs/VALIDATION.md`](VALIDATION.md) Part 0 and [`docs/CONFORMANCE.md`](CONFORMANCE.md)).
- [x] Live agent RSS verified at **`12.8–14.9 MB`** (`94.4–95.4 MB` combined with `kube-proxy`, well below the `< 60 MB` agent RSS target; `12.8–12.9 MiB` held steady after 111 upstream conformance specs).
- [x] Upstream Kubernetes `v1.36.5` `[sig-network] [Conformance]` (`47/47`), Multiple Service CIDRs (`ServiceCIDR` / `IPAddress`, KEP-1880), and live `trafficDistribution: PreferSameNode` (KEP-4444) validated end-to-end ([`docs/CONFORMANCE.md`](CONFORMANCE.md)); multi-zone `TrafficDistribution` and `kube-proxy` `nftables`-mode conformance pass remain tracked.
- [x] CNI `1.1.0` `STATUS` + `GC` implemented and unit-verified (`VERSION` `0.4.0`/`1.0.0`/`1.1.0`, `STATUS` healthy / IPAM exhausted / overlay down -> error `50`, `GC` valid attachments / `hostPort` / rehydrated-veth safety / idempotency); live `containerd` `STATUS`/`GC` exercise will run on the next cluster validation pass.
- [x] Simulated 1,000-peer watch/reconcile & 200-policy `NetworkPolicy` scale benchmarks implemented and passing (`1.60 ms` initial sync, `669 ns` incremental upsert+delete, `22.2 ms` NetPol evaluate+render); live 100+ node & hard VM power-cycle soak tests remain tracked in Milestone 3.

---

### Milestone 2 — Enterprise Networking, `ClusterNetworkPolicy` & AI/GPU `DRANET` Parity

**Goal**: Support upstream cluster-scoped policy, AI/GPU multi-NIC RDMA coexistence, and every major enterprise Kubernetes / AKS networking topology, OS, and architecture.

1. **Upstream `ClusterNetworkPolicy` (`v1alpha2`, Unified `Admin` + `Baseline` Tiers)**
   - Watch `clusternetworkpolicies.policy.networking.k8s.io` via the existing `Reflector[T]` infrastructure (gracefully no-oping when the CRD is not installed).
   - Compile non-overridable **`Admin`** tier guardrails (`Accept` / `Deny` / `Pass` evaluated *before* namespace `NetworkPolicy` chains) and cluster-wide **`Baseline`** fallback rules (evaluated *after* namespace `NetworkPolicy` chains) directly into `ip basewire_netpol` with zero extra daemons.
2. **AI / GPU `DRANET` Coexistence & Hermetic Pods (KEP-6313)**
   - Verify that `ip basewire`, `ip basewire_netpol`, and `ip basewire_hostport` nftables hooks strictly match BaseWire pod CIDRs / `bw*` interfaces and never interfere with secondary RDMA / InfiniBand / RoCE interfaces injected by **`DRANET`** (`Dynamic Resource Allocation` for networking).
   - Validate **Hermetic Pods (KEP-6313)** opt-out pods that intentionally bypass default cluster networking while sharing nodes with standard BaseWire pods.
   - Publish an end-to-end **BaseWire + DRANET on AKS** reference guide covering GPU/AI node pools with zero-overhead primary pod networking + line-rate secondary RDMA fabrics.
3. **Dual-Stack IPv4 + IPv6 Support**
   - Allocate both IPv4 (`/24`) and IPv6 (`/64` or `/80`) per-node overlay CIDRs; configure dual-stack veth addresses, IPv6 neighbor/FDB/routes over VXLAN, and `table inet basewire` (`ip` + `ip6` SNAT and `FORWARD` rules).
   - Validate dual-stack `ClusterIP`, `LoadBalancer`, and CoreDNS alongside `kube-proxy` `nftables`.
4. **Optional Wire Encryption (WireGuard)**
   - Add an opt-in `--encryption=wireguard` mode managing a kernel `wg0` interface + node public-key exchange via `Node` annotations (`basewire.io/wg-pubkey`), encrypting pod-to-pod cross-node traffic with minimal CPU/RAM overhead and automatic MTU adjustment (`1420 B` / `1390 B`).
5. **Full Enterprise & AKS Topology Validation Matrix**
   - Validate end-to-end and document exact prerequisites for:
     - **Private AKS clusters** (private API server endpoint, no public outbound IP)
     - **Custom VNet & custom NSGs** (explicit UDP/8472 intra-VNet rule validation)
     - **User-Defined Routes (UDR) + Azure Firewall** (`--outbound-type userDefinedRouting`)
     - **HTTP/HTTPS Proxy** clusters (`--http-proxy-config`, ensuring `NO_PROXY` covers pod/service CIDRs and kubelet/API server)
     - **Custom VNet DNS servers** & split-horizon Private DNS zones
     - **`kubeadm` and EKS** reference setups using the built-in `/etc/kubernetes/kubelet.conf` and `/var/lib/kubelet/kubeconfig` search paths
6. **Flow Visibility & Drop Diagnostics**
   - Add `nftables` counter/trace/NFLOG-based drop diagnostics CLI (`basewire-agent debug` or `basewire-diag`) to inspect live peer FDB/routes, IPAM utilization, policy drop counters, and per-pod veth health without SSH guesswork.
7. **Multi-OS & Multi-Arch Matrix**
   - Validate live image builds and E2E suites across:
     - **Ubuntu 24.04 LTS** (`amd64` & `arm64`)
     - **Azure Linux 3.0** (`amd64` & `arm64`) — verify `nftables`, `systemd-networkd`/`.link` rules, `sysctl`, and SELinux/AppArmor compatibility.
8. **Binary Failure Remediation, Self-Healing, A/B Rollback & Day-2 Hotfix Path**
   - **Hang / Deadlock Remediation (`systemd` Watchdog)**: Upgrade `basewire-agent.service` from `Type=simple` to `Type=notify` with `WatchdogSec=30s` and `sd_notify` liveness heartbeats tied directly to the reconciler/watch loop so wedged or deadlocked processes are automatically killed and restarted (going beyond the current `Restart=always` crash-only restart).
   - **Dataplane Drift Self-Healing & Node Problem Integration**: Periodically verify `vxlan0`, `nftables` base/netpol tables, and `10-basewire.conflist` integrity and auto-repair drift; expose persistent crash-loop/remediation failures via Node Problem Detector (NPD) / `NetworkUnavailable=True` `NodeCondition` + CNI `1.1.0` `STATUS` error `50` so AKS Node Auto-Repair can automatically remediate persistently broken nodes.
   - **A/B Binary Slots & Atomic Crash-Loop Rollback**: Maintain `current` / `previous` (last-known-good) symlinks for `/opt/cni/bin/basewire` and `/usr/local/bin/basewire-agent` with `OnFailure=` / `StartLimitBurst` automatic rollback and post-upgrade `/readyz` + `CNI STATUS` verification, so a corrupted or regressing VHD/hotfix binary automatically reverts to the last known-good version.
   - **Out-of-Band Emergency Hotfix Path**: Support a lightweight, on-demand DaemonSet or node updater (only deployed during emergency CVE/bug hotfixes — never running during normal cluster operation) that verifies SHA-256 + Cosign signature, atomically swaps the A/B slot, validates `/readyz` + `CNI STATUS`, and auto-rolls back on failure without requiring a full node-pool re-image, alongside standard PIS version rollouts and AgentBaker/Packer VHD upgrades.

**Milestone 2 Exit Criteria**:
- Green automated E2E runs across Ubuntu 24.04 + Azure Linux 3.0 (`amd64` & `arm64`), `ClusterNetworkPolicy` `v1alpha2`, `DRANET` / KEP-6313 coexistence, enterprise AKS topologies (Private, UDR/Firewall, Custom NSG, Dual-Stack, WireGuard), and fault-injection tests verifying `systemd` watchdog hang recovery, dataplane drift self-healing, NPD / `CNI STATUS` error `50` signaling, and atomic A/B crash-loop rollback + emergency hotfix verification.

---

### Milestone 3 — Conformance & GA Quality Bar

**Goal**: Meet Kubernetes upstream and enterprise production quality, security, and reliability bars before any public GA release.

1. **Full Kubernetes `sig-network` Conformance**
   - Run upstream `sonobuoy` / Kubernetes `e2e.test --ginkgo.focus="\[sig-network\]"` (Services, `EndpointSlices`, `SessionAffinity`, `ExternalTrafficPolicy=Local`, `HostPort`, `NetworkPolicy`, `ClusterNetworkPolicy`, DNS, dual-stack, Multiple Service CIDRs, Traffic Distribution) and publish exact pass/skip logs.
2. **Scale, Churn & Failure-Injection Soak Suite**
   - **Node scale stress**: 0 → 100+ node scale-out and scale-in; measure `Node Created → Ready` p50/p95/p99 and peer route convergence time.
   - **High pod churn**: Continuous create/delete cycles (1,000+ pod lifecycles/node) verifying zero IPAM leaks, zero `CNI ADD` errors, and flat memory RSS.
   - **Chaos & resilience**: API server partition (existing pod traffic uninterrupted, new local pods still start via local IPAM), simultaneous agent restarts under load, `kube-proxy` restarts, and node reboots.
3. **Supply-Chain Security & Release Hardening**
   - Signed GitHub Release artifacts (Cosign / SLSA provenance + `SHA256SUMS`), SPDX SBOM generation, automated `govulncheck` + Trivy scans in CI, and independent security review of RBAC, netlink privilege scope, and image baking scripts.
4. **AKS Production Integration Track**
   - Document and align with AgentBaker (`vhdbuilder/packer/components.json` + CSE static CIDR handoff) and AKS control plane `Node.spec.podCIDR` / native overlay route integration (see [`docs/VHD-BAKING.md`](VHD-BAKING.md)).

---

## 3. Non-Goals (Intentional Boundaries)

To keep BaseWire fast, small (~13 MB), and predictable, the following remain intentional non-goals:
- **L7 HTTP/gRPC/Kafka application-layer policy or service mesh sidecar/eBPF features** — workloads needing L7/FQDN policy or Hubble-grade L7 telemetry should use **Cilium** or a dedicated service mesh.
- **Per-pod cloud underlay NIC / secondary IP allocation (Azure CNI Dynamic/Legacy, AWS VPC CNI)** — BaseWire is strictly a lightweight overlay CNI designed to avoid underlay IP exhaustion and runtime cloud-controller/DNC calls.

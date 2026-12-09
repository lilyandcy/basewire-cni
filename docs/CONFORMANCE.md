# Upstream Kubernetes `sig-network` Conformance Report

This document records the upstream Kubernetes `v1.36.5` `sig-network` conformance and `NetworkPolicy` validation of **BaseWire** (`basewire`) running on a 3-node image-baked AKS cluster (`--network-plugin none`, zero CNI DaemonSets).

---

## 1. Test Environment

| Property | Value |
|---|---|
| **Conformance Image** | `registry.k8s.io/conformance:v1.36.5` (official upstream `ginkgo` + `e2e.test`, 7,579 total specs) |
| **Kubernetes Version** | `v1.36.5` (AKS BYO CNI, `--network-plugin none --pod-cidr 10.244.0.0/16 --enable-aad`) |
| **Region / Compute** | `westus3`, 3 × `Standard_D2s_v5` (6 vCPUs total, single availability zone) |
| **Node OS / Kernel / Runtime** | Ubuntu 24.04.5 LTS, Linux `6.8.0-1073-azure`, `containerd://2.3.7-4` |
| **CNI Deployment** | Baked AKS Prepared Image Specification (`basewire-pis` `v1`) — **0 CNI DaemonSets** (only `deploy/k8s/basewire-rbac.yaml`) |
| **`kube-proxy` Mode** | `iptables` mode (`--cluster-cidr=10.244.0.0/16 --detect-local-mode=ClusterCIDR`; AKS stock `kube-proxy` DaemonSet on this cluster) |
| **Node Pod CIDRs** | 3 unique `/24` subnets via `kube-system/basewire-ipam-state` CAS (`10.244.0.0/24`, `10.244.1.0/24`, `10.244.2.0/24`) |
| **Runner Invocation** | In-cluster `conformance/conf-runner` Pod with `cluster-admin` ServiceAccount (`--provider=local --num-nodes=3`) |

---

## 2. Executive Summary

| Suite | Focus / Scope | Matched | Executed | Passed | Failed | Skipped | Wall Time |
|---|---|---:|---:|---:|---:|---:|---:|
| **Suite A** | Official `[sig-network]` `[Conformance]` | 47 | 47 | **47 (100%)** | **0** | 0 | `94.7 s` (`1m41.6s`) |
| **Suite B (Executable)** | Upstream `[sig-network]` `Netpol` (TCP, UDP, `ipBlock`, `endPort`, named ports, `protocol: SCTP` isolation/non-TCP) | 47 | 47 | **47 (100%)** | **0** | 0 | `691.5 s` *(combined)* |
| **Suite B (Kernel SCTP)** | `[Feature:SCTPConnectivity]` `Netpol` (live SCTP sockets) | 3 | 3 | 0 | 3 *(env: no kernel SCTP)* | 0 | *(included above)* |
| **Suite C** | Targeted GA Networking (`HostPort`, `ServiceCIDR`/`IPAddress`, `SessionAffinity`, `ExternalTrafficPolicy=Local`, `TrafficDistribution`) | 20 | 14 | **13** | **1** *(VXLAN + `kube-proxy` local short-circuit)* | 6 *(single-zone pool)* | `179.0 s` (`3m03.5s`) |
| **Direct Check** | KEP-4444 `trafficDistribution: PreferSameNode` (3-node live Service) | 1 | 1 | **1 (20/20 local)** | **0** | 0 | `<10 s` |

**Headline takeaways:**
- **47 / 47 (100%)** official Kubernetes `v1.36.5` `[sig-network] [Conformance]` specs passed on the first run with zero failures and zero skips.
- **47 / 47 (100%)** executable upstream Kubernetes `NetworkPolicy` (`Netpol`) truth-table specs passed on the first run against BaseWire's native `nftables` engine (`ip basewire_netpol`) — including pod-to-self, loopback, `podSelector`, `namespaceSelector`, combined AND/OR peers, `ipBlock` + `except`, `endPort` ranges, named ports, UDP, egress + DNS, multi-policy updates/deletions, and both `protocol: SCTP` isolation / non-TCP specs.
- **1 real multi-node boot bug caught and fixed during 3-node PIS provisioning**: simultaneous pre-kubelet `ConfigMap` CIDR boot-GC race (`pkg/agent/reconciler.go`, fixed with `DefaultConfigMapGCGrace = 3m` + regression unit test, re-verified live on all 3 nodes).
- **Post-conformance resource & cleanliness check (after 111 upstream specs)**: `basewire-agent` held flat at **`12.8–12.9 MiB` RSS** across all 3 nodes with **`0`** orphan IP reclaims, **`0`** leftover `nftables` `basewire_netpol` rules, and **`0`** leftover `basewire_hostport` rules.

---

## 3. Suite-by-Suite Breakdown & Exact Commands

### Suite A — Official `[sig-network]` `[Conformance]` (**47 / 47 Passed**)

Dry-run confirmed **47** total matching `[sig-network].*\[Conformance\]` specs in `v1.36.5` (including `0` `[Serial]` specs and `0` skipped even without `--skip`):

```bash
/usr/local/bin/ginkgo --nodes=4 --no-color \
  --focus='\[sig-network\].*\[Conformance\]' \
  --skip='\[Serial\]|\[Disruptive\]|\[IPv6\]|\[Feature:IPv6DualStack\]' \
  --junit-report=/tmp/suite-a-junit.xml \
  /usr/local/bin/e2e.test -- --provider=local --num-nodes=3
```

**Result:**
```text
SUCCESS! -- 47 Passed | 0 Failed | 0 Pending | 7532 Skipped
Ginkgo ran 1 suite in 1m41.575349188s
```

Covers upstream Services (`ClusterIP`, `NodePort`, `ExternalName`, `Headless`, `EndpointSlices`, `SessionAffinity`, port updates, hairpinning), `DNS` (cluster & custom search), `Networking` (same-node & cross-node pod-to-pod TCP/UDP/HTTP), `HostPort`, `Proxy`, and `ServiceCIDR` / `IPAddress` API (KEP-1880).

---

### Suite B — Official Upstream `NetworkPolicy` (`[sig-network] Netpol`) (**47 / 47 Executable Passed**, 3 Kernel-SCTP Env Failures)

```bash
/usr/local/bin/ginkgo --nodes=4 --no-color \
  --focus='\[sig-network\].*Netpol' \
  --skip='\[IPv6\]|\[Feature:IPv6DualStack\]' \
  --junit-report=/tmp/suite-b-junit.xml \
  /usr/local/bin/e2e.test -- --provider=local --num-nodes=3
```

**Result:**
```text
Ran 50 of 7579 Specs in 691.460 seconds
FAIL! -- 47 Passed | 3 Failed | 0 Pending | 7529 Skipped
```

#### Passed (**47 / 47** non-`[Feature:SCTPConnectivity]` specs — 100%)
All 47 executable upstream `Netpol` truth-table specs passed on the very first run, including:
- Default-deny ingress, default-deny egress, allow-all ingress/egress, and empty `podSelector` / `namespaceSelector` semantics
- `podSelector`, `namespaceSelector`, and combined `namespaceSelector` + `podSelector` (AND within one peer item vs. OR across items)
- `ipBlock` with `cidr` and `except`, egress + UDP/53 DNS, `ports` + `endPort` ranges, TCP & UDP protocols, and named container ports
- Policy updates, policy stacking/union, pod label mutations, namespace label mutations, and policy deletion recovery
- Both non-kernel-SCTP upstream specs:
  - `should properly isolate pods that are selected by a policy allowing SCTP, even if the plugin doesn't support SCTP` (**PASSED**)
  - `should not mistakenly treat 'protocol: SCTP' as 'protocol: TCP', even if the plugin doesn't support SCTP` (**PASSED**)

#### Failed (**3 / 3** `[Feature:SCTPConnectivity]` specs — AKS Kernel Environment Limitation)
All 3 failures occurred during pre-policy test server setup (`unable to initialize resources: after 10 tries, 1 HTTP servers are not ready`):
1. `[sig-network] Netpol [Feature:SCTPConnectivity] ... should support a 'default-deny-ingress' policy`
2. `[sig-network] Netpol [Feature:SCTPConnectivity] ... should enforce policy based on Ports`
3. `[sig-network] Netpol [Feature:SCTPConnectivity] ... should enforce policy to allow traffic only from a pod in a different namespace based on PodSelector and NamespaceSelector`

**Verified root cause (not a BaseWire bug):** Running `/agnhost connect 127.0.0.1:8080 --protocol=sctp` directly inside a pod on the AKS Ubuntu 24.04 (`6.8.0-1073-azure`) node returned:
```text
NO_SCTP_IN_PROC_NET_PROTOCOLS
OTHER: protocol not supported
```
The AKS Ubuntu 24.04 kernel image does not enable/load the `sctp` kernel protocol (`EPROTONOSUPPORT`), so SCTP sockets cannot bind or connect on any pod regardless of CNI or NetworkPolicy.

---

### Suite C — Targeted GA Networking (`HostPort`, `ServiceCIDR`, `TrafficDistribution`, `ExternalTrafficPolicy=Local`, `SessionAffinity`) (**13 / 14 Executed Passed**, 6 Single-Zone Skips, 1 Overlay + `kube-proxy` Local Short-Circuit Quirk)

```bash
/usr/local/bin/ginkgo --nodes=4 --no-color \
  --focus='(?i)\[sig-network\].*(hostport|servicecidr|traffic.?dist|externaltrafficpolicy|session.?affinity)' \
  --skip='(?i)IPv6|DualStack|\[Disruptive\]|\[Slow\]|SCTP|LoadBalancer|CloudProvider' \
  --junit-report=/tmp/suite-c-junit.xml \
  /usr/local/bin/e2e.test -- --provider=local --num-nodes=3
```

**Result:** `14 executed` (**13 Passed | 1 Failed**), `6 Skipped` in `179.015 s`.

#### Passed (**13 / 14** executed)
- **`HostPort`**: `validates that there is no conflict between pods with same hostPort but different hostIP and protocol`
- **`ServiceCIDR` & `IPAddress` API (KEP-1880)**: both `ServiceCIDR` and `IPAddress` API operations
- **`ExternalTrafficPolicy=Local` (2 / 3)**:
  - `should support externalTrafficPolicy=Local for type=NodePort`
  - `should fallback to local terminating endpoints when there are no ready endpoints with externalTrafficPolicy=Local`
- **`SessionAffinity` (8 / 8)**: ClusterIP, NodePort, switch affinity (ClusterIP & NodePort), affinity timeout (ClusterIP & NodePort), and granular HTTP & UDP client-IP session affinity

#### Legitimately Skipped (**6 / 20** matched)
All 6 upstream `[sig-network] Traffic Distribution` specs (`PreferClose`, `PreferSameZone`, `PreferSameNode`) skipped at runtime with `Requires >= 3 zones` because the test node pool ran in a single zone (`topology.kubernetes.io/zone=0`).
- **Direct live verification of KEP-4444 (`trafficDistribution: PreferSameNode`)**: Created a 3-node DaemonSet (`td-echo`, 1 pod per node) behind a `trafficDistribution: PreferSameNode` Service. EndpointSlice populated `forNodes` hints for all 3 nodes, and **20 / 20** HTTP requests from a pod on Node 2 routed strictly to its local same-node endpoint (`td-echo-2ltl4`).

#### Remaining Failure (**1 / 14** executed — VXLAN Overlay + `kube-proxy` `iptables` Local Short-Circuit)
- **Spec:** `[sig-network] Services should implement NodePort and HealthCheckNodePort correctly when ExternalTrafficPolicy changes` (`test/e2e/network/service.go:3944`)
- **What passed inside the spec:**
  - `HealthCheckNodePort` returned `200 OK` (`localEndpoints: 1`) on the endpoint node (`10.224.0.5`) and `503 Service Unavailable` (`localEndpoints: 0`) on the other two nodes (`10.224.0.6`, `10.224.0.7`).
  - **External / cross-node traffic to the endpoint node preserved client IP**: `curl --interface 10.224.0.6 http://10.224.0.5:<nodePort>/clientip` returned **`10.224.0.6`** (exact match).
- **Where it failed:**
  - `curl --interface 10.224.0.6 http://10.224.0.6:<nodePort>/clientip` (a `hostNetwork` pod on Node A curling Node A's *own* NodePort when the sole endpoint is on remote Node B `10.244.2.7`) returned **`10.244.1.1`** (Node A's `vxlan0` VTEP IP) instead of `10.224.0.6`.
- **Packet-level root cause:** Because the request originates locally on Node A (`-m addrtype --src-type LOCAL`), `kube-proxy`'s `KUBE-EXT-*` short-circuit rule explicitly marks the packet `0x4000` (`KUBE-MARK-MASQ`) before DNATing to remote pod `10.244.2.7` on Node B. `KUBE-POSTROUTING` then executes `MASQUERADE` on the egress interface (`vxlan0`), selecting `vxlan0`'s primary IP (`10.244.1.1/32`). On flat/non-overlay networks, egress happens over `eth0` (`10.224.0.6`), so `MASQUERADE` happens to rewrite `10.224.0.6 → 10.224.0.6`. On VXLAN overlays over cloud VNets (such as Azure VNet, which drops non-VNet pod source IPs on `eth0`), masquerading to `10.244.1.1` is required so Pod B's reply (`10.244.2.7 → 10.244.1.1`) returns through `vxlan0` to Node A's conntrack table instead of leaking onto `eth0`.

---

## 4. Bug Caught & Fixed During Conformance Provisioning

### Simultaneous Multi-Node Pre-Kubelet `ConfigMap` CIDR Boot-GC Race

- **Observed during 3-node PIS boot:** When `vmss000000` and `vmss000001` booted in the exact same second (`04:16:44Z`), both claimed `10.244.1.0/24`.
- **Root cause:** Because `basewire-agent.service` runs `Before=kubelet.service`, Node A writes its `/24` claim into `kube-system/basewire-ipam-state` ~0.5 s *before* `kubelet` creates Node A's Kubernetes `Node` object. When Node B ran `claimSubnetViaConfigMap` concurrently, `ListNodes()` did not yet include Node A, so Node B's stale-node GC immediately deleted Node A's freshly written claim and allocated the same `/24`.
- **Fix (`pkg/agent/reconciler.go`):**
  - Store an RFC3339 claim timestamp alongside each entry (`<cidr> <RFC3339>`, backward-compatible with legacy `<cidr>` entries).
  - Enforce a grace window (`DefaultConfigMapGCGrace = 3 * time.Minute`) before garbage-collecting entries whose node is absent from `ListNodes()`.
  - Added regression unit test `TestConfigMapPreKubeletBootRacePreservesUnregisteredNodes` in `pkg/agent/reconciler_test.go`.
- **Live verification:** Rolled the rebuilt `basewire-agent` onto all 3 live nodes; all 3 nodes converged cleanly to unique `/24` blocks (`10.244.0.0/24`, `10.244.1.0/24`, `10.244.2.0/24`) with zero collisions.

---

## 5. Post-Conformance Memory & Dataplane Cleanliness Audit

Captured immediately after completing all 111 upstream specs (hundreds of pods, namespaces, Services, HostPorts, and NetworkPolicies created and torn down):

| Node | `basewire-agent` RSS | `basewire_ipam_orphans_reclaimed_total` | `basewire_netpol_reconcile_duration_seconds` | Leftover `nft` `basewire_netpol` lines | Leftover `nft` `basewire_hostport` lines | `/var/log/basewire-cni.log` |
|---|---:|---:|---:|---:|---:|---:|
| `vmss000000` | **`12.87 MiB`** (`13,180 KiB`) | `0` | `7.5 ms` | `0` | `0` | `114 KB` |
| `vmss000001` | **`12.82 MiB`** (`13,132 KiB`) | `0` | `15.2 ms` | `0` | `0` | `111 KB` |
| `vmss000002` | **`12.86 MiB`** (`13,172 KiB`) | `0` | `8.7 ms` | `0` | `0` | `128 KB` |

---

## 6. Cleanup Verification

All temporary Azure resources created for this conformance run (AKS cluster, managed node resource group, PIS image, and staging storage account) were deleted after testing, and post-delete verification confirmed `[]` remaining matching resource groups and `[]` remaining billable resources.

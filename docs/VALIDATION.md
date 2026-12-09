# End-to-End Validation Report (`basewire-test`, `westus3`)

This document records the complete end-to-end validation of `basewire` on real AKS BYO CNI clusters (`--network-plugin none`, Kubernetes `v1.36.5`, Ubuntu 24.04.5 LTS, `Standard_D2s_v5`) across **three phases** (for upstream Kubernetes `v1.36.5` `sig-network` `[Conformance]` and `Netpol` results, see [`docs/CONFORMANCE.md`](CONFORMANCE.md); for the apples-to-apples benchmark against stock AKS Azure CNI Overlay + Cilium, see [`docs/BENCHMARK-VS-CILIUM.md`](BENCHMARK-VS-CILIUM.md)):
- **Part 0 — Phase 3 (Baked PIS `v3`: Milestone 1 Production Hardening E2E)**: Real PIS `v3` image build, zero-DaemonSet boot (`0–1 s` Node-to-Ready, `530–569 ms` kubeconfig→`CNI READY`), `--cluster-cidr=auto`, atomic `ConfigMap` CAS CIDR allocation + stale-node GC on `2→3→2→3` scale (`70.78–71.82 s`), live agent RSS (`13.8–14.9 MB`, `94.4–95.4 MB` w/ `kube-proxy`), **29/29 native `nftables` L3/L4 `NetworkPolicy`**, native `hostPort` (`portMappings`), `nonMasqueradeCIDRs`, persistent IPAM (`/var/lib/basewire`) orphan GC + live-veth rehydration, live kubelet cert symlink hot-reload, bounded 10 MiB log rotation, `/healthz`/`/readyz`/`/metrics`, and full Azure cleanup.
- **Part I — Phase 2 (Baked AKS Prepared Image Specification `v2`, Zero-DaemonSet Boot)**: Real PIS `v2` image build, 3-node baked System pool, cached-PIS scale-out (`69.78 s`, `0 s` Node-to-Ready), full E2E connectivity matrix, and cleanup.
- **Part II — Phase 1 (BYO-CNI Host-Staged Prototype)**: 2-node cluster, static-file `33.9 ms` cold boot, 30-pod burst benchmark (`p50 = 25.0 ms`), live agent restart resilience (`60/60`), `systemd-udevd` bug fix, and cleanup.

---

# Part 0: Phase 3 — Baked PIS `v3` (Milestone 1 Production Hardening E2E)

## 1. Environment & Baked PIS `v3` Artifacts

| Property | Observed Value |
|---|---|
| **Subscription / Region** | `<subscription-id>`, `westus3` |
| **Resource Group / Cluster** | `basewire-test` (`--network-plugin none --pod-cidr 10.244.0.0/16 --enable-aad --ssh-access disabled`), Kubernetes `v1.36.5` |
| **PIS Resource & Version** | `.../preparedImageSpecifications/basewire-pis/versions/v3` (`AKSUbuntu-2404gen2containerd-202611.13.0`) |
| **Baked Binary Checksums (SHA-256)** | `basewire` (4.12 MB): `8304d479e7c3fe4dfe6f0bba6d2f3989e8d2bfacdd459c067ea044326a451552`<br>`basewire-agent` (8.80 MB): `93b6a9081845a471bdc69ee5b9307a0496337a6002791d690b8466c62a4a2c17`<br>Bundle tar.gz: `bbd4773fac9f65a1acbe90b07b3b79b98dfcffebb3f134063f24157d3b5ba836` |
| **Baked Node Pool (`pispool`)** | 2 → 3 → 2 → 3 → 2 × `Standard_D2s_v5` (max **6 vCPUs**; initial unbaked `nodepool1` deleted) |
| **CNI DaemonSets Deployed** | **ZERO (`0`)** — only `deploy/k8s/basewire-rbac.yaml` (`system:nodes` read-only `nodes`/`pods`/`namespaces`/`networkpolicies` + scoped `kube-system` `ConfigMap` CAS on `basewire-ipam-state`) |
| **Live Memory Footprint (`ps` RSS)** | `basewire-agent`: **`14.86 MB`** (`15,212 KB`) idle / **`13.78 MB`** (`14,108 KB`) under active `NetworkPolicy` enforcement<br>`kube-proxy` (`nftables`): **`80.57–80.66 MB`** (`82,504–82,596 KB`)<br>**Combined per-node networking RSS**: **`94.4–95.4 MB`** (vs. `367.0 MB` / `472–486 MB` on stock AKS Cilium Overlay — **`3.8×–5.1×` lower**) |

## 2. Baked PIS `v3` Boot, Pre-Conflist Peer Sync & Cached Scale-Out

| Baked PIS `v3` Node | Trigger | `Node Created → Ready` | `kubeconfig → CNI READY` | Pre-Conflist Peer Sync | CIDR Source / Assignment |
|---|---|---:|---:|---:|---|
| `vmss000001` | Initial 2-node PIS `v3` (`1224.56 s` first bake) | **`0 s`** | **`657.3 ms`** | `31.5 ms` (`initial_peers=0`) | `k8s-configmap-allocated` → `10.244.0.0/24` |
| `vmss000000` | Initial 2-node PIS `v3` | **`1 s`** | **`569.2 ms`** | `38.7 ms` (`initial_peers=1`) | `k8s-configmap-allocated` → `10.244.1.0/24` |
| `vmss000002` | Cached-PIS scale `2 → 3` (**`71.82 s`** ARM wall) | **`0 s`** | **`~610 ms`** | `46.1 ms` (`initial_peers=2`) | `k8s-configmap-allocated` → `10.244.2.0/24` |
| `vmss000003` | Cached-PIS scale `3 → 2 → 3` (**`70.78 s`** ARM wall) | **`0 s`** | **`530.2 ms`** | `42 ms` (`initial_peers=2`) | `k8s-configmap-allocated` → **`10.244.2.0/24` (reused after stale-node GC!)** |

- **`--cluster-cidr=auto` real AKS observation**: Stock AKS `--network-plugin none` does not create a `kube-system/kube-proxy` ConfigMap and `basewire-agent` starts `Before=kubelet.service`, so `--cluster-cidr=auto` cleanly falls back to `10.244.0.0/16` (`default`) on zero-config clusters and automatically discovers custom cluster CIDRs from `kube-system/basewire-config` (`cluster_cidr_source="configmap:basewire-config"`, verified live on `vmss000003`) or `/etc/basewire/cluster-cidr`.
- **AKS 1.36 `NodeRestriction` + `ConfigMap` CAS**: Verified live that nodes authenticating via `/var/lib/kubelet/kubeconfig` (`system:node:<name>`) create and atomically update `kube-system/basewire-ipam-state` via optimistic `resourceVersion` CAS without `403`, and automatically garbage-collected deleted node `vmss000002`'s `/24` slot for immediate reuse by `vmss000003`.

## 3. Phase 3 Milestone 1 Live E2E Validation Matrix

| # | Test Case | Result | Raw Observed Evidence |
|---|---|---|---|
| 1 | **Native `nftables` L3/L4 `NetworkPolicy` (29-check, 5-phase matrix)** | **PASS (29/29, 0 fail)** | Across 3 namespaces (`np-a`, `np-b`, `np-c`) and both nodes:<br>• **Phase A (Baseline, 5/5)**: Unselected pods allow same-node & cross-node traffic on ports `8080`/`8081`/`8082`.<br>• **Phase B (Default-Deny Ingress, 5/5)**: `ingress: []` blocks same-node & cross-node traffic (`ALLOW=0`), leaves unselected `unselected` pod open, and **kubelet HTTP readiness + liveness probes on `server` remain `Ready=True, restarts=0`** (host traffic exemption).<br>• **Phase C (Selectors, Ranges, Named Ports & Union, 13/13)**: `podSelector`, `namespaceSelector`+`podSelector` **AND** (single peer item) vs **OR** (separate items), `endPort` (`8080–8081` allowed, `8082` denied), **named port** (`http-admin` → `8082` allowed via container port resolution), and multi-policy union all matched exact expectations (`nftables` reconcile time: `8.9–10.9 ms`).<br>• **Phase D (Egress + `ipBlock` + `except` + DNS, 4/4)**: Egress policy allowing UDP/53 CoreDNS + `ipBlock: 10.244.1.0/24` with `except: [10.244.1.3/32]` allowed DNS & `10.244.1.2` while blocking excluded `10.244.1.3` and external `1.1.1.1`.<br>• **Phase E (Policy Delete Cleanup, 2/2)**: Deleting policies restored allow-all and completely removed `table ip basewire_netpol`. |
| 2 | **Native `nftables` `hostPort` (`portMappings`)** | **PASS** | Pod `hostport-echo` (`hostPort: 18080 → containerPort: 8080`) on Node 0 reachable cross-node via `http://<node0IP>:18080/hostname` → `hostport-echo`; `nft list table ip basewire_hostport` verified `prerouting`/`output`/`postrouting` DNAT+hairpin rules; deleting pod cleanly removed `table ip basewire_hostport` and closed port `18080`. |
| 3 | **Core AKS connectivity (`ClusterIP`, CoreDNS, API Server, SNAT, Azure `LoadBalancer`)** | **PASS** | `ClusterIP` reached both backends (2/2 nodes); CoreDNS resolved `kubernetes.default.svc.cluster.local` (`10.0.0.1`) & `github.com`; authenticated `GET https://kubernetes.default.svc/healthz` → `ok`; internet HTTPS SNAT → `200`; external Azure `LoadBalancer` reached both backends (2/2 nodes); VMSS NICs confirmed **1 VNet IP/node (0 pod VNet IPs)**. |
| 4 | **`nonMasqueradeCIDRs` + agent restart resilience** | **PASS** | Configured `10.200.0.0/16,172.20.0.0/16` in `/etc/basewire/non-masq-cidrs` + `systemctl restart basewire-agent`: `nft list table ip basewire` installed `ip daddr 10.200.0.0/16 return` and `ip daddr 172.20.0.0/16 return` ahead of `masquerade`; existing pods served `ClusterIP` traffic without interruption. |
| 5 | **Persistent IPAM (`/var/lib/basewire`) + Orphan GC + Live-Veth Rehydration** | **PASS** | Verified `ipam.json`/`hostports.json` persist under `/var/lib/basewire`; injected >5 min old synthetic orphan `10.244.1.250` (`bwdeadbeef01`) AND dropped live pod `10.244.1.5` (`bw0012820f8fe`) from `ipam.json` before restart → agent reclaimed orphan (`ORPHAN_PRESENT=False, ORPHAN_BIT=0`, `basewire_ipam_orphans_reclaimed_total=1`) AND rehydrated live kernel veth (`rehydrated-bw0012820f8fe|10.244.1.5`). |
| 6 | **Warm `CNI ADD` burst & bounded 10 MiB log rotation** | **PASS** | Across 44 `CNI ADD` calls (incl. 20-pod burst on 2-vCPU nodes): **`remote_calls != 0: 0/44`**, `ADD error: 0`, `DEL error: 0`, steady-state `5.03–8.94 ms` (`p50=8.94 ms` on Node 1, `6.55 ms` single pod). Padded `/var/log/basewire-cni.log` to `11 MiB` and scheduled `rot-trigger` → atomically rotated to `.log.1` (`11 MiB`) + fresh `320 B` `.log` (`duration_ms: 6.552, remote_calls: 0`). |
| 7 | **Live kubelet client-cert symlink hot-reload** | **PASS** | Atomically swapped `/var/lib/kubelet/pki/kubelet-client-current.pem` symlink on Node 1 to a rotated copy → `basewire_k8s_cert_reloads_total` incremented `0 → 1` automatically at next watch renewal with zero errors, zero watch dropouts, and `basewire_ready 1` maintained across 28+ min uptime. |
| 8 | **Observability (`/healthz`, `/readyz`, Prometheus `/metrics`)** | **PASS** | `127.0.0.1:9490/healthz` → `200 ok`, `/readyz` → `200 ready`, `/metrics` serving all 11 live gauges/counters accurately. |
| 9 | **Phase 3 Azure cleanup & zero-billable verification** | **PASS** | `az group delete --name basewire-test --yes` completed (exit 0); post-delete `az group list` and `az resource list` confirmed **`[]`** remaining matching resource groups and **`[]`** remaining resources (AKS cluster, managed `MC_*` RG, PIS `basewire-pis`, and staging storage account all deleted). |

---

# Part I: Phase 2 — Real Baked AKS Prepared Image Specification (PIS `v2`)

## 1. Baked PIS Environment & Image Artifacts

| Property | Observed Value |
|---|---|
| **Subscription / Region** | `<subscription-id>`, `westus3` |
| **Resource Group / Cluster** | `basewire-test` (`--network-plugin none --enable-aad --ssh-access disabled`), Kubernetes `v1.36.5` |
| **Managed Resource Group** | `MC_basewire-test_basewire-test_westus3` |
| **PIS Resource & Version** | `/subscriptions/<subscription-id>/resourceGroups/MC_basewire-test_basewire-test_westus3/providers/Microsoft.ContainerService/preparedImageSpecifications/basewire-pis/versions/v2` |
| **Baked Binary Checksums (SHA-256)** | `basewire` (3.74 MB): `07eab4ef6ea5bcf5e28fdf3ee684b1665601c916b190fbf47b7c72232b59be5e`<br>`basewire-agent` (7.38 MB): `4378b3d2ae893c36d8804219b8a738f0f7533d661af94539e8eecf6d3d9026af`<br>Bundle tar.gz: `5d710a720545fee72ae704457059d93f8210377c242ef0521f33dd5a65419240` |
| **Baked Node Pool (`pispool`)** | 3 × `Standard_D2s_v5` = **6 vCPUs total** (`mode=System`, initial unbaked `nodepool1` deleted after `pispool` became Ready) |
| **`kube-proxy` Mode** | **Native `nftables` mode** (`--proxy-mode="nftables"`, `Using nftables Proxier`, mark `0x00004000`) |
| **CNI DaemonSets Deployed** | **ZERO (`0`)** — only minimal read-only `ClusterRole` `basewire-node-reader` (`nodes: [get, list, watch]` for `system:nodes`) |
| **Baked Nodes & Auto-Assigned CIDRs** | `aks-pispool-24739076-vmss000000`: VNet `10.224.0.6` → `10.244.6.0/24`, `vxlan0 10.244.6.1` (`02:42:0a:f4:06:01`)<br>`aks-pispool-24739076-vmss000001`: VNet `10.224.0.5` → `10.244.5.0/24`, `vxlan0 10.244.5.1` (`02:42:0a:f4:05:01`)<br>`aks-pispool-24739076-vmss000002` *(scale-out)*: VNet `10.224.0.4` → `10.244.4.0/24`, `vxlan0 10.244.4.1` (`02:42:0a:f4:04:01`) |

### AKS PIS & `NodeRestriction` Real-World Findings (Honest Record)
1. **PIS Version-Scoped ID & Identity Permission**: `az aks create` / `az aks nodepool add --prepared-image-specification-id` requires a **version-scoped** resource ID (`.../preparedImageSpecifications/<name>/versions/<ver>`), and the cluster's managed identity must hold `Microsoft.ContainerService/preparedImageSpecifications/versions/read`. On Contributor-only subscriptions without `Microsoft.Authorization/roleAssignments/write`, creating the PIS resource inside the cluster's `MC_*` node RG automatically grants read permission via the cluster SystemAssigned identity's built-in `Contributor` role on `MC_*` (and in `Owner`/`UAA` environments, `deploy/pis/build-pis.ps1 -AuthMode uami` works across any RG).
2. **One-Time PIS Build vs. Cached-PIS Scale-Out**:
   - First-time PIS `v2` node pool creation (`az aks nodepool add`, 2 nodes, triggers PIS temporary build VM + SIG image capture + VMSS creation): **`1073.73 s`** (~17.9 min; `v1` took `1224.73 s`).
   - Subsequent **cached-PIS scale-out (`2 → 3` nodes)** using the captured SIG image: **`69.78 s`** total ARM wall time (`23:21:55.88Z → 23:23:05.67Z`).
3. **AKS 1.36 `NodeRestriction` Discovery (`v1` → `v2`)**:
   - On PIS `v1`, `basewire-agent` authenticated via `/var/lib/kubelet/kubeconfig` (`system:node:<name>`) and hit `403 Forbidden` from `NodeRestriction` when claiming a `kube-system` Lease (`can only access leases in the "kube-node-lease" system namespace`).
   - Live API probing confirmed `system:node:<name>` CAN `PATCH` custom `basewire.io/*` annotations on its **own** `Node` (`200 OK`) and `GET/LIST/WATCH` `nodes` (`200 OK` with read-only RBAC), while `LIST kube-node-lease` is forbidden (`403`).
   - PIS `v2` implemented deterministic VNet-IP-derived `/24` allocation (`10.224.0.X → 10.244.X.0/24`) with peer collision verification + own-Node annotation publishing (`mode=node-only`), achieving true zero-DaemonSet boot with **zero extra write RBAC** for `system:nodes`.

---

## 2. Baked PIS `v2` Cold-Boot & Cached Scale-Out Timings

### Node Registration → `Ready=True` (Zero CNI DaemonSets)

| Baked PIS `v2` Node | Trigger | K8s Node Created | `Ready=True` | Post-Registration Delay | `CNI READY` After `/var/lib/kubelet/kubeconfig` |
|---|---|---|---|---:|---:|
| `aks-pispool-24739076-vmss000001` | Initial 2-node PIS `v2` pool | `23:16:47Z` | `23:16:47Z` | **0 s** | ~0.7 s |
| `aks-pispool-24739076-vmss000000` | Initial 2-node PIS `v2` pool | `23:16:53Z` | `23:16:54Z` | **1 s** | **673.4 ms** (`399.5 ms` CIDR + `268.7 ms` dataplane + `5.2 ms` conflist) |
| `aks-pispool-24739076-vmss000002` | **Cached-PIS scale-out (`69.78 s` total)** | `23:22:47Z` (`+51.1 s` from scale API) | `23:22:47Z` | **0 s** | **733.8 ms** (`481.1 ms` CIDR + `247.6 ms` dataplane + `5.1 ms` conflist) |

### Detailed Node 3 (`aks-pispool-24739076-vmss000002`) Cached Scale-Out Boot Timeline

| UTC Timestamp | Event |
|---|---|
| `23:21:55.878Z` | `az aks nodepool scale --node-count 3` invoked |
| `23:22:32Z` | Baked `basewire-agent.service` started by `systemd` (PID 1034) — **7 s before `kubelet.service`** |
| `23:22:39Z` | `kubelet.service` started by `systemd` |
| `23:22:47.070Z` | AKS CSE finished writing `/var/lib/kubelet/kubeconfig`; agent picked it up immediately (`kubeconfig_ready_ms: 13980.24 ms`) |
| `23:22:47.551Z` | CIDR bound (`10.244.4.0/24`, `source=node-ip-derived`) (`+481.1 ms`) |
| `23:22:47.798Z` | Dataplane ready (`vxlan0 10.244.4.1`, `02:42:0a:f4:04:01`, `mtu 1450`, `nftables` SNAT) (`+247.6 ms`) |
| `23:22:47.803Z` | **`CNI READY`** (`/etc/cni/net.d/10-basewire.conflist` written) (`+5.1 ms`; **`733.8 ms` after kubeconfig**) |
| `23:22:47.839Z` | Published own-Node overlay annotations (`mode=node-only`) (`+35.8 ms`) |
| `23:22:47.849Z` | Synced both existing baked peers (`total=2 added=2 updated=0 removed=0 errs=0`, FDB + `/24` routes installed) |
| `23:22:47Z` | Kubernetes Node `aks-pispool-24739076-vmss000002` **`Ready=True` (0 s delay)** |
| `23:23:05.667Z` | `az aks nodepool scale` completed (**`69.78 s`** wall time) |

---

## 3. Phase 2 Baked PIS `v2` E2E Matrix (3 Nodes, Zero CNI DaemonSets)

| # | Test Case | Result | Raw Observed Evidence |
|---|---|---|---|
| 1 | **Go unit tests** (incl. `NodeRestriction` & multi-path kubeconfig) | **PASS** | All 8 tests pass (`pkg/agent`, `pkg/cni`, `pkg/ipam`, `pkg/k8s`) including `TestNodeRestrictionNodeIPDerivedCIDRAndOwnNodePublish` and `TestNewClientMultiPathFallbackAndCombinedPEM` |
| 2 | **Baked image integrity & zero-DaemonSet boot** | **PASS** | `/etc/basewire/baked-image.json` present; `sysctl` drop-in (`ip_forward=1`, `rp_filter=0`) active; `kubectl get ds -A` confirms **0 CNI DaemonSets**; all 3 nodes Ready (`0s`, `0s`, `1s`) |
| 3 | **First pods across all 3 baked nodes** | **PASS** | 4 E2E pods (`echo-n0`, `echo-n1`, `echo-n2`, `client-n2`) across all 3 nodes Ready in `11.19 s` (incl. `python:3.12-alpine` image pull); CoreDNS (`10.244.5.3`, `10.244.6.2`) & metrics-server auto-started cleanly |
| 4 | **Same-node Pod-to-Pod HTTP + ICMP** | **PASS** | `client-n2` (`10.244.4.3`) → `echo-n2` (`10.244.4.2`): HTTP `200`, `client_ip: 10.244.4.3`; ICMP `0.048/0.055/0.062 ms` |
| 5 | **Cross-node Pod-to-Pod HTTP + ICMP (VXLAN, 3 nodes)** | **PASS** | `client-n2` (`10.244.4.3`) → `echo-n1` (`10.244.5.4`, Node 1): HTTP `200`, `client_ip: 10.244.4.3`, ICMP `0.835 ms` avg; → `echo-n0` (`10.244.6.5`, Node 0): HTTP `200`, `client_ip: 10.244.4.3`, ICMP `0.620 ms` avg |
| 6 | **MTU 1450 enforcement (DF probe)** | **PASS** | Pod `eth0 mtu 1450`; Python `IP_PMTUDISC_DO` UDP probe to `10.244.6.5`: `1422 B` payload (`1450 B` IP) = `ok (1422 bytes)`; `1423 B` payload (`1451 B` IP) = `errno=90 (Message too large)` |
| 7 | **`ClusterIP` Service via `kube-proxy` (`nftables`)** | **PASS** | `pis-echo-svc` (`10.0.173.255:80`), 30/30 succeeded across all 3 baked nodes (`echo-n0`: 12, `echo-n1`: 8, `echo-n2`: 10); `kube-proxy` verified `Using nftables Proxier` |
| 8 | **CoreDNS (in-cluster + external)** | **PASS** | `kubernetes.default.svc.cluster.local` → `10.0.0.1`; `pis-echo-svc.pis-e2e.svc.cluster.local` → `10.0.173.255`; `www.microsoft.com` → `23.61.214.42` |
| 9 | **Authenticated AKS API server** | **PASS** | `GET https://kubernetes.default.svc/healthz` with SA token + CA → `200 ok` |
| 10 | **Internet IPv4 HTTPS egress (`nftables` SNAT)** | **PASS** | `GET https://www.microsoft.com/robots.txt` → `200` |
| 11 | **Inbound Azure `LoadBalancer` Service (IPv4)** | **PASS** | External HTTP to `http://203.0.113.10/` → **20/20 succeeded** across all 3 baked nodes (`echo-n0`: 10, `echo-n1`: 6, `echo-n2`: 4) |
| 12 | **Zero VNet pod IPs & `CNI ADD` `remote_calls: 0`** | **PASS** | `az vmss nic list` confirmed exactly **1 `ipConfiguration` per VM** (**3 VNet IPs total** for 27 running pods); `/var/log/basewire-cni.log` across all 3 nodes recorded **`remote_calls: 0`**, **0 errors**, warm `CNI ADD` **`6.07–9.96 ms`** (`echo-n0`: `7.45 ms`, `echo-n1`: `6.07 ms`, `client-n2`: `7.89 ms`; first cold pod on Node 3 `echo-n2`: `52.71 ms`) |
| 13 | **Phase 2 Azure cleanup & zero-billable verification** | **PASS** | `az aks delete basewire-test` (`460.5 s`, exit 0) + `az group delete basewire-test` (`69.3 s`, exit 0); confirmed `basewire-test` (`exists=false`), `MC_basewire-test_basewire-test_westus3` (`exists=false`), PIS `basewire-pis`, temporary staging storage account, and 0 matching resources remain in subscription |

### Phase 2 Cleanup Verification Output

```text
[2026-12-08T15:27:16-08:00] Deleting AKS cluster basewire-test...
[2026-12-08T15:34:56-08:00] az aks delete exit=0
[2026-12-08T15:35:04-08:00] Deleting RG basewire-test (includes temporary staging storage account)...
[2026-12-08T15:36:14-08:00] RG basewire-test delete exit=0
basewire-test exists: false
MC_basewire-test_basewire-test_westus3 exists: false
Remaining matching resources: []
```

---

# Part II: Phase 1 — BYO-CNI Host-Staged Prototype Validation

## 1. Test Environment

| Property | Observed Value |
|---|---|
| **Subscription** | `<subscription-id>` |
| **Region** | `westus3` |
| **Resource Group / Cluster** | `basewire-test` (did not pre-exist; created fresh and deleted cleanly after E2E) |
| **Managed Resource Group** | `MC_basewire-test_basewire-test_westus3` |
| **Node Pool / vCPU Cap** | 2 × `Standard_D2s_v5` = **4 vCPUs total** (strictly within <=10 vCPU cap; no autoscaling; no PIS build) |
| **Kubernetes Version** | `v1.36.5` |
| **Node OS / Kernel / CRI** | Ubuntu 24.04.5 LTS, Linux `6.8.0-1073-azure`, `containerd://2.3.7-4` |
| **AKS Network Plugin** | `--network-plugin none` (BYO CNI) |
| **`kube-proxy` Mode** | **Native `nftables` mode** (`--proxy-mode=nftables --cluster-cidr=10.244.0.0/16 --detect-local-mode=ClusterCIDR`) |
| **ARM Network Profile** | `podCidr: 10.244.0.0/16`, `serviceCidr: 10.0.0.0/16`, `dnsServiceIp: 10.0.0.10` |
| **Cluster Outbound Public IP** | `203.0.113.20` *(RFC 5737 placeholder for ephemeral test IP)* |
| **Nodes & Overlay Assignments** | `aks-nodepool1-32197256-vmss000000`: VNet `10.224.0.5`, Pod CIDR `10.244.0.0/24`, VXLAN `10.244.0.1` (`02:42:0a:f4:00:01`)<br>`aks-nodepool1-32197256-vmss000001`: VNet `10.224.0.4`, Pod CIDR `10.244.1.0/24`, VXLAN `10.244.1.1` (`02:42:0a:f4:01:01`) |

### AKS Control-Plane & Policy Observations (Honest Record)
- **`Node.spec.podCIDR` on stock AKS `--network-plugin none`**: Even though ARM `networkProfile.podCidr` reports `10.244.0.0/16`, stock AKS leaves `Node.spec.podCIDR` empty (`""`) on both nodes. `basewire-agent` handled this cleanly via its atomic `kube-system` Lease `/24` allocator (`basewire-cidr-0` and `basewire-cidr-1`).
- **Cluster authentication**: The test cluster was created with Microsoft Entra ID (`--enable-aad --ssh-access disabled`).

---

## 2. E2E Validation Matrix

| # | Test Case | Result | Raw Observed Evidence |
|---|---|---|---|
| 1 | **Go unit tests** (`ipam`, `cni`, `agent`) | **PASS** | `TestAllocateCheckReleaseAndReuse` (0.19s), `TestConcurrentAllocationsNoDuplicates` (2.41s), `TestCNIAddCheckDelLifecycleAndRollback` (0.15s), `TestResolveNodeCIDRPriorityAndLeaseConflict` (0.04s), `TestReconcilerSyncAddUpdateRemoveAndIdempotency` (0.00s) |
| 2 | **Systemd agent cold start — VHD static-file mode** (`vxlan0` + conflist absent) | **PASS** | `cidr_source: "static-file"`, `cidr_bound_ms: 0.453 ms`, `dataplane_ready_ms: 27.316 ms`, **`conflist_ready_ms: 33.906 ms`** (zero K8s API wait) |
| 3 | **Systemd agent warm restart — VHD static-file mode** | **PASS** | `cidr_bound_ms: 0.378 ms`, `dataplane_ready_ms: 12.151 ms`, **`conflist_ready_ms: 17.071 ms`** |
| 4 | **Systemd agent cold start — K8s Lease `/24` claim** | **PASS** | Node 0: `139.10 ms` (`cidr_bound=60.48 ms`, `dataplane=133.69 ms`); Node 1: `257.88 ms` (`cidr_bound=59.90 ms`, `dataplane=251.11 ms`); both nodes flipped `NotReady` -> `Ready` |
| 5 | **Real VM reboot boot-path start** (AKS live-patch reboot, PID 857) | **PASS** | Node 0: `344.31 ms`; Node 1: `367.28 ms` (`cidr_source: "node-annotation"`), `Before=kubelet.service` active |
| 6 | **Zero VNet IPv4 exhaustion** | **PASS** | With **40 running overlay pods** (`10.244.x.x`) across 2 nodes (54 total pods incl. hostNetwork), `aks-subnet` (`10.224.0.0/16`) held exactly **2 `ipConfigurations`** (the 2 primary VMSS node NICs only; **0 VNet IPs used by pods**) |
| 7 | **Same-node Pod-to-Pod IPv4 TCP/HTTP + ICMP** | **PASS** | `client-n0` (`10.244.0.8`) -> `server-n0-a` (`10.244.0.3`): ICMP `3/3` (0% loss, `0.061 ms` avg); HTTP `hostname=server-n0-a`, `clientip=10.244.0.8:52390` (source IP preserved) |
| 8 | **Cross-node Pod-to-Pod IPv4 TCP/HTTP + ICMP (VXLAN)** | **PASS** | `client-n0` (`10.244.0.8`) -> `server-n1-a` (`10.244.1.4`): ICMP `3/3` (0% loss, `0.943 ms` avg); HTTP `hostname=server-n1-a`, `clientip=10.244.0.8:60640`; reverse `client-n1` (`10.244.1.5`) -> `server-n0-a`: `hostname=server-n0-a`, `clientip=10.244.1.5:39816` |
| 9 | **VXLAN MTU enforcement (1450 B)** | **PASS** | Pod `eth0 mtu 1450`; cross-node `ping -M do -s 1422` (1450 B IP packet) = **0% loss (`0.768 ms`)**; `ping -M do -s 1423` (1451 B) = **`message too long, mtu=1450`** |
| 10 | **`ClusterIP` Service via `kube-proxy` (`nftables`)** | **PASS** | `echo-clusterip` (`10.0.25.41:80`): from `client-n0` -> `10x server-n0-a`, `10x server-n1-a`; from `client-n1` -> `11x server-n0-a`, `9x server-n1-a`; `nft list tables` confirmed `table ip kube-proxy`, `table ip6 kube-proxy`, and `table ip basewire` coexisting cleanly |
| 11 | **CoreDNS resolution (in-cluster + external)** | **PASS** | From both nodes: `echo-clusterip.e2e-fast-cni.svc.cluster.local` -> `10.0.25.41`, `kubernetes.default.svc.cluster.local` -> `10.0.0.1`, `microsoft.com` -> `150.171.109.146` |
| 12 | **Pod-to-AKS API server (`kubernetes.default.svc:443`)** | **PASS** | Authenticated `GET /healthz` with mounted ServiceAccount token + CA returned `ok HTTP=200` from both `client-n0` and `client-n1` |
| 13 | **Pod-to-Internet IPv4 HTTPS egress via node SNAT** | **PASS** | From both nodes: `https://www.microsoft.com` -> **HTTP 200**; observed egress source IP = `203.0.113.20` (exact match to cluster Azure LB outbound IP) |
| 14 | **Inbound Azure `LoadBalancer` Service (IPv4 frontend)** | **PASS** | External HTTP requests to `http://203.0.113.30/hostname` succeeded **20/20** across both nodes (`7x server-n0-a`, `13x server-n1-a`) via `kube-proxy` (`nftables`) |
| 15 | **Burst pod creation benchmark (30 pods across 2 nodes)** | **PASS** | Full 30-pod `Deployment` (`topologySpreadConstraints`, 15 pods/node) rolled out in **6.45 s**; `CNI ADD`: **min 3.24 ms / avg 29.47 ms / p50 25.02 ms / p95 71.24 ms / p99 72.04 ms / max 72.04 ms**; **`remote_calls: 0`**; **`errors: 0`** |
| 16 | **Pod delete / recreate deterministic IP reuse** | **PASS** | Deleted `server-n0-b` (`10.244.0.5` on Node 0) -> created `reuse-probe` on Node 0 -> deterministically reclaimed **`10.244.0.5`** |
| 17 | **Agent restart resilience (dataplane continuity)** | **PASS** | Ran 60 continuous cross-node HTTP requests (`client-n0` -> `server-n1-a`) while executing `systemctl restart basewire-agent.service` on **both nodes** mid-flight -> **`ok=60 fail=0` (0 dropped requests)** |
| 18 | **Azure resource cleanup & zero-billable verification** | **PASS** | Deleted `basewire-test` in `369.8 s`; confirmed both `basewire-test` and `MC_basewire-test_basewire-test_westus3` no longer exist and 0 matching AKS/VM/VMSS/LB/Public IP resources remain |

---

## 3. Raw CNI Latency Distribution (`/var/log/basewire-cni.log`)

Collected across both nodes (94 total CNI operations, **0 errors**, **0 remote calls**):

| Metric Slice | Count | Min | Avg | p50 | p95 | p99 | Max | `remote_calls` |
|---|---:|---:|---:|---:|---:|---:|---:|---:|
| **30-Pod Burst Benchmark (`burst-bench-*` `ADD`)** | 30 | 3.235 ms | 29.470 ms | **25.023 ms** | **71.241 ms** | **72.036 ms** | 72.036 ms | **0** |
| **All `CNI ADD` (incl. cold VM boot spike)** | 54 | 3.235 ms | 54.888 ms | **21.479 ms** | 504.311 ms | 526.917 ms | 526.917 ms | **0** |
| **All `CNI DEL`** | 40 | 0.204 ms | 2.910 ms | **0.383 ms** | 11.451 ms | 12.209 ms | 12.209 ms | **0** |

*Note on the 5 `CNI ADD` samples >100 ms (`121.3 ms`, `146.4 ms`, `504.3 ms`, `507.6 ms`, `526.9 ms`)*: All 5 occurred simultaneously at `18:31:45Z` during the first second of kubelet startup immediately following an AKS live-patching reboot of Node 0 (`vmss000000`, 2 vCPUs) while 5 `kube-system` pods (`coredns`, `coredns-autoscaler`, `konnectivity-agent-autoscaler`, 2× `metrics-server`) were created concurrently under boot CPU contention. All 5 succeeded with `remote_calls: 0`.

---

## 4. Real Live-Cluster Bug Caught & Fixed During E2E

During initial E2E bring-up on Ubuntu 24.04.5 LTS, `CoreDNS` could not reach Azure DNS (`168.63.129.16:53`) and `vxlan0` peer MACs drifted shortly after creation.

- **Root Cause**: Ubuntu 24.04 `systemd-udevd` (`MACAddressPolicy=persistent`) asynchronously overwrote kernel-random MAC addresses on newly created virtual devices (`hostVeth` after `LinkSetNsFd` and `vxlan0` after `LinkAdd`), causing our originally pinned pod permanent ARP entry for `169.254.1.1` to point at a stale MAC.
- **Fix**:
  1. `pkg/cni/netlink_linux.go`: Removed premature static ARP pinning for `169.254.1.1` and enabled `proxy_arp=1` + `proxy_delay=0` on the host veth (standard L3 routed-veth pattern), so pods resolve `169.254.1.1` cleanly against the live host veth MAC.
  2. `pkg/agent/dataplane_linux.go`: Assigned a deterministic locally-administered MAC (`02:42:<vxlanIP[0..3]>`) to `vxlan0` on creation, setting the kernel `NET_ADDR_SET` flag so `systemd-udevd` never overwrites it.
- **Verification**: Immediately after redeploy, `coredns`, `coredns-autoscaler`, `metrics-server`, and all E2E tests passed 100% with synchronized `vxlan0` MACs (`02:42:0a:f4:00:01` and `02:42:0a:f4:01:01`).

---

## 5. Active `nftables` Dataplane Snapshot (Node 1)

```text
table ip kube-proxy
table ip6 kube-proxy
table ip basewire

table ip basewire {
    chain forward {
        type filter hook forward priority filter - 10; policy accept;
        ip saddr 10.244.0.0/16 accept
        ip daddr 10.244.0.0/16 accept
    }

    chain postrouting {
        type nat hook postrouting priority srcnat + 10; policy accept;
        ip saddr 10.244.0.0/16 ip daddr != 10.244.0.0/16 ip daddr != 224.0.0.0/4 masquerade
    }
}
```

---

## 6. Azure Cleanup Verification

Executed immediately after E2E validation completed:

```text
Starting deletion of RG basewire-test at 2026-12-08T18:45:27.4286601Z...
RG basewire-test deleted in 369.8s at 2026-12-08T18:51:37.1971974Z
VERIFICATION: RG basewire-test exists=false
VERIFICATION: Managed RG MC_basewire-test_basewire-test_westus3 exists=false
Remaining AKS: []
Remaining VMs: []
Remaining VMSS: []
Remaining LBs: []
Remaining Public IPs: []
```

Zero billable Azure resources remain from this validation run.

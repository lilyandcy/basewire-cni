# Apples-to-Apples Benchmark: `basewire` (Baked PIS `v2`) vs. Stock AKS Azure CNI Overlay + Cilium

This report compares our baked, zero-DaemonSet **`basewire`** prototype (Phase 1 BYO-CNI burst + Phase 2 real AKS Prepared Image Specification `v2`) head-to-head against stock **AKS Azure CNI Overlay + Cilium** (`--network-plugin azure --network-plugin-mode overlay --network-dataplane cilium`) on identical Azure infrastructure.

*(For the live head-to-head benchmark against stock **AKS Azure CNI Overlay (non-Cilium)** — including scale-out to 1st pod, 2nd/warm pods, pod delete, ICMP/TCP latency, and `iperf3` throughput — see [`docs/BENCHMARK-VS-AZURE-OVERLAY.md`](BENCHMARK-VS-AZURE-OVERLAY.md).)*

---

## 1. Identical Infrastructure & Test Configuration

| Dimension | `basewire` (Phase 1 & Phase 2 PIS `v2`) | Stock AKS Azure CNI Overlay + Cilium (Phase 3) |
|---|---|---|
| **Subscription / Region** | `<subscription-id>`, `westus3` | `<subscription-id>`, `westus3` |
| **Kubernetes Version** | `v1.36.5` | `v1.36.5` |
| **Node OS / Kernel / CRI** | Ubuntu 24.04.5 LTS, `6.8.0-1073-azure`, `containerd://2.3.7-4` | Ubuntu 24.04.5 LTS, `6.8.0-1073-azure`, `containerd://2.3.7-4` |
| **Node VM SKU & Size** | `Standard_D2s_v5` (2 vCPU, 8 GiB RAM), 2 → 3 nodes (max 6 vCPUs) | `Standard_D2s_v5` (2 vCPU, 8 GiB RAM), 2 → 3 nodes (max 6 vCPUs) |
| **AKS Network Flags** | `--network-plugin none` + baked PIS `v2` systemd agent | `--network-plugin azure --network-plugin-mode overlay --network-dataplane cilium` |
| **Pod CIDR / Service CIDR** | `10.244.0.0/16` (`/24` per node), `10.0.0.0/16` | `10.244.0.0/16` (`/24` per node), `10.0.0.0/16` |
| **Service Proxy / Dataplane** | Standard `kube-proxy` (`nftables`) + VXLAN UDP/8472 | Cilium eBPF (`kube-proxy`-less) + Azure SDN native overlay |
| **Burst Workload** | 30 × `registry.k8s.io/pause:3.10` (15/node on 2 nodes, image warm) | 30 × `registry.k8s.io/pause:3.10` (15/node on 2 nodes, Node 3 cordoned, image warm) |

---

## 2. Executive Summary — Side-by-Side Comparison

| Metric | `basewire` (Baked PIS `v2` / Phase 1) | Stock AKS Azure CNI Overlay + Cilium | Delta / Observation |
|---|---:|---:|---|
| **Live Scale-Out (`2 → 3` nodes) ARM Wall Time** | **`69.78 s`** *(cached PIS `v2`)* | **`101.04 s`** | **`31.26 s` faster (`-31%`)** |
| **Node Created → `Ready=True` (Scale-Out Node 3)** | **`0 s`** *(all 3 nodes: `0 s`, `0 s`, `1 s`)* | **`+46.3 s`** (`+47 s` K8s condition; initial 2 nodes: `+35 s`, `+46 s`) | **Eliminates ~46 s post-registration wait** |
| **Node Created → `NetworkUnavailable=False`** | **`0 s`** *(no CNI taint)* | **`+51 s`** *(initial 2 nodes: `+52 s`, `+64 s`)* | **Eliminates ~51–64 s Cilium taint window** |
| **Node Created → First Workload Pod Ready (Node 3)** | Ready immediately at `0 s` | **`+55 s`** (`00:08:53Z → 00:09:48Z`, `pause:3.10`) | Workload blocked on `node.cilium.io/agent-not-ready` until `+51 s` |
| **Networking Images Pulled at Node Boot** | **`0 MB`** (0 CNI DaemonSets; baked in image) | **`632.5 MB`** (7 images across `cilium`, `azure-cns`, `ip-masq-agent`) | Primary driver of the `+46 s` boot delay |
| **30-Pod Burst Rollout Wall Time (2 nodes, warm)** | **`6.45 s`** *(Phase 1)* | **`8.89 s`** | **`2.44 s` faster (`-27%`)** |
| **30-Pod Burst `CNI ADD` Latency — p50** | **`25.02 ms`** | **`1,393 ms`** (`601 ms` IPAM/CNS + `770 ms` Cilium EP) | **`55.7×` faster p50** |
| **30-Pod Burst `CNI ADD` Latency — p95 / p99** | **`71.24 ms` / `72.04 ms`** | **`3,647 ms` / `3,981 ms`** | **`51.2×` / `55.3×` faster tail** |
| **Warm Sequential Single-Pod `CNI ADD`** | **`6.07–9.96 ms`** *(PIS `v2`)* | **`110–219 ms`** *(p50 `119 ms`, `n=5`)* | **`~15×` faster steady-state** |
| **`CNI DEL` Latency — p50 / max** | **`0.38 ms` / `12.21 ms`** (`n=40`) | **`34 ms` / `128 ms`** (`n=7`) | **`~89×` faster p50** |
| **Runtime IPAM / Daemon RPCs per `CNI ADD`** | **`0`** (local file-locked `/24` bitmap) | **Local IPC/HTTP** (`azure-ipam` → `azure-cns` + `cilium-cni` → `cilium-agent`) | Both avoid Azure ARM/DNC JIT calls in Overlay mode |
| **CNI Binaries on Disk (`/opt/cni/bin` + agent)** | **`11.12 MB`** *(PIS `v2`)* / **`12.92 MB`** *(PIS `v3` w/ NetPol + `hostPort` + `/metrics`)* | **`146.3 MB`** CNI plugins alone (`119.3 MB` `cilium-cni` + `27.0 MB` `azure-ipam`) | **`11×–13×` smaller binaries** |
| **Steady-State Per-Node Networking RAM (RSS)** | **`94.4–95.4 MB / node`** *(live `ps` on PIS `v3`: `13.8–14.9 MB` `basewire-agent` + `80.6 MB` `kube-proxy`)* | **`367.0 MB / node`** measured DaemonSet RSS (**`471–486 MB`** on `cilium-operator` nodes) | **`3.8×–5.1×` lower networking RAM** *(both live `ps`)* |
| **Pod Interface MTU** | `1450 B` *(VXLAN encapsulation overhead)* | **`1500 B`** *(Azure SDN native overlay)* | **Cilium wins** (full VNet MTU, no VXLAN header) |
| **ICMP Latency (Same-Node / Cross-Node Avg)** | `0.055–0.061 ms` / `0.620–0.943 ms` | `0.124 ms` / `1.493 ms` | Both sub-2 ms; `basewire` slightly lower in these runs |
| **VNet IP Efficiency (`ipConfigurations` / VM)** | **`1` per VM** (**0** pod VNet IPs) | **`1` per VM** (**0** pod VNet IPs) | **Tie** — both completely eliminate VNet IP exhaustion |

---

## 3. Test 1 — Node Cold Boot & Live Scale-Out (`2 → 3` Nodes)

### Initial 2-Node Cluster Provisioning (`az aks create`, `229.7 s`)

On stock AKS Azure CNI Overlay + Cilium, both initial nodes registered with `Ready=False` and `NetworkUnavailable=True` (`NoRouteCreated` / `node.cilium.io/agent-not-ready:NoSchedule`) while waiting for networking DaemonSets:

| Initial Cilium Node | K8s Node Created | `Ready=True` | `NetworkUnavailable=False` (`CiliumIsUp`) | Post-Registration Delay (`Ready` / `NetUp`) |
|---|---|---|---|---:|
| `aks-nodepool1-12124767-vmss000000` | `08:05:59Z` | `08:06:45Z` | `08:07:03Z` | **`+46 s`** / **`+64 s`** |
| `aks-nodepool1-12124767-vmss000001` | `08:05:59Z` | `08:06:34Z` | `08:06:51Z` | **`+35 s`** / **`+52 s`** |

*(By contrast, initial baked PIS `v2` nodes transitioned `Node Created → Ready=True` in **`0 s`** and **`1 s`**.)*

### Live Scale-Out (`2 → 3` Nodes): Second-by-Second Node 3 Breakdown

- **Stock AKS Cilium Overlay**: `az aks nodepool scale --node-count 3` ran from `2026-12-09T00:08:15.147Z` to `00:09:56.189Z` = **`101.04 s`**.
- **Baked PIS `v2` (`basewire`)**: `az aks nodepool scale --node-count 3` ran from `2026-12-08T23:21:55.878Z` to `23:23:05.667Z` = **`69.78 s`**.

Where did the **`+46.3 s` to `+55 s`** of post-registration delay go on Cilium Node 3 (`aks-nodepool1-12124767-vmss000002`, `10.224.0.6`)? Extracted directly from `systemd`, `kubelet`, `containerd`, `cilium-agent`, `azure-cns`, and Kubernetes events:

| UTC Timestamp | Offset from Node Created | Event on Cilium Node 3 (`vmss000002`) |
|---|---:|---|
| `00:08:15.147Z` | `-38.6 s` | `az aks nodepool scale --node-count 3` invoked |
| `00:08:47Z` | `-6.8 s` | `containerd.service` started |
| `00:08:50Z` | `-3.8 s` | `kubelet.service` started (`Ready=False`, `KubeletNotReady: container runtime network not ready: cni plugin not initialized`) |
| `00:08:53.756Z` | **`0.0 s`** | Kubernetes `Node` object created; DaemonSets (`cilium-86d9j`, `azure-cns-28m7w`, `azure-ip-masq-agent-l5b42`) scheduled immediately |
| `00:08:55Z – 00:09:43Z` | `+1 s → +49 s` | **`containerd` pulls & unpacks 7 networking container images (`632.5 MB` total)** from MCR (`cilium-distroless` 326.2 MB, `cilium-distroless-init` 137.9 MB, `cilium-log-collector` 41.4 MB, `azure-iptables-monitor` 38.5 MB, `azure-cns` 37.5 MB, `ip-masq-agent-v2` 28.9 MB, `azure-ipam` 22.5 MB) |
| `00:08:59Z` | `+5.2 s` | `first-workload-n3` (`pause:3.10`, pinned to Node 3) submitted → blocked (`FailedScheduling`: `had untolerated taint {node.cilium.io/agent-not-ready: }`) |
| `00:09:13Z – 00:09:32Z` | `+19 s → +38 s` | `cilium-86d9j` initContainers (`install-cni-binaries`, `mount-cgroup`, `apply-sysctl-overwrites`, `clean-cilium-state`) + `azure-cns` initContainer (`cni-installer`) copy `146.3 MB` of CNI binaries (`cilium-cni` + `azure-ipam`) to `/opt/cni/bin` |
| `00:09:32.736Z` | `+39.0 s` | `cilium-agent` container starts & bootstraps BPF dataplane (`952 ms` to API up) |
| `00:09:35Z` | `+41.2 s` | `azure-cns` container starts, loads `NodeNetworkConfig` (`10.244.2.0/24`) |
| `00:09:40.023Z` | **`+46.3 s`** | `azure-cns` writes `/etc/cni/net.d/05-cilium.conflist` |
| `00:09:40.083Z` | **`+46.3 s`** | `kubelet` flips **`Ready=True`** (`+47 s` in K8s `lastTransitionTime`) |
| `00:09:44Z` | **`+51 s`** | `cilium-86d9j` reaches `3/3 Ready`, clears `node.cilium.io/agent-not-ready` taint, flips **`NetworkUnavailable=False` (`CiliumIsUp`)** |
| `00:09:48Z` | **`+55 s`** | `first-workload-n3` scheduled (`00:09:44Z`), pulls `pause:3.10`, and becomes **`Ready=True`** (`10.244.2.40`) |
| `00:09:56.189Z` | `+62.4 s` | `az aks nodepool scale` ARM operation completes (**`101.04 s`** total) |

#### Networking Container Images Pulled on Every Fresh Cilium Node Boot

| Container Image (MCR) | Unpacked Size on Node 3 |
|---|---:|
| `oss/v2/cilium/cilium-distroless:1.17.13-2` | `326.2 MB` |
| `oss/v2/cilium/cilium-distroless-init:1.17.13-2` | `137.9 MB` |
| `aks/hcp/cilium-log-collector:v0.2.36` | `41.4 MB` |
| `aks/hcp/azure-iptables-monitor:v0.0.15` | `38.5 MB` |
| `containernetworking/azure-cns:v1.7.15` | `37.5 MB` |
| `aks/ip-masq-agent-v2:v0.1.33` | `28.9 MB` |
| `containernetworking/azure-ipam:v0.3.26` | `22.5 MB` |
| **Total Networking Images Pulled per Node Boot** | **`632.5 MB`** |

**Key takeaway**: Even though `cilium-agent` itself initialized in ~1 s once its container started, **~39–46 seconds** of every new node's cold boot on stock AKS Cilium Overlay is spent pulling/unpacking `632.5 MB` of DaemonSet images and running initContainers to copy `146.3 MB` of CNI binaries onto `/opt/cni/bin` after `kubelet` has already registered the node. Baking `basewire` into the PIS image eliminated that entire DaemonSet boot phase (`0 s` post-registration delay; `733.8 ms` from kubeconfig availability to `CNI READY`).

---

## 4. Test 2 — 30-Pod Burst & Warm Single-Pod `CNI ADD` / `DEL` Latency

### Methodology Notes (Fairness & Exactness)
- Node 3 was cordoned so the burst ran across exactly **2 × `Standard_D2s_v5` nodes (15 pods/node)** — matching Phase 1's 2-node cluster topology identically.
- `registry.k8s.io/pause:3.10` was **pre-pulled warm** on both Nodes 0 and 1 before starting the burst timer (eliminating registry pull variance).
- *(Minor test-harness note: an initial deployment attempt using `topologySpreadConstraints` stalled at 2 pods because Kubernetes counted the cordoned 3rd node as a topology domain; we deleted it cleanly and re-ran with explicit 2-node `nodeAffinity` + `topologySpreadConstraints` across Nodes 0 & 1, confirming **15 pods on Node 0**, **15 pods on Node 1**, and **0 `FailedCreatePodSandBox` or `NetworkPluginNotReady` events**.)*
- Exact millisecond-precision CNI timings on Cilium Overlay were extracted directly from `/var/log/cilium-cni.log` (`Processing CNI ADD request` → `Created veth pair` → `Endpoint successfully created` → `CNI ADD processing complete`) matched to the exact 30 live `burst-bench` pod names and 5 `seq-warm-*` pod names.

### Exact `CNI ADD` & `CNI DEL` Percentile Comparison

| Benchmark Slice | CNI | `n` | Min | Avg | **p50** | **p95** | **p99** | Max |
|---|---|---:|---:|---:|---:|---:|---:|---:|
| **30-Pod Burst — `CNI ADD` Total** | `basewire` | 30 | `3.24 ms` | `29.47 ms` | **`25.02 ms`** | **`71.24 ms`** | **`72.04 ms`** | `72.04 ms` |
| **30-Pod Burst — `CNI ADD` Total** | **Cilium Overlay** | 30 | `255.0 ms` | `1,573.63 ms` | **`1,393.0 ms`** | **`3,647.0 ms`** | **`3,981.0 ms`** | `3,981.0 ms` |
| &nbsp;&nbsp;↳ `Start → veth` (`azure-ipam` → `azure-cns` RPC + veth) | Cilium Overlay | 30 | `39.0 ms` | `534.40 ms` | `601.0 ms` | `805.0 ms` | `861.0 ms` | `861.0 ms` |
| &nbsp;&nbsp;↳ `veth → Cilium EP Ready` (identity + BPF attach) | Cilium Overlay | 30 | `214.0 ms` | `1,032.70 ms` | `770.0 ms` | `3,025.0 ms` | `3,342.0 ms` | `3,342.0 ms` |
| **Warm Sequential Single-Pod `CNI ADD`** | `basewire` (PIS `v2`) | 3 | `6.07 ms` | `7.14 ms` | **`7.45 ms`** | `7.89 ms` | `7.89 ms` | `7.89 ms` *(9.96 ms w/ CoreDNS)* |
| **Warm Sequential Single-Pod `CNI ADD`** | **Cilium Overlay** (`seq-warm-1..5`) | 5 | `110.0 ms` | `142.60 ms` | **`119.0 ms`** | `219.0 ms` | `219.0 ms` | `219.0 ms` |
| **`CNI DEL` Total** | `basewire` | 40 | `0.20 ms` | `2.91 ms` | **`0.38 ms`** | `11.45 ms` | `12.21 ms` | `12.21 ms` |
| **`CNI DEL` Total** | **Cilium Overlay** | 7 | `30.0 ms` | `49.14 ms` | **`34.0 ms`** | `128.0 ms` | `128.0 ms` | `128.0 ms` |

### Burst Rollout Wall Time & K8s Pod-Level Timings (30 Pods, 2 Nodes)
- **`basewire` (Phase 1)**: Full 30-pod rollout completed in **`6.45 s`**.
- **Cilium Overlay (Phase 3)**: Full 30-pod rollout completed in **`8.89 s`** (`00:16:18.870Z → 00:16:27.769Z`); Kubernetes Pod `Scheduled → Ready` (1 s granularity): `min = 3 s`, `avg = 3.87 s`, `p50 = 4 s`, `p95 = 5 s`, `p99 = 6 s`, `max = 6 s`.

### Where Cilium's Per-Pod `CNI ADD` Time Goes (Sample Trace from `/var/log/cilium-cni.log`)

Even for a **single uncontended warm pod** (`seq-warm-1` and `seq-warm-5` on Node 0):

```text
Steps for seq-warm-1 (total = 219 ms):
  +    0.0 ms  Processing CNI ADD request
  +   27.0 ms  Created veth pair        (delegated azure-ipam -> azure-cns HTTP RPC + netlink veth)
  +   47.0 ms  Configuring link / Adding route
  +  218.0 ms  Endpoint successfully created  (cilium-agent endpoint create, identity alloc, eBPF attach)
  +  219.0 ms  CNI ADD processing complete

Steps for seq-warm-5 (total = 112 ms):
  +    0.0 ms  Processing CNI ADD request
  +   18.0 ms  Created veth pair
  +   36.0 ms  Configuring link / Adding route
  +  112.0 ms  Endpoint successfully created
  +  112.0 ms  CNI ADD processing complete
```

Under a **15-pod simultaneous burst on a 2-vCPU VM**, two factors compound:
1. Delegated `azure-ipam` forks and makes local HTTP RPCs (`RequestIPConfig`) to `azure-cns` (`54` `RequestIPConfig` calls logged on Node 0 and `50` on Node 1 over the 15-minute test window), pushing `Start → veth` from `18–27 ms` up to **`601 ms` p50 / `861 ms` max**.
2. `cilium-agent` concurrently allocates endpoints, resolves security identities, and attaches/regenerates eBPF programs across 15 pods on 2 vCPUs, pushing `veth → Endpoint ready` from `90–191 ms` up to **`770 ms` p50 / `3,342 ms` max**.
3. By contrast, `basewire` executes a single `3.74 MB` static binary with a local `flock` bitmap and netlink veth setup (`0` daemon RPCs, `0` eBPF compilation/regeneration), keeping 15-pod-per-node burst `CNI ADD` at **`25.02 ms` p50 / `72.04 ms` max**.

*(Note: `azure-cns` in Azure CNI Overlay mode allocates from the node's pre-assigned `/24` `NodeNetworkConfig` locally rather than calling Azure DNC/ARM on every pod — so like `basewire`, Overlay Cilium does NOT suffer from Azure CNI Dynamic/Legacy JIT ARM latency. The overhead is purely local multi-hop CNI delegation + eBPF endpoint creation.)*

---

## 5. Test 3 — Steady-State Resource Footprint & Dataplane Comparison

### Measured Networking RAM & CPU on Stock AKS Cilium Overlay (`ps` RSS + `kubectl top`)

Measured across Nodes 0 and 1 (`Standard_D2s_v5`, 8 GiB RAM) with ~40 running pods:

| Process / Component | Node 0 RSS (`ps`) | Node 1 RSS (`ps`) | CPU (`ps %` / `kubectl top`) | Scope |
|---|---:|---:|---|---|
| `cilium-agent` | `202.1 MB` | `204.4 MB` | `1.9–2.1%` (`15–33m` pod) | Every node (DaemonSet) |
| `azure-cns` | `64.4 MB` | `61.7 MB` | `0.1%` (`2m` pod) | Every node (DaemonSet) |
| `cilium-log-collector` (`fluent-bit`) | `46.5 MB` | `46.4 MB` | `0.2%` | Every node (Cilium sidecar) |
| `azure-iptables-monitor` | `33.3 MB` | `33.5 MB` | `0.0%` | Every node (Cilium sidecar) |
| `ip-masq-agent-v2` | `20.7 MB` | `20.8 MB` | `0.0%` (`1m` pod) | Every node (DaemonSet) |
| **Per-Node DaemonSet Networking Subtotal** | **`367.0 MB`** | **`366.8 MB`** | **`~2.2–2.4%`** | **Every cluster node** |
| `cilium-operator` (2 cluster replicas) | `104.5 MB` | `119.6 MB` | `1–7m` | 2 nodes per cluster |
| **Total on Operator-Hosting Nodes** | **`471.5 MB`** | **`486.4 MB`** | — | Operator-hosting nodes |

**Live `basewire` RSS comparison (measured via `ps -eo pid,rss,comm` on PIS `v3`, identical `Standard_D2s_v5` / Ubuntu 24.04.5 / AKS `v1.36.5` node)**:
- `basewire-agent` (including Watch reflectors, `NetworkPolicy` engine, and `/metrics`): **`14.86 MB`** (`15,212 KB`) idle / **`13.78 MB`** (`14,108 KB`) under active `NetworkPolicy` enforcement.
- `kube-proxy` (`nftables` mode): **`80.57–80.66 MB`** (`82,504–82,596 KB`).
- **Combined per-node networking RSS**: **`94.4–95.4 MB`** vs. **`367.0 MB`** per node on stock AKS Cilium Overlay (**`3.85×` lower** on regular nodes, **`5.0×–5.1×` lower** vs. `471.5–486.4 MB` on `cilium-operator` nodes), with **`0`** CNI DaemonSets and `12.92 MB` total binaries on disk (vs. `146.3 MB` for `cilium-cni` + `azure-ipam`).

### Dataplane Latency, MTU, and VNet IP Efficiency

| Dataplane Metric | `basewire` (VXLAN + `kube-proxy nftables`) | Stock AKS Azure CNI Overlay + Cilium (eBPF) |
|---|---|---|
| **Pod `eth0` MTU** | `1450 B` (50 B VXLAN header overhead) | **`1500 B`** (Azure SDN native encapsulation) |
| **Same-Node Pod-to-Pod ICMP (min/avg/max)** | `0.048 / 0.055 / 0.062 ms` (PIS `v2`) | `0.084 / 0.124 / 0.279 ms` |
| **Cross-Node Pod-to-Pod ICMP (min/avg/max)** | `0.620–0.943 ms` avg (0% loss) | `1.143 / 1.493 / 2.038 ms` (0% loss) |
| **VMSS NIC `ipConfigurations` per VM** | **`1` per VM** (`0` pod VNet IPs) | **`1` per VM** (`0` pod VNet IPs) |

---

## 6. Honest Trade-Offs: What Azure CNI Overlay + Cilium Gives You That `basewire` Doesn't

`basewire` wins decisively on **node boot time (`0 s` vs. `+46–51 s` post-registration, `-31 s` ARM scale-out)**, **`CNI ADD` latency (`55×` faster burst p50/p99)**, and **memory/image footprint (`0 MB` vs. `632.5 MB` boot pull)** — specifically because it is a minimal, baked L3 VXLAN CNI paired with `kube-proxy`.

In production, stock **AKS Azure CNI Overlay + Cilium** delivers major capabilities that `basewire` deliberately omits:

1. **Azure SDN Native Overlay Routing (Full `1500 B` MTU, No Guest VXLAN Tax)**: Azure CNI Overlay programs pod CIDR routes directly into the Azure host SDN fabric (`NodeNetworkConfig`), avoiding guest-OS VXLAN encapsulation CPU overhead and preserving full **1500 B MTU** on every pod interface (vs. `1450 B` on `basewire`).
2. **L7 & FQDN Policy Enforcement**: While `basewire` (PIS `v3`) now enforces standard Kubernetes **L3/L4 `NetworkPolicy`** natively via `nftables` (live-validated 29/29 on AKS `v1.36.5`), Cilium additionally enforces `CiliumNetworkPolicy`, identity-based policy, DNS/FQDN egress rules, and L7 HTTP/gRPC/Kafka policy natively in eBPF.
3. **eBPF `kube-proxy` Replacement**: Eliminates `kube-proxy` completely, using O(1) eBPF hash maps for `ClusterIP`/`NodePort`/`LoadBalancer` Services, socket-level load balancing, and better scaling at thousands of Services.
4. **Observability & Diagnostics**: Hubble flow logs, DNS visibility, L7 metrics, `cilium-log-collector`, and native Azure Monitor / Geneva integration.
5. **Enterprise AKS Lifecycle & Features**: Managed upgrades, dual-stack IPv4/IPv6, dynamic/scalable CIDR lifecycle via AKS control plane + `azure-cns`, wire encryption options, and full Microsoft AKS production support.

### Strategic Takeaway

The benchmark pinpoints **exactly where stock AKS Cilium Overlay pays its latency tax**:
- **~46 s of node scale-out delay** comes from the **DaemonSet delivery model** (pulling `632.5 MB` of MCR images and copying `146.3 MB` of CNI binaries *after* `kubelet` starts), not from `cilium-agent`'s ~1 s core startup.
- **~1.4–4.0 s of burst `CNI ADD` latency** comes from **multi-hop local CNI delegation (`cilium-cni` → `azure-ipam` → `azure-cns`) + synchronous per-pod eBPF endpoint regeneration** under 2-vCPU burst contention.

This means AKS can either:
1. Offer a **baked minimal VHD CNI** (like `basewire` + `kube-proxy nftables`, ideally backed by Azure SDN native routes or VXLAN) for latency/boot-critical workloads that do not require Cilium L7/FQDN policy, **and/or**
2. Apply the **baked-image / zero-pull lessons** from `basewire` (pre-caching Cilium & CNS container images and `/opt/cni/bin` binaries directly in the AKS VHD / AgentBaker image) to cut ~35–40 s off stock Cilium Overlay node scale-out without giving up Cilium's enterprise dataplane features.

---

## 7. Phase 3 Azure Cleanup Verification

Executed immediately after Phase 3 metric extraction completed:

```text
Deleting AKS cluster basewire-test...
Deleting resource group basewire-test...
Verifying remaining resources across subscription...
Matching RGs: []
Matching resources: []
```

Zero billable Azure resources remain from this benchmark run (`basewire-test` and `MC_basewire-test_basewire-test_westus3` are both completely deleted).

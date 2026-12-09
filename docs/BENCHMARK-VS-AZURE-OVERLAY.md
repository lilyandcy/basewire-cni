# Apples-to-Apples Benchmark: BaseWire CNI (Baked PIS) vs. Stock AKS Azure CNI Overlay (Non-Cilium)

This report compares **PIS-baked BaseWire CNI** (`--network-plugin none`, zero CNI DaemonSets, CNI Spec `1.1.0`) head-to-head against **Stock AKS Azure CNI Overlay (non-Cilium)** (`--network-plugin azure --network-plugin-mode overlay --network-dataplane azure`, backed by `azure-cns` + `azure-ip-masq-agent` + `kube-proxy`) on identical Azure AKS infrastructure using the exact same workload manifests, container images, and automated measurement harness.

*(For the comparison against AKS Azure CNI Overlay + **Cilium**, see [`docs/BENCHMARK-VS-CILIUM.md`](BENCHMARK-VS-CILIUM.md).)*

---

## 1. Identical Infrastructure & Test Configuration

Both clusters were provisioned **sequentially** (never concurrently) in the same region with identical Kubernetes, OS, kernel, container runtime, and VM specifications:

| Dimension | Stock AKS Azure CNI Overlay (Non-Cilium) | BaseWire CNI (Baked PIS) |
|---|---|---|
| **Region** | `westus3` | `westus3` |
| **Kubernetes Version** | `v1.36.5` | `v1.36.5` |
| **Node OS / Kernel / CRI** | Ubuntu 24.04.5 LTS, `6.8.0-1073-azure`, `containerd://2.3.7-4` | Ubuntu 24.04.5 LTS, `6.8.0-1073-azure`, `containerd://2.3.7-4` |
| **Node VM SKU & Scale** | `Standard_D2s_v5` (2 vCPU, 8 GiB RAM, 12.5 Gbps NIC), `2 → 3` nodes | `Standard_D2s_v5` (2 vCPU, 8 GiB RAM, 12.5 Gbps NIC), `2 → 3` nodes *(warmed PIS pool)* |
| **AKS Network Flags** | `--network-plugin azure --network-plugin-mode overlay --network-dataplane azure` | `--network-plugin none` + baked AKS Prepared Image Specification (PIS) |
| **CNI Spec / Config** | `cniVersion: 0.3.0` (`15-azure-swift-overlay.conflist`: `azure-vnet` + `portmap`) | `cniVersion: 1.1.0` (`10-basewire.conflist`: `basewire` w/ native `portMappings`) |
| **Service Proxy** | `kube-proxy` (`v1.36.5-19`, `iptables` mode, `55.6 MiB` RSS) | `kube-proxy` (`v1.36.5-19`, `iptables` mode, `55.4 MiB` RSS) |
| **Overlay Transport / Pod MTU** | Azure SDN native overlay (`eth0` / pod `eth0` **`1500 B`**) | Linux kernel VXLAN UDP/8472 (`vxlan0` / pod `eth0` **`1450 B`**) |
| **Pod CIDR / Service CIDR** | `10.244.0.0/16` (`/24` per node), `10.0.0.0/16` | `10.244.0.0/16` (`/24` per node), `10.0.0.0/16` |
| **Scale / Warm / Delete Image** | `registry.k8s.io/e2e-test-images/busybox:1.36.1-1` (`2.22 MB`, `httpd :8080`) | `registry.k8s.io/e2e-test-images/busybox:1.36.1-1` (`2.22 MB`, `httpd :8080`) |
| **Dataplane Benchmark Image** | `nicolaka/netshoot:v0.13` (`ping`, `python3` TCP RR/CRR, `iperf3`) | `nicolaka/netshoot:v0.13` (`ping`, `python3` TCP RR/CRR, `iperf3`) |

---

## 2. Executive Summary — Side-by-Side Results

| Metric | Stock AKS Azure CNI Overlay | BaseWire CNI (Baked PIS) | Delta / Winner |
|---|---:|---:|---|
| **1. Scale-Up (`2 → 3`) ARM Wall Time** | `101.00 s` | **`78.33 s`** | **BaseWire `-22.67 s` (`-22.4%`)** |
| **1. Node Created → `Ready=True` (Node 3)** | `34.0 s` *(poll: `+55.46 s → +89.61 s`)* | **`1.0 s`** *(poll: `+61.65 s → +62.37 s`)* | **BaseWire `-33.0 s` (zero DaemonSet wait)** |
| **1. Scale-Up `t0` → 1st Pod `Ready=True`** | `100.26 s` | **`84.00 s`** | **BaseWire `-16.26 s` (`-16.2%`)** |
| **1. Scale-Up `t0` → 1st Cross-Node HTTP 200** | `101.13 s` | **`85.21 s`** | **BaseWire `-15.92 s` (`-15.7%`)** |
| **1. 1st Pod Cold Image Pull (incl. kubelet queue)** | `773 ms` (`9.526 s` incl. waiting) | **`972 ms` (`5.768 s` incl. waiting)** | **BaseWire `-3.76 s` less DaemonSet pull contention** |
| **1. 1st Pod Node-Side `CNI ADD`** | `66.0 ms` | **`36.50 ms`** (`remote_calls: 0`) | **BaseWire `1.8×` faster** |
| **2. 2nd Pod on New Node — Client `Ready=True`** | **`2,063 ms`** | `2,216 ms` | **Near-tie** (control-plane/kubelet dominated) |
| **2. 2nd Pod on New Node — Node `CNI ADD`** | `58.0 ms` | **`6.16 ms`** (`remote_calls: 0`) | **BaseWire `9.4×` faster** |
| **2. 10 Sequential Warm Pods — Client `Ready` p50 / avg** | `2,055 ms` / `2,137 ms` | **`1,848 ms` / `1,966 ms`** | **BaseWire `-207 ms` p50 (`-10.1%`)** |
| **2. 10 Sequential Warm Pods — Node `CNI ADD` p50 / avg** | `46.0 ms` / `46.4 ms` | **`6.49 ms` / `7.42 ms`** (`remote_calls: 0`) | **BaseWire `7.1×` faster p50** |
| **2. Concurrent 2-Pod Pair (`dp-server`+`dp-client`) `CNI ADD`** | `78.0 ms`, `89.0 ms` | **`5.49 ms`, `7.74 ms`** | **BaseWire `12.6×` faster** |
| **3. 10 Sequential Pod Deletes — Client Wall p50 / avg** | `3,922 ms` / `3,972 ms` | **`3,880 ms` / `3,817 ms`** | **Tie** (`~3.8–4.0 s`, kubelet/API dominated) |
| **3. Node-Side `CNI DEL` (initial / containerd GC calls)** | **`4.0 ms`** med / `2–257 ms` GC | `9.98 ms` med / **`0.47–3.72 ms`** GC | Azure faster initial `DEL`; BaseWire tighter GC tail; **0 leaks on both** |
| **4. Same-Node Latency — ICMP / `TCP_RR` / `TCP_CRR` p50** | `0.045` / **`0.032`** / **`0.107` ms** | **`0.034`** / `0.036` / `0.116` ms | **Effective tie** (`< 10 µs` apart) |
| **4. Cross-Node Latency — ICMP / `TCP_RR` / `TCP_CRR` p50** | `1.030` / `0.693` / `1.561` ms | **`0.413`** / **`0.343`** / **`1.303` ms** | **BaseWire lower in this run** *(see placement caveat in §6)* |
| **5. Same-Node Throughput — `iperf3` `-P 1` / `-P 4` med** | **`32.13` / `37.50` Gbps** (`1500 B` MTU) | `28.34` / `34.62` Gbps (`1450 B` MTU) | **Azure Overlay `+13.4%` / `+8.3%`** |
| **5. Cross-Node Throughput — `iperf3` `-P 1` / `-P 4` med** | **`10.88` / `11.98` Gbps** (`1500 B` MTU) | `9.28` / `11.25` Gbps (`1450 B` MTU) | **Azure Overlay `+17.2%` / `+6.5%`** (SmartNIC offload vs SW VXLAN) |
| **6. CNI DaemonSets per Node** | `2` (`azure-cns` [2 containers], `azure-ip-masq-agent`) | **`0`** (`systemd` baked agent) | **BaseWire eliminates all CNI pods** |
| **6. CNI-Only Per-Node Memory (Live `ps` RSS)** | `104.9 MiB` (`107,432 KB`) | **`13.2 MiB`** (`13,520 KB`) | **BaseWire `7.95×` smaller (`-87.4%`)** |
| **6. Total Networking Memory incl. `kube-proxy` (RSS)** | `160.5 MiB` (`164,324 KB`) | **`68.6 MiB`** (`70,268 KB`) | **BaseWire `2.34×` smaller (`-57.2%`)** |

---

## 3. Benchmark 1 — Scale-Up (`2 → 3`) to 1st Pod on a New Node

### Methodology
1. On a steady 2-node cluster, pin `anchor-0` (`pause:3.10`) to Node 0, `anchor-1` (`pause:3.10`) to Node 1, and a pre-warmed `prober` (`busybox:1.36.1-1`) to Node 0.
2. Submit `pod-first` (`busybox:1.36.1-1`, serving `GET /index.html` on port `8080`, `terminationGracePeriodSeconds: 0`) with `podAntiAffinity` against `anchor-0`/`anchor-1` so it waits in `Pending` and targets Node 3 the moment Node 3 becomes schedulable.
3. At `t0`, invoke `az aks nodepool scale --node-count 3` in the background while polling Kubernetes every `250 ms` for Node 3 appearance, `Ready=True`, `pod-first` scheduling, `Ready=True`, and the first successful cross-node HTTP `200 OK` from `prober` on Node 0 to `pod-first` on Node 3.

### Exact Scale-Out Timeline from `t0`

| Milestone | Stock AKS Azure CNI Overlay | BaseWire CNI (Baked PIS) | Difference |
|---|---:|---:|---|
| Scale-out invoked (`t0`) | `0.00 s` | `0.00 s` | — |
| Node 3 object appeared (polled) | `+55.46 s` | `+61.65 s` | `+6.19 s` (VM boot variance) |
| **Node 3 `Ready=True` (polled)** | `+89.61 s` | **`+62.37 s`** | **BaseWire `-27.24 s`** |
| **K8s `Node Created → Ready=True`** | **`34.0 s`** | **`1.0 s`** | **BaseWire `-33.0 s`** |
| `pod-first` `PodScheduled` (polled) | `+90.14 s` | **`+76.23 s`** | **BaseWire `-13.91 s`** |
| `pod-first` `PodScheduled → PodReadyToStartContainers` | `1.0 s` | `2.0 s` | `1 s` K8s condition granularity |
| `pod-first` cold image pull (`busybox:1.36.1-1`, `2.22 MB`) | `773 ms` (`9.526 s` incl. waiting) | `972 ms` (`5.768 s` incl. waiting) | **BaseWire `-3.76 s` less pull queueing** |
| `pod-first` node-side `CNI ADD` (CNI log) | `66.0 ms` | **`36.50 ms`** (`remote_calls: 0`) | **BaseWire `-29.5 ms` (`1.8×` faster)** |
| **`pod-first` `Ready=True` (polled)** | `+100.26 s` | **`+84.00 s`** | **BaseWire `-16.26 s`** |
| **First cross-node HTTP `200 OK` (`Node 0 → Node 3`)** | **`+101.13 s`** | **`+85.21 s`** | **BaseWire `-15.92 s`** |
| **ARM `az aks nodepool scale` completion** | `101.00 s` | **`78.33 s`** | **BaseWire `-22.67 s` (`-22.4%`)** |

### Key Observations from Scale-Out
1. **Zero post-registration CNI delay on BaseWire**: On Cluster B, `basewire-agent.service` wrote `/etc/cni/net.d/10-basewire.conflist` at `06:22:33.97Z` — **`551 ms`** after `/var/lib/kubelet/kubeconfig` appeared (`kubeconfig_ready_ms: 15834.2 ms` → `conflist_ready_ms: 16384.9 ms`, with initial peer VXLAN routes synced in `22.8 ms`). Node 3 registered directly as `Ready=True` (`1.0 s` K8s transition vs. **`34.0 s`** waiting for `azure-cns` + `azure-ip-masq-agent` DaemonSet pods on Azure CNI Overlay).
2. **Less kubelet serial image-pull contention on BaseWire**: On Azure CNI Overlay, kubelet logged `Successfully pulled image ... in 773ms (9.526s including waiting)` — **`8.75 s`** of queue wait while `azure-cns`, `cni-telemetry-sidecar`, and `azure-ip-masq-agent` competed for kubelet's serial image puller. Without CNI DaemonSets, BaseWire's queue wait dropped to **`4.80 s`** (only cluster-wide CSI/security DaemonSets remained).
3. **Scheduler backoff nuance (transparent note)**: On BaseWire, `pod-first` hit two `FailedScheduling` retries at `06:22:33.72Z` and `06:22:34.70Z` during the sub-second node taint-removal window, triggering `kube-scheduler`'s exponential backoff (`1s → 2s → 4s → 8s`) so `pod-first` wasn't scheduled until `+76.23 s` (`~13.9 s` after Node 3 was already `Ready=True`). Even absorbing that scheduler backoff, BaseWire still served the first cross-node HTTP `200 OK` **`15.92 s` earlier** (`85.21 s` vs. `101.13 s`) and completed ARM scale-out **`22.67 s` faster** (`78.33 s` vs. `101.00 s`).

---

## 4. Benchmark 2 — 2nd Pod & 10 Sequential Warm Pods on the New Node

Immediately after `pod-first` became reachable on Node 3, `pod-second` and 9 additional sequential warm pods (`pod-warm-1`..`pod-warm-9`, pinned via `nodeName` to Node 3 with `imagePullPolicy: IfNotPresent`) were created one at a time.

### Summary (10 Sequential Warm Pods on Node 3)

| Metric | Stock AKS Azure CNI Overlay | BaseWire CNI (Baked PIS) | Ratio / Delta |
|---|---:|---:|---|
| **`pod-second` — Client Create → `Ready=True`** | `2,063.3 ms` | `2,215.9 ms` | `+152.6 ms` (single-sample variance) |
| **`pod-second` — Client Create → Cross-Node HTTP 200** | `2,986.8 ms` | `3,430.7 ms` | `+443.9 ms` |
| **`pod-second` — Node-Side `CNI ADD`** | `58.0 ms` | **`6.16 ms`** | **BaseWire `9.4×` faster** |
| **10 Warm Pods — Client `Ready` (min / avg / p50 / p95 / max)** | `1,969 / 2,137 / 2,055 / 2,567 / 2,567 ms` | **`1,496 / 1,966 / 1,848 / 2,728 / 2,728 ms`** | **BaseWire `-207 ms` p50 (`-10.1%`)** |
| **10 Warm Pods — Cross-Node HTTP 200 (min / avg / p50 / p95)** | `2,833 / 3,060 / 2,987 / 3,486 ms` | **`2,710` / `3,130` / `2,938` / `3,741 ms`** | **Effective tie** (`kubectl exec` overhead ~1 s) |
| **10 Warm Pods — Node-Side `CNI ADD` (min / avg / med / p95 / max)** | `37.0 / 46.4 / 46.0 / 58.0 / 58.0 ms` | **`5.55 / 7.42 / 6.49 / 12.10 / 12.10 ms`** | **BaseWire `7.1×` faster median** |
| **Concurrent Pair (`dp-server` + `dp-client-same`) — Node `CNI ADD`** | `78.0 ms`, `89.0 ms` | **`5.49 ms`, `7.74 ms`** | **BaseWire `12.6×` faster** |
| **Remote / Daemon IPAM RPCs per `CNI ADD`** | Local HTTP RPC (`azure-vnet` → `azure-cns`) | **`0`** (local `flock` bitmap) | **Zero daemon RPC dependency** |

**Per-Pod Node-Side `CNI ADD` Breakdown (Node 3 Logs)**:
- **Azure CNI Overlay** (`/var/log/azure-vnet.log`, PID `Environment variable set` → `Plugin stopped`):
  `pod-first: 66.0 ms`, `pod-second: 58.0 ms`, `pod-warm-1..9: 38.0, 50.0, 37.0, 46.0, 52.0, 50.0, 46.0, 43.0, 44.0 ms`.
- **BaseWire CNI** (`/var/log/basewire-cni.log`, `remote_calls: 0`):
  `pod-first: 36.50 ms`, `pod-second: 6.16 ms`, `pod-warm-1..9: 5.55, 6.78, 6.21, 12.10, 8.25, 5.90, 5.82, 6.92, 10.55 ms`.

**Honest takeaway**: At the CNI layer, BaseWire is **`7.1×` faster** for sequential warm pods (`6.49 ms` vs. `46.0 ms` median) and **`12.6×` faster** when two pods start concurrently (`5.49–7.74 ms` vs. `78–89 ms`) because `azure-vnet` executes an HTTP round-trip to `azure-cns` plus `portmap` delegation whereas BaseWire runs a single static binary with `remote_calls: 0`. However, for a **single sequential pod**, end-to-end client-observed `Ready=True` (`~1.85–2.06 s`) is dominated by Kubernetes API server / kubelet / `containerd` control-plane sync cycles rather than a `40 ms` CNI delta; BaseWire's CNI speedup becomes user-visible primarily during **concurrent bursts** (see [`docs/BENCHMARK-VS-CILIUM.md`](BENCHMARK-VS-CILIUM.md)) or high-churn scheduling.

---

## 5. Benchmark 3 — Pod Deletion (10 Sequential Deletions on Node 3)

All 10 warm pods (`pod-second`, `pod-warm-1`..`pod-warm-9`, all configured with `terminationGracePeriodSeconds: 0`) were deleted sequentially via `kubectl delete pod <name> --grace-period=0 --wait=true`.

| Metric | Stock AKS Azure CNI Overlay | BaseWire CNI (Baked PIS) | Observation |
|---|---:|---:|---|
| **Client Delete Wall Time — min** | `2,972.0 ms` | **`2,923.0 ms`** | Both ~3.0 s floor (kubelet stop + API sync) |
| **Client Delete Wall Time — avg** | `3,972.1 ms` | **`3,816.9 ms`** | Within `3.9%` (statistical tie) |
| **Client Delete Wall Time — p50** | `3,921.7 ms` | **`3,880.4 ms`** | Tie |
| **Client Delete Wall Time — p95 / max** | `6,022.4 ms` / `6,022.4 ms` | **`5,112.8 ms` / `5,112.8 ms`** | BaseWire `-0.91 s` lower max |
| **Node-Side Initial `CNI DEL` (min / avg / med / max)** | **`3.0 / 3.7 / 4.0 / 5.0 ms`** | `6.82 / 9.94 / 9.98 / 13.35 ms` | Azure initial `DEL` `~6 ms` faster |
| **Node-Side Subsequent `containerd` GC `CNI DEL` Calls** | `2.0–257.0 ms` (`47, 56, 61, 145, 257 ms` spikes) | **`0.47–3.72 ms`** (median `0.67 ms`) | BaseWire idempotent no-op `DEL` has tight `<4 ms` tail |
| **Post-Delete Leaked Host Veths** | **`0`** (`3` `azv*` veths = `3` live pods) | **`0`** (`3` `bw*` veths = `3` live pods) | **Tie — 0 leaks on both** |
| **Post-Delete Leaked IPAM Allocations** | **`0`** (`Assigned: 1, Available: 255` before `dp-*`) | **`0`** (`dp-server` immediately reused `10.244.2.3`) | **Tie — clean immediate IP reuse on both** |

---

## 6. Benchmark 4 — Data-Plane Latency (Same-Node & Cross-Node Pod-to-Pod)

Measured between `nicolaka/netshoot:v0.13` pods (`dp-client-same` on Node 3 → `dp-server` on Node 3 for same-node; `dp-client-cross` on Node 0 → `dp-server` on Node 3 for cross-node):
- **ICMP**: `ping -c 200 -i 0.02 <serverIP>` (0% packet loss on all runs).
- **`TCP_RR` (persistent)**: 500 sequential 64-byte request/response round-trips over a single `TCP_NODELAY` connection (after 20 warmup iterations).
- **`TCP_CRR` (connect + RR)**: 200 sequential fresh TCP 3-way handshake + 64-byte request/response + close iterations.

### Same-Node Pod-to-Pod Latency (ms)

| Probe | CNI | `n` | Min | Avg | **p50** | **p95** | **p99** | Max |
|---|---|---:|---:|---:|---:|---:|---:|---:|
| **ICMP RTT** | Azure CNI Overlay | 200 | `0.025` | `0.044` | `0.045` | `0.057` | `0.065` | `0.078` |
| **ICMP RTT** | **BaseWire PIS** | 200 | **`0.020`** | **`0.035`** | **`0.034`** | **`0.049`** | **`0.056`** | `0.094` |
| **`TCP_RR` (64 B persistent)** | **Azure CNI Overlay** | 500 | **`0.024`** | **`0.032`** | **`0.032`** | **`0.038`** | **`0.048`** | `0.094` |
| **`TCP_RR` (64 B persistent)** | BaseWire PIS | 500 | `0.027` | `0.039` | `0.036` | `0.047` | `0.061` | **`0.087`** |
| **`TCP_CRR` (connect + 64 B)** | **Azure CNI Overlay** | 200 | `0.102` | **`0.117`** | **`0.107`** | **`0.135`** | `0.226` | `0.917` |
| **`TCP_CRR` (connect + 64 B)** | BaseWire PIS | 200 | `0.102` | `0.124` | `0.116` | `0.171` | **`0.217`** | **`0.515`** |

### Cross-Node Pod-to-Pod Latency (ms)

| Probe | CNI | `n` | Min | Avg | **p50** | **p95** | **p99** | Max |
|---|---|---:|---:|---:|---:|---:|---:|---:|
| **ICMP RTT** | Azure CNI Overlay | 200 | `0.730` | `1.838` | `1.030` | `5.390` | `8.670` | `9.290` |
| **ICMP RTT** | **BaseWire PIS** | 200 | **`0.367`** | **`0.437`** | **`0.413`** | **`0.553`** | **`0.653`** | **`1.480`** |
| **`TCP_RR` (64 B persistent)** | Azure CNI Overlay | 500 | `0.666` | `0.700` | `0.693` | `0.731` | `0.822` | `1.349` |
| **`TCP_RR` (64 B persistent)** | **BaseWire PIS** | 500 | **`0.323`** | **`0.352`** | **`0.343`** | **`0.394`** | **`0.474`** | **`0.896`** |
| **`TCP_CRR` (connect + 64 B)** | Azure CNI Overlay | 200 | `0.992` | `1.897` | `1.561` | `4.192` | **`8.265`** | `15.809` |
| **`TCP_CRR` (connect + 64 B)** | **BaseWire PIS** | 200 | **`0.601`** | **`1.622`** | **`1.303`** | **`2.432`** | `9.302` | **`11.579`** |

**Honest placement caveat**: On same-node traffic (where physical Azure fabric is excluded), both CNIs are within **4–11 µs** of each other (`~32–45 µs` p50). On cross-node traffic, BaseWire's Linux kernel VXLAN path achieved `0.343 ms` `TCP_RR` p50 (`min 0.323 ms`, tracking right alongside raw host-to-host underlay ping `min 0.444 ms` on Cluster B), while Azure CNI Overlay measured `0.693 ms` `TCP_RR` p50 (`min 0.666 ms`). Because Cluster A and Cluster B were created sequentially in separate deployments without Proximity Placement Groups, roughly `0.3–0.4 ms` of the cross-node difference is expected physical rack/spine placement variance inside `westus3` rather than software VXLAN beating Azure SDN hardware encap. The key takeaway is that **BaseWire's kernel VXLAN adds negligible latency overhead (`< 50 µs` on top of raw VNet RTT)** and exhibits clean sub-millisecond `p99` (`0.474 ms` `TCP_RR`).

---

## 7. Benchmark 5 — Data-Plane Throughput (`iperf3`, 3 × 15 s Trials)

Measured with `iperf3 -c <serverIP> -t 15 -P <1|4> -J` across 3 consecutive 15-second trials per mode (`Standard_D2s_v5` has a `12.5 Gbps` nominal VM egress NIC limit).

### Same-Node Throughput (Pod-to-Pod on Node 3)

| Stream Mode | CNI | Pod MTU | Trial 1 Recv (retx) | Trial 2 Recv (retx) | Trial 3 Recv (retx) | **Median Recv** |
|---|---|---:|---:|---:|---:|---:|
| **TCP `-P 1`** | **Azure CNI Overlay** | `1500 B` | `32.861 Gbps` (`0`) | `32.132 Gbps` (`1,078`) | `30.587 Gbps` (`6`) | **`32.132 Gbps`** |
| **TCP `-P 1`** | BaseWire PIS | `1450 B` | `28.340 Gbps` (`1,213`) | `27.016 Gbps` (`1,054`) | `28.549 Gbps` (`1,719`) | `28.340 Gbps` (`-11.8%`) |
| **TCP `-P 4`** | **Azure CNI Overlay** | `1500 B` | `37.048 Gbps` (`32`) | `37.503 Gbps` (`23`) | `37.600 Gbps` (`310`) | **`37.503 Gbps`** |
| **TCP `-P 4`** | BaseWire PIS | `1450 B` | `36.223 Gbps` (`15,495`) | `34.373 Gbps` (`9,016`) | `34.620 Gbps` (`19`) | `34.620 Gbps` (`-7.7%`) |

### Cross-Node Throughput (Node 0 → Node 3)

| Stream Mode | CNI | Pod MTU | Trial 1 Recv (retx) | Trial 2 Recv (retx) | Trial 3 Recv (retx) | **Median Recv** |
|---|---|---:|---:|---:|---:|---:|
| **TCP `-P 1`** | **Azure CNI Overlay** | `1500 B` | `10.875 Gbps` (`600`) | `10.922 Gbps` (`1,071`) | `10.718 Gbps` (`533`) | **`10.875 Gbps`** |
| **TCP `-P 1`** | BaseWire PIS | `1450 B` | `9.415 Gbps` (`406`) | `9.033 Gbps` (`424`) | `9.281 Gbps` (`448`) | `9.281 Gbps` (`-14.7%`) |
| **TCP `-P 4`** | **Azure CNI Overlay** | `1500 B` | `12.019 Gbps` (`11,623`) | `11.977 Gbps` (`7,762`) | `11.984 Gbps` (`18,539`) | **`11.984 Gbps`** |
| **TCP `-P 4`** | BaseWire PIS | `1450 B` | `10.696 Gbps` (`21,846`) | `11.430 Gbps` (`7,817`) | `11.250 Gbps` (`2,722`) | `11.250 Gbps` (`-6.1%`) |

### MTU & Offload Analysis
- **Why Azure CNI Overlay wins peak throughput**: Azure CNI Overlay preserves the full **`1500 B`** pod MTU (`+3.4%` larger TCP MSS than `1450 B`) and offloads overlay encapsulation completely to Azure's host SmartNIC/SDN fabric. On `Standard_D2s_v5` (2 vCPUs, 12.5 Gbps NIC), Azure CNI Overlay reaches `10.88 Gbps` single-stream and saturates the NIC at `11.98 Gbps` on 4 streams.
- **How BaseWire performs on 2 vCPUs**: BaseWire encapsulates in Linux kernel software (`vxlan0`, UDP/8472, `1450 B` MTU) and evaluates `table ip basewire` `nftables` hooks, yet still achieves **`9.28 Gbps`** single-stream (`-14.7%`) and **`11.25 Gbps`** 4-stream (**`90%` of the 12.5 Gbps NIC**, within **`6.1%`** of Azure SDN Overlay) while leaving zero DaemonSets on the node. On same-node traffic, the `50 B` smaller pod MTU accounts for part of the `7.7%–11.8%` delta along with the extra `basewire` forward/postrouting `nftables` hook evaluation.

---

## 8. Node Footprint — DaemonSets, Live `ps` RSS & MTU

Captured directly on Node 3 of each cluster via `ps -eo pid,rss,comm` after completing all benchmarks:

| Component | Stock AKS Azure CNI Overlay (Node 3) | BaseWire CNI PIS (Node 3) |
|---|---:|---:|
| `azure-cns` (`cns-container`) | `61,204 KB` (`59.8 MiB`) | — |
| `azure-cni-telem` (`cni-telemetry-sidecar`) | `24,916 KB` (`24.3 MiB`) | — |
| `ip-masq-agent-v` (`azure-ip-masq-agent`) | `21,312 KB` (`20.8 MiB`) | — |
| `basewire-agent` (`systemd`, incl. built-in NetPol + SNAT + `/metrics`) | — | **`13,520 KB` (`13.2 MiB`)** |
| **Subtotal: CNI-Only RAM (RSS)** | **`107,432 KB` (`104.9 MiB`)** | **`13,520 KB` (`13.2 MiB`, `-87.4%`)** |
| `kube-proxy` (`v1.36.5-19`, `iptables` mode) | `56,892 KB` (`55.6 MiB`) | `56,748 KB` (`55.4 MiB`) |
| **Total Networking RAM incl. `kube-proxy` (RSS)** | **`164,324 KB` (`160.5 MiB`)** | **`70,268 KB` (`68.6 MiB`, `-57.2%`)** |
| **CNI DaemonSets Scheduled on Node** | **`2`** (`azure-cns`, `azure-ip-masq-agent`) | **`0`** |
| **Host `eth0` / Overlay / Pod `eth0` MTU** | `1500 B` / Azure SDN / **`1500 B`** | `1500 B` / `vxlan0 1450 B` / `1450 B` |
| **Active CNI Spec Version** | `0.3.0` | **`1.1.0`** (`0.4.0` / `1.0.0` / `1.1.0`) |

---

## 9. Honest Architectural Takeaways

1. **Node Scale-Out & First-Pod Readiness**: Baking BaseWire into the node image eliminates the `34 s` post-registration wait for `azure-cns` / `azure-ip-masq-agent` DaemonSets and removes `~3.8 s` of kubelet serial image-pull queueing, cutting end-to-end `2 → 3` ARM scale-out by **`22.7 s` (`-22.4%`)** and time-to-first-reachable-pod by **`15.9 s` (`-15.7%`)**.
2. **Pod Lifecycle & CNI Overhead**: BaseWire's local `flock` bitmap IPAM (`remote_calls: 0`) cuts node-side warm `CNI ADD` by **`7.1×`** (`6.49 ms` vs. `46.0 ms`) and concurrent-pair `CNI ADD` by **`12.6×`** (`5.49–7.74 ms` vs. `78–89 ms`). For single sequential pod create (`~1.85–2.06 s`) and delete (`~3.88–3.92 s`), Kubernetes control-plane/kubelet overhead dominates both CNIs equally; both leave **zero leaked veths and zero leaked IPs**.
3. **Memory Footprint**: BaseWire uses **`7.95×` less CNI RAM** (`13.2 MiB` vs. `104.9 MiB`) and **`2.34×` less total networking RAM** including `kube-proxy` (`68.6 MiB` vs. `160.5 MiB`), while also including built-in L3/L4 `NetworkPolicy` enforcement (which Stock AKS Azure CNI Overlay non-Cilium does not include without adding Azure NPM or Calico).
4. **Throughput vs. Simplicity Trade-Off**: Stock AKS Azure CNI Overlay retains a real, honest data-plane throughput advantage (**`+17.2%`** 1-stream and **`+6.5%`** 4-stream cross-node `iperf3`, **`+8.3%–13.4%`** same-node) because Azure SDN offloads encapsulation to the host SmartNIC at full `1500 B` MTU. BaseWire's kernel VXLAN (`1450 B` MTU) still reaches `11.25 Gbps` (90% of a 12.5 Gbps NIC) with sub-millisecond cross-node RTT (`0.343 ms` `TCP_RR` p50).
5. **Cleanup Verification**: Both temporary benchmark clusters, their managed `MC_*` resource groups, the temporary PIS resource, and the staging storage account were deleted completely after testing, verified via `az group list` and `az resource list` returning `[]`.

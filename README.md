# BaseWire

> **Status: Active Preview** — End-to-end validated on real AKS clusters (`v1.36.5`, Ubuntu 24.04 LTS, `Standard_D2s_v5`) with AKS Prepared Image Specification (PIS), passing **47/47 (100%)** upstream `[sig-network] [Conformance]` and **47/47 (100%)** executable upstream `Netpol` specs (see [`docs/CONFORMANCE.md`](docs/CONFORMANCE.md)), with CNI Spec **`1.1.0` (`STATUS` + `GC`)** implemented and simulated **1,000-node** reconcile/policy scale benchmarks verified. We are actively closing the remaining [Feature Parity & Upstream SIG-Network Roadmap](docs/ROADMAP.md) items (`ClusterNetworkPolicy` `v1alpha2`, `DRANET` coexistence, Dual-Stack, Azure Linux 3.0, and live scale soak testing) before GA release.

**BaseWire** (`basewire`) is a distro-agnostic, image-baked Kubernetes IPv4 Overlay CNI paired with standard `kube-proxy` (native `nftables` mode) — built for **zero CNI pods**, **~14 MB agent RSS**, **`0 s` post-registration node boot**, and **`55×` faster burst `CNI ADD`**. Works out of the box on `kubeadm`, AKS (with Prepared Image Specification as the flagship guide), and EKS.

---

## Why BaseWire?

Production Kubernetes clusters commonly face four networking bottlenecks:
1. **35–60s post-kubelet node boot delay**: DaemonSet-delivered CNIs pull hundreds of megabytes of container images, run initContainers to copy CNI binaries, and clear node taints *after* `kubelet` has already registered the node.
2. **VNet/VPC IPv4 subnet exhaustion**: Assigning underlay IPs to every pod consumes scarce RFC1918 subnet space in large clusters.
3. **Runtime IPAM & pod startup overhead**: Multi-hop CNI delegation (`cilium-cni` → `azure-ipam` → `azure-cns`) and synchronous per-pod eBPF endpoint setup add seconds of tail latency during pod bursts.
4. **Per-node networking RAM overhead**: Full-featured DaemonSet networking stacks consume ~367–486 MB RAM per node before the first workload pod starts.

BaseWire bakes two tiny static Go binaries (`~12.9 MB` total on `linux/amd64`, zero external Go dependencies outside netlink/CNI stdlib) and a `systemd` unit (`Before=kubelet.service`) directly into your node image (e.g., via **AKS Prepared Image Specification (PIS)** or Packer), allocates pod IPs from a persistent local file-locked `/24` bitmap (`remote_calls: 0`), enforces Kubernetes L3/L4 `NetworkPolicy` and `hostPort` natively via `nftables`, and boots with **zero CNI DaemonSets** and **~14 MB RSS** (`94–95 MB` combined with `kube-proxy`).

---

## Benchmark Value Proposition: BaseWire (Baked PIS) vs. Stock AKS Azure CNI Overlay + Cilium

Measured apples-to-apples on identical AKS infrastructure (`westus3`, Kubernetes `v1.36.5`, Ubuntu 24.04.5 LTS, kernel `6.8.0-1073-azure`, `containerd://2.3.7-4`, `Standard_D2s_v5`, 2 → 3 nodes):

| Metric | BaseWire (Baked PIS) | Stock AKS Cilium Overlay | Improvement |
|---|---:|---:|---|
| **Live Scale-Out (`2 → 3` nodes) ARM Wall Time** | **`69.78 s`** *(cached PIS)* | `101.04 s` | **`31.3 s` faster (`-31%`)** |
| **Node Created → `Ready=True` (Scale-Out Node 3)** | **`0 s`** *(all 3 nodes: `0 s, 0 s, 1 s`)* | `+46.3 s` *(initial nodes: `+35 s, +46 s`)* | **Eliminates ~46 s boot wait** |
| **Node Created → `NetworkUnavailable=False`** | **`0 s`** *(no CNI taint)* | `+51 s` *(initial nodes: `+52 s, +64 s`)* | **Eliminates ~51–64 s taint delay** |
| **Networking Images Pulled per Node Boot** | **`0 MB`** *(0 CNI DaemonSets)* | `632.5 MB` *(7 MCR images)* | **Zero boot image pull** |
| **30-Pod Burst Rollout (2 nodes, warm `pause:3.10`)** | **`6.45 s`** | `8.89 s` | **`27%` faster rollout** |
| **30-Pod Burst `CNI ADD` — p50** | **`25.02 ms`** | `1,393 ms` | **`55.7×` faster p50** |
| **30-Pod Burst `CNI ADD` — p95 / p99** | **`71.24 ms` / `72.04 ms`** | `3,647 ms` / `3,981 ms` | **`51×` / `55×` faster tail** |
| **Warm Single-Pod `CNI ADD`** | **`5.03–9.96 ms`** | `110–219 ms` *(p50 `119 ms`)* | **`~15×` faster steady-state** |
| **`CNI DEL` — p50** | **`0.38 ms`** | `34.0 ms` | **`~89×` faster teardown** |
| **CNI Binaries on Disk** | **`12.92 MB`** *(CNI + agent w/ NetPol; `11.12 MB` pre-NetPol)* | `146.3 MB` *(`cilium-cni` + `azure-ipam`)* | **`11×–13×` smaller binaries** |
| **Per-Node Networking RAM (RSS)** | **`94.4–95.4 MB`** *(`13.8–14.9 MB` agent + `80.6 MB` `kube-proxy`, live `ps`)* | `367.0 MB` *(`472–486 MB` w/ operator)* | **`3.8×–5.1×` lower RAM tax** |
| **VNet IPv4 IPs Consumed by Pods** | **`0`** *(1 NIC IP / VM)* | **`0`** *(1 NIC IP / VM)* | **Tie** — zero VNet exhaustion |
| **Pod Interface MTU** | `1450 B` *(VXLAN overhead)* | **`1500 B`** *(Azure SDN native)* | **Cilium wins** (full VNet MTU) |

**Root-cause insight**: On stock AKS Cilium Overlay, `cilium-agent` itself initialized in `~1 s`, but **~39–46 s** of every node boot went to pulling/unpacking `632.5 MB` of DaemonSet images and copying `146.3 MB` of CNI binaries *after* `kubelet` registered the node; during pod bursts, delegated `azure-ipam` → `azure-cns` RPCs (`601 ms` p50) plus per-pod eBPF endpoint setup (`770 ms` p50, `3,342 ms` max) drove `CNI ADD` to `1.4–4.0 s`. See [`docs/BENCHMARK-VS-CILIUM.md`](docs/BENCHMARK-VS-CILIUM.md) for raw Cilium comparison data and [`docs/BENCHMARK-VS-AZURE-OVERLAY.md`](docs/BENCHMARK-VS-AZURE-OVERLAY.md) for the live head-to-head benchmark against **Stock AKS Azure CNI Overlay (non-Cilium)** (`78.3 s` vs. `101.0 s` scale-out, `1.0 s` vs. `34.0 s` Node Ready, `6.49 ms` vs. `46.0 ms` warm `CNI ADD`, `13.2 MiB` vs. `104.9 MiB` CNI RSS, `11.25` vs. `11.98 Gbps` 4-stream cross-node `iperf3`).

---

## Reliability & Operational Resilience

Every resilience claim below has been verified live on multi-node AKS clusters (see [`docs/VALIDATION.md`](docs/VALIDATION.md) and [`docs/CONFORMANCE.md`](docs/CONFORMANCE.md)):

1. **Zero-drop live agent restarts**: **`60/60`** in-flight HTTP requests succeeded with **0 drops** across live `systemctl restart basewire-agent.service` on both nodes, because all dataplane state (VXLAN FDB/ARP/routes and `nftables` tables) lives in the Linux kernel and is reconciled idempotently without tearing down `vxlan0`.
2. **Zero control-plane or daemon RPC dependency on `CNI ADD`**: **`remote_calls: 0`** across every live run and burst benchmark — once a node owns its `/24` block, pod creation never stalls on CNS/DNC/API-server latency or transient control-plane hiccups.
3. **Self-healing IPAM & kernel reconciliation**: Persistent `/var/lib/basewire` bitmap state, startup + periodic orphan GC past a 60 s grace window, and live kernel `bw*` veth IP rehydration ensure node crashes or restarts never leak or duplicate pod IPs (**0** orphan reclaims and **0** leftover `nftables` rules after 111 upstream conformance specs).
4. **Zero-disruption kubelet TLS cert hot-reload**: Atomic symlink swaps on `kubelet-client-current.pem` reload dynamically via `GetClientCertificate` (`basewire_k8s_cert_reloads_total: 0 → 1`) without dropping API watches or blackholing peer routes.
5. **Disk-safe observability**: Size-bounded `10 MiB` rotated NDJSON CNI log (`.1` backup) prevents node `DiskPressure`, paired with local `/healthz`, `/readyz`, and Prometheus `/metrics` (`127.0.0.1:9490`).
6. **Built-in `nftables` `NetworkPolicy` + `hostPort` inside the `~13–15 MB` agent**: Eliminates separate Azure NPM / Calico DaemonSets, reducing moving parts, memory (`12.8–12.9 MiB` RSS even after 111 conformance specs), and blast radius — while maintaining lower low-load pod RTT (`0.055–0.061 ms` same-node / `0.62–0.94 ms` cross-node vs. Cilium `0.124 ms` / `1.493 ms`).

---

## Architecture

```mermaid
flowchart LR
    subgraph Node0["Node 0 (Underlay 10.224.0.5, Pod CIDR 10.244.0.0/24)"]
        P0A["Pod A (10.244.0.3/32)\neth0 mtu 1450\ngw 169.254.1.1"]
        VETH0["host veth bw...\nproxy_arp=1, proxy_delay=0\nroute 10.244.0.3/32"]
        KP0["kube-proxy (nftables)\ntable ip kube-proxy"]
        NFT0["BaseWire (nftables)\ntable ip basewire\n+ basewire_netpol + basewire_hostport"]
        VXL0["vxlan0 (VNI 4096, UDP 8472)\n10.244.0.1/32\nMAC 02:42:0a:f4:00:01"]
        ETH0["eth0 (10.224.0.5)"]
        P0A <--> VETH0 <--> KP0 <--> NFT0
        NFT0 <--> VXL0 <--> ETH0
        NFT0 <--> ETH0
    end

    subgraph Node1["Node 1 (Underlay 10.224.0.4, Pod CIDR 10.244.1.0/24)"]
        ETH1["eth0 (10.224.0.4)"]
        VXL1["vxlan0 (VNI 4096, UDP 8472)\n10.244.1.1/32\nMAC 02:42:0a:f4:01:01"]
        VETH1["host veth bw...\nroute 10.244.1.4/32"]
        P1A["Pod B (10.244.1.4/32)"]
        ETH1 <--> VXL1 <--> VETH1 <--> P1A
    end

    ETH0 <== "VXLAN UDP/8472\n(Node Underlay Network)" ==> ETH1
```

### Components

| Component | Path | Responsibility |
|---|---|---|
| **CNI plugin** | `cmd/basewire`, `pkg/cni`, `pkg/ipam` | Static Go binary (`/opt/cni/bin/basewire`, `4.1 MB` `amd64` / `4.0 MB` `arm64`) implementing CNI **`0.4.0` / `1.0.0` / `1.1.0`** (`ADD`, `DEL`, `CHECK`, `STATUS`, `GC`, `VERSION`). Concurrency-safe `flock` persistent `/24` bitmap IPAM (`/var/lib/basewire`), L3-routed veth (`bw*`, `mtu 1450`, `proxy_arp=1`, `proxy_delay=0`, link-local `169.254.1.1` gateway), native `nftables` `hostPort` (`portMappings`, `ip basewire_hostport`), sub-millisecond local `STATUS` readiness check (overlay link UP + IPAM headroom, returning CNI error code `50` when unavailable), deterministic `GC` against `cni.dev/valid-attachments` (safely preserving live kernel-rehydrated pods), idempotent `DEL`, and size-bounded rotated NDJSON latency logging (`/var/log/basewire-cni.log`, `10 MiB` cap + `.1` backup). **Zero remote/daemon calls on `CNI ADD` / `STATUS` / `GC`.** |
| **Node agent** | `cmd/basewire-agent`, `pkg/agent`, `pkg/k8s`, `pkg/netpol`, `pkg/metrics` | Static Go `systemd` daemon (`/usr/local/bin/basewire-agent`, `8.8 MB` `amd64` / `8.2 MB` `arm64`, `Before=kubelet.service`). Auto-locates distro kubeconfigs (`/etc/basewire/kubeconfig`, `/etc/kubernetes/kubelet.conf`, `/var/lib/kubelet/kubeconfig`) with dynamic kubelet TLS cert/token hot-reloading, `--cluster-cidr=auto` discovery, `--non-masquerade-cidrs` SNAT exemptions, atomic `ConfigMap` CAS multi-subnet CIDR allocation (`kube-system/basewire-ipam-state` with stale-node GC), bounded pre-conflist peer sync, scalable `Watch` reflectors (`ResourceVersion` + `410 Gone` relist), startup/periodic kernel IPAM & `hostPort` orphan reconciliation, native `nftables` L3/L4 `NetworkPolicy` enforcement (`ip basewire_netpol`), and `/healthz`, `/readyz`, Prometheus `/metrics` (`basewire_*`) on `127.0.0.1:9490`. |
| **Packaging & PIS** | `deploy/systemd/`, `deploy/k8s/`, `deploy/pis/` | Baked `systemd` unit (`basewire-agent.service`) + `10-basewire.link` (`MACAddressPolicy=none`) + `99-basewire.conf` (`ip_forward=1`, `rp_filter=0`), least-privilege `system:nodes` RBAC (`basewire-rbac.yaml`), and reproducible AKS PIS build scripts. |

---

## Feature Parity Snapshot vs. AKS Cilium Overlay

We are transparent about what is implemented and validated versus what remains before GA (see [`docs/ROADMAP.md`](docs/ROADMAP.md)):

| Capability | BaseWire Today | Target GA | AKS Cilium Overlay |
|---|---|---|---|
| Zero-DaemonSet image-baked boot & fast `CNI ADD` | **Live AKS Validated** (`0 s` boot, `25 ms` burst p50) | Ready | DaemonSet (`+46–51 s`, `1,393 ms` burst p50) |
| IPv4 Overlay (0 pod underlay IPs), `ClusterIP`, CoreDNS, SNAT, `LoadBalancer` | **Live AKS Validated** | Ready | Ready |
| Kubernetes `NetworkPolicy` (L3/L4) | **Upstream Conformance Validated** (`47/47` executable `Netpol` + `29/29` E2E) | `nftables` controller | Ready (eBPF + L7/FQDN) |
| Native `hostPort` (`portMappings`), `--cluster-cidr=auto`, `--non-masquerade-cidrs` | **Live AKS Validated** | Ready | Ready |
| Cert hot-reload, atomic multi-subnet CIDR CAS, Watch reflectors, orphan GC, rotated logs, `/metrics` | **Live AKS Validated** | Ready | Ready |
| Upstream `sig-network` Conformance (`v1.36.5`) | **`47/47` `[Conformance]` + `47/47` `Netpol`** ([report](docs/CONFORMANCE.md)) | Full + scale soak | Ready |
| CNI Spec `1.1.0` (`STATUS` + `GC`) & `kube-proxy` `nftables` GA Service KEPs | **CNI `1.1.0` (`STATUS` + `GC`) implemented & unit-verified**; KEP-1880 & KEP-4444 live-verified ([Milestone 1](docs/ROADMAP.md)) | Ready | Partial / eBPF |
| 1,000-Node Peer Reconcile & `NetworkPolicy` Scale Benchmarks | **`1.60 ms`** 1,000-peer initial sync, **`669 ns`** incremental peer upsert+delete, **`22.2 ms`** NetPol eval+render (50 local pods × 200 policies × 1,000 pods) | Live soak (Milestone 3) | Ready |
| `ClusterNetworkPolicy` `v1alpha2`, AI/GPU `DRANET` & KEP-6313, Dual-Stack, WireGuard, Azure Linux 3.0 | Planned ([Milestone 2](docs/ROADMAP.md)) | Ready | Partial / Ready |

---

## Quick Start

For a controlled **same-CNI, same-PIS-content** comparison of systemd versus
DaemonSet startup, see [PIS startup comparison](docs/PIS-STARTUP-COMPARISON.md).
The DaemonSet variant is experimental and does not change the default deployment.

Follow the flagship deployment guide in **[`docs/GETTING-STARTED.md`](docs/GETTING-STARTED.md)** to build or download the static binaries, bake an AKS Prepared Image Specification (PIS) (or any `kubeadm` / EKS node image), apply the single minimal RBAC manifest (`deploy/k8s/basewire-rbac.yaml`), and boot a zero-DaemonSet cluster.

### Build & Test Locally

```bash
# Linux / macOS / WSL
make vet test build-linux-amd64 build-linux-arm64
make package VERSION=v0.2.0
```

```powershell
# Windows PowerShell
.\scripts\build.ps1
```

### Repository Layout

```text
.github/workflows/       # CI (vet, race test, amd64+arm64 build) & tag-based Release workflow
cmd/
  basewire/              # CNI plugin binary entrypoint
  basewire-agent/        # Systemd node daemon entrypoint
pkg/
  agent/                 # Atomic ConfigMap CAS CIDR allocator, cluster-cidr auto-discovery, VXLAN + nftables dataplane, peer route reconciler
  cni/                   # CNI ADD/DEL/CHECK lifecycle, netlink veth setup, native nftables hostPort, rotated NDJSON metrics
  config/                # NetConf schema (with portMappings capability), atomic conflist writer, static CIDR file loader
  ipam/                  # Persistent file-locked local /24 bitmap allocator + kernel orphan GC / live-veth rehydration
  k8s/                   # Stdlib K8s REST client (TLS cert/token hot-reload, ConfigMap/Node/Lease/Pod/NS/NetPol, Watch Reflector)
  metrics/               # Local HTTP server for /healthz, /readyz, and Prometheus /metrics (basewire_*)
  netpol/                # Native nftables L3/L4 Kubernetes NetworkPolicy engine (podSelector, namespaceSelector, ipBlock, named ports)
deploy/
  systemd/               # basewire-agent.service, 10-basewire.link, 99-basewire.conf
  k8s/                   # Minimal zero-DaemonSet RBAC + optional BYO-CNI installer DaemonSet
  pis/                   # Reproducible AKS Prepared Image Specification (PIS) baking recipe
scripts/
  build.ps1              # Runs unit tests and cross-compiles static linux/amd64 binaries
docs/
  GETTING-STARTED.md          # Flagship AKS PIS + distro-agnostic BYO CNI deployment, verification & upgrade guide
  CONFORMANCE.md              # Upstream Kubernetes v1.36.5 sig-network & Netpol conformance report
  BENCHMARK-VS-AZURE-OVERLAY.md # Head-to-head benchmark vs. stock AKS Azure CNI Overlay (non-Cilium)
  BENCHMARK-VS-CILIUM.md      # Apples-to-apples benchmark vs. stock AKS Azure CNI Overlay + Cilium
  ROADMAP.md                  # 3-milestone feature-parity & upstream SIG-Network / CNI roadmap
  VALIDATION.md               # Live AKS PIS v3 + PIS v2 + BYO-CNI E2E evidence
  VHD-BAKING.md               # Systemd boot-path design, PIS details & AgentBaker VHD recipe
```

---

## Documentation Index

- **[`docs/GETTING-STARTED.md`](docs/GETTING-STARTED.md)** — Flagship guide for deploying BaseWire on AKS with Prepared Image Specification (PIS) and `--network-plugin none` (plus `kubeadm`/EKS notes).
- **[`docs/CONFORMANCE.md`](docs/CONFORMANCE.md)** — Upstream Kubernetes `v1.36.5` `sig-network` `[Conformance]` (`47/47`), `Netpol` (`47/47` executable), and targeted GA networking results.
- **[`docs/BENCHMARK-VS-AZURE-OVERLAY.md`](docs/BENCHMARK-VS-AZURE-OVERLAY.md)** — Live head-to-head benchmark vs. stock AKS Azure CNI Overlay (non-Cilium): scale-out to 1st pod, 2nd & warm pods, pod deletion, ICMP/TCP latency, `iperf3` throughput, and live RSS/MTU footprint.
- **[`docs/BENCHMARK-VS-CILIUM.md`](docs/BENCHMARK-VS-CILIUM.md)** — Apples-to-apples benchmark vs. stock AKS Azure CNI Overlay + Cilium (scale-out boot timeline, 30-pod burst `CNI ADD` percentiles, RAM/image footprint, and honest trade-offs).
- **[`docs/ROADMAP.md`](docs/ROADMAP.md)** — Concrete 3-milestone feature-parity and upstream Kubernetes SIG-Network / CNI roadmap.
- **[`docs/VALIDATION.md`](docs/VALIDATION.md)** — Full live AKS E2E validation matrices, raw timings, and engineering findings.
- **[`docs/VHD-BAKING.md`](docs/VHD-BAKING.md)** — VHD/systemd boot-path design, PIS workflow, AgentBaker VHD recipe, and remaining AKS control-plane gates.

---

## Contributing & Security

- **[`CONTRIBUTING.md`](CONTRIBUTING.md)** — Local build, test, cross-compilation, and pull request guidelines.
- **[`SECURITY.md`](SECURITY.md)** — Vulnerability reporting process and security posture.

---

## License

[MIT](LICENSE)

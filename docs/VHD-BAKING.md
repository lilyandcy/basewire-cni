# VHD-Baked Systemd Integration, AKS PIS Workflow & AgentBaker Recipe

This document covers:
1. Why DaemonSet-installed CNIs add ~30–60s to node boot and how VHD baking eliminates that delay.
2. **Live-validated AKS Prepared Image Specification (PIS `v2`) workflow** (reproducible scripts in `deploy/pis/`) with real zero-DaemonSet boot timings and `NodeRestriction` findings.
3. **Concrete AgentBaker VHD integration recipe** (`vhdbuilder/packer/components.json`, install script, systemd drop-ins, and CSE activation).
4. Remaining AKS control-plane and production gates.

---

## 1. Why DaemonSet-Installed CNIs Add ~30s+ to Node Boot

In standard AKS clusters, a newly booted VM goes through:

1. Linux kernel + `systemd` boot (`network-online.target`, `containerd.service`, `kubelet.service`).
2. `kubelet` starts, checks `/etc/cni/net.d/`, finds no conflist, and marks the node `NotReady` (`NetworkPluginNotReady`).
3. The API server schedules the CNI DaemonSet pod onto the `NotReady` node.
4. `containerd` pulls (or unpacks) the CNI installer/agent container image(s), runs init containers to copy binaries + conflist, and starts the CNI daemon.
5. `kubelet`'s next CNI poll detects `/etc/cni/net.d/10-*.conflist`, flips the node to `Ready`, and only then can workload pods (`CoreDNS`, user workloads) start.
6. If the CNI also performs JIT per-pod IPAM (DNC/CNS RPCs during `CNI ADD`), every pod sandbox pays additional network/control-plane latency and failure modes.

## 2. VHD-Baked Boot Sequence (`basewire`)

Baking `basewire` directly into the node image shifts local dataplane readiness into the `systemd` critical path (`Before=kubelet.service`), with **zero CNI DaemonSets**:

```mermaid
sequenceDiagram
    participant Boot as systemd / AKS CSE
    participant Agent as basewire-agent.service
    participant Kubelet as kubelet.service
    participant K8s as AKS API Server

    Note over Boot: Baked VHD / PIS image already contains:<br/>/opt/cni/bin/basewire<br/>/usr/local/bin/basewire-agent<br/>/etc/systemd/system/basewire-agent.service<br/>/etc/systemd/network/10-basewire.link<br/>/etc/sysctl.d/99-basewire.conf

    Boot->>Agent: Start basewire-agent.service<br/>(Before=kubelet.service)
    alt Production CSE static CIDR mode (~34 ms)
        Boot->>Boot: CSE writes /etc/basewire/node-cidr.json
        Agent->>Agent: Read node-cidr.json (0.45 ms) -> vxlan0 + nftables (27.3 ms) -> conflist (33.9 ms)
    else Zero-DaemonSet PIS BYO-CNI mode (~734 ms after kubeconfig)
        Boot->>Boot: CSE writes /var/lib/kubelet/kubeconfig
        Agent->>K8s: Auth as system:node:<name> (read-only nodes)
        Agent->>Agent: Derive /24 from VNet IPv4 + peer scan (400-481 ms)
        Agent->>Agent: vxlan0 + nftables (248-269 ms) -> atomic conflist (5 ms)
    end
    Agent-->>K8s: Patch own Node annotations + watch peers (FDB/ARP/routes)
    Boot->>Kubelet: kubelet.service sees 10-basewire.conflist immediately
    Kubelet->>K8s: Register Node Ready=True (0-1s from Node creation)
```

### Files Baked into the Image

| Path on Node Image | Purpose | Size |
|---|---|---|
| `/opt/cni/bin/basewire` | Static Go CNI binary (`ADD`/`DEL`/`CHECK`/`VERSION`, `remote_calls: 0`) | ~3.7 MB |
| `/opt/cni/bin/portmap` | Standard CNI `portmap` plugin (already present in AKS VHDs) | Existing |
| `/usr/local/bin/basewire-agent` | Static Go systemd node daemon | ~7.4 MB |
| `/etc/systemd/system/basewire-agent.service` | Systemd unit (`Before=kubelet.service`, `--kubeconfig /etc/basewire/kubeconfig,/var/lib/kubelet/kubeconfig`) | ~1 KB |
| `/usr/local/lib/basewire/run-agent.sh` | Shared host agent launcher used by systemd and the experimental PIS DaemonSet | <1 KB |
| `/etc/systemd/network/10-basewire.link` | `MACAddressPolicy=none` for `vxlan0` and `bw*` veths (prevents Ubuntu 24.04 `udevd` MAC drift) | <1 KB |
| `/etc/sysctl.d/99-basewire.conf` | `net.ipv4.ip_forward=1`, `net.ipv4.conf.all.rp_filter=0`, `net.ipv4.conf.default.rp_filter=0` | <1 KB |
| `/etc/basewire/baked-image.json` | Build provenance manifest (SHA-256 hashes, UTC build timestamp) | <1 KB |

### Measured Boot Timing Breakdown (Real `Standard_D2s_v5` AKS Nodes)

| Mode | CIDR Bind | Dataplane Ready (`vxlan0` + `nftables`) | Conflist Ready (CNI Ready) | K8s Node Created → `Ready=True` |
|---|---:|---:|---:|---:|
| **Static provision-time file — cold** (`vxlan0` + conflist absent) | 0.453 ms | 27.316 ms | **33.906 ms** | 0 s (no K8s API wait) |
| **Static provision-time file — warm restart** | 0.378 ms | 12.151 ms | **17.071 ms** | 0 s |
| **Baked PIS `v2` — Zero-DaemonSet initial boot (`vmss000000`)** | 399.5 ms *(after kubeconfig)* | 268.7 ms | **673.4 ms** *(after kubeconfig)* | **1 s** (`vmss000001`: **0 s**) |
| **Baked PIS `v2` — Cached-PIS scale-out (`vmss000002`, `69.78 s` total)** | 481.1 ms *(after kubeconfig)* | 247.6 ms | **733.8 ms** *(after kubeconfig)* | **0 s** (`23:22:47Z → 23:22:47Z`) |
| **Stock BYO-CNI — cold Lease claim (Phase 1)** | 59.9–60.5 ms | 133.7–251.1 ms | **139.1–257.9 ms** | Post-DaemonSet |

---

## 3. Reproducible AKS Prepared Image Specification (PIS) Workflow

All scripts live under `deploy/pis/`:
- `deploy/pis/install-basewire.sh`: Runs on the ephemeral PIS builder VM. Downloads the staged tarball (`set +x` so credentials never log), verifies SHA-256 of the tarball and both static binaries, installs all 5 files, writes `/etc/basewire/baked-image.json`, enables `basewire-agent.service` (**never starts it** and never creates live IPAM state on the builder VM), and deletes all temporary files.
- `deploy/pis/pis-customization-scripts.template.json`: PIS `ImageCustomizationScript` JSON template.
- `deploy/pis/build-pis.ps1`: Builds binaries, packages tarball + checksums, uploads to a private Azure Storage Account (`allowBlobPublicAccess=false`), creates/updates the PIS version (`az aks prepared-image-specification create`), and outputs `pisVersionId`. Supports `-AuthMode uami` (managed identity RBAC in Owner/UAA environments) and `-AuthMode sas` (short-lived 2h read-only HTTPS blob SAS for Contributor-only subscriptions).

### Observed AKS PIS Integration Notes
1. Pass the **version-scoped** ID to `--prepared-image-specification-id`:
   `/subscriptions/<sub>/resourceGroups/<rg>/providers/Microsoft.ContainerService/preparedImageSpecifications/<name>/versions/<ver>`.
2. The cluster managed identity needs `Microsoft.ContainerService/preparedImageSpecifications/versions/read` on that PIS version. When `roleAssignments/write` is unavailable, creating the PIS in the cluster's `MC_*` node RG automatically satisfies this via the cluster identity's `Contributor` role on `MC_*`.
3. Apply only `deploy/k8s/basewire-rbac.yaml` (grants `system:nodes` read-only `nodes: [get, list, watch]`). **No CNI DaemonSet is deployed.**

---

## 4. Concrete AgentBaker VHD Integration Recipe

To bake `basewire` natively into official AKS VHDs via [Azure/AgentBaker](https://github.com/Azure/AgentBaker) without requiring PIS per cluster:

### Step 1: Pin Release Artifacts in `vhdbuilder/packer/components.json`

Add a `ContainerImages` / `DownloadFiles` entry under `Packages` in `vhdbuilder/packer/components.json` (matching the existing `cni-plugins` download convention):

```json
{
  "name": "basewire",
  "downloadLocation": "/opt/basewire/downloads",
  "downloadURIs": {
    "ubuntu": {
      "current": {
        "versionsV2": [
          {
            "latestVersion": "0.2.0",
            "previousLatestVersion": ""
          }
        ],
        "downloadURL": "https://acs-mirror.azureedge.net/basewire/v${version}/basewire-linux-${CPU_ARCH}-v${version}.tar.gz"
      }
    },
    "azurelinux": {
      "current": {
        "versionsV2": [
          {
            "latestVersion": "0.2.0",
            "previousLatestVersion": ""
          }
        ],
        "downloadURL": "https://acs-mirror.azureedge.net/basewire/v${version}/basewire-linux-${CPU_ARCH}-v${version}.tar.gz"
      }
    }
  }
}
```

### Step 2: Bake Binaries & Drop-ins in `vhdbuilder/packer/install-dependencies.sh`

Extract the verified archive into the VHD during Packer image build. **Do NOT enable `basewire-agent.service` unconditionally** on shared AKS VHDs—leave it disabled by default so Azure CNI / Cilium / BYO clusters are unaffected:

```bash
installBaseWire() {
    local tarball="/opt/basewire/downloads/basewire-linux-${CPU_ARCH}-v${BASEWIRE_VERSION}.tar.gz"
    local stage="/tmp/basewire-stage"
    mkdir -p "${stage}" /opt/cni/bin /usr/local/bin /usr/local/lib/basewire /etc/systemd/system /etc/systemd/network /etc/sysctl.d /etc/basewire
    tar -xzf "${tarball}" -C "${stage}"
    (cd "${stage}" && sha256sum -c SHA256SUMS)

    install -m 0755 "${stage}/basewire" /opt/cni/bin/basewire
    install -m 0755 "${stage}/basewire-agent" /usr/local/bin/basewire-agent
    install -m 0755 "${stage}/run-basewire-agent.sh" /usr/local/lib/basewire/run-agent.sh
    install -m 0644 "${stage}/basewire-agent.service" /etc/systemd/system/basewire-agent.service
    install -m 0644 "${stage}/10-basewire.link" /etc/systemd/network/10-basewire.link
    install -m 0644 "${stage}/99-basewire.conf" /etc/sysctl.d/99-basewire.conf

    # Disabled on base VHD; CSE activates only when NETWORK_PLUGIN == "basewire"
    systemctl daemon-reload
    systemctl disable basewire-agent.service || true
    rm -rf "${stage}" "${tarball}"
}
```

### Step 3: Conditional CSE Activation (`parts/linux/cloud-init/artifacts/cse_main.sh`)

During node provisioning, when AKS control plane selects fast-overlay mode (`NETWORK_PLUGIN="basewire"`), CSE writes the optional provision-time CIDR file (for ~34 ms pre-kubelet boot) and starts the baked unit **before** `kubelet.service`:

```bash
configureBaseWire() {
    if [[ "${NETWORK_PLUGIN}" != "basewire" ]]; then
        return 0
    fi

    mkdir -p /etc/basewire /var/lib/basewire/ipam /run/basewire
    if [[ -n "${NODE_POD_CIDR:-}" ]]; then
        cat >/etc/basewire/node-cidr.json <<EOF
{
  "podCidr": "${NODE_POD_CIDR}",
  "clusterCidr": "${POD_CIDR:-10.244.0.0/16}"
}
EOF
        chmod 0644 /etc/basewire/node-cidr.json
    fi

    sysctl --system >/dev/null 2>&1 || true
    systemctl enable --now basewire-agent.service
    # Wait briefly (<1s in static-file mode) for atomic conflist before starting kubelet
    for _ in $(seq 1 50); do
        [[ -f /etc/cni/net.d/10-basewire.conflist ]] && break
        sleep 0.1
    done
}
```

---

## 5. Observed AKS Control-Plane & `NodeRestriction` Findings

During live E2E testing on stock AKS (`--network-plugin none`, Kubernetes `v1.36.5`):

- ARM `networkProfile.podCidr` was populated with `10.244.0.0/16` and `kube-proxy` automatically ran in native `nftables` mode (`--proxy-mode=nftables --cluster-cidr=10.244.0.0/16 --detect-local-mode=ClusterCIDR`).
- **`Node.spec.podCIDR` remained empty (`""`)** because AKS disables `kube-controller-manager`'s `--allocate-node-cidrs` controller under `--network-plugin none`.
- Under `/var/lib/kubelet/kubeconfig` (`system:node:<name>`), AKS 1.36 `NodeRestriction` rejects `kube-system` Lease access (`403`) and `LIST kube-node-lease` (`403`), but natively permits `PATCH` of custom `basewire.io/*` annotations on the node's own `Node` object (`200 OK`).

---

## 6. Remaining AKS Control-Plane & Production Gates

Moving this validated baked-image prototype to a GA AKS networking mode requires:

### A. Control-Plane CIDR Ownership
- **Option 1 (Preferred for ~34 ms pre-kubelet boot)**: AKS control plane / Node Bootstrapping (CSE) assigns a node-lifetime `/24` and writes `/etc/basewire/node-cidr.json` before `systemd` starts `basewire-agent.service`. This eliminates the VNet-IP-to-`/24` address-space coupling (needed when VNet subnets exceed `/24` or span multiple non-contiguous subnets) and keeps `CNI READY` independent of API-server reachability during early boot.
- **Option 2 (Zero CSE changes)**: Enable `kube-controller-manager --allocate-node-cidrs=true --cluster-cidr=<podCidr> --node-cidr-mask-size=24` for this network plugin mode so `Node.spec.podCIDR` is populated natively.

### B. Day-2 Operations, Scale & Security
- **Upgrade mechanism**: VHD upgrades roll binaries automatically during node image upgrades; for urgent CVE hotfixes without node reimage, an optional one-shot DaemonSet can atomically swap `/usr/local/bin/basewire-agent` and `systemctl restart basewire-agent.service` (validated in E2E with **0/60 dropped cross-node HTTP requests** during simultaneous restarts on both nodes).
- **Large-cluster scalability**: Replace the prototype's watch/list loop with a SharedInformer / protobuf watch with jittered resync and incremental delta netlink diffing for 1,000+ node clusters.
- **NetworkPolicy & Observability**: Pair with a policy engine (e.g. eBPF/nftables policy controller) if Kubernetes `NetworkPolicy` is required, and export Prometheus/OpenMetrics histograms (`cni_add_duration_seconds`, `ipam_allocated_ips`, `peer_sync_lag_seconds`, `agent_boot_ready_seconds`) to AKS Geneva/MDM.
- **VXLAN UDP/8472 NSG Rules**: Ensure custom cluster NSGs permit intra-VNet `UDP/8472` between node subnets (default Azure VNet `AllowVnetInBound` permits it, as verified across all 3 baked nodes).
- **SBOM, Signing & CVE Pipeline**: Sign release tarballs and include `basewire` / `basewire-agent` in AgentBaker's SBOM and Trivy/secret scanning VHD gates.

# Getting Started: Deploy `basewire` on AKS with Prepared Image Specification (PIS)

This guide walks through baking **`basewire`** directly into an AKS node image using **AKS Prepared Image Specification (PIS)** and running it on an AKS BYO CNI (`--network-plugin none`) cluster with **zero CNI DaemonSets**.

By baking the CNI binaries, `systemd` unit, `.link` rule, and `sysctl` drop-ins into the node image, new nodes start `basewire-agent` *before* `kubelet` and transition `Node Created → Ready=True` in **0–1 seconds** instead of waiting ~46–55 seconds for networking DaemonSets to pull ~632 MB of images and initialize.

> **Status**: `basewire` is an active preview prototype validated on Kubernetes `v1.36.5` (Ubuntu 24.04 LTS, `amd64`). Review the [Feature Parity Roadmap](ROADMAP.md) before considering non-test workloads.

---

## Prerequisites

1. **Azure CLI (`az`)** with the `aks-preview` extension installed and up to date:
   ```bash
   az extension add --name aks-preview --upgrade
   ```
2. **PIS Feature Registered** on your Azure subscription (one-time per subscription):
   ```bash
   az feature register --namespace Microsoft.ContainerService --name PreparedImageSpecificationPreview
   az feature show --namespace Microsoft.ContainerService --name PreparedImageSpecificationPreview --query properties.state -o tsv
   # Once "Registered", refresh the provider:
   az provider register --namespace Microsoft.ContainerService
   ```
3. **`kubectl`** and **Go** (only needed if building from source; see [Release Artifacts](#step-1-build-or-download-static-binaries)).
4. **Supported Node OS / Architecture**:
   - Validated on **Ubuntu 24.04 LTS** (`Standard_D2s_v5` / `amd64`) with AKS `kube-proxy` in native `nftables` mode.
   - `linux/arm64` static builds are produced by `make build-linux-arm64` / CI (live `arm64` + Azure Linux 3.0 validation is tracked in [Milestone 2](ROADMAP.md#milestone-2--aks-enterprise-networking-parity)).
5. **VNet / NSG Requirement**: Intra-VNet **UDP/8472** (VXLAN) must be allowed between cluster nodes (permitted by default via Azure's built-in `AllowVnetInBound` rule).

---

## Step 1: Build (or Download) Static Binaries

### Option A — Build from Source

On **Linux / macOS / WSL**:
```bash
git clone https://github.com/seguler/basewire-cni.git
cd basewire-cni
make vet test package VERSION=v0.2.0
```

This produces:
- `bin/basewire` (~4.1 MB static `linux/amd64`, ~4.0 MB `linux/arm64`)
- `bin/basewire-agent` (~8.8 MB static `linux/amd64`, ~8.2 MB `linux/arm64`)
- `dist/basewire-v0.2.0-linux-amd64.tar.gz` + `dist/SHA256SUMS`

On **Windows (PowerShell)**:
```powershell
.\scripts\build.ps1
```

### Option B — Download a GitHub Release Bundle

```bash
VERSION=v0.2.0
curl -fsSLO "https://github.com/seguler/basewire-cni/releases/download/${VERSION}/basewire-${VERSION}-linux-amd64.tar.gz"
curl -fsSLO "https://github.com/seguler/basewire-cni/releases/download/${VERSION}/SHA256SUMS"
sha256sum -c SHA256SUMS --ignore-missing
```

---

## Step 2: Create an AKS BYO CNI Cluster

Set your variables and create a baseline AKS cluster with `--network-plugin none` and an explicit overlay `--pod-cidr`:

```bash
export LOCATION="westus3"
export RG="basewire-rg"
export CLUSTER="basewire-cluster"

az group create --name "${RG}" --location "${LOCATION}"

az aks create \
  --resource-group "${RG}" \
  --name "${CLUSTER}" \
  --location "${LOCATION}" \
  --node-count 1 \
  --node-vm-size Standard_D2s_v5 \
  --os-sku Ubuntu \
  --network-plugin none \
  --pod-cidr 10.244.0.0/16 \
  --enable-aad \
  --ssh-access disabled \
  --no-ssh-key

az aks get-credentials --resource-group "${RG}" --name "${CLUSTER}" --admin
```

> **Why start with 1 bootstrap node?** You can attach a PIS-backed System node pool in Step 5 and then delete the initial unbaked `nodepool1`, leaving a 100% baked zero-DaemonSet cluster.

---

## Step 3: Build & Register the AKS Prepared Image Specification (PIS)

The PIS customization script (`deploy/pis/install-basewire.sh`):
- Downloads the staged tarball with `set +x` (credentials are never logged)
- Verifies SHA-256 checksums of both the tarball and installed static binaries
- Installs `/opt/cni/bin/basewire`, `/usr/local/bin/basewire-agent`, `/usr/local/lib/basewire/run-agent.sh`, `basewire-agent.service`, `10-basewire.link`, and `99-basewire.conf`
- Writes `/etc/basewire/baked-image.json` provenance metadata
- Runs `systemctl enable basewire-agent.service` — **never starts the agent** and **leaves zero live conflist, IPAM state, credentials, or temp files in the captured image**

### Choosing PIS Resource Group & Auth Mode

AKS requires the cluster's managed identity to hold `Microsoft.ContainerService/preparedImageSpecifications/versions/read` on the PIS version:

- **Option A — Place PIS in the cluster's `MC_*` node RG (easiest; works even on Contributor-only subscriptions without `roleAssignments/write`)**: The cluster's SystemAssigned identity already has `Contributor` on its own `MC_*` RG.
- **Option B — Place PIS in a dedicated RG with UAMI RBAC (recommended for production / shared across clusters)**: Uses a User-Assigned Managed Identity (`-AuthMode uami`) with `Storage Blob Data Reader` (zero SAS tokens) and grants your cluster identity `Prepared Image Specification Reader` (or `Reader`) on the PIS resource.

#### Using the Included PowerShell Helper (`deploy/pis/build-pis.ps1`)

**Option A (Contributor-only / `MC_*` RG + short-lived 2h read-only SAS):**
```powershell
$nodeRg = (az aks show -g $env:RG -n $env:CLUSTER --query nodeResourceGroup -o tsv).Trim()

.\deploy\pis\build-pis.ps1 `
  -ResourceGroup $nodeRg `
  -Location "westus3" `
  -PisName "basewire-pis" `
  -PisVersion "v1" `
  -AuthMode sas
```

**Option B (Dedicated RG + Managed Identity RBAC — zero SAS tokens):**
```powershell
.\deploy\pis\build-pis.ps1 `
  -ResourceGroup "basewire-rg" `
  -Location "westus3" `
  -PisName "basewire-pis" `
  -PisVersion "v1" `
  -AuthMode uami

# Grant the AKS cluster identity read access to the PIS version
$clusterPrincipalId = (az aks show -g basewire-rg -n basewire-cluster --query identity.principalId -o tsv).Trim()
$pisId = (Get-Content "$env:TEMP\basewire-pis-out\pis-build-meta.json" | ConvertFrom-Json).pisId
az role assignment create --assignee-object-id $clusterPrincipalId --assignee-principal-type ServicePrincipal --role "Reader" --scope $pisId
```

#### Using Pure Bash (Linux / macOS / Azure Cloud Shell)

```bash
NODE_RG="$(az aks show -g "${RG}" -n "${CLUSTER}" --query nodeResourceGroup -o tsv)"
SA_NAME="basewire$RANDOM"
CONTAINER="basewire"
PIS_NAME="basewire-pis"
PIS_VERSION="v1"
BUNDLE="dist/basewire-v0.2.0-linux-amd64.tar.gz"

BUNDLE_SHA="$(sha256sum "${BUNDLE}" | awk '{print $1}')"
CNI_SHA="$(sha256sum bin/basewire | awk '{print $1}')"
AGENT_SHA="$(sha256sum bin/basewire-agent | awk '{print $1}')"

# 1. Stage the tarball in a private storage container
az storage account create -g "${NODE_RG}" -n "${SA_NAME}" -l "${LOCATION}" \
  --sku Standard_LRS --min-tls-version TLS1_2 --allow-blob-public-access false
SA_KEY="$(az storage account keys list -g "${NODE_RG}" -n "${SA_NAME}" --query '[0].value' -o tsv)"
az storage container create --account-name "${SA_NAME}" --name "${CONTAINER}" --account-key "${SA_KEY}"
az storage blob upload --account-name "${SA_NAME}" --container-name "${CONTAINER}" \
  --name bundle.tar.gz --file "${BUNDLE}" --overwrite --account-key "${SA_KEY}"

EXPIRY="$(date -u -d '+2 hours' '+%Y-%m-%dT%H:%M:%SZ')"
SAS="$(az storage blob generate-sas --account-name "${SA_NAME}" --container-name "${CONTAINER}" \
  --name bundle.tar.gz --permissions r --expiry "${EXPIRY}" --https-only --account-key "${SA_KEY}" -o tsv)"
BUNDLE_URL="https://${SA_NAME}.blob.core.windows.net/${CONTAINER}/bundle.tar.gz?${SAS}"

# 2. Render customization script JSON and create the PIS version
python3 - "${BUNDLE_URL}" "${BUNDLE_SHA}" "${CNI_SHA}" "${AGENT_SHA}" "${PIS_VERSION}" <<'PY'
import json, sys
url, bsha, csha, asha, ver = sys.argv[1:6]
script = open("deploy/pis/install-basewire.sh", "r").read()
for k, v in [
    ("__AUTH_MODE__", "sas"),
    ("__BUNDLE_URL__", url),
    ("__UAMI_CLIENT_ID__", ""),
    ("__BUNDLE_SHA256__", bsha),
    ("__CNI_BIN_SHA256__", csha),
    ("__AGENT_BIN_SHA256__", asha),
    ("__PIS_VERSION__", ver),
]:
    script = script.replace(k, v)
json.dump([{
    "name": "install-basewire",
    "executionPoint": "NodeImageBuildTime",
    "scriptType": "Bash",
    "script": script,
    "postScriptAction": "None",
}], open("/tmp/customization-scripts.json", "w"), indent=2)
PY

az aks prepared-image-specification create \
  --resource-group "${NODE_RG}" \
  --name "${PIS_NAME}" \
  --location "${LOCATION}" \
  --version "${PIS_VERSION}" \
  --customization-scripts @/tmp/customization-scripts.json

rm -f /tmp/customization-scripts.json

export PIS_VERSION_ID="$(az aks prepared-image-specification show \
  -g "${NODE_RG}" -n "${PIS_NAME}" --query id -o tsv)/versions/${PIS_VERSION}"
echo "PIS Version ID: ${PIS_VERSION_ID}"
```

> **Important**: Always pass the **version-scoped** ID (`.../preparedImageSpecifications/<name>/versions/<version>`) to `--prepared-image-specification-id`.

---

## Step 4: Apply Minimal Least-Privilege RBAC (Zero CNI DaemonSets)

Before adding the baked node pool, apply the single RBAC manifest:

```bash
kubectl apply -f deploy/k8s/basewire-rbac.yaml
```

What this grants to `system:nodes`:
- `ClusterRole/basewire-node-reader`: read-only `get, list, watch` on `nodes` (peer VXLAN overlay discovery), `pods`, `namespaces`, and `networkpolicies` (native `nftables` L3/L4 `NetworkPolicy` enforcement).
- `Role/basewire-ipam-configmap` in `kube-system`: scoped ConfigMap access for atomic CAS multi-subnet node CIDR allocation (`basewire-ipam-state`, supporting `>254` nodes and `/12`–`/16` cluster CIDRs with automatic stale-node GC) and read-only `--cluster-cidr=auto` discovery (`kube-proxy`, `basewire-config`).
- **Zero CNI DaemonSets** are deployed — `basewire-agent` automatically searches `/etc/basewire/kubeconfig`, `/etc/kubernetes/kubelet.conf` (`kubeadm`), and `/var/lib/kubelet/kubeconfig` (AKS / EKS), hot-reloads rotated client certificates automatically, and exposes local `/healthz`, `/readyz`, and Prometheus `/metrics` (`basewire_*`) on `http://127.0.0.1:9490`.

> **Distro-agnostic note (`kubeadm` & EKS)**: Although this guide uses AKS Prepared Image Specification (PIS) as the flagship image-baking walkthrough, the same static binaries, `basewire-agent.service`, and `deploy/k8s/basewire-rbac.yaml` work unmodified on `kubeadm` (via `/etc/kubernetes/kubelet.conf`) and EKS (via `/var/lib/kubelet/kubeconfig`) when baked into your AMI/VM image or installed via `deploy/k8s/byo-cni-installer.yaml`.

> **Optional configuration**: To exempt peered VNets, ExpressRoute, or VPN destinations from pod SNAT masquerade, list CIDRs in `/etc/basewire/non-masq-cidrs` (one per line or comma-separated) or pass `--non-masquerade-cidrs=...`. To override auto-discovered `--cluster-cidr`, write the CIDR to `/etc/basewire/cluster-cidr` or create `kube-system/basewire-config` with `data.clusterCIDR`.

---

## Step 5: Add the PIS-Backed Node Pool & Measure Scale-Out

1. Add a 2-node System pool backed by your PIS version (the first pool using a new PIS version builds & caches the Shared Image Gallery image once, ~15–18 min):
   ```bash
   az aks nodepool add \
     --resource-group "${RG}" \
     --cluster-name "${CLUSTER}" \
     --name pispool \
     --mode System \
     --node-count 2 \
     --node-vm-size Standard_D2s_v5 \
     --os-sku Ubuntu \
     --prepared-image-specification-id "${PIS_VERSION_ID}"
   ```

2. Remove the initial unbaked bootstrap pool so only baked nodes remain:
   ```bash
   az aks nodepool delete --resource-group "${RG}" --cluster-name "${CLUSTER}" --name nodepool1
   ```

3. **Test cached-PIS scale-out (`2 → 3` nodes)** — uses the cached prepared image directly (~70s total ARM wall time, `0 s` Node Created → Ready):
   ```bash
   time az aks nodepool scale \
     --resource-group "${RG}" \
     --cluster-name "${CLUSTER}" \
     --name pispool \
     --node-count 3
   ```

---

## Step 6: Verify Everything Works

### 1. Confirm Zero CNI DaemonSets & Instant `Node Ready`

```bash
# Confirm no CNI DaemonSets exist (only kube-proxy, konnectivity, CSI, etc.)
kubectl get daemonsets -A

# Inspect Node Created -> Ready=True delay (expect 0-1s) and overlay annotations
kubectl get nodes -o custom-columns=\
NAME:.metadata.name,\
CREATED:.metadata.creationTimestamp,\
READY_AT:'.status.conditions[?(@.type=="Ready")].lastTransitionTime',\
POD_CIDR:'.metadata.annotations.basewire\.io/pod-cidr',\
VXLAN_IP:'.metadata.annotations.basewire\.io/vxlan-ip'
```

### 2. Verify Cross-Node Pod-to-Pod, `ClusterIP`, CoreDNS, and Azure `LoadBalancer`

```bash
kubectl create namespace basewire-smoke

# Deploy 3 echo pods spread across all 3 nodes + ClusterIP + LoadBalancer Services
cat <<'EOF' | kubectl apply -n basewire-smoke -f -
apiVersion: apps/v1
kind: Deployment
metadata:
  name: echo
spec:
  replicas: 3
  selector:
    matchLabels:
      app: echo
  template:
    metadata:
      labels:
        app: echo
    spec:
      topologySpreadConstraints:
        - maxSkew: 1
          topologyKey: kubernetes.io/hostname
          whenUnsatisfiable: DoNotSchedule
          labelSelector:
            matchLabels:
              app: echo
      containers:
        - name: echo
          image: registry.k8s.io/e2e-test-images/agnhost:2.53
          args: ["netexec", "--http-port=8080"]
          ports:
            - containerPort: 8080
---
apiVersion: v1
kind: Service
metadata:
  name: echo-clusterip
spec:
  selector:
    app: echo
  ports:
    - port: 80
      targetPort: 8080
---
apiVersion: v1
kind: Service
metadata:
  name: echo-lb
spec:
  type: LoadBalancer
  selector:
    app: echo
  ports:
    - port: 80
      targetPort: 8080
EOF

kubectl rollout status -n basewire-smoke deploy/echo --timeout=120s
kubectl get pods -n basewire-smoke -o wide

# Verify ClusterIP load balancing across nodes, CoreDNS, and HTTPS egress SNAT
kubectl run -n basewire-smoke -it --rm probe --image=curlimages/curl:8.11.1 --restart=Never -- sh -c '
  echo "--- ClusterIP (10 requests) ---"
  for i in $(seq 1 10); do curl -s http://echo-clusterip.basewire-smoke.svc.cluster.local/hostname; echo; done | sort | uniq -c
  echo "--- External HTTPS SNAT ---"
  curl -s -o /dev/null -w "HTTP %{http_code}\n" https://www.microsoft.com/robots.txt
'

# Verify inbound Azure LoadBalancer
LB_IP="$(kubectl get svc -n basewire-smoke echo-lb -o jsonpath='{.status.loadBalancer.ingress[0].ip}')"
for i in $(seq 1 10); do curl -s "http://${LB_IP}/hostname"; echo; done | sort | uniq -c
```

### 3. Inspect Boot Milestones & `CNI ADD` Latency on Any Node

Using `az vmss run-command invoke` (no SSH required):
```bash
NODE_RG="$(az aks show -g "${RG}" -n "${CLUSTER}" --query nodeResourceGroup -o tsv)"
VMSS="$(az vmss list -g "${NODE_RG}" --query '[0].name' -o tsv)"

az vmss run-command invoke -g "${NODE_RG}" -n "${VMSS}" --instance-id 0 \
  --command-id RunShellScript \
  --scripts 'cat /run/basewire/agent-ready.json; echo "---"; curl -s http://127.0.0.1:9490/metrics; echo "---"; tail -n 10 /var/log/basewire-cni.log' \
  --query 'value[0].message' -o tsv
```

Expected highlights:
- `10-basewire.conflist`: written atomically with CNI `1.1.0` (`cniVersions: ["0.4.0", "1.0.0", "1.1.0"]`), advertising `portMappings`, and supporting `STATUS` (local `vxlan0` UP + IPAM headroom check returning CNI error `50` if unavailable) and `GC` (deterministic `cni.dev/valid-attachments` cleanup).
- `agent-ready.json`: `conflist_ready_ms` ~`650–750 ms` after `/var/lib/kubelet/kubeconfig` appears (or `~34 ms` with static `/etc/basewire/node-cidr.json`), including bounded pre-conflist peer route sync.
- `http://127.0.0.1:9490/metrics`: live `basewire_ready 1`, peer count, IPAM allocated/capacity & reclaimed orphan counters, `NetworkPolicy` policy/pod counts, watch reconnects, kubelet cert reloads, and CNI op counters.
- `basewire-cni.log`: `"remote_calls": 0` on every `ADD`/`DEL`/`GC` entry (size-capped at `10 MiB` with `.1` rotation), with warm `CNI ADD` latencies around `6–10 ms`.

---

## Step 7: Day-2 Upgrades

1. **Standard image upgrade (recommended)**: Build updated binaries, publish a new PIS version (e.g., `-PisVersion v2`), and update or roll a new node pool pointing at `.../versions/v2`.
2. **Emergency live agent restart**: Restarting `basewire-agent.service` does **not** tear down `vxlan0`, pod veths, or `nftables` rules — validated in E2E with **60/60 zero dropped cross-node HTTP requests** during simultaneous restarts across nodes.

---

## Step 8: Troubleshooting & Teardown

### Quick Checks
- **Node stays `NotReady` (`cni plugin not initialized`)**:
  - Check `journalctl -u basewire-agent -n 50 --no-pager` via `az vmss run-command invoke`.
  - Confirm `deploy/k8s/basewire-rbac.yaml` was applied (`kubectl get clusterrolebinding basewire-node-reader`).
  - Confirm the PIS version ID passed to `az aks nodepool add` includes `/versions/<ver>`.
- **Cross-node pod traffic times out**:
  - Verify your VNet NSG allows **UDP/8472** between node subnets.
  - Check peer routes and FDB entries on a node: `ip route show dev vxlan0` and `bridge fdb show dev vxlan0`.
- **Large packets drop across nodes**:
  - Pod interfaces use `mtu 1450` (50 B VXLAN overhead). Verify `ip link show eth0` inside a pod reports `mtu 1450`.

### Clean Teardown

Delete the cluster and resource group (also deletes the `MC_*` managed RG and any PIS/storage resources placed inside them):

```bash
az aks delete --resource-group "${RG}" --name "${CLUSTER}" --yes
az group delete --name "${RG}" --yes
```

# Controlled PIS startup comparison

This experiment compares **the same BaseWire CNI**, not BaseWire versus Cilium:

The [100-pair live results](PIS-STARTUP-100-PAIR-RESULTS.md) contain the larger
comparison, sanitized timing data, interruptions, and interpretation limits.
The earlier [five-pair smoke results](PIS-STARTUP-RESULTS.md) remain available
separately.

| Arm | Baked contents | Agent startup |
|---|---|---|
| A | CNI binary, agent binary, shared launcher, sysctl/link settings, cached bootstrap and workload images | Enabled systemd unit before kubelet |
| B | Identical binaries, launcher, settings and cached images | Host-network DaemonSet after node registration; systemd unit masked |

No IPAM, policy, routing or CNI ADD implementation changes are made. Both agents
use the host's network/mount/PID namespaces, tools, paths and rotating kubelet
credentials. The DaemonSet enters the host with `nsenter`; it does not start
systemd, copy binaries, download packages or install a second CNI.
Its CPU/memory limits match systemd's 50% CPU and 192 MiB limits.

This is an experimental, privileged host-access deployment, not a production
packaging recommendation. Do not deploy it over an existing managed Azure
CNI/Cilium installation or run both agent supervisors on the same node.

## Preparation

Use two disposable AKS Standard clusters in the same region, each with a single
two-node Ubuntu pool. Match the Kubernetes version, AKS base image, SKU (the
original benchmark used `Standard_D2s_v5`), zone, disk, maxPods, service proxy mode,
network settings, addons and policies. Disable autoscaling and scheduled upgrades
during the experiment. Both clusters must use `--network-plugin none` and
`--pod-cidr 10.244.0.0/16`. Do not modify a production cluster.

PIS is currently an AKS preview. Follow its registration and CLI prerequisites:
https://learn.microsoft.com/azure/aks/prepared-image-specification

1. Build the unchanged binaries with `scripts\build.ps1`. Build the small
   `deploy\daemonset\Dockerfile` image and push to an approved registry. Record its
   immutable `repository@sha256:digest` reference. This image contains `nsenter`,
   **not** the agent. Use a digest-pinned upstream **agnhost** image for the
   workload (`netexec` server and `connect` client).
2. Bake both PIS versions from the same checkout and binaries. Supply **both**
   image digests to **both** builds, so neither arm downloads experiment images
   during scale-out:

   ```powershell
   .\deploy\pis\build-pis.ps1 -Subscription <test-subscription> -ResourceGroup <test-rg> -AuthMode uami `
     -PisName basewire-systemd -PisVersion v1 -StartupMode systemd `
     -BootstrapImage <bootstrap@sha256:digest> -WorkloadImage <agnhost@sha256:digest> `
     -OutDir .\pis-out\systemd
   .\deploy\pis\build-pis.ps1 -Subscription <test-subscription> -ResourceGroup <test-rg> -AuthMode uami `
     -PisName basewire-daemonset -PisVersion v1 -StartupMode daemonset `
     -BootstrapImage <same-bootstrap@sha256:digest> -WorkloadImage <same-agnhost@sha256:digest> `
     -OutDir .\pis-out\daemonset
   ```

   The existing builder requires Python 3 and Azure CLI. Prefer managed identity
   staging (`uami`); the caller needs the required storage/RBAC permissions.
   Use distinct UAMI/storage names if you need separate build identities.
3. Configure each cluster's sole pool with the matching version-scoped PIS ID
   and `--labels basewire.io/startup=systemd` or
   `--labels basewire.io/startup=daemonset`. Grant its cluster identity read access
   to the PIS as required by AKS. Ensure registry access for the PIS image cache.
   Initial image preparation is **not** part of the cached scale-out comparison.
4. Apply `deploy\k8s\basewire-rbac.yaml` to both clusters. Render
   `__BOOTSTRAP_IMAGE__` in `deploy\k8s\basewire-agent-daemonset.yaml` with the exact
   cached bootstrap digest and apply **only to arm B**.
   The pool label selects the arm, so this manifest must not select arm A.
5. Wait for both clusters to have exactly two Ready nodes and confirm equivalent
   kube-proxy configuration. The workload and bootstrap use `imagePullPolicy:
   Never`: a missing/mismatched image cache is a failure, not an unnoticed pull.

The shared launcher is installed at `/usr/local/lib/basewire/run-agent.sh`.
Normal PIS builds still default to systemd; DaemonSet mode is opt-in. The original
`byo-cni-installer.yaml` only stages a systemd installation and is **not** arm B.

## Run the matched 2-to-3 node test

Requires Node.js 24+, Azure CLI signed in to the intended subscription, and
kubectl with two explicit contexts. Do not store credentials in the config.
Paths below are relative to the directory where you run the command.

```json
{
  "subscription": "<test-subscription>",
  "resourceGroup": "<test-rg>",
  "arms": [
    {
      "mode": "systemd",
      "cluster": "<cluster-a>",
      "context": "<explicit-context-a>",
      "pool": "<pool-a>",
      "pisMetadata": "pis-out/systemd/pis-build-meta.json"
    },
    {
      "mode": "daemonset",
      "cluster": "<cluster-b>",
      "context": "<explicit-context-b>",
      "pool": "<pool-b>",
      "pisMetadata": "pis-out/daemonset/pis-build-meta.json"
    }
  ]
}
```

```powershell
node .\scripts\compare-pis-startup.mjs --config .\pis-out\comparison.json `
  --output .\pis-out\results --trials 5 --allow-scale
```

`--trials` accepts 1-100 paired trials (default 5). A 100-trial run performs
100 scale-outs per mode, 200 total, with a scale-down after each. At the observed
smoke-test pace, allow roughly 11-12 hours plus initial image/cluster preparation.
Keep the execution host awake and authenticated, retain incremental evidence,
and tear down the disposable cloud resources after the run, including on failure.
Read-only `kubectl get` calls retry a TLS handshake timeout at most twice, logging
each retry. Mutations and other errors are not retried. Condition timestamps
remain the source of readiness durations; retry delays can increase observed
completion upper bounds.

The runner validates context/API-server identity, BYO networking, pool settings,
PIS IDs, labels, matching binary/launcher hashes and cached image digests **before
scaling**. Use a new output directory. It creates a dedicated namespace, refuses
to reuse an existing one, and alternates A/B order on successive trials.

Each trial:

- Starts an anchor server on an existing node and pre-submits a workload excluded
  from the two existing nodes, so it waits for the new node without polling bias.
- Requests `2 -> 3`, records ARM completion observation, Node creation/Ready and
  first workload Ready timestamps, and checks cross-node TCP in both directions.
- After timing, verifies SHA-256 of live host binaries/launcher, the baked mode,
  correct systemd active state, and exactly one agent process.
- Preserves raw Node/Pod/Event snapshots and failures, deletes only its own probe
  pods, then scales that test pool back to two and waits for readiness.

The runner stops on a failed trial and attempts scale-down even if probe cleanup
fails. It does **not** delete clusters, PIS versions or staging resources; clean up
those specifically named test resources after reviewing the evidence. Never
delete a shared resource group.

## Interpretation and limitations

`results.json` contains individual samples plus nearest-rank p50/p95 summaries.
Failures remain counted and are excluded from successful-latency percentiles.
Five samples are a smoke comparison, not a statistically reliable p95 estimate.
Preserve all runs, including slow/failing ones, and use more repeated pairs
before drawing production conclusions.

Compare **scale request -> first workload Ready** and **registration -> Ready**
separately. ARM completion is a client-observed upper bound with polling/CLI
overhead, not an exact ARM event timestamp. Node/Pod condition timestamps can
have one-second resolution and cross-machine clock skew; signed differences
are preserved rather than clamped to manufacture "0s". Cross-node TCP completion
is also a client-observed upper bound after readiness/ARM polling.

DaemonSet scheduling, sandbox/container creation and container cgroup supervision
are intrinsic to arm B. Images, binaries and CNI behavior are controlled; this
does not isolate a single CPU instruction or prove that Cilium would have the
same overhead. Independent clusters still have Azure placement/provisioning
variance. Check equivalent zones, kube-proxy mode, quotas, addon activity and
node-image/kernel/runtime versions in the saved evidence.

The workflow `PIS startup experiment` validates code, packaging and bootstrap
image tooling; **it does not run Azure measurements or fabricate live results**.

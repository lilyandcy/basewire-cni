# PIS-baked systemd versus DaemonSet: live AKS results

These are the original five-pair smoke results. The subsequent
[100-pair comparison](PIS-STARTUP-100-PAIR-RESULTS.md) found a paired p50 total
Node Ready penalty of approximately 5 seconds for the DaemonSet. The original
five pairs are not included in that larger dataset.

## Result

On December 9, 2026, five alternating pairs of live AKS scale-outs completed
successfully. Starting the identical baked BaseWire agent through a cached
DaemonSet increased **registration-to-Node-Ready time by a paired median of
4 seconds**. The paired median difference in **scale-request-to-Node-Ready time
was only +0.082 seconds** (effectively zero at this test's timestamp
precision), with individual differences from -5.061 to +6.130 seconds.

This small experiment supports a seconds-sized post-registration startup cost,
not a large end-to-end scaling penalty, for this particular preinstalled,
image-cached DaemonSet design. It does **not** show that removing DaemonSets
explains the latency of AKS-managed Cilium.

## Measurements

All durations are seconds. Each arm has five successful observations and no
failed measured scale operations. Parentheses show the observed minimum and
maximum, **not confidence intervals**.

| Metric | systemd median (min-max) | DaemonSet median (min-max) |
|---|---:|---:|
| Node registration to Node Ready | 1 (1-3) | 5 (4-8) |
| Scale request to Node Ready | 52.015 (49.407-54.686) | 50.648 (46.954-58.342) |
| Node registration to workload Ready | 25 (18-32) | 18 (15-36) |
| Scale request to workload Ready | 76.015 (69.212-83.686) | 63.648 (59.954-86.342) |
| Scale request to observed ARM completion | 61.385 (60.541-73.022) | 61.915 (50.970-72.007) |
| Scale request to observed bidirectional TCP success | 91.666 (83.028-103.397) | 80.992 (79.310-102.425) |

Paired differences below are DaemonSet minus systemd. The median of paired
differences is not generally the difference between the two arm medians.

| Pair | Execution order | systemd registration-to-Ready | DaemonSet registration-to-Ready | Post-registration difference | Scale-request-to-Ready difference |
|---|---|---:|---:|---:|---:|
| 1 | systemd, DaemonSet | 3 | 6 | +3 | +0.082 |
| 2 | DaemonSet, systemd | 1 | 5 | +4 | +1.241 |
| 3 | systemd, DaemonSet | 1 | 5 | +4 | -0.631 |
| 4 | DaemonSet, systemd | 1 | 4 | +3 | -5.061 |
| 5 | systemd, DaemonSet | 1 | 8 | +7 | +6.130 |

The DaemonSet cluster registered its new node earlier in every pair, offsetting
some or all of its later post-registration readiness. That pre-registration
difference is not evidence that DaemonSet startup accelerates VM provisioning.
The lower DaemonSet workload median is likewise an observation, not an
established CNI performance improvement.

The sanitized [measurement data](benchmarks/pis-startup-2026-12-09.json) includes
every measured row, its UTC timestamps, paired differences, control hashes, and
the runner's summary. Full node, pod, event, and host-evidence snapshots are
retained locally rather than published with account/resource identifiers.

## Configuration and controls

| Setting | Both arms |
|---|---|
| Region / zone | westus3 / 1 |
| Kubernetes | 1.36.5 |
| Node size | Standard_D2s_v5 |
| OS | Ubuntu, AKSUbuntu-2404gen2containerd-202611.13.0 |
| OS disk | Managed, 128 GiB |
| Pool | One system pool, two baseline nodes, autoscaling disabled |
| Network | BYO CNI (`networkPlugin=none`), IPv4 pod CIDR 10.244.0.0/16 |
| kube-proxy | v1.36.5-19, identical container configuration, iptables mode confirmed in logs |
| Agent budget | 500m CPU maximum, 192 MiB memory maximum |
| Workload | agnhost 2.53 netexec, HTTP readiness probe |

Two separately prepared images contained the same CNI binary, agent binary,
shared host launcher, bootstrap image, workload image, and host network setup.
No Go dataplane or IPAM code was changed. Activation differed:

- **systemd:** the host service starts the shared launcher before kubelet.
- **DaemonSet:** the host service is masked; a privileged host-network/host-PID
  pod enters the host namespaces and runs that same launcher and binary.

Both images cached both container images. Bootstrap, workload, and diagnostic
pods used digest-pinned images with `imagePullPolicy: Never`. Each measured new
node passed live binary/launcher SHA256 checks, baked startup-mode checks,
systemd-state checks, and an exactly-one-agent-process check. Every measured
workload landed on its new node and passed TCP checks to and from an existing
node: **10/10 scale-outs, 20/20 directional TCP checks**.

Execution used runner revision
`2d49ce1799aff68be50753163adec10da7a80ebc`, based on upstream Go source
`f9a392b55b82ee532e0ba2a38c6bacfc79a3c64e`. The implementation and setup are
documented in [PIS-STARTUP-COMPARISON.md](PIS-STARTUP-COMPARISON.md).

## Measurement boundaries and limitations

The runner precreates a workload that cannot use either existing node, then
requests a two-to-three-node scale-out. Node creation and Kubernetes Ready
condition timestamps supply registration/readiness measurements. The client
timestamp immediately before invoking Azure CLI starts end-to-end timing.
After collecting evidence, each arm scales back to two Ready nodes.

Initial PIS image preparation/replication and initial cluster creation are
excluded. This is a **warm prepared-image, cached-container scale-out**
experiment, not a cold image-baking benchmark or a conventional CNI installer
DaemonSet that must download and copy its binaries.

ARM completion is observed by polling. TCP checks run after both ARM completion
and workload readiness, so their times are observation upper bounds, not
earliest connectivity timestamps. Pod Ready also includes scheduling,
container/application startup, and HTTP probing; it is not CNI ADD duration.
For example, the first systemd trial's sandbox was ready at 21:52:41 UTC and its
container started at 21:52:44, but readiness probes reported connection refused
until 21:53:01 and Ready transitioned at 21:53:02.

There is one cluster per startup mode. Alternating order reduces temporal bias,
but does not eliminate cluster-placement, VM-provisioning, scheduler, startup
load, or clock differences. Matching resource maxima also does not make systemd
and Kubernetes cgroup scheduling identical. Kubernetes condition timestamps here have
one-second precision. Five pairs are smoke evidence, not reliable production
p95 estimates; the JSON runner's nearest-rank p95 is simply the maximum with
five samples. No universal zero-second post-registration result was reproduced:
systemd observations were 1-3 seconds.

Live validation initially exposed Azure CLI JSON schema and Kubernetes
node-affinity admission issues in the new harness. Both were corrected before
any measured scale-out; the earlier rejected preflight/admission attempts are
not performance samples. No CNI binary changes were needed.

This experiment does not test managed Cilium, network-policy parity, application
packet latency/throughput, large-cluster behavior, upgrades, or long-term
recovery. BYO-CNI ownership and PIS preview support/maintenance risks remain.

## Cleanup

Both experiment clusters, both PIS specifications and their versions, the
private registry, staging storage account, and three temporary managed
identities were removed: nine top-level resources plus both AKS-managed node
resource groups. The three temporary identities have no residual role
assignments. All 58 resources from the pre-experiment inventory remain present;
the shared resource group was preserved.

The subscription's PIS preview registration, installed local CLI tooling, and
local evidence files were retained. No experiment cloud resources were left
running. Repeating the test requires rebuilding its deleted private images and
PIS resources using the setup guide.

# PIS startup comparison: 100 completed pairs

## Result

**The larger run favors systemd for Node Ready, not clearly for workload Ready.**
Across 100 new completed pairs, the DaemonSet had a paired p50 penalty of
**4 seconds after registration** and **4.992 seconds from scale request to
Node Ready**. It reached Node Ready later in **81 of 100 pairs**, and later
after registration in **all 100 pairs**.

The earlier five-pair result, where pre-registration differences offset the
DaemonSet's startup cost, did not persist across this larger sample.
However, workload Ready did not show a comparable benefit: its paired mean
DaemonSet penalty was only 0.219 seconds, with wide individual differences.
These are observed differences for this BaseWire packaging experiment, not
measurements of managed Cilium or application packet latency.

The run completed **100 scale-outs per mode, 200 total**, plus **one aborted
systemd attempt** retained as a failure. It used two measured batches of 54 and
46 pairs, not one uninterrupted cluster pair. Setup-only restarts and the
aborted attempt are described below. The earlier five smoke-test pairs are
**not included** in these 100 pairs.

The [sanitized evidence](benchmarks/pis-startup-100-pairs-2026-12-10.json)
contains all 200 completed rows, the failed-attempt record, timestamps, batch
provenance, image/binary digests, distributions, and every signed paired
difference. Raw Kubernetes and host evidence remains local.

## Timing distributions

Durations are seconds. Each arm has 100 completed observations. Percentiles use
nearest rank: p50 is the 50th sorted observation and p95 is the 95th. These are
empirical percentiles, not confidence bounds or production SLO estimates.

| Metric | systemd p50 | systemd p95 | DaemonSet p50 | DaemonSet p95 |
|---|---:|---:|---:|---:|
| Scale request to registration | 46.613 | 55.577 | 45.384 | 54.517 |
| Registration to Node Ready | 1 | 2 | 5 | 9 |
| Scale request to Node Ready | 46.805 | 56.577 | 50.384 | 60.554 |
| Registration to workload Ready | 21 | 33 | 21 | 35 |
| Scale request to workload Ready | 69.265 | 80.550 | 67.664 | 86.159 |
| Scale request to observed ARM completion | 53.536 | 72.050 | 60.982 | 72.552 |
| Scale request to observed bidirectional TCP success | 85.450 | 97.219 | 82.544 | 98.875 |

### Signed paired effects

Each difference is **DaemonSet minus systemd for the same pair**. A positive
value means the DaemonSet took longer. Differences between arm percentiles are
not the same statistic as percentiles of paired differences.

| Metric | Paired p50 difference | Paired mean difference | DaemonSet slower |
|---|---:|---:|---:|
| Scale request to registration | -0.017 | -0.561 | 50/100 |
| Registration to Node Ready | +4 | +4.640 | 100/100 |
| Scale request to Node Ready | +4.992 | +4.079 | 81/100 |
| Scale request to workload Ready | +0.661 | +0.219 | 53/100 |

The registration-to-Ready penalty ranged from **2 to 10 seconds**. The total
scale-request-to-Node-Ready difference ranged from **-14.663 to +17.687
seconds**, illustrating the remaining provisioning/boot variability.

This explains why the earlier five-pair inversion is not a contradiction.
Total time includes both the pre-registration and post-registration phases.
Across these 100 pairs, the mean pre-registration difference was -0.561
seconds, while the mean post-registration difference was +4.640 seconds,
leaving a mean total Node Ready penalty of +4.079 seconds. Phase **means** add;
their percentiles generally do not.

The workload-Ready difference ranged from -27.663 to +44.340 seconds. Its lower
DaemonSet arm p50 does not establish a workload improvement: paired results
were mixed, the paired mean was near zero, and its observed p95 was higher.
Scheduling, container/application startup, and HTTP probing are included in
this milestone, not just CNI initialization.

## Controls

Both arms used westus3 zone 1, Kubernetes 1.36.5,
`AKSUbuntu-2404gen2containerd-202611.13.0`, `Standard_D2s_v5`, a 128 GiB Managed
OS disk, one two-node system pool, and BYO CNI (`networkPlugin=none`).
Autoscaling and automatic upgrades were disabled. Each observation scaled
2 -> 3 -> 2, restoring two Ready nodes before the next observation.

The agent/CNI binaries, shared launcher, network settings, and cached workload
image were identical across all measured batches. Within each batch, both
arms also contained the identical digest-pinned bootstrap image. systemd
launched the shared host agent before kubelet; the DaemonSet launched it
through a privileged host-network/host-PID `nsenter` bootstrap after registration.
systemd was masked in the DaemonSet arm. A `Type=simple` systemd service does
not wait for complete agent initialization before kubelet starts.

Both modes used the same agent flags and host kubelet credentials, with
matching configured resource maxima. Both used kube-proxy
`mcr.microsoft.com/oss/v2/kubernetes/kube-proxy:v1.36.5-19`, identical container
configuration, and iptables mode confirmed in logs.

All 200 completed observations passed:

- Live CNI, agent, and launcher SHA256 comparisons against their PIS metadata.
- Baked startup-mode, systemd-state, and exactly-one-agent-process checks.
- Workload placement on the newly added node with cached-image policy `Never`.
- Cross-node TCP checks in both directions: **400 successful directional checks**.

PIS preparation, replication, and initial cluster creation are excluded. This
remains a warm prepared-image/cached-container experiment, not a CNI installer
DaemonSet downloading and copying binaries at boot.

## Interruptions and batch sensitivity

Measurements span **2026-12-09 23:44:38 UTC through 2026-12-10 10:26:33 UTC**,
including the interruption between batches.

| Measured batch | Completed pairs | Paired post-registration Node Ready p50 penalty | Paired total Node Ready p50 penalty |
|---|---:|---:|---:|
| Initial | 54 | +5s | +5.733s |
| Continuation | 46 | +4s | +2.353s |

The direction of the Node Ready difference held in both measured batches,
although its magnitude changed. The evidence JSON also contains complete
per-batch distributions and mean effects.

After 54 pairs, a read-only `kubectl get pod` call failed with a **TLS handshake
timeout** during systemd pair 55. The runner preserved that attempt as failed
and stopped. No timing was imputed and the failed attempt was not relabeled.
The eventual totals are **100 completed + 1 aborted systemd attempts** and
**100 completed DaemonSet attempts**. A client/API handshake failure alone
does not identify a CNI defect, but it is still an observed experiment failure.

Automatic teardown removed the clusters. An initial cleanup query against an
already-deleted cluster scope failed; cleanup was corrected to enumerate role
assignments and filter the exact experiment scopes. Two later setup-only
attempts produced no scale-out samples: one encountered an ARM pool still
`Updating` despite Ready nodes, and one encountered a non-reusable deleted PIS
version identifier. Setup was corrected to wait for consecutive stable pool
reads and to use a fresh PIS version.

The final 46 pairs used recreated clusters and PIS version v2. The bootstrap
image was rebuilt from the same Dockerfile after teardown, so it has a
different digest from the first batch. Both digests are recorded in the
evidence; they must not be described as bit-identical across batches.
The CNI/agent/launcher hashes and workload digest did not change.

The initial batch used runner revision
`830b098920487c0494f0fd7a4f4e54026d40d212`. The measured continuation used
`f5b79cc3c9ba4c4a2c24ae8e13629e9663d8b9d2`, adding only bounded, logged retries
for read-only `kubectl get` TLS handshake timeouts. Mutations and other errors
are not retried. No such retry was logged during the 92 completed continuation
observations. The binaries remain based on upstream Go source
`f9a392b55b82ee532e0ba2a38c6bacfc79a3c64e`.

## Interpretation limits

The observations are repeated scale-outs on two sequential matched-cluster
batches, not 100 independent cluster pairs. Alternating order reduces temporal
bias but does not remove cluster placement, boot load, scheduler, or other
batch effects. Reported digits do not imply sub-second accuracy: Kubernetes
condition timestamps have one-second precision, and client/node clock offsets
were not independently calibrated. A zero-second systemd observation means
the recorded timestamps coincided at that resolution.

ARM completion is polled. TCP is checked after workload readiness and ARM
completion, so both are observed upper bounds rather than earliest completion
or earliest connectivity timestamps. CPU/memory maxima do not make systemd
and Kubernetes cgroup scheduling identical.

**Practical conclusion:** keeping BaseWire PIS-baked but starting it through
this cached DaemonSet adds a few seconds to Node Ready in this experiment.
The systemd Node Ready advantage did not translate into a comparable
workload-Ready improvement.
This does not establish managed Cilium startup performance, network-policy
equivalence, production p95, packet latency, upgrade safety, or long-term
recovery behavior.

## Cleanup

Final teardown completed at **2026-12-10 10:37:26 UTC**. The two test clusters,
two PIS specifications and their versions, private registry, staging storage,
and three temporary managed identities were deleted, along with both
AKS-managed node resource groups. All three final temporary identities have
zero residual role assignments.

All **58 pre-existing resources** remain, and the shared resource group was
preserved. No experiment cloud resources remain running. Local evidence,
installed tooling, and the previously enabled subscription preview
registration were retained.

import { spawnSync } from 'node:child_process';
import { existsSync, mkdirSync, readFileSync, readdirSync, writeFileSync } from 'node:fs';
import { resolve } from 'node:path';
import { parseArgs } from 'node:util';
import { pathToFileURL } from 'node:url';

const digestImage = /^[a-zA-Z0-9][a-zA-Z0-9._:/-]*@sha256:[a-f0-9]{64}$/;
const sleep = ms => new Promise(resolve => setTimeout(resolve, ms));

export function cli(file, args, input, run = spawnSync) {
  let executable = file;
  let argv = args;
  // az is a .cmd shim on Windows. Encode arguments instead of shell-interpolating them.
  if (process.platform === 'win32' && file === 'az') {
    const encoded = Buffer.from(JSON.stringify(args)).toString('base64');
    const script = `$cliArgs = ConvertFrom-Json ([Text.Encoding]::UTF8.GetString([Convert]::FromBase64String('${encoded}'))); & az @cliArgs; exit $LASTEXITCODE`;
    executable = 'pwsh';
    argv = ['-NoProfile', '-NonInteractive', '-EncodedCommand', Buffer.from(script, 'utf16le').toString('base64')];
  }
  for (let attempt = 1; attempt <= 3; attempt++) {
    const result = run(executable, argv, {
      input, encoding: 'utf8', timeout: 90_000, maxBuffer: 32 * 1024 * 1024,
    });
    if (result.error) throw result.error;
    if (result.status === 0) return result.stdout.trim();
    const error = `${file} ${args.join(' ')} failed (${result.status}): ${result.stderr || result.stdout}`;
    if (file !== 'kubectl' || !args.includes('get') || attempt === 3 ||
      !/TLS handshake timeout/.test(result.stderr || '')) throw new Error(error);
    console.error(`Retrying read-only kubectl get after TLS handshake timeout (${attempt}/3): ${error}`);
  }
}

function save(path, data) {
  writeFileSync(path, typeof data === 'string' ? data : JSON.stringify(data, null, 2));
}

export function validateMetadata(systemd, daemonset) {
  if (systemd.startupMode !== 'systemd' || daemonset.startupMode !== 'daemonset') {
    throw new Error('PIS metadata must identify systemd and daemonset respectively.');
  }
  for (const field of ['cniSha256', 'agentSha256', 'launcherSha256', 'bootstrapImage', 'workloadImage']) {
    if (!systemd[field] || systemd[field] !== daemonset[field]) {
      throw new Error(`PIS comparison mismatch: ${field}`);
    }
    for (const item of [systemd, daemonset]) {
      if (!item.pisVersionId) throw new Error('PIS metadata is missing pisVersionId.');
      for (const field of ['cniSha256', 'agentSha256', 'launcherSha256']) {
        if (!/^[a-f0-9]{64}$/.test(item[field])) throw new Error(`Invalid ${field}.`);
      }
    }
  }
  for (const field of ['bootstrapImage', 'workloadImage']) {
    if (!digestImage.test(systemd[field])) throw new Error(`${field} must be pinned by digest.`);
  }
}

export function validatePools(pools) {
  for (const pool of pools) {
    if (pool.count !== 2 || pool.enableAutoScaling || pool.provisioningState !== 'Succeeded') {
      throw new Error('Both pools must be stable at two nodes with autoscaling disabled.');
    }
    if (pool.osType !== 'Linux' || pool.osSku !== 'Ubuntu') {
      throw new Error('This host-namespace experiment requires Linux/Ubuntu pools.');
    }
  }
  for (const key of ['vmSize', 'osSku', 'osDiskType', 'osDiskSizeGb', 'kubeletDiskType',
    'orchestratorVersion', 'currentOrchestratorVersion', 'nodeImageVersion', 'maxPods',
    'availabilityZones', 'nodeTaints', 'kubeletConfig', 'linuxOsConfig', 'mode']) {
    if (JSON.stringify(pools[0][key]) !== JSON.stringify(pools[1][key])) {
      throw new Error(`Node pool comparison mismatch: ${key}`);
    }
  }
}

export function readyTime(object) {
  return object.status?.conditions?.find(c => c.type === 'Ready' && c.status === 'True')?.lastTransitionTime;
}

export function measurement(start, node, pod, armObservedSeconds) {
  if (!readyTime(node) || !readyTime(pod)) throw new Error('Cannot measure a node/pod that is not Ready.');
  const created = Date.parse(node.metadata.creationTimestamp);
  const nodeReady = Date.parse(readyTime(node));
  const podReady = Date.parse(readyTime(pod));
  if (![created, nodeReady, podReady].every(Number.isFinite)) throw new Error('Invalid readiness timestamps.');
  return {
    node: node.metadata.name,
    scaleRequestedAt: new Date(start).toISOString(),
    nodeCreatedAt: node.metadata.creationTimestamp,
    nodeReadyAt: readyTime(node),
    workloadReadyAt: readyTime(pod),
    scaleToNodeReadySeconds: (nodeReady - start) / 1000,
    registrationToNodeReadySeconds: (nodeReady - created) / 1000,
    scaleToWorkloadReadySeconds: (podReady - start) / 1000,
    registrationToWorkloadReadySeconds: (podReady - created) / 1000,
    armObservedSeconds,
  };
}

export function summarize(rows) {
  const result = {};
  for (const mode of ['systemd', 'daemonset']) {
    const successes = rows.filter(r => r.mode === mode && r.status === 'passed');
    result[mode] = { passed: successes.length, failed: rows.filter(r => r.mode === mode && r.status === 'failed').length };
    for (const metric of ['scaleToNodeReadySeconds', 'registrationToNodeReadySeconds',
      'scaleToWorkloadReadySeconds', 'registrationToWorkloadReadySeconds', 'armObservedSeconds',
      'scaleToConnectivitySeconds']) {
      const sorted = successes.map(r => r[metric]).filter(Number.isFinite).sort((a, b) => a - b);
      const percentile = p => sorted.length ? sorted[Math.ceil(sorted.length * p) - 1] : null;
      result[mode][metric] = { p50: percentile(0.5), p95: percentile(0.95), samples: sorted.length };
    }
  }
  return result;
}

function podSpec(name, image, { node, pool, excluded = [] } = {}) {
  const spec = {
    restartPolicy: 'Never',
    automountServiceAccountToken: false,
    containers: [{
      name: 'probe', image, imagePullPolicy: 'Never',
      args: ['netexec', '--http-port=8080'],
      readinessProbe: { httpGet: { path: '/healthz', port: 8080 }, periodSeconds: 1 },
      resources: { requests: { cpu: '10m', memory: '16Mi' }, limits: { memory: '128Mi' } },
    }],
  };
  if (node) spec.nodeName = node;
  if (pool) {
    spec.nodeSelector = { agentpool: pool };
    spec.affinity = { nodeAffinity: { requiredDuringSchedulingIgnoredDuringExecution: {
      nodeSelectorTerms: [{ matchFields: excluded.map(name => ({
        key: 'metadata.name', operator: 'NotIn', values: [name],
      })) }],
    } } };
  }
  return { apiVersion: 'v1', kind: 'Pod', metadata: { name, namespace: 'basewire-startup-bench' }, spec };
}

export async function trial(arm, trialNumber, env) {
  const { az, kubectl, output, timeoutSeconds, pollSeconds, meta } = env;
  const folder = resolve(output, `${trialNumber}-${arm.mode}`);
  mkdirSync(folder, { recursive: true });
  const before = kubectl(['get', 'nodes', '-l', `agentpool=${arm.pool}`, '-o', 'json']).items;
  if (before.length !== 2 || before.some(n => !readyTime(n))) throw new Error('Expected exactly two Ready baseline nodes.');
  const previous = new Set(before.map(n => n.metadata.name));
  const suffix = `${trialNumber}-${arm.mode}`;
  const anchorName = `anchor-${suffix}`;
  const targetName = `target-${suffix}`;
  const diagnosticName = `host-evidence-${suffix}`;
  const row = { mode: arm.mode, trial: trialNumber, status: 'failed' };
  let scaleAttempted = false;
  const created = [];
  try {
    kubectl(['create', '-f', '-'], podSpec(anchorName, meta.workloadImage, { node: before[0].metadata.name }));
    created.push(anchorName);
    kubectl(['wait', '--for=condition=Ready', `pod/${anchorName}`, '--timeout=120s']);
    kubectl(['create', '-f', '-'], podSpec(targetName, meta.workloadImage, { pool: arm.pool, excluded: [...previous] }));
    created.push(targetName);
    const anchor = kubectl(['get', 'pod', anchorName, '-o', 'json']);
    const start = Date.now();
    scaleAttempted = true;
    az(['aks', 'nodepool', 'scale', '--node-count', '3', '--no-wait']);
    const deadline = start + timeoutSeconds * 1000;
    let node, target, armObservedSeconds;
    while (Date.now() < deadline) {
      const nodes = kubectl(['get', 'nodes', '-l', `agentpool=${arm.pool}`, '-o', 'json']).items;
      const added = nodes.filter(n => !previous.has(n.metadata.name));
      if (added.length > 1) throw new Error('More than one new node: external scaling invalidated this trial.');
      node = added[0];
      target = kubectl(['get', 'pod', targetName, '-o', 'json']);
      const pool = az(['aks', 'nodepool', 'show']);
      if (pool.provisioningState === 'Failed') throw new Error('ARM scale operation failed.');
      if (pool.provisioningState === 'Succeeded' && pool.count === 3 && armObservedSeconds === undefined) {
        armObservedSeconds = (Date.now() - start) / 1000;
      }
      save(resolve(folder, 'latest-nodes.json'), nodes);
      save(resolve(folder, 'latest-target.json'), target);
      if (node && readyTime(node) && readyTime(target) && armObservedSeconds !== undefined) break;
      await sleep(pollSeconds * 1000);
    }
    if (!node || !readyTime(node) || !readyTime(target) || armObservedSeconds === undefined) {
      throw new Error(`Scale/readiness timed out after ${timeoutSeconds}s.`);
    }
    if (target.spec.nodeName !== node.metadata.name) throw new Error('Workload did not land on the newly added node.');
    for (const key of ['kernelVersion', 'osImage', 'containerRuntimeVersion', 'kubeletVersion']) {
      if (node.status.nodeInfo[key] !== before[0].status.nodeInfo[key]) {
        throw new Error(`New node ${key} differs from the baseline.`);
      }
    }
    Object.assign(row, measurement(start, node, target, armObservedSeconds));
    for (const [source, ip] of [[anchorName, target.status.podIP], [targetName, anchor.status.podIP]]) {
      kubectl(['exec', source, '--', '/agnhost', 'connect', `${ip}:8080`, '--protocol=tcp', '--timeout=5s']);
    }
    row.crossNodeTCP = 'passed-both-directions';
    row.scaleToConnectivitySeconds = (Date.now() - start) / 1000;

    // Collect host evidence only after the timed workload is Ready.
    const diagnostic = podSpec(diagnosticName, meta.bootstrapImage, { node: node.metadata.name });
    diagnostic.spec.hostNetwork = true;
    diagnostic.spec.hostPID = true;
    diagnostic.spec.containers = [{
      name: 'probe', image: meta.bootstrapImage, imagePullPolicy: 'Never',
      command: ['/bin/sleep', 'infinity'], securityContext: { privileged: true },
    }];
    kubectl(['create', '-f', '-'], diagnostic);
    created.push(diagnosticName);
    kubectl(['wait', '--for=condition=Ready', `pod/${diagnosticName}`, '--timeout=90s']);
    const host = command => kubectl(['exec', diagnosticName, '--', '/usr/bin/nsenter',
      '--target', '1', '--mount', '--uts', '--ipc', '--net', '--pid', '--root', '--wd=/', '--', ...command]);
    const hashes = host(['sha256sum', '/opt/cni/bin/basewire', '/usr/local/bin/basewire-agent', '/usr/local/lib/basewire/run-agent.sh']);
    save(resolve(folder, 'host-sha256.txt'), hashes);
    const actual = hashes.split('\n').map(line => line.trim().split(/\s+/)[0]);
    if (JSON.stringify(actual) !== JSON.stringify([meta.cniSha256, meta.agentSha256, meta.launcherSha256])) {
      throw new Error('Live baked binaries/launcher differ from PIS metadata.');
    }
    const baked = JSON.parse(host(['cat', '/etc/basewire/baked-image.json']));
    save(resolve(folder, 'baked-image.json'), baked);
    if (baked.startupMode !== arm.mode) throw new Error('Live startup mode differs from the requested arm.');
    const active = host(['/bin/sh', '-c', 'if systemctl is-active --quiet basewire-agent.service; then echo active; else echo inactive; fi']);
    if (active !== (arm.mode === 'systemd' ? 'active' : 'inactive')) throw new Error('Unexpected systemd agent state.');
    const agents = host(['pgrep', '-xc', 'basewire-agent']);
    if (agents !== '1') throw new Error(`Expected exactly one live agent, got ${agents}.`);
    row.hostChecks = 'passed';
    row.status = 'passed';
  } catch (error) {
    row.error = error.message;
  } finally {
    for (const [file, args] of [
      ['pods.json', ['get', 'pods', '-A', '-o', 'json']],
      ['events.json', ['get', 'events', '-A', '-o', 'json']],
      ['nodes.json', ['get', 'nodes', '-o', 'json']],
    ]) {
      try { save(resolve(folder, file), kubectl(args)); }
      catch (error) {
        row.status = 'failed';
        row.evidenceError = `${row.evidenceError || ''}${file}: ${error.message}\n`;
      }
    }
    try {
      if (created.length) kubectl(['delete', 'pod', ...created, '--wait=true', '--timeout=60s']);
    } catch (error) {
      row.status = 'failed';
      row.cleanupError = error.message;
    }
    try {
      if (scaleAttempted) {
        az(['aks', 'nodepool', 'scale', '--node-count', '2', '--no-wait']);
        const deadline = Date.now() + timeoutSeconds * 1000;
        let settled = false;
        while (Date.now() < deadline) {
          const nodes = kubectl(['get', 'nodes', '-l', `agentpool=${arm.pool}`, '-o', 'json']).items;
          const pool = az(['aks', 'nodepool', 'show']);
          if (pool.provisioningState === 'Failed') throw new Error('ARM scale-down failed.');
          if (pool.provisioningState === 'Succeeded' && pool.count === 2 &&
            nodes.length === 2 && nodes.every(n => readyTime(n))) { settled = true; break; }
          await sleep(pollSeconds * 1000);
        }
        if (!settled) throw new Error('Pool did not settle at two Ready nodes after scale-down.');
      }
    } catch (error) {
      row.status = 'failed';
      row.cleanupError = `${row.cleanupError || ''}${error.message}`;
    }
    save(resolve(folder, 'result.json'), row);
  }
  return row;
}

export function parseTrialCount(value) {
  const trials = Number(value);
  if (!Number.isInteger(trials) || trials < 1 || trials > 100) {
    throw new Error('Trials must be an integer from 1 to 100.');
  }
  return trials;
}

async function main() {
  const { values } = parseArgs({ options: {
    config: { type: 'string' }, output: { type: 'string' },
    trials: { type: 'string', default: '5' },
    'allow-scale': { type: 'boolean', default: false },
  } });
  if (!values.config || !values.output || !values['allow-scale']) {
    throw new Error('Usage: node scripts/compare-pis-startup.mjs --config FILE --output DIRECTORY --trials 5 --allow-scale');
  }
  const trials = parseTrialCount(values.trials);
  const config = JSON.parse(readFileSync(values.config, 'utf8'));
  if (!config.subscription || !config.resourceGroup || config.arms?.length !== 2 ||
    config.arms[0].mode !== 'systemd' || config.arms[1].mode !== 'daemonset') {
    throw new Error('Config requires subscription, resourceGroup and ordered systemd/daemonset arms.');
  }
  if (config.arms[0].cluster === config.arms[1].cluster || config.arms[0].context === config.arms[1].context) {
    throw new Error('Use two separate, disposable clusters/contexts for matched cluster-wide 2-to-3 scaling.');
  }
  if (existsSync(values.output) && readdirSync(values.output).length) {
    throw new Error('Output directory must be new or empty; preserve evidence from previous runs.');
  }
  mkdirSync(values.output, { recursive: true });
  const metadata = config.arms.map(a => JSON.parse(readFileSync(a.pisMetadata, 'utf8')));
  validateMetadata(...metadata);
  const environments = config.arms.map((arm, i) => {
    if (!arm.cluster || !arm.context || !arm.pool) throw new Error('Each arm needs cluster, context and pool.');
    const az = args => {
      const poolCommand = args[1] === 'nodepool';
      const scope = poolCommand ? ['--cluster-name', arm.cluster, '--name', arm.pool] : ['--name', arm.cluster];
      const result = cli('az', [...args, '--subscription', config.subscription,
        '--resource-group', config.resourceGroup, ...scope, '--output', 'json', '--only-show-errors']);
      return result ? JSON.parse(result) : null;
    };
    const kubectl = (args, object) => {
      const result = cli('kubectl', ['--context', arm.context, '--namespace', 'basewire-startup-bench', ...args],
        object ? JSON.stringify(object) : undefined);
      return args.includes('json') && result.startsWith('{') ? JSON.parse(result) : result;
    };
    return { az, kubectl, meta: metadata[i], output: values.output, timeoutSeconds: 900, pollSeconds: 2 };
  });
  const pools = [];
  const clusters = [];
  for (const [i, env] of environments.entries()) {
    const cluster = env.az(['aks', 'show']);
    if (cluster.networkProfile?.networkPlugin !== 'none') throw new Error('Only AKS BYO-CNI clusters are allowed.');
    if (cluster.agentPoolProfiles?.length !== 1) throw new Error('Each test cluster must have exactly one two-node pool.');
    const kubeconfig = env.kubectl(['config', 'view', '--minify', '-o', 'json']);
    const server = new URL(kubeconfig.clusters[0].cluster.server).hostname.toLowerCase();
    if (![cluster.fqdn, cluster.privateFqdn].filter(Boolean).map(s => s.toLowerCase()).includes(server)) {
      throw new Error('kubectl context does not match the specified AKS cluster.');
    }
    const pool = env.az(['aks', 'nodepool', 'show']);
    if (pool.preparedImageSpecificationProfile?.preparedImageSpecificationId?.toLowerCase() !== metadata[i].pisVersionId.toLowerCase()) {
      throw new Error('Node pool PIS version differs from the supplied build metadata.');
    }
    if (pool.nodeLabels?.['basewire.io/startup'] !== config.arms[i].mode) throw new Error('Pool startup label is missing/wrong.');
    const nodes = env.kubectl(['get', 'nodes', '-o', 'json']).items;
    if (nodes.length !== 2 || nodes.some(n => !readyTime(n))) throw new Error('Each cluster must have exactly two Ready nodes.');
    if (i === 1) {
      const ds = env.kubectl(['get', 'daemonset', 'basewire-agent-pis', '-n', 'kube-system', '-o', 'json']);
      if (ds.spec.template.spec.containers[0].image !== metadata[i].bootstrapImage ||
        ds.spec.template.spec.containers[0].imagePullPolicy !== 'Never' || ds.status.numberReady !== 2) {
        throw new Error('DaemonSet must be Ready on both nodes using the exact cached bootstrap image.');
      }
    }
    pools.push(pool);
    clusters.push(cluster);
    save(resolve(values.output, `${config.arms[i].mode}-preflight.json`), { cluster, pool, nodes });
  }
  validatePools(pools);
  for (const key of ['location', 'kubernetesVersion']) {
    if (clusters[0][key] !== clusters[1][key]) throw new Error(`Cluster ${key} differs.`);
  }
  const networkKeys = ['podCidr', 'serviceCidr', 'dnsServiceIp', 'outboundType', 'loadBalancerSku'];
  for (const key of networkKeys) {
    if (clusters[0].networkProfile[key] !== clusters[1].networkProfile[key]) throw new Error(`Network ${key} differs.`);
  }
  // Never reuse/delete a namespace that might contain someone else's workloads.
  const rows = [];
  const ownedNamespaces = [];
  try {
    for (const env of environments) {
      env.kubectl(['create', 'namespace', 'basewire-startup-bench']);
      ownedNamespaces.push(env);
    }
    for (let n = 1; n <= trials; n++) {
      for (const i of n % 2 ? [0, 1] : [1, 0]) {
        const row = await trial(config.arms[i], n, environments[i]);
        rows.push(row);
        save(resolve(values.output, 'results.json'), { rows, summary: summarize(rows) });
        console.log(JSON.stringify(row));
        if (row.status !== 'passed') throw new Error(`Trial failed; inspect ${values.output}. No further scaling attempted.`);
      }
    }
  } finally {
    const cleanupErrors = [];
    for (const env of ownedNamespaces) {
      try { env.kubectl(['delete', 'namespace', 'basewire-startup-bench', '--wait=true', '--timeout=90s']); }
      catch (error) { cleanupErrors.push(error.message); }
    }
    if (cleanupErrors.length) throw new Error(`Namespace cleanup failed: ${cleanupErrors.join('; ')}`);
  }
  console.log(JSON.stringify(summarize(rows), null, 2));
}

if (process.argv[1] && import.meta.url === pathToFileURL(resolve(process.argv[1])).href) {
  main().catch(error => { console.error(error.message); process.exitCode = 1; });
}

import assert from 'node:assert/strict';
import { mkdtempSync, readFileSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import test from 'node:test';
import { cli, measurement, parseTrialCount, summarize, trial, validateMetadata, validatePools } from './compare-pis-startup.mjs';

const hash = 'a'.repeat(64);
const metadata = {
  cniSha256: hash, agentSha256: hash, launcherSha256: hash,
  bootstrapImage: `example.test/bootstrap@sha256:${hash}`,
  workloadImage: `example.test/agnhost@sha256:${hash}`,
  pisVersionId: '/pis/versions/v1',
};
const ready = (name, created = '2026-12-09T12:00:30Z', transition = '2026-12-09T12:00:31Z') => ({
  metadata: { name, creationTimestamp: created },
  spec: {},
  status: {
    conditions: [{ type: 'Ready', status: 'True', lastTransitionTime: transition }],
    nodeInfo: { kernelVersion: 'same' }, podIP: '10.244.0.2',
  },
});

test('accepts 100 paired trials while retaining a bounded positive integer limit', () => {
  for (const value of ['1', '5', '100']) assert.equal(parseTrialCount(value), Number(value));
  for (const value of ['0', '-1', '1.5', '101', 'NaN', 'Infinity']) {
    assert.throws(() => parseTrialCount(value), /integer from 1 to 100/);
  }
});

test('bounds and logs TLS handshake retries for reads without retrying mutations or other failures', t => {
  const warnings = [];
  t.mock.method(console, 'error', message => warnings.push(message));
  const timeout = { status: 1, stderr: 'Unable to connect to the server: net/http: TLS handshake timeout', stdout: '' };
  let calls = 0;
  assert.equal(cli('kubectl', ['get', 'pod', 'target'], undefined, () => {
    calls++;
    return calls === 1 ? timeout : { status: 0, stdout: 'ready\n' };
  }), 'ready');
  assert.equal(calls, 2);
  assert.equal(warnings.length, 1);
  assert.match(warnings[0], /Retrying read-only/);
  for (const [command, result, expectedCalls] of [
    ['get', timeout, 3], ['delete', timeout, 1],
    ['get', { ...timeout, stderr: 'Forbidden' }, 1],
  ]) {
    calls = 0;
    assert.throws(() => cli('kubectl', [command, 'pod', 'target'], undefined, () => {
      calls++;
      return result;
    }), /failed/);
    assert.equal(calls, expectedCalls);
  }
});

test('rejects mismatched binaries, mutable image tags and swapped startup modes', () => {
  const a = { ...metadata, startupMode: 'systemd' };
  const b = { ...metadata, startupMode: 'daemonset' };
  assert.doesNotThrow(() => validateMetadata(a, b));
  assert.throws(() => validateMetadata(a, { ...b, agentSha256: 'b'.repeat(64) }), /agentSha256/);
  assert.throws(() => validateMetadata(
    { ...a, bootstrapImage: 'ubuntu:24.04' }, { ...b, bootstrapImage: 'ubuntu:24.04' },
  ), /pinned by digest/);
  assert.throws(() => validateMetadata(b, a), /respectively/);
});

test('rejects unmatched infrastructure and autoscaling before mutation', () => {
  const pool = { count: 2, enableAutoScaling: false, provisioningState: 'Succeeded', vmSize: 'Standard_D2s_v5', osType: 'Linux', osSku: 'Ubuntu', osDiskSizeGb: 128, linuxOsConfig: null };
  assert.doesNotThrow(() => validatePools([pool, { ...pool }]));
  assert.throws(() => validatePools([pool, { ...pool, vmSize: 'Standard_D4s_v5' }]), /vmSize/);
  assert.throws(() => validatePools([pool, { ...pool, osDiskSizeGb: 256 }]), /osDiskSizeGb/);
  assert.throws(() => validatePools([pool, { ...pool, linuxOsConfig: { sysctls: {} } }]), /linuxOsConfig/);
  assert.throws(() => validatePools([pool, { ...pool, enableAutoScaling: true }]), /autoscaling/);
});

test('distinguishes ARM, post-registration and workload timing without clamping clock skew', () => {
  const start = Date.parse('2026-12-09T12:00:00Z');
  const node = ready('new');
  const pod = ready('target', undefined, '2026-12-09T12:00:35Z');
  const row = measurement(start, node, pod, 70);
  assert.equal(row.scaleToNodeReadySeconds, 31);
  assert.equal(row.registrationToNodeReadySeconds, 1);
  assert.equal(row.registrationToWorkloadReadySeconds, 5);
  assert.equal(row.armObservedSeconds, 70);
  assert.equal(measurement(start, ready('skew', undefined, '2026-12-09T12:00:29Z'), pod, 70).registrationToNodeReadySeconds, -1);
  assert.throws(() => measurement(start, { status: {} }, pod, 70), /not Ready/);
});

test('summary excludes failures, retains their count and handles missing samples', () => {
  const summary = summarize([
    { mode: 'systemd', status: 'passed', scaleToNodeReadySeconds: 30 },
    { mode: 'systemd', status: 'passed', scaleToNodeReadySeconds: 40 },
    { mode: 'systemd', status: 'failed', scaleToNodeReadySeconds: 999 },
  ]);
  assert.deepEqual(summary.systemd.scaleToNodeReadySeconds, { p50: 30, p95: 40, samples: 2 });
  assert.equal(summary.systemd.failed, 1);
  assert.equal(summary.daemonset.scaleToNodeReadySeconds.p50, null);
});

test('trial checks real placement/connectivity/host hashes and always scales back down', async () => {
  for (const failure of [null, 'hash', 'pod-delete', 'connectivity']) {
    const output = mkdtempSync(join(tmpdir(), 'basewire-bench-'));
    const azCalls = [];
    let scaled = false;
    let targetName;
    const baseline = [ready('old-0'), ready('old-1')];
    const kubectl = (args, object) => {
      if (args[0] === 'create') {
        if (object.metadata.name.startsWith('target-')) {
          targetName = object.metadata.name;
          assert.equal(object.spec.nodeName, undefined);
          assert.deepEqual(object.spec.affinity.nodeAffinity.requiredDuringSchedulingIgnoredDuringExecution
            .nodeSelectorTerms[0].matchFields, [
              { key: 'metadata.name', operator: 'NotIn', values: ['old-0'] },
              { key: 'metadata.name', operator: 'NotIn', values: ['old-1'] },
            ]);
        }
        return 'created';
      }
      if (args[0] === 'get' && args[1] === 'nodes') return { items: scaled ? [...baseline, ready('new')] : baseline };
      if (args[0] === 'get' && args[1] === 'pod') return {
        ...ready(args[2]), spec: { nodeName: args[2] === targetName ? 'new' : 'old-0' },
      };
      if (args[0] === 'get') return { items: [] };
      if (args.includes('sha256sum')) return `${failure === 'hash' ? 'b'.repeat(64) : hash}  cni\n${hash}  agent\n${hash}  launcher`;
      if (args.includes('cat')) return JSON.stringify({ startupMode: 'daemonset' });
      if (args.includes('/bin/sh')) return 'inactive';
      if (args.includes('pgrep')) return '1';
      if (args.includes('/agnhost') && failure === 'connectivity') throw new Error('TCP failed');
      if (args[0] === 'delete' && failure === 'pod-delete') throw new Error('pod delete failed');
      return 'ok';
    };
    const az = args => {
      azCalls.push(args);
      if (args.includes('scale')) scaled = args[args.indexOf('--node-count') + 1] === '3';
      return { provisioningState: 'Succeeded', count: scaled ? 3 : 2 };
    };
    try {
      const result = await trial({ mode: 'daemonset', pool: 'pool' }, 1,
        { az, kubectl, output, timeoutSeconds: 10, pollSeconds: 0, meta: metadata });
      assert.equal(result.status, failure ? 'failed' : 'passed');
      assert.ok(azCalls.some(args => args.includes('scale') && args.includes('2')));
      assert.equal(JSON.parse(readFileSync(join(output, '1-daemonset', 'result.json'))).status, result.status);
      if (failure === 'hash') assert.match(result.error, /binaries\/launcher/);
      if (failure === 'pod-delete') assert.match(result.cleanupError, /pod delete/);
    } finally {
      rmSync(output, { recursive: true });
    }
  }
});

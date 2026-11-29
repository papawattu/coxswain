// SA0 §1: @standardagents/builder is proprietary; it must never be a dependency.
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import { mkdtempSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { fileURLToPath } from 'node:url';

const script = fileURLToPath(new URL('../scripts/no-builder.mjs', import.meta.url));
const lock = fileURLToPath(new URL('../package-lock.json', import.meta.url));
const run = (file: string) => spawnSync(process.execPath, [script, file], { encoding: 'utf8' });

test('the committed lockfile has no @standardagents/builder', () => {
  const r = run(lock);
  assert.equal(r.status, 0, r.stderr);
});

test('positive control: a lockfile with @standardagents/builder (direct or nested) fails the check', () => {
  const dir = mkdtempSync(join(tmpdir(), 'sa1a-lock-'));
  for (const p of ['node_modules/@standardagents/builder', 'node_modules/x/node_modules/@standardagents/builder']) {
    const f = join(dir, 'lock.json');
    writeFileSync(f, JSON.stringify({ packages: { '': {}, [p]: { version: '0.45.13' } } }));
    const r = run(f);
    assert.equal(r.status, 1, `${p}: ${r.stdout}`);
    assert.match(r.stderr, /@standardagents\/builder is in the lockfile/);
  }
});

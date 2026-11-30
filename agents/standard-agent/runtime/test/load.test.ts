// Packaging: Entry Point Exports, PackedMeta, Package Signature; coxswain's packer.
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { mkdirSync, mkdtempSync, readFileSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { loadPackage, loadPackageModule } from '../src/load.ts';
import { pack } from '../src/pack.ts';
import { packFixture, packageModule, codes } from './helpers.ts';

test('Packaging Entry Point Exports: a packed bundle loads, every registry resolves', async () => {
  const file = await packFixture('hello');
  const { pkg, issues } = await loadPackage(file);
  assert.deepEqual(issues, []);
  assert.ok(pkg);
  assert.deepEqual([...pkg.defs.agents.keys()], ['hello_agent']);
  assert.deepEqual([...pkg.defs.prompts.keys()], ['hello_prompt']);
  assert.deepEqual([...pkg.defs.tools.keys()], ['multiply']);
  assert.deepEqual([...pkg.defs.models.keys()], ['lab_qwen']);
  assert.deepEqual([...pkg.defs.hooks.keys()], ['hookcheck']);
});

test('Packaging: the bundle is one self-contained ESM (no import left)', async () => {
  const src = readFileSync(await packFixture('hello'), 'utf8');
  assert.equal(/^\s*import\s/m.test(src), false);
  assert.equal(/\bfrom\s*["']/.test(src), false);
});

test('Packaging PackedMeta: __meta comes from package.json, packedAt is a literal stamped at pack time', async () => {
  const file = await packFixture('hello', 1234567);
  assert.match(readFileSync(file, "utf8"), /"packedAt": 1234567\b/);
  const { pkg } = await loadPackage(file);
  assert.deepEqual(pkg?.meta, {
    packageId: 'standardagent-hello',
    version: '0.0.1',
    entryAgents: ['hello_agent'],
    packedAt: 1234567,
    description: 'SA1a fixture: one model, one prompt, one function tool, one agent.',
  });
  // Two imports of the same bundle report the same packedAt (it is not evaluated at import time).
  const again = await loadPackage(file);
  assert.equal(again.pkg?.meta.packedAt, 1234567);
});

test('Packaging Package Signature: injected at load time, the package object is untouched', async () => {
  const mod = packageModule();
  const original = (await mod.agents.a!())!;
  const { pkg } = await loadPackageModule(mod, 'local');
  assert.deepEqual(pkg?.defs.agents.get('a')?.__package, { packageId: 'pkg', version: '1.0.0', source: 'local', packedAt: 1 });
  assert.equal('__package' in original, false);
});

test('Packaging: a missing required registry is reported, optional ones are not', async () => {
  const mod: Record<string, unknown> = packageModule();
  delete mod.hooks;
  const { issues } = await loadPackageModule(mod);
  assert.deepEqual(issues.map((i) => [i.code, i.path]), [['package_registry_missing', 'hooks']]);
});

test('Packaging PackedMeta: a missing or malformed __meta is reported', async () => {
  const mod: Record<string, unknown> = packageModule();
  delete mod.__meta;
  assert.deepEqual(codes((await loadPackageModule(mod)).issues), ['package_meta_invalid']);
  const bad = packageModule({ meta: { packageId: '', packedAt: 'now' } });
  assert.deepEqual((await loadPackageModule(bad)).issues.map((i) => i.path).sort(), ['__meta.packageId', '__meta.packedAt']);
});

test('Packaging: an entry agent that is not in the agents registry is reported', async () => {
  const { issues } = await loadPackageModule(packageModule({ meta: { entryAgents: ['a', 'ghost'] } }));
  assert.deepEqual(issues.map((i) => [i.code, i.path]), [['package_entry_agent_missing', '__meta.entryAgents[1]']]);
});

test('Packaging: a loader that throws or returns a non-object is reported, the rest still load', async () => {
  const mod = packageModule();
  (mod.tools as Record<string, unknown>).boom = async () => { throw new Error('kaput'); };
  (mod.tools as Record<string, unknown>).num = async () => 42;
  (mod.tools as Record<string, unknown>).notfn = { description: 'x' };
  const { pkg, issues } = await loadPackageModule(mod);
  assert.deepEqual(issues.map((i) => [i.code, i.path]), [
    ['package_loader_failed', 'tools.boom'],
    ['package_loader_invalid', 'tools.num'],
    ['package_loader_invalid', 'tools.notfn'],
  ]);
  assert.ok(pkg?.defs.tools.has('t'));
});

test('Packaging: an import failure is an issue, not a throw', async () => {
  const { issues } = await loadPackage('/nonexistent/bundle.mjs');
  assert.deepEqual(codes(issues), ['package_import_failed']);
});

test('Packaging: the packer requires the "standardagent" keyword (MUST)', async () => {
  const dir = mkdtempSync(join(tmpdir(), 'sa1a-kw-'));
  mkdirSync(join(dir, 'src'));
  writeFileSync(join(dir, 'src/index.ts'), 'export const agents = {};');
  writeFileSync(join(dir, 'package.json'), JSON.stringify({ name: 'x', version: '1.0.0', keywords: [], standardagent: { entryAgents: [] } }));
  await assert.rejects(pack({ dir, outfile: join(dir, 'out.mjs') }), /keywords must include "standardagent"/);
});

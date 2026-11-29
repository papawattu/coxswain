// Coxswain's packing step (SA0: the official packer is in the proprietary
// @standardagents/builder, so coxswain has its own).
//
// Input: a package directory with package.json and src/index.ts, a registry
// module exporting `agents`, `prompts`, `tools`, `models`, `hooks`,
// `handlers` (and optionally `effects`, `threadEndpoints`) but NOT `__meta`.
// Output: one self-contained ESM file. __meta is generated from package.json
// with `packedAt` stamped as a literal at pack time (SA0: a Date.now() in the
// source runs at import time, which is wrong).
import { readFileSync } from 'node:fs';
import { join } from 'node:path';
import { build } from 'esbuild';
import type { PackedMeta } from '@standardagents/spec';

export interface PackOptions {
  dir: string;
  outfile: string;
  /** ms since the epoch; defaults to now. Tests pass a fixed value. */
  packedAt?: number;
}

export function metaFromPackageJson(dir: string, packedAt: number): PackedMeta {
  const pj = JSON.parse(readFileSync(join(dir, 'package.json'), 'utf8'));
  if (typeof pj.name !== 'string' || !pj.name) throw new Error(`${dir}/package.json: name is required (it is the packageId)`);
  if (typeof pj.version !== 'string' || !pj.version) throw new Error(`${dir}/package.json: version is required`);
  // Packaging: "The keywords array MUST include "standardagent" for discovery."
  if (!Array.isArray(pj.keywords) || !pj.keywords.includes('standardagent')) throw new Error(`${dir}/package.json: keywords must include "standardagent"`);
  const sa = pj.standardagent;
  if (!sa || !Array.isArray(sa.entryAgents)) throw new Error(`${dir}/package.json: the standardagent field with entryAgents is required`);
  return {
    packageId: pj.name,
    version: pj.version,
    entryAgents: sa.entryAgents,
    packedAt,
    ...(typeof pj.description === 'string' ? { description: pj.description } : {}),
  };
}

export async function pack({ dir, outfile, packedAt = Date.now() }: PackOptions): Promise<PackedMeta> {
  const meta = metaFromPackageJson(dir, packedAt);
  await build({
    stdin: {
      contents: `export * from './src/index.ts';\nexport const __meta = ${JSON.stringify(meta)};\n`,
      resolveDir: dir,
      sourcefile: 'standardagent-entry.ts',
      loader: 'ts',
    },
    bundle: true,
    platform: 'node',
    format: 'esm',
    target: 'node24',
    outfile,
    logLevel: 'silent',
  });
  return meta;
}

// CLI: node src/pack.ts <package dir> <outfile>
if (import.meta.main) {
  const [dir, outfile] = process.argv.slice(2);
  if (!dir || !outfile) {
    console.error('usage: node src/pack.ts <package dir> <outfile>');
    process.exit(2);
  }
  const meta = await pack({ dir, outfile });
  console.log(JSON.stringify(meta));
}

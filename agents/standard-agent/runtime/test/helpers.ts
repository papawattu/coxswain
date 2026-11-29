import { mkdtempSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { fileURLToPath } from 'node:url';
import { pack } from '../src/pack.ts';
import { loadPackageModule, Registry } from '../src/load.ts';
import { validatePackage } from '../src/validate.ts';
import { openaiChat } from '../src/openai-chat.ts';

export const FIXTURES = fileURLToPath(new URL('./fixtures/', import.meta.url));
export const TESTDATA = fileURLToPath(new URL('./testdata/', import.meta.url));

/** Pack test/fixtures/<name> to a fresh temp dir; returns the bundle path. */
export async function packFixture(name: string, packedAt = 1700000000000): Promise<string> {
  const outfile = join(mkdtempSync(join(tmpdir(), 'sa1a-')), `${name}.mjs`);
  await pack({ dir: join(FIXTURES, name), outfile, packedAt });
  return outfile;
}

type Defs = Record<string, Record<string, unknown> | undefined>;
const loaders = (defs: Defs) => Object.fromEntries(Object.entries(defs).filter(([, v]) => v !== undefined).map(([k, v]) => [k, async () => v]));

/**
 * A valid in-memory package (plain objects, not define*, so a spec can make
 * any one field invalid). Each registry is merged with `over`; a value of
 * undefined deletes that entry.
 */
export function packageModule(over: { agents?: Defs; prompts?: Defs; tools?: Defs; models?: Defs; handlers?: Defs; hooks?: Defs; meta?: Record<string, unknown> } = {}) {
  return {
    agents: loaders({ a: { name: 'a', sideA: { prompt: 'p' }, sideB: { human: true } }, ...over.agents }),
    prompts: loaders({ p: { name: 'p', toolDescription: 'p', model: 'm', prompt: 'p', tools: ['t'] }, ...over.prompts }),
    tools: loaders({ t: { description: 't', args: null, execute: async () => ({ status: 'success' }) }, ...over.tools }),
    models: loaders({ m: { name: 'm', provider: openaiChat, model: 'x' }, ...over.models }),
    hooks: loaders({ ...over.hooks }),
    handlers: loaders({ ...over.handlers }),
    __meta: { packageId: 'pkg', version: '1.0.0', entryAgents: ['a'], packedAt: 1, ...over.meta },
  };
}

/** Load + validate an in-memory package; returns every issue (load and validation). */
export async function issuesOf(mod: unknown) {
  const { pkg, issues } = await loadPackageModule(mod);
  if (!pkg) return issues;
  return [...issues, ...validatePackage(pkg, new Registry([pkg]))];
}

export const codes = (issues: { code: string }[]) => issues.map((i) => i.code).sort();

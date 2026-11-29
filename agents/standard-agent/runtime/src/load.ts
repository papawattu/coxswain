// Package loading and discovery (Packaging: Entry Point Exports, Namespace
// Isolation, Qualified Names, Package Signature).
//
// A packed package is an ESM module exporting named registries of lazy
// loaders plus `__meta`. loadPackage imports it, resolves every loader once,
// and injects the package signature into each definition (signatures are
// "injected at load time, not embedded in source"). Problems are returned as
// issues, never thrown, so one pass reports all of them (Agents §8 SHOULD).
import { pathToFileURL } from 'node:url';
import { isVisibleInNamespace, parseQualifiedName } from '@standardagents/spec';
import type { NamespaceContext, PackageSignature, PackedExports, PackedMeta } from '@standardagents/spec';
import type { Issue } from './issues.ts';

/** The registries a packed package exports. effects and threadEndpoints are optional (PackedExports). */
export const REQUIRED_REGISTRIES = ['agents', 'prompts', 'tools', 'models', 'hooks', 'handlers'] as const;
export const OPTIONAL_REGISTRIES = ['effects', 'threadEndpoints'] as const;
export type RegistryKind = (typeof REQUIRED_REGISTRIES)[number] | (typeof OPTIONAL_REGISTRIES)[number];

/** A resolved definition: the loader's value plus the injected signature. */
export type Loaded = Record<string, unknown> & { __package: PackageSignature };

export interface LoadedPackage {
  meta: PackedMeta;
  signature: PackageSignature;
  defs: Record<RegistryKind, Map<string, Loaded>>;
}

export interface LoadResult {
  pkg?: LoadedPackage;
  issues: Issue[];
}

function isRecord(v: unknown): v is Record<string, unknown> {
  return typeof v === 'object' && v !== null && !Array.isArray(v);
}

function metaIssues(meta: unknown): Issue[] {
  const out: Issue[] = [];
  const bad = (path: string, message: string) => out.push({ code: 'package_meta_invalid', severity: 'error', path, message });
  if (!isRecord(meta)) {
    bad('__meta', 'the package must export __meta (PackedMeta)');
    return out;
  }
  if (typeof meta.packageId !== 'string' || !meta.packageId) bad('__meta.packageId', 'packageId must be a non-empty string');
  if (typeof meta.version !== 'string' || !meta.version) bad('__meta.version', 'version must be a non-empty string');
  if (!Array.isArray(meta.entryAgents) || meta.entryAgents.some((a) => typeof a !== 'string')) bad('__meta.entryAgents', 'entryAgents must be an array of agent names');
  if (typeof meta.packedAt !== 'number' || !Number.isFinite(meta.packedAt)) bad('__meta.packedAt', 'packedAt must be a number (ms since the epoch)');
  return out;
}

/** Resolve every loader of an imported package module. */
export async function loadPackageModule(mod: unknown, source: PackageSignature['source'] = 'local'): Promise<LoadResult> {
  const issues: Issue[] = [];
  if (!isRecord(mod)) return { issues: [{ code: 'package_module_invalid', severity: 'error', path: '', message: 'the package module is not an object' }] };
  issues.push(...metaIssues(mod.__meta));
  if (issues.length) return { issues };
  const meta = mod.__meta as PackedMeta;
  const signature: PackageSignature = { packageId: meta.packageId, version: meta.version, source, packedAt: meta.packedAt };

  const defs = {} as LoadedPackage['defs'];
  for (const kind of [...REQUIRED_REGISTRIES, ...OPTIONAL_REGISTRIES]) {
    defs[kind] = new Map();
    const reg = mod[kind];
    if (reg === undefined) {
      if ((REQUIRED_REGISTRIES as readonly string[]).includes(kind)) {
        issues.push({ code: 'package_registry_missing', severity: 'error', path: kind, message: `the package must export a '${kind}' registry (PackedExports)` });
      }
      continue;
    }
    if (!isRecord(reg)) {
      issues.push({ code: 'package_registry_invalid', severity: 'error', path: kind, message: `'${kind}' must be an object of loaders` });
      continue;
    }
    for (const [name, loader] of Object.entries(reg)) {
      const path = `${kind}.${name}`;
      if (typeof loader !== 'function') {
        issues.push({ code: 'package_loader_invalid', severity: 'error', path, message: 'each registry entry must be a () => Promise<Definition> loader' });
        continue;
      }
      let def: unknown;
      try {
        def = await loader();
      } catch (e) {
        issues.push({ code: 'package_loader_failed', severity: 'error', path, message: `the loader threw: ${e instanceof Error ? e.message : String(e)}` });
        continue;
      }
      // A thread endpoint may be a function (a Controller); every other definition is an object.
      if (!isRecord(def) && !(kind === 'threadEndpoints' && typeof def === 'function')) {
        issues.push({ code: 'package_loader_invalid', severity: 'error', path, message: 'the loader did not resolve to a definition object' });
        continue;
      }
      // Copy, so the injected signature never mutates the package's own object.
      const loaded = (typeof def === 'function' ? Object.assign(def, { __package: signature }) : { ...def, __package: signature }) as Loaded;
      defs[kind].set(name, loaded);
    }
  }
  for (const [i, a] of meta.entryAgents.entries()) {
    if (!defs.agents.has(a)) {
      issues.push({ code: 'package_entry_agent_missing', severity: 'error', path: `__meta.entryAgents[${i}]`, message: `entry agent '${a}' is not in the agents registry` });
    }
  }
  return { pkg: { meta, signature, defs }, issues };
}

/** Import a bundled package (one ESM file) and load it. */
export async function loadPackage(file: string, source: PackageSignature['source'] = 'local'): Promise<LoadResult> {
  let mod: PackedExports;
  try {
    mod = await import(pathToFileURL(file).href);
  } catch (e) {
    return { issues: [{ code: 'package_import_failed', severity: 'error', path: file, message: e instanceof Error ? e.message : String(e) }] };
  }
  return loadPackageModule(mod, source);
}

/**
 * The set of loaded packages, resolving names under the Visibility Rules.
 * Coxswain has no unpacked (host) definitions: every definition is packed
 * (D152 (a): the package is baked into its harness image).
 */
export class Registry {
  readonly packages = new Map<string, LoadedPackage>();

  constructor(pkgs: LoadedPackage[]) {
    for (const p of pkgs) this.packages.set(p.meta.packageId, p);
  }

  /**
   * Resolve `name` (local or qualified) of `kind` as seen from `ns`.
   * Local names resolve only inside a package's own namespace. A qualified
   * name resolves when the Visibility Rules allow it: own package, or
   * another package's entry agent.
   */
  resolve(kind: RegistryKind, name: string, ns: NamespaceContext): Loaded | undefined {
    const [pkgId, short] = parseQualifiedName(name);
    const owner = pkgId ?? (ns.type === 'packed' ? ns.packageId : null);
    if (owner === null) return undefined; // global code, unqualified: only unpacked definitions, and there are none
    const pkg = this.packages.get(owner);
    const def = pkg?.defs[kind].get(short);
    if (!pkg || !def) return undefined;
    const isEntry = kind === 'agents' && pkg.meta.entryAgents.includes(short);
    return isVisibleInNamespace(def, ns, isEntry) ? def : undefined;
  }
}

// Hook resolution and execution (SA3): Hooks §1.3, §2.4, §3, §4, §5;
// Runtime §4 (the request-context order); Messages §3 (injectMessage).
//
// A hook decorates a turn owned by something else: its failure is non-fatal
// to the decorated turn (Hooks preamble; §3.1, §4.2, §4.4, §5.1, §5.5). The
// exceptions are the gates the spec makes a hook's failure fatal on
// (Messages §3.1: a before_create_message that throws rejects injectMessage;
// Threads: a before_update_message that throws rejects updateMessage) and
// composition itself: a declared hook that cannot be resolved fails closed
// (Hooks §1.3; Agents §6), never silently skipped.
//
// What this slice fires: every thread-scoped position the prompt-backed flow
// owns (Hooks §1.1 minus after_subagent_created, a parent/child position
// SA5 owns). User-scoped hooks take a UserState and need the user surface
// (SA6/SA7); they are rejected at validation.
import type {
  HookExecutionContext,
  HookExecutionSource,
  NamespaceContext,
  ThreadHookName,
} from '@standardagents/spec';
import type { Loaded, LoadedPackage, Registry } from './load.ts';

/**
 * The thread-scoped hook names of Hooks §1.1. NOT in trigger order: the tool
 * positions fire in the order Hooks §5 describes (tool_call_started first,
 * then the success/failure transform, then before_store_tool_result, then
 * tool_call_done).
 */
export const THREAD_HOOK_NAMES: readonly ThreadHookName[] = [
  'after_thread_created',
  'after_subagent_created',
  'after_system_message',
  'filter_messages',
  'prefilter_llm_history',
  'before_create_message',
  'after_create_message',
  'before_update_message',
  'after_update_message',
  'before_store_tool_result',
  'tool_call_started',
  'after_tool_call_success',
  'after_tool_call_failure',
  'tool_call_done',
];

/** User-scoped names (ThreadHookName excludes exactly these three). */
export const USER_HOOK_NAMES: readonly string[] = ['user_client_attached', 'user_client_detached', 'user_value_changed'];

/**
 * A hook the active prompt or agent declared but the runtime cannot run.
 * Thrown at resolution; the flow settles failed/fatal_error with this
 * message (fail-closed: Hooks §1.3, Agents §6).
 */
export class HookCompositionError extends Error {
  constructor(id: string, why: string) {
    super(`hook '${id}' ${why}`);
    this.name = 'HookCompositionError';
  }
}

/** One resolved hook: its registry key (the reference) and its definition. */
export interface ResolvedHook {
  id: string;
  def: Loaded;
}

export interface HookSet {
  hooks: ResolvedHook[];
  source: HookExecutionSource;
}

/**
 * Resolve the base hook set for one active prompt (Hooks §1.3): a non-empty
 * prompt `hooks` array is the base set; otherwise the agent's `hooks` array
 * is the fallback. Fails closed: a declared id that does not resolve, or
 * resolves to something unusable, throws (the runtime never silently runs a
 * partially installed composition).
 */
export function resolveHookSet(
  pkg: LoadedPackage,
  registry: Registry,
  ns: NamespaceContext,
  prompt: Loaded | undefined,
  agent: Loaded,
  opts: { atRest?: boolean } = {},
): HookSet {
  const promptIds = !opts.atRest && Array.isArray(prompt?.hooks) ? (prompt.hooks as unknown[]) : [];
  const ids: unknown[] = promptIds.length ? promptIds : (Array.isArray(agent.hooks) ? agent.hooks as unknown[] : []);
  const source: HookExecutionSource = promptIds.length
    ? { kind: 'prompt', promptName: prompt!.name as string }
    : { kind: 'agent', agentName: agent.name as string };
  const hooks: ResolvedHook[] = [];
  for (const id of ids) {
    if (typeof id !== 'string' || !id) throw new HookCompositionError(String(id), 'has a non-string id; it fails composition closed');
    const def = registry.resolve('hooks', id, ns);
    if (!def) throw new HookCompositionError(id, 'is declared but is not defined in a visible package; it fails composition closed');
    if (typeof def.execute !== 'function') throw new HookCompositionError(id, 'has no execute function; it fails composition closed');
    if (typeof def.hook !== 'string' || !THREAD_HOOK_NAMES.includes(def.hook as ThreadHookName)) {
      throw new HookCompositionError(id, `declares hook '${String(def.hook)}', which is not a thread-scoped hook name; it fails composition closed`);
    }
    hooks.push({ id, def });
  }
  return { hooks, source };
}

type HookExecute = (state: unknown, ...args: unknown[]) => Promise<unknown>;
const isRecord = (v: unknown): v is Record<string, unknown> => typeof v === 'object' && v !== null && !Array.isArray(v);

/**
 * Run the hooks of one resolved set at their positions.
 *
 * - `transform`: each hook sees the previous hook's result and may return a
 *   replacement (Hooks §3.1, §4.1, §4.3, §5.2, §5.3, §5.4). A hook that
 *   throws, or returns a value the position cannot use, is logged and the
 *   last good value is kept — the failure is non-fatal to the decorated turn.
 *   `null`/`undefined` means "leave unchanged" (§3.1; §5.3/§5.4).
 * - `gate`: the transform mode where a hook that throws is fatal to the
 *   OPERATION (not the turn): Messages §3.1 and Threads (updateMessage) —
 *   the operation rejects and nothing is persisted or applied.
 * - `observe`: every hook runs; a failure is logged and never propagates
 *   (§4.2, §4.4, §5.1, §5.5).
 */
export class HookRunner {
  private readonly set: HookSet;
  private readonly log: (ev: Record<string, unknown>) => void;
  private readonly byName = new Map<string, ResolvedHook[]>();

  constructor(set: HookSet, log: (ev: Record<string, unknown>) => void) {
    this.set = set;
    this.log = log;
    for (const h of set.hooks) {
      const name = h.def.hook as string;
      const list = this.byName.get(name) ?? [];
      list.push(h);
      this.byName.set(name, list);
    }
  }

  /** Hooks §2.4: deterministic runtime provenance for this set. */
  private ctx(): HookExecutionContext {
    return { source: this.set.source };
  }

  /** Hooks §1.3 step order: declaration order inside the base set. */
  private at(name: string): ResolvedHook[] {
    return this.byName.get(name) ?? [];
  }

  /**
   * `prefix` carries the position's leading arguments (the tool hooks take
   * (state, toolCall, result): Hooks §5.1-§5.5).
   */
  async transform<T>(name: string, state: unknown, value: T, usable: (v: unknown) => boolean, prefix: unknown[] = []): Promise<T> {
    let v = value;
    for (const h of this.at(name)) {
      try {
        const out = await (h.def.execute as unknown as HookExecute)(state, ...prefix, v, this.ctx());
        if (out === null || out === undefined) continue;
        if (!usable(out)) throw new Error(`returned a value that cannot replace the ${name} value`);
        v = out as T;
      } catch (e) {
        this.fail(h, name, e);
      }
    }
    return v;
  }

  /** The gate mode: the first hook that throws rejects; the value is unchanged. */
  async gate<T>(name: string, state: unknown, value: T, usable: (v: unknown) => boolean, prefix: unknown[] = []): Promise<T> {
    let v = value;
    for (const h of this.at(name)) {
      let out: unknown;
      try {
        out = await (h.def.execute as unknown as HookExecute)(state, ...prefix, v, this.ctx());
      } catch (e) {
        this.fail(h, name, e);
        throw e;
      }
      if (out === null || out === undefined) continue;
      if (!usable(out)) {
        this.fail(h, name, new Error(`returned a value that cannot replace the ${name} value`));
        throw new Error(`hook '${h.id}' returned a value that cannot replace the ${name} value`);
      }
      v = out as T;
    }
    return v;
  }

  async observe(name: string, state: unknown, args: unknown[]): Promise<void> {
    for (const h of this.at(name)) {
      try {
        await (h.def.execute as unknown as HookExecute)(state, ...args, this.ctx());
      } catch (e) {
        this.fail(h, name, e);
      }
    }
  }

  /** A hook failure is visible in the runner's stdout (activity audit), never silent. */
  private fail(h: ResolvedHook, name: string, e: unknown): void {
    this.log({ ev: 'hook_error', hook: h.id, position: name, error: (e instanceof Error ? e.message : String(e)).slice(0, 500) });
  }
}

/** Use-ability predicates for the transform positions (the spec's return types). */
export const hooks = {
  providerMessages: (v: unknown): boolean => Array.isArray(v),
  message: (v: unknown): boolean => isRecord(v),
  updates: (v: unknown): boolean => isRecord(v),
  toolResult: (v: unknown): boolean => isRecord(v) && (v.status === 'success' || v.status === 'error'),
};

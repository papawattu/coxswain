// The prompt-backed step cycle (Runtime §3) for one thread, one flow at a time
// (§11), with tools (§5), the durable queue (§9), persistence before advancing
// (§1, §16), run status (Execution State §4) and stop conditions (Agents §4,
// Runtime §6). SA3 wires the hook positions through the HookRunner: every
// thread-scoped position the prompt-backed flow owns fires in the spec's
// order (Hooks §1.1, §3, §4, §5; Runtime §4 for the request-context order).
//
// Not here (named seams): after_subagent_created (SA5), runCode and
// getValue/setValue (SA4), prompt tools, agent handoffs and subagents (SA5),
// handler-backed sides, effects and decide() (SA6). A model call to a prompt
// or agent tool returns an error tool result naming the slice; a handler side
// fails the run with reason fatal_error naming SA6.
import { randomUUID } from 'node:crypto';
import { parseQualifiedName } from '@standardagents/spec';
import type {
  ExecutionState,
  HookToolCall,
  InjectMessageInput,
  Message,
  MessageUpdates,
  NamespaceContext,
  ProviderTool,
  QueueMessageInput,
  ThreadStatus,
  ToolResult,
} from '@standardagents/spec';
import type { Loaded, LoadedPackage, Registry } from './load.ts';
import { createProvider, requestModelId, type ModelEnv } from './model.ts';
import { renderSystemPrompt, snapshot, toProviderMessages, type PromptLike } from './context.ts';
import { HookRunner, hooks as hookPred, resolveHookSet } from './hooks.ts';
import { ThreadStore, type QueueItem, type ThreadRecord } from './store.ts';
import { toProviderTool } from './tools.ts';

export const DEFAULT_MAX_TOTAL_STEPS = 100;

export interface RunOptions {
  registry: Registry;
  pkg: LoadedPackage;
  /** Entry agent to run; default: the package's first entry agent. */
  agent?: string;
  threadDir: string;
  /** Queued as a side-B (role user) message before the flow starts. */
  input?: string;
  env: ModelEnv;
  signal?: AbortSignal;
  /** Runtime hard cap on model steps in one flow (Runtime §6 "runtime hard caps"). */
  maxTotalSteps?: number;
  log?: (ev: Record<string, unknown>) => void;
}

export interface RunResult {
  status: ThreadStatus;
  /** The run's answer: the stop tool's property or result, the session message, or the last response text. */
  answer: string | null;
  /** True when no flow ran (nothing queued). */
  idleNoWork?: boolean;
}

/** Thrown out of a flow to settle it with a specific state and reason. */
class Settle {
  readonly state: 'idle' | 'failed';
  readonly reason: string;
  readonly answer: string | null;
  readonly detail?: string;
  constructor(state: 'idle' | 'failed', reason: string, answer: string | null = null, detail?: string) {
    this.state = state;
    this.reason = reason;
    this.answer = answer;
    this.detail = detail;
  }
}

let lastMicros = 0;
const micros = () => (lastMicros = Math.max(Date.now() * 1000, lastMicros + 1));

const sideKey = (s: 'a' | 'b') => (s === 'a' ? 'sideA' : 'sideB');
const other = (s: 'a' | 'b'): 'a' | 'b' => (s === 'a' ? 'b' : 'a');
/** Messages §4: role 'user' is the side B perspective, 'assistant' the side A perspective. */
const roleOf = (s: 'a' | 'b') => (s === 'a' ? 'assistant' : 'user');
const isRecord = (v: unknown): v is Record<string, unknown> => typeof v === 'object' && v !== null && !Array.isArray(v);
const errResult = (error: string, error_code: string): ToolResult => ({ status: 'error', error, error_code });

export async function runThread(o: RunOptions): Promise<RunResult> {
  const log = o.log ?? (() => {});
  const ns: NamespaceContext = { type: 'packed', packageId: o.pkg.meta.packageId };
  const agentName = o.agent ?? o.pkg.meta.entryAgents[0];
  const agent = o.registry.resolve('agents', agentName, ns);
  if (!agent) throw new Error(`agent '${agentName}' is not defined in ${o.pkg.meta.packageId}`);
  const store = new ThreadStore(o.threadDir);
  const flowId = randomUUID();

  // Runtime §11: one flow per thread. A stale lock (its executor is gone) is recovered first.
  if (store.acquire(flowId) === 'stale') {
    const t = store.readThread();
    if (t?.status.state === 'running') {
      settleRecord(store, t, 'failed', 'execution_lost');
      log({ ev: 'execution_lost', threadId: t.threadId, via: 'stale lock' });
    }
    store.release();
    if (store.acquire(flowId) !== 'acquired') throw new Error('could not take the thread lock after recovering a stale one');
  }

  try {
    let thread = store.readThread();
    // Execution State §4.3: a thread left running by a gone executor settles to failed/execution_lost.
    if (thread?.status.state === 'running') {
      settleRecord(store, thread, 'failed', 'execution_lost');
      log({ ev: 'execution_lost', threadId: thread.threadId });
    }
    const fresh = thread === null; // readThread returns null (not undefined) for a new thread dir
    thread ??= {
      threadId: randomUUID(),
      agentId: agentName,
      createdAt: micros(),
      status: { state: 'idle', since: 0, reason: null },
      counters: { stepCount: 0, sideAStepCount: 0, sideBStepCount: 0, sessionTurns: 0 },
      nextSide: 'a',
    };
    store.writeThread(thread);
    const t: ThreadRecord = thread;

    const queue = store.readQueue();
    if (o.input !== undefined) {
      queue.push({ kind: 'message', message: newMessage({ role: 'user', content: o.input }, 'b', 'pending') });
      store.writeQueue(queue);
    }
    if (!queue.length) return { status: t.status, answer: null, idleNoWork: true };

    setStatus(store, t, 'running', null);
    const flow = new Flow(o, store, t, agent, ns, flowId, log, fresh);
    let result: Settle;
    try {
      result = await flow.run();
    } catch (e) {
      result = e instanceof Settle ? e : new Settle('failed', 'fatal_error', null, e instanceof Error ? e.message : String(e));
    }
    if (o.signal?.aborted && result.reason !== 'session_fail') result = new Settle('idle', 'aborted', result.answer, 'SIGTERM / abort');
    setStatus(store, t, result.state, result.reason);
    log({ ev: 'settled', state: result.state, reason: result.reason, ...(result.detail ? { detail: result.detail } : {}) });
    return { status: t.status, answer: result.answer };
  } finally {
    store.release();
  }
}

/** Execution State §4.3: `since` changes only when state or reason changes; persisted with the thread. */
export function setStatus(store: ThreadStore, t: ThreadRecord, state: ThreadStatus['state'], reason: string | null): void {
  if (t.status.state === state && (t.status.reason ?? null) === reason) return;
  t.status = { state, since: micros(), reason };
  store.writeThread(t);
}
function settleRecord(store: ThreadStore, t: ThreadRecord, state: 'idle' | 'failed', reason: string): void {
  setStatus(store, t, state, reason);
}

function newMessage(input: QueueMessageInput | { role: Message['role']; content: string | null }, side: 'a' | 'b', status: Message['status'] = 'completed'): Message {
  const i = input as QueueMessageInput;
  return {
    id: randomUUID(),
    role: input.role,
    content: input.content,
    created_at: micros(),
    depth: 0,
    silent: i.silent ?? false,
    status,
    metadata: { ...(i.metadata ?? {}), side },
  };
}

class Flow {
  private messages: Message[];
  private queue: QueueItem[];
  private stopped = false;
  private forced: 'a' | 'b' | undefined;
  private readonly provider = new Map<string, ReturnType<typeof createProvider>>();
  private readonly o: RunOptions;
  private readonly store: ThreadStore;
  private readonly t: ThreadRecord;
  private readonly agent: Loaded;
  private readonly ns: NamespaceContext;
  private readonly flowId: string;
  private readonly log: (ev: Record<string, unknown>) => void;
  private readonly fresh: boolean;
  private readonly hookRunners = new Map<string, HookRunner>();
  constructor(o: RunOptions, store: ThreadStore, t: ThreadRecord, agent: Loaded, ns: NamespaceContext, flowId: string, log: (ev: Record<string, unknown>) => void, fresh: boolean) {
    this.o = o;
    this.store = store;
    this.t = t;
    this.agent = agent;
    this.ns = ns;
    this.flowId = flowId;
    this.log = log;
    this.fresh = fresh;
    this.messages = store.readMessages();
    this.queue = store.readQueue();
  }

  private resolve(kind: 'prompts' | 'tools' | 'models' | 'agents', name: string) {
    return this.o.registry.resolve(kind, name, this.ns);
  }

  /** The side's prompt, when the side is prompt-backed (human/handler sides have none). */
  private promptOf(side: 'a' | 'b'): Loaded | undefined {
    const cfg = this.agent[sideKey(side)] as Record<string, unknown>;
    if (cfg.human === true || typeof cfg.handler === 'string' || typeof cfg.prompt !== 'string') return undefined;
    return this.resolve('prompts', cfg.prompt);
  }

  /**
   * The HookRunner for a side's active prompt (Hooks §1.3): the prompt's
   * hooks when it declares a non-empty set, else the agent's fallback. A
   * declared hook that cannot resolve throws HookCompositionError and the
   * flow settles failed/fatal_error — fail closed, never silently skipped.
   */
  private runnerFor(side: 'a' | 'b', prompt?: Loaded): HookRunner {
    const p = prompt ?? this.promptOf(side);
    const key = `hooks:${String(p?.name ?? '')}`;
    let r = this.hookRunners.get(key);
    if (!r) {
      r = new HookRunner(resolveHookSet(this.o.pkg, this.o.registry, this.ns, p, this.agent), this.log);
      this.hookRunners.set(key, r);
    }
    return r;
  }

  /** Hooks §5.1 / Tools §7: the progress value when the tool declares a progressArgument. */
  private progressOf(name: string, args: Record<string, unknown>): string | undefined {
    const tool = this.resolve('tools', name);
    const p = tool?.progressArgument;
    if (typeof p !== 'string' || !p) return undefined;
    const v = args[p];
    return typeof v === 'string' ? v : undefined;
  }

  /**
   * Persist one message BEFORE the flow advances (Runtime §1, §16; Tools §9).
   * before/after_create_message run for every insert (Hooks §4.1/§4.2). A
   * before_create_message that throws on a core-path insert is non-fatal to
   * the turn (Hooks preamble): the last good message is stored and the error
   * is logged. The gate mode applies to the injectMessage() operation
   * (Messages §3.1), where a throw rejects and nothing is persisted.
   */
  private async persist(m: Message, side: 'a' | 'b', prompt: Loaded): Promise<Message> {
    const runner = this.runnerFor(side, prompt);
    const state = this.hookState(side);
    const created = await runner.transform('before_create_message', state, m, hookPred.message);
    // The stored message must not alias the transform result: a
    // before_create_message hook that keeps its returned object may mutate
    // it later, and the mutation must not reach the stored history (F1).
    const stored = structuredClone(created);
    this.messages.push(stored);
    this.store.writeMessages(this.messages);
    // A copy: the observer's payload must not reach into the stored message
    // (spec: the after_create_message payload "cannot mutate messages").
    await runner.observe('after_create_message', state, [structuredClone(stored)]);
    return structuredClone(stored);
  }

  async run(): Promise<Settle> {
    // Hooks §1.1: after thread creation, before the first message processing
    // or LLM request. At rest there is no active prompt, so the agent-level
    // hooks resolve (Hooks §1.3). A composition failure settles the run
    // failed/fatal_error (fail closed).
    if (this.fresh) {
      const set = resolveHookSet(this.o.pkg, this.o.registry, this.ns, undefined, this.agent, { atRest: true });
      await new HookRunner(set, this.log).observe('after_thread_created', this.hookState('a'), []);
    }
    // The first queued message's perspective picks the side that acts on it (Messages §4).
    const first = this.queue.find((q) => q.kind === 'message');
    if (first && first.kind === 'message') this.t.nextSide = first.message.role === 'user' ? 'a' : 'b';
    let lastTurnStop: Settle | undefined;
    for (;;) {
      const side = this.t.nextSide;
      const cfg = this.agent[sideKey(side)] as Record<string, unknown>;
      if (cfg.human === true) return lastTurnStop ?? new Settle('idle', 'awaiting_human');
      if (typeof cfg.handler === 'string') throw new Settle('failed', 'fatal_error', null, `side ${side} is handler-backed; handler sides are SA6`);
      const turnEnd = await this.sideTurn(side, cfg);
      if (turnEnd.reason !== 'stop_on_response' && turnEnd.reason !== 'stop_tool') return turnEnd;
      // The side turn ended; the session goes on unless a cap says otherwise (Agents §4 item 4).
      this.t.counters.sessionTurns++;
      this.t.nextSide = this.forced ?? other(side);
      this.forced = undefined;
      this.store.writeThread(this.t);
      const maxTurns = this.agent.maxSessionTurns as number | undefined;
      if (maxTurns !== undefined && this.t.counters.sessionTurns >= maxTurns) return new Settle('idle', 'max_session_turns', turnEnd.answer);
      lastTurnStop = turnEnd;
    }
  }

  /** One side's turn: steps until a stop condition. */
  private async sideTurn(side: 'a' | 'b', cfg: Record<string, unknown>): Promise<Settle> {
    const prompt = this.resolve('prompts', cfg.prompt as string);
    if (!prompt) throw new Settle('failed', 'fatal_error', null, `prompt '${String(cfg.prompt)}' is not defined`);
    const model = this.resolve('models', prompt.model as string);
    if (!model) throw new Settle('failed', 'fatal_error', null, `model '${String(prompt.model)}' is not defined`);
    const offered = this.offeredTools(prompt);
    const providerTools: ProviderTool[] = [...offered].flatMap((n) => {
      const tool = this.resolve('tools', n);
      return tool ? [toProviderTool(parseQualifiedName(n)[1], tool as never)] : [];
    });
    const maxSteps = cfg.maxSteps as number | undefined;
    const maxTotal = this.o.maxTotalSteps ?? DEFAULT_MAX_TOTAL_STEPS;
    let turnSteps = 0;

    for (;;) {
      // 1. Drain queued messages and tools for this step (§9: FIFO, durable).
      await this.drain(side, prompt);
      if (this.stopped) return new Settle('idle', 'aborted');
      // Safety limits before a new model call (Agents §4 item 4; Runtime §6 hard cap).
      if (maxSteps !== undefined && turnSteps >= maxSteps) return new Settle('idle', 'max_side_steps', this.lastText(side));
      if (this.t.counters.stepCount >= maxTotal) return new Settle('idle', 'max_total_steps', this.lastText(side));

      // 2. Assemble context (§4), in the spec's hook order (Runtime §4):
      // after_system_message (step 2), the stable snapshot (step 3),
      // filter_messages exactly once (step 4), the provider-message transform
      // (step 5), prefilter_llm_history (step 6), then dispatch (step 7).
      const runner = this.runnerFor(side, prompt);
      const hstate = this.hookState(side);
      const env = async (p: string) => this.envValue(side, p);
      const loadPrompt = (n: string) => this.resolve('prompts', n) as unknown as PromptLike | undefined;
      // Hooks §3.1: a returned string replaces the rendered system message; null/undefined keeps it.
      const system = await runner.transform('after_system_message', hstate, await renderSystemPrompt(prompt as unknown as PromptLike, loadPrompt, env), (v) => typeof v === 'string');
      // Hooks §3.2: exactly once on the snapshot (which includes silent messages); the returned
      // array becomes the persisted-history input for the provider transform; the result stays
      // confined to this request.
      const snap = await runner.transform('filter_messages', hstate, snapshot(this.messages), (v) => Array.isArray(v));
      // Hooks §3.3: after the provider-message transform, before dispatch; confined to the request.
      const history = await runner.transform('prefilter_llm_history', hstate, toProviderMessages(snap, { side }), hookPred.providerMessages);

      // 3. Call the selected model (§4.7 dispatch).
      let provider = this.provider.get(model.name as string);
      if (!provider) this.provider.set(model.name as string, (provider = createProvider(model as never, this.o.env)));
      let res;
      try {
        res = await provider.generate({
          model: requestModelId(model as never, this.o.env),
          messages: [{ role: 'system', content: system }, ...history],
          ...(providerTools.length ? { tools: providerTools } : {}),
          ...(prompt.toolChoice ? { toolChoice: prompt.toolChoice as 'auto' } : {}),
          ...(prompt.parallelToolCalls !== undefined ? { parallelToolCalls: prompt.parallelToolCalls as boolean } : {}),
          ...(prompt.providerOptions || model.providerOptions ? { providerOptions: { ...(model.providerOptions as object), ...(prompt.providerOptions as object) } } : {}),
          signal: this.o.signal,
        });
      } catch (e) {
        if (this.o.signal?.aborted) return new Settle('idle', 'aborted');
        return new Settle('failed', 'step_error', null, e instanceof Error ? e.message : String(e));
      }
      turnSteps++;
      this.t.counters.stepCount++;
      this.t.counters[side === 'a' ? 'sideAStepCount' : 'sideBStepCount']++;

      // 4. Persist the response.
      const calls = res.toolCalls ?? [];
      await this.persist({
        ...newMessage({ role: roleOf(side), content: res.content }, side),
        prompt: prompt.name as string,
        reasoning_content: res.reasoning ?? null,
        tool_calls: calls.length ? JSON.stringify(calls.map((c) => ({ id: c.id, type: 'function', function: { name: c.name, arguments: JSON.stringify(c.arguments) } }))) : null,
      } as Message, side, prompt);
      this.store.writeThread(this.t);
      this.log({ ev: 'step', side, step: this.t.counters.stepCount, toolCalls: calls.map((c) => c.name), finishReason: res.finishReason, usage: res.usage });

      // 5./6. Execute tool calls sequentially in returned order (§5.1); persist each result before the next (§5.2).
      // The tool-execution hooks fire in trigger order (Hooks §5): started, then
      // the success/failure transform, then before_store_tool_result, then the
      // persist, then done. Each fires exactly once per call.
      const ran: { name: string; args: Record<string, unknown>; result: ToolResult }[] = [];
      for (const call of calls) {
        const hookCall: HookToolCall = { id: call.id, type: 'function', function: { name: call.name, arguments: JSON.stringify(call.arguments) } };
        await runner.observe('tool_call_started', hstate, [hookCall, this.progressOf(call.name, call.arguments)]); // §5.1
        const raw = (call.extraContent as Record<string, unknown> | undefined)?.rawArguments;
        let result: ToolResult = raw !== undefined
          ? errResult(`the tool call's arguments are not a JSON object: ${String(raw).slice(0, 200)}`, 'invalid_arguments')
          : !offered.has(call.name)
            ? errResult(`tool '${call.name}' is not available to prompt '${String(prompt.name)}'`, 'tool_not_available')
            : await this.execTool(call.name, call.arguments, side);
        // §5.3/§5.4: the matching transform; null keeps the original. §5.2: before storage.
        result = result.status === 'success'
          ? await runner.transform('after_tool_call_success', hstate, result, hookPred.toolResult, [hookCall])
          : await runner.transform('after_tool_call_failure', hstate, result, hookPred.toolResult, [hookCall]);
        result = await runner.transform('before_store_tool_result', hstate, result, hookPred.toolResult, [hookCall]);
        await this.persistToolResult(call.id, call.name, result, side, prompt);
        ran.push({ name: call.name, args: call.arguments, result });
        this.log({ ev: 'tool', name: call.name, status: result.status, ...(result.error ? { error: result.error } : {}) });
        // A copy: the observational payload must not alias the result object
        // the stop bindings (evaluateStop) still read from `ran`.
        await runner.observe('tool_call_done', hstate, [hookCall, structuredClone(result)]); // §5.5: success or failure, observational
        if (this.stopped) return new Settle('idle', 'aborted');
      }

      // 7. Evaluate stop conditions, in Agents §4 order.
      const stop = this.evaluateStop(side, cfg, res.content, ran);
      if (stop) return stop;
    }
  }

  /** Agents §4 / Runtime §6: session bindings, then stopTool, then stopOnResponse. (Limits are checked before the next call.) */
  private evaluateStop(side: 'a' | 'b', cfg: Record<string, unknown>, content: string | null, ran: { name: string; args: Record<string, unknown>; result: ToolResult }[]): Settle | undefined {
    const binding = (k: string) => cfg[k] as { name: string; messageProperty?: string } | undefined;
    const prop = (args: Record<string, unknown>, p?: string) => (p && args[p] !== undefined ? String(args[p]) : null);
    for (const [k, state, reason] of [['sessionStop', 'idle', 'session_stop'], ['sessionFail', 'failed', 'session_fail']] as const) {
      const b = binding(k);
      const hit = b && ran.find((r) => r.name === b.name);
      if (hit) return new Settle(state, reason, prop(hit.args, b.messageProperty) ?? hit.result.result ?? content);
    }
    const stopTool = cfg.stopTool as string | undefined;
    const hit = stopTool ? ran.find((r) => r.name === stopTool) : undefined;
    if (hit) return new Settle('idle', 'stop_tool', prop(hit.args, cfg.stopToolResponseProperty as string | undefined) ?? hit.result.result ?? null);
    if (cfg.stopOnResponse !== false && ran.length === 0) return new Settle('idle', 'stop_on_response', content);
    void side;
    return undefined;
  }

  private lastText(side: 'a' | 'b'): string | null {
    for (let i = this.messages.length - 1; i >= 0; i--) {
      const m = this.messages[i];
      if (m.role === roleOf(side) && m.content) return m.content;
    }
    return null;
  }

  /** The names a prompt offers the model (its `tools` entries). */
  private offeredTools(prompt: Loaded): Set<string> {
    const names = (Array.isArray(prompt.tools) ? prompt.tools : []).map((e: unknown) => (typeof e === 'string' ? e : (e as { name: string }).name));
    // Session and stop bindings name tools too; they are offered when the package defines them.
    return new Set(names);
  }

  /** Step 1: drain the durable queue in FIFO order. A message is appended once (by id) before the queue entry is removed. */
  private async drain(side: 'a' | 'b', prompt: Loaded): Promise<void> {
    while (this.queue.length) {
      const item = this.queue[0];
      if (item.kind === 'message') {
        if (!this.messages.some((m) => m.id === item.message.id)) await this.persist({ ...item.message, status: 'completed' }, side, prompt);
      } else {
        // A queued tool is persisted as the call plus its result, so the thread history stays a valid call/result pair.
        if (!this.messages.some((m) => m.tool_call_id === item.id)) {
          // Hooks §5: a queued tool call fires the same tool-execution
          // positions, exactly once, as a model-returned one.
          const runner = this.runnerFor(side, prompt);
          const hstate = this.hookState(side);
          const hookCall: HookToolCall = { id: item.id, type: 'function', function: { name: item.name, arguments: JSON.stringify(item.args) } };
          await this.persist({
            ...newMessage({ role: roleOf(side), content: null }, side),
            tool_calls: JSON.stringify([{ id: item.id, type: 'function', function: { name: item.name, arguments: JSON.stringify(item.args) } }]),
            metadata: { side, queued: true },
          } as Message, side, prompt);
          await runner.observe('tool_call_started', hstate, [hookCall, this.progressOf(item.name, item.args)]);
          let result = await this.execTool(item.name, item.args, side);
          result = result.status === 'success'
            ? await runner.transform('after_tool_call_success', hstate, result, hookPred.toolResult, [hookCall])
            : await runner.transform('after_tool_call_failure', hstate, result, hookPred.toolResult, [hookCall]);
          result = await runner.transform('before_store_tool_result', hstate, result, hookPred.toolResult, [hookCall]);
          await this.persistToolResult(item.id, item.name, result, side, prompt);
          await runner.observe('tool_call_done', hstate, [hookCall, structuredClone(result)]);
        }
      }
      this.queue.shift();
      this.store.writeQueue(this.queue);
    }
  }

  private async persistToolResult(id: string, name: string, r: ToolResult, side: 'a' | 'b', prompt: Loaded): Promise<void> {
    await this.persist({
      ...newMessage({ role: 'tool', content: r.status === 'success' ? (r.result ?? '') : (r.error ?? 'error') }, side),
      name,
      tool_call_id: id,
      tool_status: r.status,
      ...(r.error_code ? { metadata: { side, error_code: r.error_code } } : {}),
    } as Message, side, prompt);
  }

  /** Run one function tool: args validated (Tools §9), errors become results (Runtime §5.2). */
  async execTool(name: string, args: Record<string, unknown>, side: 'a' | 'b'): Promise<ToolResult> {
    const tool = this.resolve('tools', name);
    if (!tool) {
      if (this.resolve('prompts', name)) return errResult(`'${name}' is a prompt tool; prompt tools are not supported until SA5`, 'not_supported');
      if (this.resolve('agents', name)) return errResult(`'${name}' is an agent handoff; handoffs are not supported until SA5`, 'not_supported');
      return errResult(`tool '${name}' is not defined`, 'tool_not_found');
    }
    let parsed: unknown = undefined;
    if (tool.args) {
      const r = (tool.args as { safeParse(v: unknown): { success: boolean; data?: unknown; error?: { issues: { path: PropertyKey[]; message: string }[] } } }).safeParse(args);
      if (!r.success) {
        const why = (r.error?.issues ?? []).map((i) => `${i.path.map(String).join('.') || '(root)'}: ${i.message}`).join('; ');
        return errResult(`invalid arguments for '${name}': ${why}`, 'invalid_arguments');
      }
      parsed = r.data;
    }
    try {
      const out = await (tool.execute as (s: unknown, a?: unknown) => Promise<ToolResult>)(this.stateFor(tool, name, side), parsed);
      if (!out || (out.status !== 'success' && out.status !== 'error')) return errResult(`tool '${name}' returned no ToolResult`, 'invalid_result');
      return out;
    } catch (e) {
      return { status: 'error', error: e instanceof Error ? e.message : String(e), error_code: 'tool_threw', ...(e instanceof Error && e.stack ? { stack: e.stack } : {}) };
    }
  }

  /** Is `target` inside the calling tool's `uses` list? (Tools §2.1: local or qualified names.) */
  private allowedBy(tool: Loaded, target: string): boolean {
    if (!Array.isArray(tool.uses)) return true; // `uses` omitted: no restriction
    const [pkg, short] = parseQualifiedName(target);
    const own = this.o.pkg.meta.packageId;
    return (tool.uses as string[]).some((u) => {
      const [upkg, ushort] = parseQualifiedName(u);
      return (upkg ?? own) === (pkg ?? own) && ushort === short;
    });
  }

  /**
   * The ThreadState a hook sees: the full ThreadState (Hooks §2.1; HookContext
   * = ThreadState), including unrestricted queueTool/invokeTool — the spec's
   * HookExecutionSource names state.invokeTool() / state.queueTool() from
   * hook context. Tools see the `uses`-restricted versions instead (Tools
   * §2.1, stateFor).
   */
  private hookState(side: 'a' | 'b'): Record<string, unknown> {
    const flow = this;
    return {
      ...this.baseState(side),
      queueTool: (target: string, args: Record<string, unknown>) => {
        flow.queue.push({ kind: 'tool', id: `queued-${randomUUID()}`, name: target, args: args ?? {} });
        flow.store.writeQueue(flow.queue);
      },
      invokeTool: async (target: string, args: Record<string, unknown>) => flow.execTool(target, args ?? {}, side),
    };
  }

  /**
   * The ThreadState common to hooks and tools (Threads §1.2): identity,
   * message access and operations (SA3: injectMessage / updateMessage /
   * deleteMessage are live), execution state, and the package read surface.
   * queueTool/invokeTool are added by the caller: unrestricted for hooks
   * (hookState), `uses`-restricted for tools (stateFor). Methods of later
   * slices throw, naming the slice.
   */
  private baseState(side: 'a' | 'b'): Record<string, unknown> {
    const flow = this;
    const seam = (method: string, slice: string) => () => {
      throw new Error(`ThreadState.${method} is not available yet (${slice})`);
    };
    const execution: ExecutionState = {
      flowId: this.flowId,
      currentSide: side,
      get stepCount() { return flow.t.counters.stepCount; },
      get sideAStepCount() { return flow.t.counters.sideAStepCount; },
      get sideBStepCount() { return flow.t.counters.sideBStepCount; },
      get stopped() { return flow.stopped; },
      stoppedBy: undefined,
      get messageHistory() {
        // A fresh window over the CURRENT persisted history (spec: "live
        // chronological persisted history"): each read reflects what is
        // persisted now, and the copies keep hook and tool mutations out of
        // the store.
        return flow.messages.map((m) => structuredClone(m));
      },
      forceTurn: (s: 'a' | 'b') => { flow.forced = s; },
      stop: () => { flow.stopped = true; },
      abortSignal: this.o.signal ?? new AbortController().signal,
      promptPath: [String((this.agent[sideKey(side)] as Record<string, unknown>).prompt)],
    };
    return {
      threadId: this.t.threadId,
      agentId: this.t.agentId,
      userId: null,
      createdAt: this.t.createdAt,
      children: [],
      terminated: null,
      arguments: {},
      context: {},
      execution,
      getMessages: async (opt: { limit?: number; offset?: number; order?: 'asc' | 'desc'; includeSilent?: boolean } = {}) => {
        let all = flow.messages.filter((m) => opt.includeSilent !== false || !m.silent);
        if (opt.order === 'desc') all = [...all].reverse();
        const off = opt.offset ?? 0;
        const page = all.slice(off, opt.limit !== undefined ? off + opt.limit : undefined);
        // Copies: the read surface cannot be used to reach into the persisted
        // messages (spec: message operations receive payloads that "cannot
        // mutate messages").
        return { messages: page.map((m) => structuredClone(m)), total: all.length, hasMore: off + page.length < all.length };
      },
      getMessage: async (id: string) => {
        const found = flow.messages.find((m) => m.id === id);
        return found ? structuredClone(found) : null;
      },
      queueMessage: async (input: QueueMessageInput) => {
        flow.queue.push({ kind: 'message', message: newMessage(input, input.role === 'user' ? 'b' : 'a', 'pending') });
        flow.store.writeQueue(flow.queue);
      },
      status: async () => ({ ...flow.t.status }),
      loadModel: async (n: string) => flow.resolveOrThrow('models', n),
      loadPrompt: async (n: string) => flow.resolveOrThrow('prompts', n),
      loadAgent: async (n: string) => flow.resolveOrThrow('agents', n),
      getPromptNames: () => [...flow.o.pkg.defs.prompts.keys()],
      getAgentNames: () => [...flow.o.pkg.defs.agents.keys()],
      getModelNames: () => [...flow.o.pkg.defs.models.keys()],
      env: async (p: string) => flow.envValue(side, p),
      // Messages §3: a persisted message. before/after_create_message MUST run
      // (Hooks §4.1/§4.2); a before_create_message that throws rejects and no
      // message is persisted (the gate mode — the failure prevents the
      // operation). It MUST NOT restart the request-context hooks: it only
      // persists, and the next assembly's snapshot picks it up (Runtime §4;
      // Messages §3.4).
      injectMessage: async (input: InjectMessageInput) => {
        const runner = flow.runnerFor(side);
        const st = flow.hookState(side);
        const m = newMessage(input, input.role === 'user' ? 'b' : 'a', 'completed');
        const created = await runner.gate('before_create_message', st, m, hookPred.message);
        flow.messages.push(created);
        flow.store.writeMessages(flow.messages);
        await runner.observe('after_create_message', st, [structuredClone(created)]);
        // The caller gets a copy: mutating the returned message must not
        // reach the stored message (F1).
        return structuredClone(created);
      },
      // Hooks §4.3/§4.4: before_update_message transforms the update data
      // (a throw rejects and the message keeps its stored value);
      // after_update_message observes. metadata merges with the existing.
      updateMessage: async (messageId: string, updates: MessageUpdates) => {
        const idx = flow.messages.findIndex((m) => m.id === messageId);
        if (idx === -1) throw new Error(`message '${messageId}' is not found`);
        const runner = flow.runnerFor(side);
        const st = flow.hookState(side);
        const u = await runner.gate('before_update_message', st, updates as Record<string, unknown>, hookPred.updates, [messageId]);
        const m = flow.messages[idx];
        const updated: Message = {
          ...m,
          ...(typeof u.content === 'string' ? { content: u.content } : {}),
          ...(isRecord(u.metadata) ? { metadata: { ...(m.metadata as Record<string, unknown>), ...u.metadata } } : {}),
        };
        flow.messages[idx] = updated;
        flow.store.writeMessages(flow.messages);
        await runner.observe('after_update_message', st, [structuredClone(updated)]);
        // The caller gets a copy: mutating the returned message must not
        // reach the stored message (F1).
        return structuredClone(updated);
      },
      // Threads: tool call results are cascade-deleted when their parent
      // message is removed. There is no hook position on delete (Hooks §1.1).
      deleteMessage: async (messageId: string) => {
        const idx = flow.messages.findIndex((m) => m.id === messageId);
        if (idx === -1) return false;
        const parent = flow.messages[idx];
        flow.messages.splice(idx, 1);
        if (parent.tool_calls) {
          const ids = new Set((JSON.parse(parent.tool_calls) as { id: string }[]).map((c) => c.id));
          flow.messages = flow.messages.filter((m) => !(m.role === 'tool' && typeof m.tool_call_id === 'string' && ids.has(m.tool_call_id)));
        }
        flow.store.writeMessages(flow.messages);
        return true;
      },
      runCode: seam('runCode', 'SA4'),
      getValue: seam('getValue', 'SA4'),
      setValue: seam('setValue', 'SA4'),
      getChildThread: seam('getChildThread', 'SA5'),
      getParentThread: seam('getParentThread', 'SA5'),
      notifyParent: seam('notifyParent', 'SA5'),
      setStatus: seam('setStatus', 'SA5'),
      stopSession: seam('stopSession', 'SA5'),
      scheduleEffect: seam('scheduleEffect', 'SA6'),
      decide: seam('decide', 'SA6'),
      emit: seam('emit', 'SA7'),
    };
  }

  /**
   * The ThreadState a TOOL sees: the base state plus the `uses`-restricted
   * queueTool/invokeTool (Tools §2.1). Hooks receive the full state — with
   * the unrestricted queueTool/invokeTool — via hookState (Hooks §2.1).
   */
  private stateFor(tool: Loaded, toolName: string, side: 'a' | 'b'): Record<string, unknown> {
    const flow = this;
    return {
      ...this.baseState(side),
      // Tools §2.1: queueTool throws for a target outside `uses`; invokeTool returns an error result.
      queueTool: (target: string, args: Record<string, unknown>) => {
        if (!flow.allowedBy(tool, target)) throw new Error(`tool '${toolName}' may not queue '${target}': it is not in its uses list`);
        flow.queue.push({ kind: 'tool', id: `queued-${randomUUID()}`, name: target, args: args ?? {} });
        flow.store.writeQueue(flow.queue);
      },
      invokeTool: async (target: string, args: Record<string, unknown>) => {
        if (!flow.allowedBy(tool, target)) return errResult(`tool '${toolName}' may not invoke '${target}': it is not in its uses list`, 'uses_violation');
        return flow.execTool(target, args ?? {}, side);
      },
    };
  }

  /**
   * Threads §2.3 precedence, as far as SA1b has sources: thread env (none
   * until setEnv lands), agent.env, then the side's prompt.env. User and
   * instance env are not read: the runtime never exposes its process
   * environment to package code. A missing value is ''.
   */
  envValue(side: 'a' | 'b', p: string): string {
    const prompt = this.resolve('prompts', String((this.agent[sideKey(side)] as Record<string, unknown>).prompt));
    return (this.agent.env as Record<string, string> | undefined)?.[p] ?? (prompt?.env as Record<string, string> | undefined)?.[p] ?? '';
  }

  private resolveOrThrow(kind: 'models' | 'prompts' | 'agents', n: string) {
    const d = this.resolve(kind, n);
    if (!d) throw new Error(`${kind.slice(0, -1)} '${n}' is not defined`); // Threads §11.3: throw on not found
    return d;
  }
}

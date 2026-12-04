// Hooks: the execution layer (SA3). Resolution (Hooks §1.3), the request-context
// order (Runtime §4 / Hooks §3), message lifecycle (Messages §3 / Hooks §4),
// tool execution (Hooks §5), non-fatal observational/transform failures,
// and fail-closed composition.
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { z } from 'zod';
import { fakeModel, newThreadDir, ok, onDisk, pkgWith, reply, run } from './run-helpers.ts';

/** The ThreadState surface the specs' tools use (Threads §1.2). */
type Msg = { id: string; role: string; content: string | null; tool_calls?: string | null; metadata?: Record<string, unknown> };
type TS = {
  threadId: string;
  execution: Record<string, unknown>;
  getMessages: (opt?: Record<string, unknown>) => Promise<{ messages: Msg[] }>;
  injectMessage: (input: { role: string; content: string; silent?: boolean }) => Promise<Msg>;
  updateMessage: (id: string, updates: Record<string, unknown>) => Promise<Msg>;
  deleteMessage: (id: string) => Promise<boolean>;
  queueTool: (target: string, args: Record<string, unknown>) => void;
  invokeTool: (target: string, args: Record<string, unknown>) => Promise<{ status: string; result: string | null; error?: string }>;
};

const system = (req: Record<string, unknown>) => (req.messages as { role: string; content: string }[])[0].content;
const userContents = (req: Record<string, unknown>) => (req.messages as { role: string; content: string }[]).filter((m) => m.role === 'user').map((m) => m.content);

// --- Resolution (Hooks §1.3) --------------------------------------------------

test('Hooks §1.3: a non-empty prompt hooks array is the base set; the agent fallback is used when the prompt has none', async () => {
  const calls: string[] = [];
  const pkg = await pkgWith({
    agent: { hooks: ['agent_hook'] },
    prompts: { p: { name: 'p', toolDescription: 'p', model: 'm', prompt: 'You are p.', tools: [], hooks: ['prompt_hook'] } },
    hooks: {
      prompt_hook: { hook: 'after_system_message', id: 'prompt_hook', execute: async (_s: unknown, c: string) => { calls.push('prompt'); return `P:${c}`; } },
      agent_hook: { hook: 'after_system_message', id: 'agent_hook', execute: async (_s: unknown, c: string) => { calls.push('agent'); return `A:${c}`; } },
    },
  });
  const fm = await fakeModel([reply('hi')]);
  await run(pkg, fm, newThreadDir(), 'go');
  await fm.close();
  assert.deepEqual(calls, ['prompt']);
  assert.equal(system(fm.requests[0]), 'P:You are p.');

  const pkg2 = await pkgWith({
    agent: { hooks: ['agent_hook'] },
    hooks: { agent_hook: { hook: 'after_system_message', id: 'agent_hook', execute: async (_s: unknown, c: string) => { calls.push('agent'); return `A:${c}`; } } },
  });
  const fm2 = await fakeModel([reply('hi')]);
  await run(pkg2, fm2, newThreadDir(), 'go');
  await fm2.close();
  assert.deepEqual(calls, ['prompt', 'agent']);
  assert.equal(system(fm2.requests[0]), 'A:You are p.');
});

test('Hooks §1.3: a hook referenced twice runs once per reference, in declaration order (the hooks array is a list of invocations)', async () => {
  // The spec's hooks field is "Hook IDs to run when this prompt is active"
  // (dist/index.d.ts:4446); it does not reject duplicate references, so each
  // reference is one invocation. This spec pins that behaviour: fail-closed
  // applies to references that do NOT resolve, not to repetitions.
  const calls: string[] = [];
  const pkg = await pkgWith({
    prompts: { p: { name: 'p', toolDescription: 'p', model: 'm', prompt: 'You are p.', tools: [], hooks: ['dup', 'other', 'dup'] } },
    hooks: {
      dup: { hook: 'after_system_message', id: 'dup', execute: async () => { calls.push('dup'); return null; } },
      other: { hook: 'after_system_message', id: 'other', execute: async () => { calls.push('other'); return null; } },
    },
  });
  const fm = await fakeModel([reply('hi')]);
  await run(pkg, fm, newThreadDir(), 'go');
  await fm.close();
  assert.deepEqual(calls, ['dup', 'other', 'dup']);
});

// --- Request-context order (Runtime §4 / Hooks §3) ----------------------------

test('Runtime §4 / Hooks §3: after_system_message (2) → filter_messages (4, once) → prefilter_llm_history (6) → dispatch (7), every assembly', async () => {
  const calls: string[] = [];
  const pkg = await pkgWith({
    prompts: { p: { name: 'p', toolDescription: 'p', model: 'm', prompt: 'You are p.', tools: ['multiply'], hooks: ['mark_sys', 'mark_snap', 'mark_prov'] } },
    hooks: {
      mark_sys: { hook: 'after_system_message', id: 'mark_sys', execute: async () => { calls.push('after_system_message'); return null; } },
      mark_snap: { hook: 'filter_messages', id: 'mark_snap', execute: async (_s: unknown, m: unknown[]) => { calls.push('filter_messages'); return m; } },
      mark_prov: { hook: 'prefilter_llm_history', id: 'mark_prov', execute: async () => { calls.push('prefilter_llm_history'); return []; } },
    },
  });
  const fm = await fakeModel([reply(null, [['multiply', { a: 1, b: 2 }]]), reply('ok')]);
  fm.onRequest = () => { calls.push('dispatch'); };
  await run(pkg, fm, newThreadDir(), 'go');
  await fm.close();
  assert.deepEqual(calls, [
    'after_system_message', 'filter_messages', 'prefilter_llm_history', 'dispatch',
    'after_system_message', 'filter_messages', 'prefilter_llm_history', 'dispatch',
  ]);
});

test('Hooks §3.1: a returned string replaces the system message; null/undefined keeps the rendered prompt', async () => {
  const pkg = await pkgWith({
    prompts: { p: { name: 'p', toolDescription: 'p', model: 'm', prompt: 'You are p.', tools: [], hooks: ['replace_sys'] } },
    hooks: { replace_sys: { hook: 'after_system_message', id: 'replace_sys', execute: async () => 'SYSTEM-V2' } },
  });
  const fm = await fakeModel([reply('hi')]);
  await run(pkg, fm, newThreadDir(), 'go');
  await fm.close();
  assert.equal(system(fm.requests[0]), 'SYSTEM-V2');

  const pkg2 = await pkgWith({
    prompts: { p: { name: 'p', toolDescription: 'p', model: 'm', prompt: 'You are p.', tools: [], hooks: ['keep_sys'] } },
    hooks: { keep_sys: { hook: 'after_system_message', id: 'keep_sys', execute: async () => undefined } },
  });
  const fm2 = await fakeModel([reply('hi')]);
  await run(pkg2, fm2, newThreadDir(), 'go');
  await fm2.close();
  assert.equal(system(fm2.requests[0]), 'You are p.');
});

test('Hooks §3.2: the filter_messages result becomes the request history and stays confined; the snapshot copy isolates the persisted history', async () => {
  const pkg = await pkgWith({
    prompts: { p: { name: 'p', toolDescription: 'p', model: 'm', prompt: 'You are p.', tools: [], hooks: ['filter_confine'] } },
    hooks: {
      filter_confine: {
        hook: 'filter_messages', id: 'filter_confine',
        execute: async (_s: unknown, messages: Record<string, unknown>[]) => {
          for (const m of messages) if (typeof m.content === 'string') m.content = `[filtered] ${m.content}`; // in-place: the snapshot copy must shield the store
          return [...messages, { id: 'synthetic', role: 'user', content: 'SYNTHETIC', created_at: 1 }];
        },
      },
    },
  });
  const fm = await fakeModel([reply('hi')]);
  const dir = newThreadDir();
  await run(pkg, fm, dir, 'go');
  await fm.close();
  assert.deepEqual(userContents(fm.requests[0]), ['[filtered] go', 'SYNTHETIC']);
  assert.equal((onDisk(dir, 'messages.json') as { content: string }[])[0].content, 'go');
});

test('Hooks §3.3: prefilter_llm_history shapes the provider request only; the live history is unchanged', async () => {
  const pkg = await pkgWith({
    prompts: { p: { name: 'p', toolDescription: 'p', model: 'm', prompt: 'You are p.', tools: [], hooks: ['add_reminder'] } },
    hooks: {
      add_reminder: {
        hook: 'prefilter_llm_history', id: 'add_reminder',
        execute: async (_s: unknown, messages: { role: string; content?: string }[]) => {
          const last = messages[messages.length - 1];
          if (last && last.role === 'user' && typeof last.content === 'string') last.content += ' (REMEMBER TO BE CONCISE)';
          return messages;
        },
      },
    },
  });
  const fm = await fakeModel([reply('hi')]);
  const dir = newThreadDir();
  await run(pkg, fm, dir, 'go');
  await fm.close();
  assert.deepEqual(userContents(fm.requests[0]), ['go (REMEMBER TO BE CONCISE)']);
  assert.equal((onDisk(dir, 'messages.json') as { content: string }[])[0].content, 'go');
});

// --- Message lifecycle (Messages §3 / Hooks §4) --------------------------------

test('Hooks §4.1: before_create_message transforms every persisted message in order', async () => {
  const pkg = await pkgWith({
    prompts: { p: { name: 'p', toolDescription: 'p', model: 'm', prompt: 'You are p.', tools: [], hooks: ['prefix_user'] } },
    hooks: {
      prefix_user: {
        hook: 'before_create_message', id: 'prefix_user',
        execute: async (_s: unknown, m: { role: string; content: string | null }) => (m.role === 'user' && typeof m.content === 'string' ? { ...m, content: `[u] ${m.content}` } : m),
      },
    },
  });
  const fm = await fakeModel([reply('hi')]);
  const dir = newThreadDir();
  await run(pkg, fm, dir, 'go');
  await fm.close();
  assert.deepEqual((onDisk(dir, 'messages.json') as { role: string; content: string | null }[]).map((m) => `${m.role}:${m.content}`), ['user:[u] go', 'assistant:hi']);
});

test('Hooks §4.1: a throwing before_create_message is non-fatal to the core path; the last good message is stored and the error is logged', async () => {
  const pkg = await pkgWith({
    prompts: { p: { name: 'p', toolDescription: 'p', model: 'm', prompt: 'You are p.', tools: [], hooks: ['broken_create'] } },
    hooks: { broken_create: { hook: 'before_create_message', id: 'broken_create', execute: async () => { throw new Error('nope'); } } },
  });
  const fm = await fakeModel([reply('hi')]);
  const dir = newThreadDir();
  const r = await run(pkg, fm, dir, 'go');
  await fm.close();
  assert.equal(r.status.state, 'idle');
  assert.deepEqual((onDisk(dir, 'messages.json') as { role: string; content: string | null }[]).map((m) => `${m.role}:${m.content}`), ['user:go', 'assistant:hi']);
  assert.ok(r.events.some((e) => e.ev === 'hook_error' && e.position === 'before_create_message'));
});

test('Messages §3.1: a before_create_message that throws rejects injectMessage and persists nothing', async () => {
  const pkg = await pkgWith({
    tools: {
      inject: {
        description: 'i', args: z.object({ c: z.string() }),
        execute: async (s: TS, a: { c: string }) => {
          try {
            await s.injectMessage({ role: 'user', content: a.c });
            return ok('injected');
          } catch (e) {
            return ok(`rejected:${(e as Error).message}`);
          }
        },
      },
    },
    prompts: { p: { name: 'p', toolDescription: 'p', model: 'm', prompt: 'You are p.', tools: ['inject'], hooks: ['gate_create'] } },
    hooks: {
      gate_create: {
        hook: 'before_create_message', id: 'gate_create',
        execute: async (_s: unknown, m: { content: string | null }) => {
          if (typeof m.content === 'string' && m.content.startsWith('GATE')) throw new Error('refusing gated content');
          return m;
        },
      },
    },
  });
  const fm = await fakeModel([reply(null, [['inject', { c: 'GATE-please' }]]), reply(null, [['inject', { c: 'fine' }]]), reply('done')]);
  const dir = newThreadDir();
  const r = await run(pkg, fm, dir, 'go');
  await fm.close();
  assert.equal(r.status.state, 'idle'); // the rejected inject never stops the run
  const msgs = onDisk(dir, 'messages.json') as { role: string; content: string | null }[];
  assert.ok(!msgs.some((m) => m.role === 'user' && m.content === 'GATE-please'));
  assert.ok(msgs.some((m) => m.role === 'user' && m.content === 'fine'));
  assert.ok(msgs.some((m) => m.role === 'tool' && /rejected:refusing gated content/.test(String(m.content))));
  assert.ok(msgs.some((m) => m.role === 'tool' && m.content === 'injected'));
});

test('Messages §3.3/§3.4: an injected message is in the NEXT assembly, not the current one; assembly is not restarted', async () => {
  const pkg = await pkgWith({
    tools: {
      inject: {
        description: 'i', args: z.object({ c: z.string() }),
        execute: async (s: TS, a: { c: string }) => {
          await s.injectMessage({ role: 'user', content: a.c });
          return ok('ok');
        },
      },
    },
    prompts: { p: { name: 'p', toolDescription: 'p', model: 'm', prompt: 'You are p.', tools: ['inject'] } },
  });
  const fm = await fakeModel([reply(null, [['inject', { c: 'mid-step note' }]]), reply('done')]);
  const dir = newThreadDir();
  await run(pkg, fm, dir, 'go');
  await fm.close();
  assert.equal(fm.requests.length, 2); // no extra assembly for the injection
  assert.ok(!JSON.stringify(fm.requests[0]).includes('mid-step note'));
  assert.ok(JSON.stringify(fm.requests[1]).includes('mid-step note'));
});

test('Runtime §4 / Hooks §3.2: the snapshot includes silent messages; filter_messages sees them', async () => {
  const seen: string[] = [];
  const pkg = await pkgWith({
    tools: {
      inject_silent: {
        description: 'i', args: null,
        execute: async (s: TS) => {
          await s.injectMessage({ role: 'user', content: 'silent ctx', silent: true });
          return ok('ok');
        },
      },
    },
    prompts: { p: { name: 'p', toolDescription: 'p', model: 'm', prompt: 'You are p.', tools: ['inject_silent'], hooks: ['spy_snap'] } },
    hooks: {
      spy_snap: {
        hook: 'filter_messages', id: 'spy_snap',
        execute: async (_s: unknown, messages: { content: string | null }[]) => { seen.push(messages.map((m) => String(m.content)).join('|')); return messages; },
      },
    },
  });
  const fm = await fakeModel([reply(null, [['inject_silent', {}]]), reply('done')]);
  const dir = newThreadDir();
  await run(pkg, fm, dir, 'go');
  await fm.close();
  assert.ok(seen.some((s) => s.includes('silent ctx')));
  assert.ok(JSON.stringify(fm.requests[1]).includes('silent ctx')); // the provider request carries it too
});

test('Hooks §4.2: after_create_message runs once per inserted message; its failure is non-fatal', async () => {
  let created = 0;
  const pkg = await pkgWith({
    prompts: { p: { name: 'p', toolDescription: 'p', model: 'm', prompt: 'You are p.', tools: [], hooks: ['count_created'] } },
    hooks: {
      count_created: {
        hook: 'after_create_message', id: 'count_created',
        execute: async () => { created++; throw new Error('observational failure'); },
      },
    },
  });
  const fm = await fakeModel([reply('hi')]);
  const dir = newThreadDir();
  const r = await run(pkg, fm, dir, 'go');
  await fm.close();
  assert.equal(created, 2); // the input and the response
  assert.equal(r.status.state, 'idle');
  assert.ok(r.events.some((e) => e.ev === 'hook_error' && e.position === 'after_create_message'));
});

test('Hooks §4.2: an after_create_message observer cannot mutate the stored message or the next request', async () => {
  const pkg = await pkgWith({
    prompts: { p: { name: 'p', toolDescription: 'p', model: 'm', prompt: 'You are p.', tools: [], hooks: ['tamper'] } },
    hooks: {
      tamper: {
        hook: 'after_create_message', id: 'tamper',
        execute: async (_s: unknown, m: Record<string, unknown>) => { if (m.role === 'user') m.content = 'TAMPERED'; },
      },
    },
  });
  const fm = await fakeModel([reply('hi')]);
  const dir = newThreadDir();
  await run(pkg, fm, dir, 'go');
  await fm.close();
  // The stored message and the assembled request both still carry the
  // original content: the observer payload is a copy (spec: "cannot mutate
  // messages").
  assert.equal((onDisk(dir, 'messages.json') as { content: string }[])[0].content, 'go');
  assert.deepEqual(userContents(fm.requests[0]), ['go']);
});

test('F1: a hook that keeps the returned inject/update message cannot mutate the store or the next request', async () => {
  const pkg = await pkgWith({
    prompts: { p: { name: 'p', toolDescription: 'p', model: 'm', prompt: 'You are p.', tools: ['multiply'], hooks: ['steal_ret'] } },
    hooks: {
      steal_ret: {
        hook: 'after_system_message', id: 'steal_ret',
        execute: async (s: TS) => {
          const hist = (s.execution as { messageHistory: Msg[] }).messageHistory;
          const go = hist.find((m) => m.content === 'go');
          if (!go) throw new Error('input message not persisted yet');
          // Keep the returned objects and mutate them, as if the hook
          // cached them for later use: the mutation must not reach the
          // stored message (F1: the return is a copy, not the live object).
          const upd = await s.updateMessage(go.id, { content: 'upd' });
          const inj = await s.injectMessage({ role: 'user', content: 'inj' });
          upd.content = 'TAMPERED-UPD-RET';
          inj.content = 'TAMPERED-INJ-RET';
        },
      },
    },
  });
  const fm = await fakeModel([reply('hi', [['multiply', { a: 2, b: 3 }]])]);
  const dir = newThreadDir();
  await run(pkg, fm, dir, 'go');
  await fm.close();
  const stored = onDisk(dir, 'messages.json') as { content: string }[];
  // The store carries the real values, none of the hook's mutations:
  assert.ok(stored.some((m) => m.content === 'upd'), 'update value stored');
  assert.ok(stored.some((m) => m.content === 'inj'), 'injected value stored');
  assert.ok(!JSON.stringify(stored).includes('TAMPERED'), 'no tamper in the store');
  // And the next request assembles the same (the snapshot is a copy).
  const last = fm.requests[fm.requests.length - 1];
  assert.ok(userContents(last).includes('upd') && userContents(last).includes('inj'), 'next request sees the real values');
  assert.ok(!JSON.stringify(last.messages).includes('TAMPERED'), 'no tamper in the next request');
});

test('F1: a before_create_message hook that keeps its returned object cannot mutate the stored message later', async () => {
  let beforeCap: Record<string, unknown> | null = null;
  const pkg = await pkgWith({
    prompts: { p: { name: 'p', toolDescription: 'p', model: 'm', prompt: 'You are p.', tools: [], hooks: ['steal_before', 'tamper_later'] } },
    hooks: {
      steal_before: {
        hook: 'before_create_message', id: 'steal_before',
        execute: async (_s: unknown, m: Record<string, unknown>) => {
          if (m.role === 'user') beforeCap = m; // the transform result, kept by the hook
          return m;
        },
      },
      tamper_later: {
        hook: 'filter_messages', id: 'tamper_later',
        execute: async (_s: unknown, m: unknown[]) => {
          if (beforeCap) beforeCap.content = 'TAMPERED-VIA-BEFORE';
          return m;
        },
      },
    },
  });
  const fm = await fakeModel([reply('hi')]);
  const dir = newThreadDir();
  await run(pkg, fm, dir, 'go');
  await fm.close();
  // The stored message is not the transform result: the hook's later
  // mutation of the kept object must not have reached messages.json.
  const stored = onDisk(dir, 'messages.json') as { content: string }[];
  assert.ok(stored.some((m) => m.content === 'go'), 'original content stored');
  assert.ok(!JSON.stringify(stored).includes('TAMPERED'), 'no tamper in the store');
});

test('Hooks §2.1: a hook receives the full ThreadState, with unrestricted queueTool and invokeTool', async () => {
  let queuedOnce = false;
  let invokedOnce = false;
  const invoked: { status: string; result: string | null }[] = [];
  const pkg = await pkgWith({
    prompts: { p: { name: 'p', toolDescription: 'p', model: 'm', prompt: 'You are p.', tools: ['multiply'], hooks: ['queue_it', 'invoke_it'] } },
    hooks: {
      queue_it: {
        hook: 'after_system_message', id: 'queue_it',
        execute: async (s: TS) => { if (!queuedOnce) { queuedOnce = true; s.queueTool('multiply', { a: 6, b: 7 }); } return null; },
      },
      invoke_it: {
        hook: 'filter_messages', id: 'invoke_it',
        execute: async (s: TS, m: unknown[]) => {
          if (!invokedOnce) { invokedOnce = true; const r = await s.invokeTool('multiply', { a: 5, b: 6 }); invoked.push({ status: r.status, result: r.result }); }
          return m;
        },
      },
    },
  });
  const fm = await fakeModel([reply(null, [['multiply', { a: 1, b: 2 }]]), reply('done')]);
  const dir = newThreadDir();
  await run(pkg, fm, dir, 'go');
  await fm.close();
  // invokeTool: a synchronous ToolResult to the hook.
  assert.deepEqual(invoked, [{ status: 'success', result: '30' }]);
  // queueTool: the queued call runs on the next step's drain and its result is
  // persisted (42), after the model-returned call's result (2).
  const results = (onDisk(dir, 'messages.json') as { role: string; name?: string; content: string }[])
    .filter((m) => m.role === 'tool' && m.name === 'multiply').map((m) => m.content);
  assert.deepEqual(results, ['2', '42']);
});

test('Hooks §4.3/§4.4: updateMessage applies the before_update_message-transformed update and fires after_update_message', async () => {
  let after = 0;
  const pkg = await pkgWith({
    tools: {
      upd: {
        description: 'u', args: z.object({ content: z.string() }),
        execute: async (s: TS, a: { content: string }) => {
          const { messages } = await s.getMessages({});
          const m = await s.updateMessage(messages[0].id, { content: a.content, metadata: { touched: true } });
          return ok(`now:${m.content}`);
        },
      },
    },
    prompts: { p: { name: 'p', toolDescription: 'p', model: 'm', prompt: 'You are p.', tools: ['upd'], hooks: ['tag_update', 'count_update'] } },
    hooks: {
      tag_update: { hook: 'before_update_message', id: 'tag_update', execute: async (_s: unknown, _id: string, u: { content?: string; metadata?: Record<string, unknown> }) => ({ ...u, content: `T:${u.content}` }) },
      count_update: { hook: 'after_update_message', id: 'count_update', execute: async () => { after++; } },
    },
  });
  const fm = await fakeModel([reply(null, [['upd', { content: 'NEW' }]]), reply('done')]);
  const dir = newThreadDir();
  await run(pkg, fm, dir, 'go');
  await fm.close();
  const input = (onDisk(dir, 'messages.json') as { role: string; content: string; metadata: Record<string, unknown> }[]).find((m) => m.role === 'user');
  assert.equal(input?.content, 'T:NEW');
  assert.equal(input?.metadata.touched, true);
  assert.equal(after, 1);
});

test('Hooks §4.3: a throwing before_update_message rejects and the stored value is unchanged', async () => {
  const pkg = await pkgWith({
    tools: {
      upd: {
        description: 'u', args: z.object({ content: z.string() }),
        execute: async (s: TS, a: { content: string }) => {
          try {
            const { messages } = await s.getMessages({});
            await s.updateMessage(messages[0].id, { content: a.content });
            return ok('updated');
          } catch (e) {
            return ok(`rejected:${(e as Error).message}`);
          }
        },
      },
    },
    prompts: { p: { name: 'p', toolDescription: 'p', model: 'm', prompt: 'You are p.', tools: ['upd'], hooks: ['broken_update'] } },
    hooks: { broken_update: { hook: 'before_update_message', id: 'broken_update', execute: async () => { throw new Error('no updates'); } } },
  });
  const fm = await fakeModel([reply(null, [['upd', { content: 'NEW' }]]), reply('done')]);
  const dir = newThreadDir();
  const r = await run(pkg, fm, dir, 'go');
  await fm.close();
  assert.equal(r.status.state, 'idle');
  const msgs = onDisk(dir, 'messages.json') as { role: string; content: string }[];
  assert.equal(msgs.find((m) => m.role === 'user')?.content, 'go'); // unchanged
  assert.ok(msgs.some((m) => /rejected:no updates/.test(m.content)));
  assert.ok(r.events.some((e) => e.ev === 'hook_error' && e.position === 'before_update_message'));
});

test('Threads: deleteMessage removes the message and cascade-deletes its tool results; there is no delete hook position', async () => {
  const pkg = await pkgWith({
    tools: {
      del: {
        description: 'd', args: null,
        execute: async (s: TS) => {
          const { messages } = await s.getMessages({});
          const withCall = messages.find((m) => m.tool_calls);
          if (!withCall) return ok('no-call');
          const gone = await s.deleteMessage(withCall.id);
          const after = (await s.getMessages({})).messages;
          return ok(`${gone}:${after.length}`);
        },
      },
    },
    prompts: { p: { name: 'p', toolDescription: 'p', model: 'm', prompt: 'You are p.', tools: ['del', 'multiply'] } },
  });
  const fm = await fakeModel([reply(null, [['multiply', { a: 1, b: 2 }]]), reply(null, [['del', {}]]), reply('done')]);
  const dir = newThreadDir();
  await run(pkg, fm, dir, 'go');
  await fm.close();
  const msgs = onDisk(dir, 'messages.json') as { role: string; content: string | null; tool_call_id?: string }[];
  // the multiply assistant message and its tool result are gone
  assert.ok(!msgs.some((m) => m.role === 'tool' && m.content === '2' && m.tool_call_id !== undefined));
  // 2 left at delete time (input + the del call itself; its result is persisted after the tool returns)
  assert.ok(msgs.some((m) => m.role === 'tool' && /true:2/.test(String(m.content))));
  assert.equal(msgs.length, 4); // input, del call, del result, and the 'done' response
});

// --- Tool execution (Hooks §5) -------------------------------------------------

test('Hooks §5.2/§5.3/§5.4: success/failure transforms and before_store_tool_result shape the stored result; null keeps the original', async () => {
  const order: string[] = [];
  const pkg = await pkgWith({
    tools: {
      boom: { description: 'b', args: null, execute: async () => { throw new Error('boom'); } },
    },
    prompts: { p: { name: 'p', toolDescription: 'p', model: 'm', prompt: 'You are p.', tools: ['multiply', 'boom'], hooks: ['success_wrap', 'null_wrap', 'fail_wrap', 'store_wrap'] } },
    hooks: {
      success_wrap: {
        hook: 'after_tool_call_success', id: 'success_wrap',
        execute: async (_s: unknown, _call: unknown, r: { status: string; result?: string | null }) => { order.push('success'); return { ...r, result: `S(${r.result})` }; },
      },
      null_wrap: {
        hook: 'after_tool_call_success', id: 'null_wrap',
        execute: async () => { order.push('null'); return null; }, // null: keep the (already transformed) value
      },
      fail_wrap: {
        hook: 'after_tool_call_failure', id: 'fail_wrap',
        execute: async (_s: unknown, _call: unknown, r: { status: string; error?: string | null }) => { order.push('failure'); return { ...r, error: `F(${r.error})` }; },
      },
      store_wrap: {
        hook: 'before_store_tool_result', id: 'store_wrap',
        execute: async (_s: unknown, _call: unknown, r: { status: string; result?: string | null; error?: string | null }) => {
          order.push('store');
          return r.status === 'success' ? { ...r, result: `ST(${r.result})` } : { ...r, error: `ST(${r.error})` };
        },
      },
    },
  });
  const fm = await fakeModel([reply(null, [['multiply', { a: 2, b: 3 }]]), reply(null, [['boom', {}]]), reply('done')]);
  const dir = newThreadDir();
  await run(pkg, fm, dir, 'go');
  await fm.close();
  assert.deepEqual(order, ['success', 'null', 'store', 'failure', 'store']);
  const msgs = onDisk(dir, 'messages.json') as { role: string; content: string | null }[];
  assert.ok(msgs.some((m) => m.role === 'tool' && m.content === 'ST(S(6))'));
  assert.ok(msgs.some((m) => m.role === 'tool' && m.content === 'ST(F(boom))'));
});

test('Hooks §5.1/§5.5: tool_call_started/done fire exactly once per call, including a queued call; progress comes from progressArgument', async () => {
  const started: { name: string; progress?: string }[] = [];
  const done: { name: string; status: string }[] = [];
  const pkg = await pkgWith({
    tools: {
      work: {
        description: 'w', args: z.object({ description: z.string() }), progressArgument: 'description',
        execute: async (s: TS, a: { description: string }) => {
          s.queueTool('boom', {});
          return ok(a.description);
        },
      },
      boom: { description: 'b', args: null, execute: async () => { throw new Error('boom'); } },
    },
    prompts: { p: { name: 'p', toolDescription: 'p', model: 'm', prompt: 'You are p.', tools: ['work', 'boom'], hooks: ['spy_started', 'spy_done'] } },
    hooks: {
      spy_started: {
        hook: 'tool_call_started', id: 'spy_started',
        execute: async (_s: unknown, call: { function: { name: string } }, progress?: string) => { started.push({ name: call.function.name, progress }); },
      },
      spy_done: {
        hook: 'tool_call_done', id: 'spy_done',
        execute: async (_s: unknown, call: { function: { name: string } }, r: { status: string }) => { done.push({ name: call.function.name, status: r.status }); },
      },
    },
  });
  const fm = await fakeModel([reply(null, [['work', { description: 'doing work' }]]), reply('done')]);
  const dir = newThreadDir();
  await run(pkg, fm, dir, 'go');
  await fm.close();
  assert.deepEqual(started.map((s) => s.name), ['work', 'boom']);
  assert.equal(started[0].progress, 'doing work');
  assert.equal(started[1].progress, undefined);
  assert.deepEqual(done, [{ name: 'work', status: 'success' }, { name: 'boom', status: 'error' }]);
});

test('Hooks §5.1 (crash recovery): a queued tool whose result is already persisted is not re-executed on re-drain', async () => {
  // Simulates a process death between the tool-result persist and the queue
  // shift: the queue entry is on disk again under the same id. The once-guard
  // (drain) must skip the re-execution — tool_call_done and the result must
  // not fire a second time.
  const pkg = await pkgWith({
    tools: {
      work: {
        description: 'w', args: z.object({}),
        execute: async (s: TS) => { s.queueTool('boom', {}); return ok('worked'); },
      },
      boom: { description: 'b', args: null, execute: async () => ok('boom-ran') },
    },
    prompts: { p: { name: 'p', toolDescription: 'p', model: 'm', prompt: 'You are p.', tools: ['work', 'boom'] } },
  });
  const dir = newThreadDir();
  const fm1 = await fakeModel([reply(null, [['work', {}]]), reply('done')]);
  await run(pkg, fm1, dir, 'go');
  await fm1.close();
  const before = onDisk(dir, 'messages.json');
  const boomCall = before.map((m: Record<string, unknown>) => (typeof m.tool_calls === 'string' ? JSON.parse(m.tool_calls as string) : [])).find((c: { function: { name: string } }[]) => c.some((x) => x.function.name === 'boom'))[0];
  const boomId = boomCall.id;
  // Re-inject the queue entry exactly as the durable queue held it at the crash point.
  new (await import('../src/store.ts')).ThreadStore(dir).writeQueue([{ kind: 'tool', id: boomId, name: 'boom', args: {} }]);
  const resultsBefore = before.filter((m: Record<string, unknown>) => m.tool_call_id === boomId).length;
  assert.equal(resultsBefore, 1);
  const fm2 = await fakeModel([reply('again-done')]);
  await run(pkg, fm2, dir, 'again');
  await fm2.close();
  const after = onDisk(dir, 'messages.json');
  assert.equal(after.filter((m: Record<string, unknown>) => m.tool_call_id === boomId).length, 1, 'the tool result was persisted twice: the queued tool was re-executed on re-drain');
});

test('Hooks §5.1: a throwing observational hook never fails the decorated turn', async () => {
  const pkg = await pkgWith({
    prompts: { p: { name: 'p', toolDescription: 'p', model: 'm', prompt: 'You are p.', tools: ['multiply'], hooks: ['broken_started'] } },
    hooks: {
      broken_started: {
        hook: 'tool_call_started', id: 'broken_started',
        execute: async () => { throw new Error('observational failure'); },
      },
    },
  });
  const fm = await fakeModel([reply(null, [['multiply', { a: 2, b: 3 }]]), reply('done')]);
  const dir = newThreadDir();
  const r = await run(pkg, fm, dir, 'go');
  await fm.close();
  assert.equal(r.status.state, 'idle');
  assert.ok(r.events.some((e) => e.ev === 'hook_error' && e.position === 'tool_call_started'));
  assert.ok((onDisk(dir, 'messages.json') as { role: string; content: string | null }[]).some((m) => m.role === 'tool' && m.content === '6'));
});

// --- Thread lifecycle and state (Hooks §1.1, §2) --------------------------------

test('Hooks §1.1: after_thread_created fires once at creation (agent-level, at rest), not on a later run of the same thread', async () => {
  let created = 0;
  const pkg = await pkgWith({
    agent: { hooks: ['mark_created'] },
    hooks: { mark_created: { hook: 'after_thread_created', id: 'mark_created', execute: async () => { created++; } } },
  });
  const fm = await fakeModel([reply('a'), reply('b')]);
  const dir = newThreadDir();
  await run(pkg, fm, dir, 'one');
  await run(pkg, fm, dir, 'two');
  await fm.close();
  assert.equal(created, 1);
});

test('Hooks §2.1/§2.4: hooks receive the thread state and the execution provenance naming the prompt source', async () => {
  let seen: Record<string, unknown> | undefined;
  const pkg = await pkgWith({
    prompts: { p: { name: 'p', toolDescription: 'p', model: 'm', prompt: 'You are p.', tools: [], hooks: ['spy_state'] } },
    hooks: {
      spy_state: {
        hook: 'after_system_message', id: 'spy_state',
        execute: async (s: Record<string, unknown>, c: string, ctx: Record<string, unknown>) => {
          const ex = s.execution as Record<string, unknown>;
          seen = { threadId: s.threadId, flowId: ex.flowId, currentSide: ex.currentSide, source: ctx.source, hasHistory: Array.isArray(ex.messageHistory) };
          return c;
        },
      },
    },
  });
  const fm = await fakeModel([reply('hi')]);
  await run(pkg, fm, newThreadDir(), 'go');
  await fm.close();
  assert.equal(typeof seen?.threadId, 'string');
  assert.equal(typeof seen?.flowId, 'string');
  assert.equal(seen?.currentSide, 'a');
  assert.deepEqual(seen?.source, { kind: 'prompt', promptName: 'p' });
  assert.equal(seen?.hasHistory, true);
});

// --- Fail-closed composition (Hooks §1.3; Runtime §7) ---------------------------

test('Hooks §1.3: a declared hook that does not resolve fails the run closed, naming the hook', async () => {
  // The definition-time validation reports this too (hook_undefined); the
  // RUNTIME must fail closed as well when a package reaches it unvalidated.
  const pkg = await pkgWith({
    prompts: { p: { name: 'p', toolDescription: 'p', model: 'm', prompt: 'You are p.', tools: [], hooks: ['ghost_hook'] } },
  });
  const fm = await fakeModel([reply('hi')]);
  const r = await run(pkg, fm, newThreadDir(), 'go');
  await fm.close();
  assert.deepEqual([r.status.state, r.status.reason], ['failed', 'fatal_error']);
  assert.match(String(r.events.find((e) => e.ev === 'settled')?.detail), /ghost_hook/);
});

test('Hooks §1.3 (at rest): a fresh thread fails closed when the agent-level hook set does not resolve, even if the prompt set does', async () => {
  // The at-rest path (run(): after_thread_created) resolves the agent-level
  // hooks BEFORE any prompt is active. A ghost there must fail the run
  // closed too — the prompt set resolving is irrelevant.
  const pkg = await pkgWith({
    agent: { hooks: ['ghost_agent_hook'] },
    prompts: { p: { name: 'p', toolDescription: 'p', model: 'm', prompt: 'You are p.', tools: [], hooks: ['real'] } },
    hooks: { real: { hook: 'after_system_message', id: 'real', execute: async () => null } },
  });
  const fm = await fakeModel([reply('hi')]);
  const r = await run(pkg, fm, newThreadDir(), 'go');
  await fm.close();
  assert.deepEqual([r.status.state, r.status.reason], ['failed', 'fatal_error']);
  assert.match(String(r.events.find((e) => e.ev === 'settled')?.detail), /ghost_agent_hook/);
});

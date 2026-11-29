// Runtime §4 (context assembly), Prompts §2 (structured prompts), Messages §4 (perspective).
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { fakeModel, newThreadDir, ok, onDisk, pkgWith, reply, run } from './run-helpers.ts';
import { hookSeam, toProviderMessages } from '../src/context.ts';

const roles = (req: Record<string, unknown>) => (req.messages as { role: string; content: unknown }[]).map((m) => `${m.role}:${typeof m.content === 'string' ? m.content : JSON.stringify(m.content)}`);

test('Runtime §4.1 / Prompts §2.3: the system prompt is interpolated (text, include, env parts)', async () => {
  const pkg = await pkgWith({
    agent: { env: { WHO: 'agent-who' } },
    prompts: {
      p: { name: 'p', toolDescription: 'p', model: 'm', tools: [], env: { WHO: 'prompt-who', ONLY_PROMPT: 'from-prompt' }, prompt: [
        { type: 'text', content: 'Hello ' }, { type: 'env', property: 'WHO' }, { type: 'text', content: '; ' },
        { type: 'include', prompt: 'shared' }, { type: 'text', content: '; ' }, { type: 'env', property: 'ONLY_PROMPT' }, { type: 'text', content: '|' }, { type: 'env', property: 'MISSING' },
      ] },
      shared: { name: 'shared', toolDescription: 's', model: 'm', prompt: [{ type: 'text', content: 'rules' }] },
    },
  });
  const fm = await fakeModel([reply('hi')]);
  await run(pkg, fm, newThreadDir(), 'go');
  await fm.close();
  // agent.env wins over prompt.env (Threads §2.3); a missing value renders as ''
  assert.equal((fm.requests[0].messages as { content: string }[])[0].content, 'Hello agent-who; rules; from-prompt|');
});

test('Runtime §4.7: without COX_MODEL_BASE_URL nothing is dispatched; the run settles failed, not running', async () => {
  const dir = newThreadDir();
  const r = await run(await pkgWith(), { base: '' } as never, dir, 'go', { env: { COX_MODEL: 'loop-model' } });
  assert.deepEqual([r.status.state, r.status.reason], ['failed', 'fatal_error']);
  assert.equal(onDisk(dir, 'thread.json').status.state, 'failed');
  assert.match(String(r.events.find((e) => e.ev === 'settled')?.detail), /COX_MODEL_BASE_URL is not set/);
});

test('Runtime §4.7: dispatch sends COX_MODEL (coxswain interpretation), the offered tools, and the system prompt first', async () => {
  const fm = await fakeModel([reply('hi')]);
  await run(await pkgWith(), fm, newThreadDir(), 'go', { env: { COX_MODEL_BASE_URL: fm.base, COX_MODEL: 'loop-model' } });
  await fm.close();
  const req = fm.requests[0] as { model: string; tools: { function: { name: string } }[] };
  assert.equal(req.model, 'loop-model');
  assert.deepEqual(req.tools.map((t) => t.function.name), ['multiply']);
  assert.deepEqual(roles(fm.requests[0]), ['system:You are p.', 'user:go']);
});

test('Runtime §4.3: the snapshot is taken at assembly; a message queued during a step is in the NEXT request, not this one', async () => {
  const pkg = await pkgWith({
    tools: { note: { description: 'n', args: null, execute: async (s: any) => { await s.queueMessage({ role: 'user', content: 'late note' }); return ok('noted'); } } },
    prompts: { p: { name: 'p', toolDescription: 'p', model: 'm', prompt: 'p', tools: ['note'] } },
  });
  const fm = await fakeModel([reply(null, [['note', {}]]), reply('done')]);
  const dir = newThreadDir();
  await run(pkg, fm, dir, 'go');
  await fm.close();
  assert.equal(roles(fm.requests[0]).some((r) => r.includes('late note')), false);
  // Runtime §9 "if active: inject before next model call"
  assert.deepEqual(roles(fm.requests[1]).slice(-1), ['user:late note']);
});

test('Runtime §4 / Messages §4: perspective: own turns are assistant, the other side is user, its tool calls are hidden', async () => {
  const pkg = await pkgWith({
    agent: { sideA: { prompt: 'p' }, sideB: { prompt: 'q' }, maxSessionTurns: 2 },
    // includePastTools: true, so ONLY the perspective rule can hide side A's tool traffic
    prompts: { q: { name: 'q', toolDescription: 'q', model: 'm', prompt: 'You are q.', tools: [], includeChat: true, includePastTools: true } },
  });
  const fm = await fakeModel([reply(null, [['multiply', { a: 2, b: 3 }]]), reply('A says 6'), reply('B replies')]);
  await run(pkg, fm, newThreadDir(), 'start');
  await fm.close();
  // the third request is side B's: side A's text is 'user', side A's tool call and result are not visible,
  // and the original side-B message 'start' is B's own (assistant)
  assert.deepEqual(roles(fm.requests[2]), ['system:You are q.', 'assistant:start', 'user:A says 6']);
});

test('Prompts §1.2 includeChat=false (coxswain interpretation): earlier turns are excluded; the current turn is kept', async () => {
  const dir = newThreadDir();
  const fm = await fakeModel([reply('first answer'), reply(null, [['multiply', { a: 1, b: 2 }]]), reply('second answer')]);
  const pkg = await pkgWith();
  await run(pkg, fm, dir, 'first question');
  await run(pkg, fm, dir, 'second question');
  await fm.close();
  assert.deepEqual(roles(fm.requests[1]), ['system:You are p.', 'user:second question']);
  assert.deepEqual(roles(fm.requests[2]).slice(1), ['user:second question', 'assistant:null', 'tool:2']);
});

test('Prompts §1.2 includeChat=true: earlier turns are included; includePastTools=false still hides their tool traffic', async () => {
  const dir = newThreadDir();
  const fm = await fakeModel([reply(null, [['multiply', { a: 1, b: 2 }]]), reply('first answer'), reply('second answer')]);
  const pkg = await pkgWith({ prompts: { p: { name: 'p', toolDescription: 'p', model: 'm', prompt: 'You are p.', tools: ['multiply'], includeChat: true } } });
  await run(pkg, fm, dir, 'first question');
  await run(pkg, fm, dir, 'second question');
  await fm.close();
  assert.deepEqual(roles(fm.requests[2]), ['system:You are p.', 'user:first question', 'assistant:first answer', 'user:second question']);
});

test('Prompts §1.2 includePastTools=true: tool traffic of earlier turns is included', async () => {
  const dir = newThreadDir();
  const fm = await fakeModel([reply(null, [['multiply', { a: 1, b: 2 }]]), reply('first answer'), reply('second answer')]);
  const pkg = await pkgWith({ prompts: { p: { name: 'p', toolDescription: 'p', model: 'm', prompt: 'You are p.', tools: ['multiply'], includeChat: true, includePastTools: true } } });
  await run(pkg, fm, dir, 'first question');
  await run(pkg, fm, dir, 'second question');
  await fm.close();
  assert.deepEqual(roles(fm.requests[2]), ['system:You are p.', 'user:first question', 'assistant:null', 'tool:2', 'assistant:first answer', 'user:second question']);
});

test('Runtime §4.2/§4.4/§4.6: the three hook positions are seams called in order on every assembly (SA3 fills them)', async () => {
  const calls: string[] = [];
  const saved = { ...hookSeam };
  hookSeam.after_system_message = async (m) => { calls.push('after_system_message'); return m; };
  hookSeam.filter_messages = async (s) => { calls.push('filter_messages'); return s; };
  hookSeam.prefilter_llm_history = async (h) => { calls.push('prefilter_llm_history'); return h; };
  try {
    const fm = await fakeModel([reply(null, [['multiply', { a: 1, b: 2 }]]), reply('ok')]);
    await run(await pkgWith(), fm, newThreadDir(), 'go');
    await fm.close();
  } finally {
    Object.assign(hookSeam, saved);
  }
  assert.deepEqual(calls, ['after_system_message', 'filter_messages', 'prefilter_llm_history', 'after_system_message', 'filter_messages', 'prefilter_llm_history']);
});

test('Execution State §2.2: what filter_messages returns stays in the request; persisted history is unchanged', async () => {
  const saved = { ...hookSeam };
  // mutate the snapshot IN PLACE: only a real copy keeps the persisted history unchanged
  hookSeam.filter_messages = async (s) => { for (const m of s) if (m.content) m.content = `[filtered] ${m.content}`; return s; };
  const dir = newThreadDir();
  try {
    const fm = await fakeModel([reply('ok')]);
    await run(await pkgWith(), fm, dir, 'go');
    await fm.close();
    assert.deepEqual(roles(fm.requests[0]).slice(1), ['user:[filtered] go']);
  } finally {
    Object.assign(hookSeam, saved);
  }
  assert.equal(onDisk(dir, 'messages.json')[0].content, 'go');
});

test('Runtime §4.5: stored system messages are not sent (the rendered prompt replaces them)', () => {
  const out = toProviderMessages([{ id: '1', role: 'system', content: 'old', created_at: 1, metadata: { side: 'a' } }, { id: '2', role: 'user', content: 'hi', created_at: 2, metadata: { side: 'b' } }], { side: 'a', turnStart: 0, includeChat: false, includePastTools: false });
  assert.deepEqual(out, [{ role: 'user', content: 'hi' }]);
});

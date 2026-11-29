// Agents §4 / Runtime §6: stop conditions, in order; Execution State §4.2 reason codes.
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { z } from 'zod';
import { fakeModel, newThreadDir, ok, onDisk, pkgWith, reply, run } from './run-helpers.ts';

const finishTools = {
  finish: { description: 'f', args: z.object({ answer: z.string() }), execute: async () => ok('finished') },
  give_up: { description: 'g', args: z.object({ why: z.string() }), execute: async () => ok('gave up') },
  done: { description: 'd', args: z.object({ text: z.string() }), execute: async () => ok('done-result') },
};
const prompt = (extra: Record<string, unknown> = {}) => ({ p: { name: 'p', toolDescription: 'p', model: 'm', prompt: 'p', tools: ['multiply', 'finish', 'give_up', 'done'], ...extra } });

test('Agents §4.3: stopOnResponse (default true): a text response with no tool calls ends the turn', async () => {
  const fm = await fakeModel([reply('just text')]);
  const r = await run(await pkgWith(), fm, newThreadDir(), 'go');
  await fm.close();
  assert.deepEqual([r.status.state, r.status.reason, r.answer, fm.requests.length], ['idle', 'stop_on_response', 'just text', 1]);
});

test('Agents §4.2: stopTool ends the turn when called; stopToolResponseProperty extracts the answer', async () => {
  const pkg = await pkgWith({ agent: { sideA: { prompt: 'p', stopTool: 'done', stopToolResponseProperty: 'text' } }, tools: finishTools, prompts: prompt() });
  const fm = await fakeModel([reply(null, [['multiply', { a: 2, b: 2 }]]), reply(null, [['done', { text: 'the answer is 4' }]]), reply('never asked')]);
  const r = await run(pkg, fm, newThreadDir(), 'go');
  await fm.close();
  assert.deepEqual([r.status.reason, r.answer, fm.requests.length], ['stop_tool', 'the answer is 4', 2]);
});

test('Agents §4.2: stopTool without a response property answers with the tool result', async () => {
  const pkg = await pkgWith({ agent: { sideA: { prompt: 'p', stopTool: 'done' } }, tools: finishTools, prompts: prompt() });
  const fm = await fakeModel([reply(null, [['done', { text: 'x' }]])]);
  const r = await run(pkg, fm, newThreadDir(), 'go');
  await fm.close();
  assert.deepEqual([r.status.reason, r.answer], ['stop_tool', 'done-result']);
});

test('Agents §4.1: sessionStop ends the session successfully, messageProperty is the answer', async () => {
  const pkg = await pkgWith({ agent: { sideA: { prompt: 'p', sessionStop: { name: 'finish', messageProperty: 'answer' } } }, tools: finishTools, prompts: prompt() });
  const fm = await fakeModel([reply(null, [['finish', { answer: 'all done' }]])]);
  const r = await run(pkg, fm, newThreadDir(), 'go');
  await fm.close();
  assert.deepEqual([r.status.state, r.status.reason, r.answer], ['idle', 'session_stop', 'all done']);
});

test('Agents §4.1: sessionFail ends the session as failed (Execution State §4.2 session_fail)', async () => {
  const pkg = await pkgWith({ agent: { sideA: { prompt: 'p', sessionFail: { name: 'give_up', messageProperty: 'why' } } }, tools: finishTools, prompts: prompt() });
  const fm = await fakeModel([reply(null, [['give_up', { why: 'impossible' }]])]);
  const dir = newThreadDir();
  const r = await run(pkg, fm, dir, 'go');
  await fm.close();
  assert.deepEqual([r.status.state, r.status.reason, r.answer], ['failed', 'session_fail', 'impossible']);
  assert.equal(onDisk(dir, 'thread.json').status.reason, 'session_fail');
});

test('Agents §4 order: a session binding wins over stopTool in the same step', async () => {
  const pkg = await pkgWith({ agent: { sideA: { prompt: 'p', stopTool: 'done', sessionStop: { name: 'finish', messageProperty: 'answer' } } }, tools: finishTools, prompts: prompt() });
  const fm = await fakeModel([reply(null, [['done', { text: 'from stop tool' }], ['finish', { answer: 'from session' }]])]);
  const r = await run(pkg, fm, newThreadDir(), 'go');
  await fm.close();
  assert.deepEqual([r.status.reason, r.answer], ['session_stop', 'from session']);
});

test('Agents §4 order: sessionFail is checked with sessionStop, before stopTool', async () => {
  const pkg = await pkgWith({ agent: { sideA: { prompt: 'p', stopTool: 'done', sessionFail: { name: 'give_up' } } }, tools: finishTools, prompts: prompt() });
  const fm = await fakeModel([reply(null, [['done', { text: 'x' }], ['give_up', { why: 'y' }]])]);
  const r = await run(pkg, fm, newThreadDir(), 'go');
  await fm.close();
  assert.deepEqual([r.status.state, r.status.reason], ['failed', 'session_fail']);
});

test('Agents §4 order: stopTool wins over stopOnResponse when a step has text and the stop tool', async () => {
  const pkg = await pkgWith({ agent: { sideA: { prompt: 'p', stopTool: 'done' } }, tools: finishTools, prompts: prompt() });
  const fm = await fakeModel([reply('some text', [['done', { text: 'x' }]])]);
  const r = await run(pkg, fm, newThreadDir(), 'go');
  await fm.close();
  assert.equal(r.status.reason, 'stop_tool');
});

test('Agents §4.4: maxSteps caps the side turn (max_side_steps); stopOnResponse=false keeps it stepping', async () => {
  const pkg = await pkgWith({ agent: { sideA: { prompt: 'p', stopOnResponse: false, maxSteps: 3 } } });
  const fm = await fakeModel([reply('one'), reply('two'), reply('three'), reply('four')]);
  const r = await run(pkg, fm, newThreadDir(), 'go');
  await fm.close();
  assert.deepEqual([r.status.state, r.status.reason, fm.requests.length, r.answer], ['idle', 'max_side_steps', 3, 'three']);
});

test('Agents §4.4: maxSessionTurns caps the session (max_session_turns) for two prompt sides', async () => {
  const pkg = await pkgWith({ agent: { sideA: { prompt: 'p' }, sideB: { prompt: 'p' }, maxSessionTurns: 3 } });
  const fm = await fakeModel([reply('a1'), reply('b1'), reply('a2'), reply('b2')]);
  const dir = newThreadDir();
  const r = await run(pkg, fm, dir, 'go');
  await fm.close();
  assert.deepEqual([r.status.reason, fm.requests.length], ['max_session_turns', 3]);
  assert.equal(onDisk(dir, 'thread.json').counters.sessionTurns, 3);
});

test('Runtime §6: the runtime hard cap stops a flow (max_total_steps)', async () => {
  const pkg = await pkgWith({ agent: { sideA: { prompt: 'p', stopOnResponse: false } } });
  // 6 replies then a 500: without the cap the run ends in step_error, not an endless loop
  const fm = await fakeModel([...Array.from({ length: 6 }, (_, i) => reply(`r${i}`)), { status: 500 }]);
  const r = await run(pkg, fm, newThreadDir(), 'go', { maxTotalSteps: 4 });
  await fm.close();
  assert.deepEqual([r.status.reason, fm.requests.length], ['max_total_steps', 4]);
});

test('Execution State §3: state.execution.stop() stops the loop after the current tool (aborted)', async () => {
  const pkg = await pkgWith({
    tools: { halt: { description: 'h', args: null, execute: async (s: any) => { s.execution.stop(); return ok('halting'); } } },
    prompts: { p: { name: 'p', toolDescription: 'p', model: 'm', prompt: 'p', tools: ['halt', 'multiply'] } },
  });
  const fm = await fakeModel([reply(null, [['halt', {}], ['multiply', { a: 1, b: 1 }]]), reply('never')]);
  const dir = newThreadDir();
  const r = await run(pkg, fm, dir, 'go');
  await fm.close();
  assert.deepEqual([r.status.reason, fm.requests.length], ['aborted', 1]);
  // the second tool call did not run
  assert.equal(onDisk(dir, 'messages.json').filter((m: { role: string }) => m.role === 'tool').length, 1);
});

test('Execution State §2: a tool sees execution state (flowId, side, step counts, live history)', async () => {
  let seen: Record<string, unknown> = {};
  const pkg = await pkgWith({
    tools: { peek: { description: 'p', args: null, execute: async (s: any) => { seen = { flowId: typeof s.execution.flowId, side: s.execution.currentSide, steps: s.execution.stepCount, history: s.execution.messageHistory.length, status: (await s.status()).state }; return ok('x'); } } },
    prompts: { p: { name: 'p', toolDescription: 'p', model: 'm', prompt: 'p', tools: ['peek'] } },
  });
  const fm = await fakeModel([reply(null, [['peek', {}]]), reply('ok')]);
  await run(pkg, fm, newThreadDir(), 'go');
  await fm.close();
  assert.deepEqual(seen, { flowId: 'string', side: 'a', steps: 1, history: 2, status: 'running' });
});

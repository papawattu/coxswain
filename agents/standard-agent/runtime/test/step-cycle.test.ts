// Runtime §3 (step cycle), §1/§16 (persist before advancing), §5 (tools),
// Tools §2.1 (uses) and §9 (args validated, errors are results).
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { z } from 'zod';
import { fakeModel, newThreadDir, ok, onDisk, pkgWith, reply, run, shape } from './run-helpers.ts';

test('Runtime §3: one cycle runs in order: drain, assemble, call, persist response, tools, persist results, stop', async () => {
  const fm = await fakeModel([reply(null, [['multiply', { a: 17, b: 23 }]]), reply('391')]);
  const dir = newThreadDir();
  const r = await run(await pkgWith(), fm, dir, 'What is 17 times 23?');
  await fm.close();
  assert.deepEqual(r.status.state, 'idle');
  assert.equal(r.status.reason, 'stop_on_response');
  assert.equal(r.answer, '391');
  assert.deepEqual(shape(onDisk(dir, 'messages.json')), [
    'user(b) What is 17 times 23?', // 1. drained from the queue
    'assistant(a) calls[multiply]', // 4. the response, persisted
    'tool(a) multiply=success:391', // 6. the result, persisted
    'assistant(a) 391',
  ]);
  // 2./3. the second model call saw the persisted tool result
  const second = fm.requests[1].messages as { role: string; content: unknown }[];
  assert.deepEqual(second.map((m) => m.role), ['system', 'user', 'assistant', 'tool']);
  assert.equal(second[3].content, '391');
  assert.deepEqual(onDisk(dir, 'queue.json'), []);
});

test('Runtime §1/§16: the response is persisted BEFORE tools run, and each result BEFORE the next model call', async () => {
  const dir = newThreadDir();
  const seenByTool: string[][] = [];
  const pkg = await pkgWith({
    tools: { look: { description: 'look', args: null, execute: async () => { seenByTool.push(shape(onDisk(dir, 'messages.json'))); return ok('seen'); } } },
    prompts: { p: { name: 'p', toolDescription: 'p', model: 'm', prompt: 'p', tools: ['look'] } },
  });
  const fm = await fakeModel([reply(null, [['look', {}]]), reply('done')]);
  const onDiskAtCall: string[][] = [];
  fm.onRequest = () => { onDiskAtCall.push(shape(onDisk(dir, 'messages.json') ?? [])); };
  await run(pkg, fm, dir, 'go');
  await fm.close();
  assert.deepEqual(seenByTool, [['user(b) go', 'assistant(a) calls[look]']]);
  assert.deepEqual(onDiskAtCall, [
    ['user(b) go'],
    ['user(b) go', 'assistant(a) calls[look]', 'tool(a) look=success:seen'],
  ]);
});

test('Runtime §5.1: tool calls execute sequentially, in the returned order, never concurrently', async () => {
  const order: string[] = [];
  let inFlight = 0;
  let maxInFlight = 0;
  const slow = (name: string) => ({
    description: name, args: null,
    execute: async () => {
      inFlight++; maxInFlight = Math.max(maxInFlight, inFlight); order.push(`start ${name}`);
      await new Promise((r) => setTimeout(r, 15 - name.length));
      order.push(`end ${name}`); inFlight--; return ok(name);
    },
  });
  const pkg = await pkgWith({ tools: { t1: slow('t1'), t22: slow('t22'), t333: slow('t333') }, prompts: { p: { name: 'p', toolDescription: 'p', model: 'm', prompt: 'p', tools: ['t1', 't22', 't333'] } } });
  const fm = await fakeModel([reply(null, [['t333', {}], ['t1', {}], ['t22', {}]]), reply('ok')]);
  const dir = newThreadDir();
  await run(pkg, fm, dir, 'go');
  await fm.close();
  assert.deepEqual(order, ['start t333', 'end t333', 'start t1', 'end t1', 'start t22', 'end t22']);
  assert.equal(maxInFlight, 1);
  assert.deepEqual(shape(onDisk(dir, 'messages.json')).slice(2, 5), ['tool(a) t333=success:t333', 'tool(a) t1=success:t1', 'tool(a) t22=success:t22']);
});

test('Runtime §5.2: a tool that throws becomes a persisted error result; the loop goes on', async () => {
  const pkg = await pkgWith({ tools: { boom: { description: 'boom', args: null, execute: async () => { throw new Error('kaput'); } } }, prompts: { p: { name: 'p', toolDescription: 'p', model: 'm', prompt: 'p', tools: ['boom'] } } });
  const fm = await fakeModel([reply(null, [['boom', {}]]), reply('recovered')]);
  const dir = newThreadDir();
  const r = await run(pkg, fm, dir, 'go');
  await fm.close();
  assert.equal(r.status.state, 'idle');
  assert.equal(r.answer, 'recovered');
  const tool = onDisk(dir, 'messages.json')[2];
  assert.equal(tool.tool_status, 'error');
  assert.equal(tool.content, 'kaput');
  assert.equal(tool.metadata.error_code, 'tool_threw');
  // and the model saw it as an error result
  assert.deepEqual((fm.requests[1].messages as Record<string, unknown>[])[3], { role: 'tool', tool_call_id: tool.tool_call_id, content: 'Error: kaput' });
});

test('Runtime §5.2: a tool that returns something other than a ToolResult is an error result', async () => {
  const pkg = await pkgWith({ tools: { bad: { description: 'bad', args: null, execute: async () => 42 } }, prompts: { p: { name: 'p', toolDescription: 'p', model: 'm', prompt: 'p', tools: ['bad'] } } });
  const fm = await fakeModel([reply(null, [['bad', {}]]), reply('ok')]);
  const dir = newThreadDir();
  await run(pkg, fm, dir, 'go');
  await fm.close();
  assert.equal(onDisk(dir, 'messages.json')[2].metadata.error_code, 'invalid_result');
});

test('Tools §9: args are validated against the schema; invalid args never reach execute', async () => {
  let called = 0;
  const pkg = await pkgWith({ tools: { multiply: { description: 'm', args: z.object({ a: z.number().int(), b: z.number().int() }), execute: async () => { called++; return ok('x'); } } } });
  const fm = await fakeModel([reply(null, [['multiply', { a: 'seventeen', b: 23 }]]), reply('ok')]);
  const dir = newThreadDir();
  await run(pkg, fm, dir, 'go');
  await fm.close();
  const tool = onDisk(dir, 'messages.json')[2];
  assert.equal(called, 0);
  assert.equal(tool.tool_status, 'error');
  assert.equal(tool.metadata.error_code, 'invalid_arguments');
  assert.match(tool.content, /a: /);
});

test('Tools §9: arguments that are not a JSON object are an error result', async () => {
  const fm = await fakeModel([
    { choices: [{ message: { content: null, tool_calls: [{ id: 'c1', type: 'function', function: { name: 'multiply', arguments: '{"a":' } }] }, finish_reason: 'tool_calls' }] },
    reply('ok'),
  ]);
  const dir = newThreadDir();
  await run(await pkgWith(), fm, dir, 'go');
  await fm.close();
  const tool = onDisk(dir, 'messages.json')[2];
  assert.equal(tool.metadata.error_code, 'invalid_arguments');
  assert.match(tool.content, /not a JSON object: \{"a":/);
});

test('Runtime §5: a tool the prompt does not offer is an error result, not a call', async () => {
  let called = 0;
  const pkg = await pkgWith({ tools: { secret: { description: 's', args: null, execute: async () => { called++; return ok('x'); } } } });
  const fm = await fakeModel([reply(null, [['secret', {}]]), reply('ok')]);
  const dir = newThreadDir();
  await run(pkg, fm, dir, 'go');
  await fm.close();
  assert.equal(called, 0);
  assert.equal(onDisk(dir, 'messages.json')[2].metadata.error_code, 'tool_not_available');
});

test('Runtime §5.3 seam: a prompt tool or agent handoff returns an error result naming SA5', async () => {
  const pkg = await pkgWith({ prompts: { p: { name: 'p', toolDescription: 'p', model: 'm', prompt: 'p', tools: ['q', 'a'] }, q: { name: 'q', toolDescription: 'q', model: 'm', prompt: 'q' } } });
  const fm = await fakeModel([reply(null, [['q', {}], ['a', {}]]), reply('ok')]);
  const dir = newThreadDir();
  await run(pkg, fm, dir, 'go');
  await fm.close();
  const [q, a] = onDisk(dir, 'messages.json').slice(2, 4);
  assert.match(q.content, /prompt tool.*SA5/);
  assert.match(a.content, /handoff.*SA5/);
});

// Tools §2.1: when `uses` is supplied, queueTool throws and invokeTool returns an error for a target outside it.
function usesPkg(uses: string[] | undefined, body: (state: any) => Promise<unknown>) {
  return pkgWith({
    tools: {
      caller: { description: 'c', args: null, ...(uses ? { uses } : {}), execute: async (state: any) => ok(String(await body(state))) },
      allowed: { description: 'x', args: null, execute: async () => ok('allowed-ran') },
      other: { description: 'x', args: null, execute: async () => ok('other-ran') },
    },
    prompts: { p: { name: 'p', toolDescription: 'p', model: 'm', prompt: 'p', tools: ['caller'] } },
  });
}

test('Tools §2.1: invokeTool of a target outside uses returns an error result; inside uses runs it', async () => {
  const fm = await fakeModel([reply(null, [['caller', {}]]), reply('ok')]);
  const dir = newThreadDir();
  await run(await usesPkg(['allowed'], async (s) => {
    const no = await s.invokeTool('other', {});
    const yes = await s.invokeTool('allowed', {});
    return `${no.status}:${no.error_code}|${yes.status}:${yes.result}`;
  }), fm, dir, 'go');
  await fm.close();
  assert.equal(onDisk(dir, 'messages.json')[2].content, 'error:uses_violation|success:allowed-ran');
});

test('Tools §2.1: queueTool of a target outside uses throws', async () => {
  const fm = await fakeModel([reply(null, [['caller', {}]]), reply('ok')]);
  const dir = newThreadDir();
  await run(await usesPkg(['allowed'], async (s) => {
    try { s.queueTool('other', {}); return 'no throw'; } catch (e) { return `threw: ${(e as Error).message}`; }
  }), fm, dir, 'go');
  await fm.close();
  assert.match(onDisk(dir, 'messages.json')[2].content, /^threw: .*not in its uses list/);
});

test('Tools §2.1: an empty uses list permits no targets; an omitted one permits any', async () => {
  for (const [uses, want] of [[[], 'error'], [undefined, 'success']] as const) {
    const fm = await fakeModel([reply(null, [['caller', {}]]), reply('ok')]);
    const dir = newThreadDir();
    await run(await usesPkg(uses as string[] | undefined, async (s) => (await s.invokeTool('other', {})).status), fm, dir, 'go');
    await fm.close();
    assert.equal(onDisk(dir, 'messages.json')[2].content, want, `uses=${JSON.stringify(uses)}`);
  }
});

test('Tools §2.1: a qualified name of the own package matches a local uses entry', async () => {
  const fm = await fakeModel([reply(null, [['caller', {}]]), reply('ok')]);
  const dir = newThreadDir();
  await run(await usesPkg(['allowed'], async (s) => (await s.invokeTool('pkg/allowed', {})).result), fm, dir, 'go');
  await fm.close();
  assert.equal(onDisk(dir, 'messages.json')[2].content, 'allowed-ran');
});

test('Threads §3.1 + Runtime §9: a queued tool runs at the next step drain and is persisted as a call/result pair', async () => {
  const fm = await fakeModel([reply(null, [['caller', {}]]), reply('ok')]);
  const dir = newThreadDir();
  await run(await usesPkg(['allowed'], async (s) => { s.queueTool('allowed', {}); return 'queued'; }), fm, dir, 'go');
  await fm.close();
  assert.deepEqual(shape(onDisk(dir, 'messages.json')), [
    'user(b) go',
    'assistant(a) calls[caller]',
    'tool(a) caller=success:queued',
    'assistant(a) calls[allowed]', // drained before the second model call
    'tool(a) allowed=success:allowed-ran',
    'assistant(a) ok',
  ]);
  assert.equal(onDisk(dir, 'messages.json')[3].metadata.queued, true);
  // the second model call saw the queued tool's result
  assert.deepEqual((fm.requests[1].messages as Record<string, unknown>[]).map((m) => m.role), ['system', 'user', 'assistant', 'tool', 'assistant', 'tool']);
});

test('Threads §1.2: a ThreadState method of a later slice throws, naming the slice', async () => {
  const fm = await fakeModel([reply(null, [['caller', {}]]), reply('ok')]);
  const dir = newThreadDir();
  await run(await usesPkg(undefined, async (s) => { try { s.runCode('1'); return 'no'; } catch (e) { return (e as Error).message; } }), fm, dir, 'go');
  await fm.close();
  assert.match(onDisk(dir, 'messages.json')[2].content, /runCode is not available yet \(SA4\)/);
});

test('Runtime §3: a model error settles the run failed/step_error, the thread is not left running', async () => {
  const fm = await fakeModel([{ status: 500 }]);
  const dir = newThreadDir();
  const r = await run(await pkgWith(), fm, dir, 'go');
  await fm.close();
  assert.equal(r.status.state, 'failed');
  assert.equal(r.status.reason, 'step_error');
  assert.equal(onDisk(dir, 'thread.json').status.state, 'failed');
});

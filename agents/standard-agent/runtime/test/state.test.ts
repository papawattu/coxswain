// Runtime §1/§16 persistence, §9 durable FIFO queue, §11 one flow per thread,
// Execution State §4 run status (persisted, since, execution_lost).
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { readdirSync, writeFileSync } from 'node:fs';
import { hostname } from 'node:os';
import { join } from 'node:path';
import { fakeModel, newThreadDir, onDisk, pkgWith, reply, run, shape } from './run-helpers.ts';
import { procStart, ThreadBusyError, ThreadStore, writeFileAtomic } from '../src/store.ts';
import { setStatus } from '../src/run.ts';

test('Runtime §1: a later run resumes the thread: same id, history kept, counters carried', async () => {
  const dir = newThreadDir();
  const pkg = await pkgWith({ prompts: { p: { name: 'p', toolDescription: 'p', model: 'm', prompt: 'p', tools: [], includeChat: true } } });
  const fm = await fakeModel([reply('one'), reply('two')]);
  await run(pkg, fm, dir, 'first');
  const id = onDisk(dir, 'thread.json').threadId;
  await run(pkg, fm, dir, 'second');
  await fm.close();
  const t = onDisk(dir, 'thread.json');
  assert.equal(t.threadId, id);
  assert.equal(t.counters.stepCount, 2);
  assert.deepEqual(shape(onDisk(dir, 'messages.json')), ['user(b) first', 'assistant(a) one', 'user(b) second', 'assistant(a) two']);
});

test('Runtime §9: queued messages are durable and drained in FIFO order', async () => {
  const dir = newThreadDir();
  const store = new ThreadStore(dir);
  const msg = (id: string, content: string) => ({ kind: 'message' as const, message: { id, role: 'user' as const, content, created_at: 1, status: 'pending' as const, metadata: { side: 'b' } } });
  store.writeQueue([msg('q1', 'one'), msg('q2', 'two'), msg('q3', 'three')]);
  const fm = await fakeModel([reply('ok')]);
  await run(await pkgWith(), fm, dir, undefined);
  await fm.close();
  assert.deepEqual(shape(onDisk(dir, 'messages.json')).slice(0, 3), ['user(b) one', 'user(b) two', 'user(b) three']);
  assert.deepEqual(onDisk(dir, 'queue.json'), []);
  assert.equal(onDisk(dir, 'messages.json')[0].status, 'completed');
});

test('Runtime §9: the input is queued durably before the flow starts (a failed run leaves it in the history)', async () => {
  const dir = newThreadDir();
  const fm = await fakeModel([{ status: 500 }]);
  await run(await pkgWith(), fm, dir, 'keep me');
  await fm.close();
  assert.deepEqual(shape(onDisk(dir, 'messages.json')), ['user(b) keep me']);
});

test('Runtime §9: a queued message already persisted (crash between append and dequeue) is not duplicated', async () => {
  const dir = newThreadDir();
  const store = new ThreadStore(dir);
  const m = { id: 'dup', role: 'user' as const, content: 'once', created_at: 1, status: 'completed' as const, metadata: { side: 'b' } };
  store.writeMessages([m]);
  store.writeQueue([{ kind: 'message', message: { ...m, status: 'pending' } }]);
  const fm = await fakeModel([reply('ok')]);
  await run(await pkgWith(), fm, dir, undefined);
  await fm.close();
  assert.equal(onDisk(dir, 'messages.json').filter((x: { id: string }) => x.id === 'dup').length, 1);
});

test('Runtime §9: nothing queued and no input: no flow runs, status is untouched', async () => {
  const dir = newThreadDir();
  const fm = await fakeModel([]);
  const r = await run(await pkgWith(), fm, dir, undefined);
  await fm.close();
  assert.equal(r.idleNoWork, true);
  assert.equal(fm.requests.length, 0);
  assert.deepEqual(onDisk(dir, 'thread.json').status, { state: 'idle', since: 0, reason: null });
});

test('Execution State §4.3: the status is running during the flow and persisted; settled after', async () => {
  const dir = newThreadDir();
  const fm = await fakeModel([reply('ok')]);
  let during: unknown;
  fm.onRequest = () => { during = onDisk(dir, 'thread.json').status; };
  const r = await run(await pkgWith(), fm, dir, 'go');
  await fm.close();
  assert.equal((during as { state: string }).state, 'running');
  assert.equal((during as { reason: unknown }).reason, null);
  assert.deepEqual(onDisk(dir, 'thread.json').status, r.status);
  assert.equal(r.status.state, 'idle');
});

test('Execution State §4.3: since changes only when state or reason changes', async () => {
  const dir = newThreadDir();
  const fm = await fakeModel([reply('a'), reply('b')]);
  const pkg = await pkgWith();
  const r1 = await run(pkg, fm, dir, 'one');
  // a flow that settles with the same state and reason still went through running: since moves
  const r2 = await run(pkg, fm, dir, 'two');
  assert.ok(r2.status.since > r1.status.since);
  // no transition (nothing to run): since is unchanged
  const r3 = await run(pkg, fm, dir, undefined);
  await fm.close();
  assert.equal(r3.idleNoWork, true);
  assert.equal(onDisk(dir, 'thread.json').status.since, r2.status.since);
});

test('Execution State §4.3: a thread left running by a gone executor settles failed/execution_lost, then recovers', async () => {
  const dir = newThreadDir();
  const fm = await fakeModel([reply('first'), reply('recovered')]);
  const pkg = await pkgWith();
  await run(pkg, fm, dir, 'one');
  // Simulate a crash: status running and a lock held by a process that no longer exists.
  const t = onDisk(dir, 'thread.json');
  writeFileSync(join(dir, 'thread.json'), JSON.stringify({ ...t, status: { state: 'running', since: t.status.since + 1, reason: null } }));
  writeFileSync(join(dir, 'lock'), JSON.stringify({ pid: 2 ** 22 + 7, host: hostname(), procStart: '1', flowId: 'dead' }));
  const r = await run(pkg, fm, dir, 'two');
  await fm.close();
  assert.deepEqual(r.events.find((e) => e.ev === 'execution_lost')?.via, 'stale lock');
  assert.equal(r.status.state, 'idle');
  assert.equal(r.answer, 'recovered');
});

test('Execution State §4.3: execution_lost is recorded on the thread before the recovery run sets running', async () => {
  const dir = newThreadDir();
  const fm = await fakeModel([reply('first'), reply('recovered')]);
  const pkg = await pkgWith();
  await run(pkg, fm, dir, 'one');
  const t = onDisk(dir, 'thread.json');
  writeFileSync(join(dir, 'thread.json'), JSON.stringify({ ...t, status: { state: 'running', since: t.status.since + 1, reason: null } }));
  let statusAtCall: unknown;
  let lostSince = 0;
  // the thread record as the model call sees it: running again, after an execution_lost transition
  fm.onRequest = (_b, n) => { if (n === 2) statusAtCall = onDisk(dir, 'thread.json').status; };
  const r = await run(pkg, fm, dir, 'two');
  await fm.close();
  const lost = r.events.find((e) => e.ev === 'execution_lost');
  assert.ok(lost, 'no execution_lost event');
  assert.equal((statusAtCall as { state: string }).state, 'running');
  lostSince = (statusAtCall as { since: number }).since;
  assert.ok(lostSince > t.status.since + 1);
});

test('Runtime §11: a second concurrent flow on the same thread is refused', async () => {
  const dir = newThreadDir();
  const fm = await fakeModel(['hang']);
  const pkg = await pkgWith();
  const ac = new AbortController();
  let started!: () => void;
  const isStarted = new Promise<void>((r) => (started = r));
  fm.onRequest = () => started();
  const first = run(pkg, fm, dir, 'one', { signal: ac.signal });
  await isStarted;
  await assert.rejects(run(pkg, fm, dir, 'two'), (e) => e instanceof ThreadBusyError && /one flow per thread/.test(e.message));
  ac.abort();
  const r1 = await first;
  await fm.close();
  assert.deepEqual([r1.status.state, r1.status.reason], ['idle', 'aborted']);
  // the refused flow queued nothing and ran nothing
  assert.equal(fm.requests.length, 1);
});

test('Runtime §11: cross-thread concurrency is allowed', async () => {
  const fm = await fakeModel([reply('a'), reply('b')]);
  const pkg = await pkgWith();
  const [a, b] = await Promise.all([run(pkg, fm, newThreadDir(), 'x'), run(pkg, fm, newThreadDir(), 'y')]);
  await fm.close();
  assert.deepEqual([a.status.state, b.status.state], ['idle', 'idle']);
});

test('Runtime §11: the lock is released when the flow ends, also when it fails', async () => {
  const dir = newThreadDir();
  const fm = await fakeModel([{ status: 500 }, reply('ok')]);
  const pkg = await pkgWith();
  await run(pkg, fm, dir, 'one');
  assert.equal(readdirSync(dir).includes('lock'), false);
  const r = await run(pkg, fm, dir, 'two');
  await fm.close();
  assert.equal(r.status.state, 'idle');
});

test('Runtime §11: a lock held by a live process on this host is not stale', () => {
  const dir = newThreadDir();
  const store = new ThreadStore(dir);
  assert.equal(store.acquire('f1'), 'acquired');
  assert.throws(() => new ThreadStore(dir).acquire('f2'), ThreadBusyError);
  store.release();
  assert.equal(new ThreadStore(dir).acquire('f3'), 'acquired');
});

test('Runtime §11: a lock from another host, or a reused pid with another start time, is stale', () => {
  // each case differs from a live lock in exactly one field
  for (const lock of [{ pid: process.pid, host: 'other-host', procStart: procStart(process.pid), flowId: 'f' }, { pid: process.pid, host: hostname(), procStart: 'not-my-start', flowId: 'f' }]) {
    const dir = newThreadDir();
    writeFileSync(join(dir, 'lock'), JSON.stringify(lock));
    assert.equal(new ThreadStore(dir).acquire('me'), 'stale', JSON.stringify(lock));
  }
});

test('Runtime §1 crash safety: an atomic write replaces the file whole and leaves no temp file', () => {
  const dir = newThreadDir();
  const f = join(dir, 'x.json');
  writeFileAtomic(f, '{"v":1}');
  writeFileAtomic(f, '{"v":2}');
  assert.deepEqual(readdirSync(dir), ['x.json']);
  assert.equal(onDisk(dir, 'x.json' as never).v, 2);
});

test('Execution State §4.3: a flow that cannot run (a handler side, SA6) still settles failed, never left running', async () => {
  const dir = newThreadDir();
  const pkg = await pkgWith({ agent: { sideA: { handler: 'h' } } });
  const fm = await fakeModel([]);
  const r = await run(pkg, fm, dir, 'go');
  await fm.close();
  assert.deepEqual([r.status.state, r.status.reason], ['failed', 'fatal_error']);
  assert.equal(onDisk(dir, 'thread.json').status.state, 'failed');
  assert.match(String(r.events.find((e) => e.ev === 'settled')?.detail), /handler sides are SA6/);
});

test('Execution State §4.3: setStatus with the same state and reason keeps since and does not rewrite the thread', () => {
  const dir = newThreadDir();
  const store = new ThreadStore(dir);
  const t = { threadId: 't', agentId: 'a', createdAt: 1, status: { state: 'idle' as const, since: 5, reason: 'stop_on_response' }, counters: { stepCount: 0, sideAStepCount: 0, sideBStepCount: 0, sessionTurns: 0 }, nextSide: 'a' as const, turnStart: 0 };
  setStatus(store, t, 'idle', 'stop_on_response');
  assert.equal(t.status.since, 5);
  assert.equal(onDisk(dir, 'thread.json'), undefined);
  setStatus(store, t, 'idle', 'max_side_steps');
  assert.ok(t.status.since > 5);
  assert.equal(onDisk(dir, 'thread.json').status.reason, 'max_side_steps');
});

// The runtime CLI as the CLIEngine runs it (D152 (a); runner/cli_engine.go):
// a subprocess of the built dist/runtime.mjs, the answer on stdout, exit codes
// the engine maps, and SIGTERM to the process group.
import { test, after } from 'node:test';
import assert from 'node:assert/strict';
import { spawn, type ChildProcess } from 'node:child_process';
import { existsSync, mkdtempSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { fileURLToPath } from 'node:url';
import { build } from 'esbuild';
import { EXIT } from '../src/cli.ts';
import { packFixture } from './helpers.ts';
import { fakeModel, newThreadDir, onDisk, reply, shape, type FakeModel } from './run-helpers.ts';

const runtime = join(mkdtempSync(join(tmpdir(), 'sa1b-cli-')), 'runtime.mjs');
// Top-level setup (not a before hook): a before hook does not run when a name
// pattern filters out every test in this file, but after does.
// The same build as `npm run build`, to a temp path.
await build({ entryPoints: [fileURLToPath(new URL('../src/cli.ts', import.meta.url))], bundle: true, platform: 'node', format: 'esm', target: 'node24', outfile: runtime, logLevel: 'silent' });
const bundle = await packFixture('hello');
const fm: FakeModel = await fakeModel([]);
// A child left running by a failed assertion would keep this file alive; kill its group after the tests.
const children = new Set<ChildProcess>();
after(() => {
  for (const c of children) if (c.exitCode === null && c.signalCode === null) try { process.kill(-c.pid!, 'SIGKILL'); } catch { /* gone */ }
});

interface Ran { code: number | null; signal: NodeJS.Signals | null; stdout: string; stderr: string }
function start(args: string[], env: Record<string, string> = {}): { child: ChildProcess; done: Promise<Ran> } {
  // detached: the child leads its own process group, as the CLIEngine runs it (Setpgid).
  const child = spawn(process.execPath, [runtime, ...args], { env: { PATH: process.env.PATH ?? '', COX_MODEL_BASE_URL: fm.base, ...env }, detached: true, stdio: ['ignore', 'pipe', 'pipe'] });
  let stdout = '';
  let stderr = '';
  child.stdout!.on('data', (c) => (stdout += c));
  child.stderr!.on('data', (c) => (stderr += c));
  children.add(child);
  const done = new Promise<Ran>((r) => child.on('close', (code, signal) => r({ code, signal, stdout, stderr })));
  return { child, done };
}
const cli = (args: string[], env?: Record<string, string>) => start(args, env).done;
/** The engine gives SIGTERM a 5 s grace before SIGKILL; a child not out in 6 s is a FAIL, not a test timeout. */
const EXIT_DEADLINE_MS = 6000;
async function exitWithin(done: Promise<Ran>, what: string, ms = EXIT_DEADLINE_MS): Promise<Ran> {
  let timer: NodeJS.Timeout | undefined;
  const late = new Promise<never>((_, reject) => { timer = setTimeout(() => reject(new assert.AssertionError({ message: `${what}: the runtime did not exit within ${ms} ms` })), ms); });
  try {
    return await Promise.race([done, late]);
  } finally {
    clearTimeout(timer);
  }
}
const events = (stderr: string) => stderr.trim().split('\n').filter(Boolean).map((l) => JSON.parse(l) as Record<string, unknown>);
const requestSeen = () => new Promise<void>((r) => { fm.onRequest = () => { fm.onRequest = undefined; r(); }; });

test('CLI: success exits 0 and stdout carries ONLY the answer; progress is JSON lines on stderr', async () => {
  fm.script = [reply(null, [['multiply', { a: 6, b: 7 }]]), reply('42')];
  const dir = newThreadDir();
  const r = await cli([bundle, dir, 'What is 6 times 7?']);
  assert.equal(r.code, EXIT.ok, r.stderr);
  assert.equal(r.stdout, '42\n');
  const ev = events(r.stderr);
  assert.ok(ev.every((e) => e.source === 'standard-agent-runtime'));
  assert.deepEqual(ev.filter((e) => e.ev === 'settled').map((e) => [e.state, e.reason]), [['idle', 'stop_on_response']]);
  assert.deepEqual(shape(onDisk(dir, 'messages.json')), ['user(b) What is 6 times 7?', 'assistant(a) calls[multiply]', 'tool(a) multiply=success:42', 'assistant(a) 42']);
});

test('CLI: COX_MODEL is the model sent (the Loop picks the model)', async () => {
  fm.script = [reply('ok')];
  fm.requests.length = 0;
  await cli([bundle, newThreadDir(), 'hi'], { COX_MODEL: 'loop-model' });
  assert.equal(fm.requests[0].model, 'loop-model');
});

// SA3 end to end: the packed hello bundle carries a hookcheck
// after_system_message hook; through the real CLI and the real bundle, the
// system message the model receives must carry the hook-injected instruction.
test('CLI / Hooks §3.1 (SA3): a packed bundle hook rewrites the system message the model receives', async () => {
  fm.script = [reply('hooks OK')];
  fm.requests.length = 0;
  const r = await cli([bundle, newThreadDir(), 'What is 6 times 7? HOOKCHECK']);
  assert.equal(r.code, EXIT.ok, r.stderr);
  assert.equal(r.stdout, 'hooks OK\n');
  const systemMessage = (fm.requests[0].messages as { role: string; content: string }[])[0].content;
  assert.ok(systemMessage.includes('HOOKCHECK'), `the system message the model received does not carry the hook-injected instruction: ${systemMessage}`);
});

test('CLI: usage errors exit 2 (missing args; no prompt and nothing queued)', async () => {
  assert.equal((await cli([])).code, EXIT.usage);
  const r = await cli([bundle, newThreadDir()]);
  assert.equal(r.code, EXIT.usage);
  assert.ok(events(r.stderr).some((e) => e.ev === 'no_work'));
});

test('CLI: an invalid or missing package exits 2 and reports the issues', async () => {
  const r = await cli(['/nonexistent/bundle.mjs', newThreadDir(), 'hi']);
  assert.equal(r.code, EXIT.usage);
  assert.ok(events(r.stderr).some((e) => e.ev === 'definition_issue' && e.code === 'package_import_failed'));
});

test('CLI: a package that loads but fails definition-time validation exits 2 before any model call', async () => {
  fm.requests.length = 0;
  const r = await cli([await packFixture('invalid'), newThreadDir(), 'hi']);
  assert.equal(r.code, EXIT.usage);
  assert.ok(events(r.stderr).some((e) => e.ev === 'definition_issue' && e.code === 'agent_prompt_undefined'));
  assert.equal(fm.requests.length, 0);
});

test('CLI: a failed run exits 1 (step_error)', async () => {
  fm.script = [{ status: 500 }];
  const dir = newThreadDir();
  const r = await cli([bundle, dir, 'hi']);
  assert.equal(r.code, EXIT.failed);
  assert.equal(r.stdout, '');
  assert.deepEqual([onDisk(dir, 'thread.json').status.state, onDisk(dir, 'thread.json').status.reason], ['failed', 'step_error']);
});

test('CLI: a run stopped by a safety limit exits 4 (the hello agent has maxSteps 4)', async () => {
  fm.script = Array.from({ length: 6 }, () => reply(null, [['multiply', { a: 1, b: 1 }]]));
  const r = await cli([bundle, newThreadDir(), 'loop forever']);
  assert.equal(r.code, EXIT.limit);
  assert.ok(events(r.stderr).some((e) => e.ev === 'settled' && e.reason === 'max_side_steps'));
});

test('CLI: SIGTERM to the process group aborts the model call, settles idle/aborted, releases the lock, exits 143', async () => {
  fm.script = ['hang'];
  const dir = newThreadDir();
  const seen = requestSeen();
  const { child, done } = start([bundle, dir, 'hi']);
  await seen;
  const t0 = Date.now();
  process.kill(-child.pid!, 'SIGTERM'); // as the CLIEngine does: syscall.Kill(-pid, SIGTERM)
  const r = await exitWithin(done, 'after SIGTERM');
  assert.equal(r.code, EXIT.terminated, r.stderr);
  assert.ok(Date.now() - t0 < 5000, 'not within the CLIEngine 5 s grace');
  assert.deepEqual([onDisk(dir, 'thread.json').status.state, onDisk(dir, 'thread.json').status.reason], ['idle', 'aborted']);
  assert.equal(existsSync(join(dir, 'lock')), false);
});

test('CLI / Runtime §11: a second runtime on a busy thread exits 3', async () => {
  fm.script = ['hang'];
  const dir = newThreadDir();
  const seen = requestSeen();
  const first = start([bundle, dir, 'one']);
  await seen;
  const second = await cli([bundle, dir, 'two']);
  assert.equal(second.code, EXIT.busy);
  assert.ok(events(second.stderr).some((e) => e.ev === 'thread_busy'));
  process.kill(-first.child.pid!, 'SIGTERM');
  assert.equal((await exitWithin(first.done, 'the first runtime after SIGTERM')).code, EXIT.terminated);
});

test('CLI / Execution State §4.3: after SIGKILL (no clean exit) the next run settles execution_lost and recovers', async () => {
  fm.script = ['hang'];
  const dir = newThreadDir();
  const seen = requestSeen();
  const killed = start([bundle, dir, 'before the crash']);
  await seen;
  process.kill(-killed.child.pid!, 'SIGKILL');
  assert.equal((await exitWithin(killed.done, 'after SIGKILL')).signal, 'SIGKILL');
  // the crash left the thread running with a lock whose holder is gone, and the input persisted
  assert.equal(onDisk(dir, 'thread.json').status.state, 'running');
  assert.equal(existsSync(join(dir, 'lock')), true);
  assert.deepEqual(shape(onDisk(dir, 'messages.json')), ['user(b) before the crash']);
  fm.script = [reply('back')];
  const r = await cli([bundle, dir, 'after the crash']);
  assert.equal(r.code, EXIT.ok, r.stderr);
  assert.equal(r.stdout, 'back\n');
  assert.ok(events(r.stderr).some((e) => e.ev === 'execution_lost'));
  assert.deepEqual(onDisk(dir, 'thread.json').status.reason, 'stop_on_response');
});

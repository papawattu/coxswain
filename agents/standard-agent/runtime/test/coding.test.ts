// SA2b (I289): the minimal coding agent package (test/fixtures/coding) — its
// four host-side tools (readFile, writeFile, editFile, runCommand) through
// the real runtime, plus an end-to-end CLI run that fixes a file and verifies
// with a command, the way the kind gocli acceptance does.
import { test, after } from 'node:test';
import assert from 'node:assert/strict';
import { spawn, type ChildProcess } from 'node:child_process';
import { mkdtempSync, readFileSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { fileURLToPath } from 'node:url';
import { build } from 'esbuild';
import { loadPackage } from '../src/load.ts';
import { EXIT } from '../src/cli.ts';
import { packFixture } from './helpers.ts';
import { fakeModel, newThreadDir, reply, type FakeModel } from './run-helpers.ts';

const bundle = await packFixture('coding');

// Load-level: the package loads, validates, and every registry resolves.
{
  const { pkg, issues } = await loadPackage(bundle);
  assert.deepEqual(issues, []);
  assert.ok(pkg);
  assert.deepEqual([...pkg.defs.agents.keys()], ['coding_agent']);
  assert.deepEqual([...pkg.defs.prompts.keys()], ['coding_prompt']);
  assert.deepEqual([...pkg.defs.tools.keys()].sort(), ['editFile', 'readFile', 'runCommand', 'writeFile']);
  assert.deepEqual([...pkg.defs.models.keys()], ['lab_qwen']);
  assert.deepEqual([...pkg.defs.hooks.keys()], ['hookcheck']);
}

// The CLI as the CLIEngine runs it: a subprocess of the built runtime with
// cwd = the workspace (the engine sets cmd.Dir = the workspace).
const runtime = join(mkdtempSync(join(tmpdir(), 'sa2b-cli-')), 'runtime.mjs');
await build({ entryPoints: [fileURLToPath(new URL('../src/cli.ts', import.meta.url))], bundle: true, platform: 'node', format: 'esm', target: 'node24', outfile: runtime, logLevel: 'silent' });
const fm: FakeModel = await fakeModel([]);
const children = new Set<ChildProcess>();
after(() => {
  for (const c of children) if (c.exitCode === null && c.signalCode === null) try { process.kill(-c.pid!, 'SIGKILL'); } catch { /* gone */ }
});

function workspace(): string {
  const ws = mkdtempSync(join(tmpdir(), 'sa2b-ws-'));
  writeFileSync(join(ws, 'main.go'), 'package main\n\nimport "fmt"\n\nfunc main() { fmt.Println(Round(0.5)) }\n\nfunc Round(v float64) int { return 0 }\n');
  return ws;
}

interface Ran { code: number | null; signal: NodeJS.Signals | null; stdout: string; stderr: string }
function cli(goal: string, ws: string, env: Record<string, string> = {}): Promise<Ran> {
  const child = spawn(process.execPath, [runtime, bundle, newThreadDir(), goal], {
    cwd: ws,
    env: { PATH: process.env.PATH ?? '', COX_MODEL_BASE_URL: fm.base, ...env },
    detached: true,
    stdio: ['ignore', 'pipe', 'pipe'],
  });
  let stdout = '';
  let stderr = '';
  child.stdout!.on('data', (c) => (stdout += c));
  child.stderr!.on('data', (c) => (stderr += c));
  children.add(child);
  return new Promise<Ran>((r) => child.on('close', (code, signal) => r({ code, signal, stdout, stderr })));
}
const toolResults = (stderr: string) =>
  stderr.trim().split('\n').filter(Boolean)
    .map((l) => JSON.parse(l) as Record<string, unknown>)
    .filter((e) => e.ev === 'tool');
const lastMessage = (body: Record<string, unknown>) => (body.messages as unknown[])[(body.messages as unknown[]).length - 1];

test('coding readFile: returns the file contents', async () => {
  const ws = workspace();
  fm.script = [
    reply(null, [['readFile', { path: 'main.go' }]]),
    reply('read it'),
  ];
  const r = await cli('Read main.go.', ws);
  assert.equal(r.code, EXIT.ok, r.stderr);
  const ev = toolResults(r.stderr);
  assert.equal(ev.length, 1);
  assert.equal(ev[0].name, 'readFile');
  assert.equal(ev[0].status, 'success');
});

test('coding readFile: a missing file is an error kept as the tool result', async () => {
  const ws = workspace();
  fm.script = [
    reply(null, [['readFile', { path: 'nope.go' }]]),
    reply('it is missing'),
  ];
  const r = await cli('Read nope.go.', ws);
  assert.equal(r.code, EXIT.ok, r.stderr);
  const ev = toolResults(r.stderr);
  assert.equal(ev[0].status, 'error');
  assert.match(String(ev[0].error), /ENOENT|no such file/);
});

test('coding readFile: a path outside the workspace is refused', async () => {
  const ws = workspace();
  const outside = join(mkdtempSync(join(tmpdir(), 'sa2b-out-')), 'secret.txt');
  writeFileSync(outside, 'top secret');
  fm.script = [
    reply(null, [['readFile', { path: outside }]]),
    reply('refused'),
  ];
  const r = await cli(`Read ${outside}.`, ws);
  assert.equal(r.code, EXIT.ok, r.stderr);
  const ev = toolResults(r.stderr);
  assert.equal(ev[0].status, 'error');
  assert.match(String(ev[0].error), /outside the workspace/);
});

test('coding writeFile: creates the file (parent dirs included) and the next readFile sees it', async () => {
  const ws = workspace();
  fm.script = [
    reply(null, [['writeFile', { path: 'pkg/new.go', content: 'package pkg\n\nfunc P() int { return 7 }\n' }]]),
    reply(null, [['readFile', { path: 'pkg/new.go' }]]),
    reply('wrote and read it back'),
  ];
  const r = await cli('Create pkg/new.go.', ws);
  assert.equal(r.code, EXIT.ok, r.stderr);
  assert.equal(readFileSync(join(ws, 'pkg/new.go'), 'utf8'), 'package pkg\n\nfunc P() int { return 7 }\n');
  const ev = toolResults(r.stderr);
  assert.equal(ev[0].status, 'success');
  assert.equal(ev[1].status, 'success');
});

test('coding editFile: replaces the exact span; a second edit sees the change', async () => {
  const ws = workspace();
  fm.script = [
    reply(null, [['editFile', { path: 'main.go', oldText: 'func Round(v float64) int { return 0 }', newText: 'func Round(v float64) int { return 42 }' }]]),
    reply(null, [['readFile', { path: 'main.go' }]]),
    reply('edited'),
  ];
  const r = await cli('Fix Round.', ws);
  assert.equal(r.code, EXIT.ok, r.stderr);
  assert.ok(readFileSync(join(ws, 'main.go'), 'utf8').includes('return 42'));
  const ev = toolResults(r.stderr);
  assert.equal(ev[0].status, 'success');
});

test('coding editFile: oldText with zero occurrences is an error', async () => {
  const ws = workspace();
  fm.script = [
    reply(null, [['editFile', { path: 'main.go', oldText: 'func DoesNotExist()', newText: 'x' }]]),
    (body) => {
      assert.match(JSON.stringify(lastMessage(body)), /NOT_FOUND|not found/);
      return reply('not there');
    },
  ];
  const r = await cli('Edit main.go.', ws);
  assert.equal(r.code, EXIT.ok, r.stderr);
  const ev = toolResults(r.stderr);
  assert.equal(ev[0].status, 'error');
});

test('coding editFile: oldText with two occurrences is an error (it must occur exactly once)', async () => {
  const ws = workspace();
  writeFileSync(join(ws, 'dup.txt'), 'a\nb\na\n');
  fm.script = [
    reply(null, [['editFile', { path: 'dup.txt', oldText: 'a', newText: 'z' }]]),
    (body) => {
      assert.match(JSON.stringify(lastMessage(body)), /AMBIGUOUS|occurs 2 times/);
      return reply('ambiguous');
    },
  ];
  const r = await cli('Edit dup.txt.', ws);
  assert.equal(r.code, EXIT.ok, r.stderr);
  const ev = toolResults(r.stderr);
  assert.equal(ev[0].status, 'error');
  assert.equal(readFileSync(join(ws, 'dup.txt'), 'utf8'), 'a\nb\na\n');
});

test('coding runCommand: runs in the workspace and reports exit code and output', async () => {
  const ws = workspace();
  writeFileSync(join(ws, 'hello.txt'), 'hi\n');
  fm.script = [
    reply(null, [['runCommand', { command: 'cat hello.txt && echo done' }]]),
    (body) => {
      // The model's second turn must see the command's output and exit 0.
      const m = JSON.stringify(lastMessage(body));
      assert.match(m, /exit 0/);
      assert.match(m, /hi/);
      assert.match(m, /done/);
      return reply('ran it');
    },
  ];
  const r = await cli('Run a command.', ws);
  assert.equal(r.code, EXIT.ok, r.stderr);
  const ev = toolResults(r.stderr);
  assert.equal(ev[0].status, 'success');
});

test('coding runCommand: a non-zero exit is reported, not a failure of the run', async () => {
  const ws = workspace();
  fm.script = [
    reply(null, [['runCommand', { command: 'exit 3' }]]),
    (body) => {
      // The model's second turn must see exit 3 in the tool result message.
      assert.match(JSON.stringify(lastMessage(body)), /exit 3/);
      return reply('it exited 3');
    },
  ];
  const r = await cli('Run a failing command.', ws);
  assert.equal(r.code, EXIT.ok, r.stderr);
  assert.equal(r.stdout.trim(), 'it exited 3');
});

test('coding runCommand: a command past timeoutMs is terminated and reported as timed out', async () => {
  const ws = workspace();
  const t0 = Date.now();
  fm.script = [
    reply(null, [['runCommand', { command: 'sleep 30', timeoutMs: 400 }]]),
    (body) => {
      assert.match(JSON.stringify(lastMessage(body)), /timed out/);
      return reply('timed out');
    },
  ];
  const r = await cli('Run a slow command.', ws);
  assert.equal(r.code, EXIT.ok, r.stderr);
  assert.ok(Date.now() - t0 < 5000, `the 400 ms timeout must not wait for the command: ${Date.now() - t0} ms`);
  assert.equal(r.stdout.trim(), 'timed out');
});

// End-to-end: the scripted model reads the broken file, edits it, verifies
// with a command, and replies — the shape of the kind gocli acceptance
// (the agent's diff is what the verify Job checks).
test('coding end-to-end: read, edit, verify with runCommand, one-line answer', async () => {
  const ws = workspace();
  fm.script = [
    reply(null, [['readFile', { path: 'main.go' }]]),
    reply(null, [['editFile', { path: 'main.go', oldText: 'func Round(v float64) int { return 0 }', newText: 'func Round(v float64) int { return 42 }' }]]),
    reply(null, [['runCommand', { command: 'grep -n "return 42" main.go' }]]),
    (body) => {
      assert.match(JSON.stringify(lastMessage(body)), /return 42/);
      return reply('Fixed Round to return 42.');
    },
  ];
  const r = await cli('Fix Round so it returns 42.', ws);
  assert.equal(r.code, EXIT.ok, r.stderr);
  assert.equal(r.stdout.trim(), 'Fixed Round to return 42.');
  assert.ok(readFileSync(join(ws, 'main.go'), 'utf8').includes('func Round(v float64) int { return 42 }'));
  const ev = toolResults(r.stderr);
  assert.deepEqual(ev.map((e) => e.name), ['readFile', 'editFile', 'runCommand']);
  assert.ok(ev.every((e) => e.status === 'success'));
});

// SA2b (I289): the minimal coding agent package (test/fixtures/coding) — its
// four host-side tools (readFile, writeFile, editFile, runCommand) through
// the real runtime, plus an end-to-end CLI run that fixes a file and verifies
// with a command, the way the kind gocli acceptance does.
import { test, after } from 'node:test';
import assert from 'node:assert/strict';
import { spawn, execFileSync, type ChildProcess } from 'node:child_process';
import { mkdtempSync, readFileSync, existsSync, symlinkSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { fileURLToPath } from 'node:url';
import { build } from 'esbuild';
import { loadPackage } from '../src/load.ts';
import { EXIT } from '../src/cli.ts';
import { packFixture } from './helpers.ts';
import { fakeModel, newThreadDir, reply, type FakeModel } from './run-helpers.ts';

const bundle = await packFixture('coding');

// Where the go build/test spec (below) can run: the pinned node image has no
// go; devbox and the agent image do. (A skip here names itself — it is not a
// silent pass.)
const hasGo = (() => { try { execFileSync('go', ['version'], { stdio: 'pipe' }); return true; } catch { return false; } })();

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

// Fail-fast guard for specs where a broken kill/timeout mechanism would hang
// the CLI forever: without it such a mutation only fails the spec by the
// test runner's 30 s timeout, with no message saying what hung.
function within<T>(p: Promise<T>, ms: number, what: string): Promise<T> {
  return new Promise<T>((resolve, reject) => {
    const t = setTimeout(() => reject(new Error(`FAIL-FAST: ${what} (no CLI return within ${ms} ms)`)), ms);
    p.then(
      (v) => { clearTimeout(t); resolve(v); },
      (e) => { clearTimeout(t); reject(e); },
    );
  });
}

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

test('coding inWorkspace: a symlink in the workspace to an outside file is refused', async () => {
  const ws = workspace();
  const outside = join(mkdtempSync(join(tmpdir(), 'sa2b-out-')), 'secret.txt');
  writeFileSync(outside, 'top secret');
  symlinkSync(outside, join(ws, 'esc'));
  fm.script = [
    reply(null, [['readFile', { path: 'esc' }]]),
    reply('refused'),
  ];
  const r = await cli('Read esc.', ws);
  assert.equal(r.code, EXIT.ok, r.stderr);
  const ev = toolResults(r.stderr);
  assert.equal(ev[0].status, 'error');
  assert.match(String(ev[0].error), /outside the workspace/);
  assert.equal(readFileSync(outside, 'utf8'), 'top secret'); // the outside file is untouched
});

test('coding inWorkspace: writeFile through an in-workspace symlinked directory is refused', async () => {
  const ws = workspace();
  const outdir = mkdtempSync(join(tmpdir(), 'sa2b-out-'));
  symlinkSync(outdir, join(ws, 'esc'));
  fm.script = [
    reply(null, [['writeFile', { path: 'esc/leak.txt', content: 'leak' }]]),
    reply('refused'),
  ];
  const r = await cli('Write esc/leak.txt.', ws);
  assert.equal(r.code, EXIT.ok, r.stderr);
  const ev = toolResults(r.stderr);
  assert.equal(ev[0].status, 'error');
  assert.match(String(ev[0].error), /outside the workspace/);
  assert.throws(() => readFileSync(join(outdir, 'leak.txt'), 'utf8')); // nothing written outside
});

test('coding inWorkspace: a symlink the agent creates itself cannot be used to edit outside', async () => {
  const ws = workspace();
  const outside = join(mkdtempSync(join(tmpdir(), 'sa2b-out-')), 'secret.txt');
  writeFileSync(outside, 'top secret');
  fm.script = [
    reply(null, [['runCommand', { argv: ['ln', '-s', outside, 'esc'] }]]),
    reply(null, [['editFile', { path: 'esc', oldText: 'top secret', newText: 'EDITED' }]]),
    reply('refused'),
  ];
  const r = await cli('Edit esc.', ws);
  assert.equal(r.code, EXIT.ok, r.stderr);
  const ev = toolResults(r.stderr);
  assert.equal(ev[0].status, 'success'); // ln ran: runCommand is exec-fenced, not path-fenced
  assert.equal(ev[1].status, 'error'); // editFile through the new symlink is refused
  assert.match(String(ev[1].error), /outside the workspace/);
  assert.equal(readFileSync(outside, 'utf8'), 'top secret'); // the outside file is untouched
});

test('coding inWorkspace: a dangling symlink in the workspace is refused, not treated as a new path', async () => {
  const ws = workspace();
  // The target does not exist, so realpath ENOENTs: the old code walked the
  // path up to the workspace root as a not-yet-existing tail and would have
  // opened the (outside) target through the link.
  const outsideDir = mkdtempSync(join(tmpdir(), 'sa2b-out-'));
  symlinkSync(join(outsideDir, 'missing.txt'), join(ws, 'dangle'));
  fm.script = [
    reply(null, [['readFile', { path: 'dangle' }]]),
    reply(null, [['writeFile', { path: 'dangle', content: 'leak' }]]),
    reply('refused'),
  ];
  const r = await cli('Touch dangle.', ws);
  assert.equal(r.code, EXIT.ok, r.stderr);
  const ev = toolResults(r.stderr);
  assert.equal(ev.length, 2);
  for (const e of ev) {
    assert.equal(e.status, 'error');
    assert.match(String(e.error), /outside the workspace/);
  }
  assert.throws(() => readFileSync(join(outsideDir, 'missing.txt'), 'utf8')); // nothing written outside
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
  // The file exists and does not contain oldText: with the NOT_FOUND gate
  // removed the no-op replace would report success (and the assertions
  // below fail fast — they must not rely on the fake-model callback, which
  // only fails by timeout when the gate is gone and the CLI hangs).
  writeFileSync(join(ws, 'main.go'), 'package main\n\nfunc Exists() {}\n');
  fm.script = [
    reply(null, [['editFile', { path: 'main.go', oldText: 'func DoesNotExist()', newText: 'x' }]]),
    reply('not there'),
  ];
  const r = await cli('Edit main.go.', ws);
  assert.equal(r.code, EXIT.ok, r.stderr);
  const ev = toolResults(r.stderr);
  assert.equal(ev[0].status, 'error');
  assert.match(String(ev[0].error), /NOT_FOUND|not found/);
  assert.equal(readFileSync(join(ws, 'main.go'), 'utf8'), 'package main\n\nfunc Exists() {}\n');
});

test('coding editFile: oldText with two occurrences is an error (it must occur exactly once)', async () => {
  const ws = workspace();
  writeFileSync(join(ws, 'dup.txt'), 'a\nb\na\n');
  fm.script = [
    reply(null, [['editFile', { path: 'dup.txt', oldText: 'a', newText: 'z' }]]),
    reply('ambiguous'),
  ];
  const r = await cli('Edit dup.txt.', ws);
  assert.equal(r.code, EXIT.ok, r.stderr);
  const ev = toolResults(r.stderr);
  assert.equal(ev[0].status, 'error');
  assert.match(String(ev[0].error), /AMBIGUOUS|exactly once/);
  assert.equal(readFileSync(join(ws, 'dup.txt'), 'utf8'), 'a\nb\na\n');
});

test('coding editFile: newText with $$ and $& substitution patterns is written literally', async () => {
  const ws = workspace();
  writeFileSync(join(ws, 'Makefile'), 'all:\n\techo OLD\n');
  fm.script = [
    reply(null, [['editFile', { path: 'Makefile', oldText: 'echo OLD', newText: 'echo $$HOME $& $` end' }]]),
    reply(null, [['readFile', { path: 'Makefile' }]]),
    reply('edited'),
  ];
  const r = await cli('Edit Makefile.', ws);
  assert.equal(r.code, EXIT.ok, r.stderr);
  // The file carries the literal text (a string-pattern replace would have
  // turned $$HOME into the home directory and $& into the match); the
  // readFile result the model saw must match it.
  const file = readFileSync(join(ws, 'Makefile'), 'utf8');
  assert.equal(file, 'all:\n\techo $$HOME $& $` end\n');
  const ev = toolResults(r.stderr);
  assert.equal(ev.length, 2);
  assert.equal(ev[0].status, 'success');
  assert.equal(ev[1].status, 'success');
});

test('coding runCommand: runs in the workspace and reports exit code and output', async () => {
  const ws = workspace();
  writeFileSync(join(ws, 'hello.txt'), 'hi\n');
  fm.script = [
    reply(null, [['runCommand', { argv: ['cat', 'hello.txt'] }]]),
    (body) => {
      // One command per call (no shell): the old `cat hello.txt && echo
      // done` is now two calls, and the model must see each result.
      const m = JSON.stringify(lastMessage(body));
      assert.match(m, /exit 0/);
      assert.match(m, /hi/);
      return reply(null, [['runCommand', { argv: ['echo', 'done'] }]]);
    },
    (body) => {
      const m = JSON.stringify(lastMessage(body));
      assert.match(m, /exit 0/);
      assert.match(m, /done/);
      return reply('ran them');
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
    reply(null, [['runCommand', { argv: ['false'] }]]),
    (body) => {
      // The model's second turn must see exit 1 in the tool result message.
      assert.match(JSON.stringify(lastMessage(body)), /exit 1/);
      return reply('it exited 1');
    },
  ];
  const r = await cli('Run a failing command.', ws);
  assert.equal(r.code, EXIT.ok, r.stderr);
  assert.equal(r.stdout.trim(), 'it exited 1');
});

// D160 (the owner's decision, 12-05; called D156 in the #566 thread): runCommand takes an argv array and
// spawns with no shell. These specs fail on the old `spawn('/bin/sh',
// ['-c', command])` path: a shell WOULD interpret metacharacters and WOULD
// parse a string that looks like a command line.

test('coding runCommand: shell metacharacters in an argv element are passed literally (no shell to interpret them)', async () => {
  const ws = workspace();
  let cbErr: unknown;
  fm.script = [
    reply(null, [['runCommand', { argv: ['echo', 'a $HOME `id` $(cat /etc/passwd) * && b'] }]]),
    (body) => {
      try {
        // A shell would have expanded $HOME, executed `id`, substituted
        // $(cat /etc/passwd), globbed *, and run the second command — the
        // literal string is what the model must see instead.
        const m = JSON.stringify(lastMessage(body));
        assert.match(m, /a \$HOME `id` \$\(cat \/etc\/passwd\) \* && b/);
        assert.match(m, /exit 0/);
      } catch (e) { cbErr = e; }
      return reply('literal');
    },
  ];
  const r = await cli('Echo a literal.', ws);
  if (cbErr !== undefined) throw cbErr;
  assert.equal(r.code, EXIT.ok, r.stderr);
  const ev = toolResults(r.stderr);
  assert.equal(ev[0].status, 'success');
});

test('coding runCommand: a string the model meant as a command line is not parsed (there is no shell to run it)', async () => {
  const ws = workspace();
  let cbErr: unknown;
  fm.script = [
    reply(null, [['runCommand', { argv: ['echo hi && echo there'] }]]),
    (body) => {
      try {
        // A shell would have run both echos and reported exit 0. Spawned
        // directly, no program named "echo hi && echo there" exists: spawn
        // ENOENT is the tool result the model sees, and neither echo ran.
        const m = JSON.stringify(lastMessage(body));
        assert.match(m, /ENOENT/);
        assert.ok(!m.includes('exit 0'), 'a shell would have reported exit 0');
      } catch (e) { cbErr = e; }
      return reply('not run');
    },
  ];
  const r = await cli('Run it.', ws);
  if (cbErr !== undefined) throw cbErr;
  assert.equal(r.code, EXIT.ok, r.stderr);
  const ev = toolResults(r.stderr);
  assert.equal(ev.length, 1);
  // A spawn failure is the model's result to react to, not a broken tool.
  assert.equal(ev[0].status, 'success');
});

test('coding runCommand: argv runs go build and go test directly (no shell between tool and binary)',
  { skip: hasGo ? false : 'no go toolchain on PATH (the pinned node image ships none; the spec runs where go exists — devbox, the agent image)' },
  async () => {
  const ws = workspace();
  // go 1.19: the lowest directive both available toolchains accept (the
  // devbox PATH has go1.19.8; the agent image ships go1.26).
  writeFileSync(join(ws, 'go.mod'), 'module ws\n\ngo 1.19\n');
  fm.script = [
    reply(null, [['runCommand', { argv: ['go', 'build', '.'] }]]),
    (body) => {
      assert.match(JSON.stringify(lastMessage(body)), /exit 0/);
      return reply(null, [['runCommand', { argv: ['go', 'test', '.'] }]]);
    },
    (body) => {
      assert.match(JSON.stringify(lastMessage(body)), /exit 0/);
      return reply('built and tested');
    },
  ];
  const r = await within(cli('Build and test.', ws, { HOME: process.env.HOME ?? '/tmp' }), 30_000,
    'the go build/test run never returned (a callback assertion threw and the CLI hung, or the tool hung)');
  assert.equal(r.code, EXIT.ok, r.stderr);
  // go build produced the binary in the cwd, named after the module's root
  // package ("ws", the module name) — proof the build really ran, not just a
  // reported exit code.
  assert.ok(existsSync(join(ws, 'ws')), 'go build must have produced the binary');
  const ev = toolResults(r.stderr);
  assert.equal(ev.length, 2);
  assert.ok(ev.every((e) => e.status === 'success'));
});

test('coding runCommand: a command past timeoutMs is terminated and reported as timed out', async () => {
  const ws = workspace();
  const t0 = Date.now();
  fm.script = [
    reply(null, [['runCommand', { argv: ['sleep', '30'], timeoutMs: 400 }]]),
    (body) => {
      assert.match(JSON.stringify(lastMessage(body)), /timed out/);
      return reply('timed out');
    },
  ];
  const r = await within(cli('Run a slow command.', ws), 10_000,
    'the timed-out command never released the tool call (the kill did not work)');
  assert.equal(r.code, EXIT.ok, r.stderr);
  assert.ok(Date.now() - t0 < 5000, `the 400 ms timeout must not wait for the command: ${Date.now() - t0} ms`);
  assert.equal(r.stdout.trim(), 'timed out');
});

test('coding runCommand: output past the cap is bounded while the stream is read, keeping the head and tail content', async () => {
  const ws = workspace();
  // `seq 1 3000` is 13893 chars: past the 8000 cap, and position-dependent,
  // so a tail cut from the first 8000 characters (accumulate-then-cut) ends
  // at 1821 and fails the tail assertion below.
  // The content assertions must run in the fake-model callback (the tool
  // result only exists in the model request); a failure is caught there and
  // re-thrown AFTER the CLI returns, so the real AssertionError — not the
  // fail-fast hang message — is what the spec reports (N2).
  let cbErr: unknown;
  fm.script = [
    reply(null, [['runCommand', { argv: ['seq', '1', '3000'] }]]),
    (body) => {
      try {
        const m = JSON.stringify(lastMessage(body));
        assert.match(m, /\[truncated: 13893 chars total\]/);
        // The head is the stream's START ...
        assert.match(m, /--- stdout ---\\n1\\n2\\n3\\n4\\n5\\n6\\n7\\n8\\n9\\n10\\n11\\n/);
        // ... and the tail is the stream's END (a first-8000-char tail stops
        // at 1821 and cannot contain 3000). The double newline is the
        // stream's own final newline + the format's separator.
        assert.match(m, /2998\\n2999\\n3000\\n\\n--- stderr ---/);
        // Bounded: the tool result carries the 8000 kept chars + marker, not
        // the full 13893.
        const content = (lastMessage(body) as { content: string }).content;
        assert.ok(content.length < 9_000, `the tool result must stay bounded: ${content.length} chars`);
      } catch (e) { cbErr = e; }
      return reply('big output');
    },
  ];
  const r = await within(cli('Run a chatty command.', ws), 10_000,
    'the capped command never returned its tool result (the stream handling hung)');
  if (cbErr !== undefined) throw cbErr;
  assert.equal(r.code, EXIT.ok, r.stderr);
  const ev = toolResults(r.stderr);
  assert.equal(ev.length, 1);
  assert.equal(ev[0].status, 'success');
});

test('coding runCommand: a 700 MB output stays bounded in memory (a whole-stream buffer cannot survive it)', async () => {
  const ws = workspace();
  // `head -c 700000000 /dev/zero` is exactly 700,000,000 characters (NUL x
  // 700,000,000) — the shell-free equivalent of the old `yes | head -c
  // 700000000` pipeline (D160: no shell, so no pipes). Any implementation
  // that keeps the whole stream in one string dies: a JS string is capped at
  // 2^28-1 chars (~268 MB), so the first concat past the limit throws
  // RangeError: Invalid string length and the CLI exits 1 — mutation R3b
  // (head keeps the whole stream, text() unchanged) passes every other spec
  // here and fails exactly this way (the reviewer's scratch run: exit 1
  // through Readable.push in 2.5 s).
  // The streaming implementation keeps only the 4000+4000 head/tail, so
  // the tool result stays 8036 chars no matter how big the stream is.
  let cbErr: unknown;
  fm.script = [
    reply(null, [['runCommand', { argv: ['head', '-c', '700000000', '/dev/zero'] }]]),
    (body) => {
      try {
        const m = JSON.stringify(lastMessage(body));
        assert.match(m, /\[truncated: 700000000 chars total\]/);
        const content = (lastMessage(body) as { content: string }).content;
        assert.ok(content.length < 9_000, `the tool result must stay bounded: ${content.length} chars`);
      } catch (e) { cbErr = e; }
      return reply('huge output');
    },
  ];
  const r = await within(cli('Run a huge command.', ws), 15_000,
    'the 700 MB command never returned (the stream handling is not bounded)');
  if (cbErr !== undefined) throw cbErr;
  assert.equal(r.code, EXIT.ok, r.stderr);
  const ev = toolResults(r.stderr);
  assert.equal(ev.length, 1);
  assert.equal(ev[0].status, 'success');
});

test('coding runCommand: a backgrounded child does not outlive the command', async () => {
  const ws = workspace();
  const marker = join(ws, 'bg.pid');
  // The model runs sh ITSELF (a legitimate argv[0] — D160 forbids the tool
  // from wrapping the model's string, not from the model invoking sh):
  // sh forks a background sleep, prints its PID, and exits — the group
  // sweep must kill the straggler.
  fm.script = [
    reply(null, [['runCommand', { argv: ['sh', '-c', `sleep 300 & echo $! > ${marker}`] }]]),
    reply('backgrounded'),
  ];
  const r = await within(cli('Background a sleep.', ws), 10_000,
    'the backgrounded child held the CLI open (the group sweep did not work)');
  assert.equal(r.code, EXIT.ok, r.stderr);
  const pid = Number(readFileSync(marker, 'utf8').trim());
  // The sweep kills the group, but whether the corpse is reaped depends on
  // who is PID 1 in the container (a zombie is dead: it cannot run).
  const sleepDead = () => {
    try {
      return readFileSync(`/proc/${pid}/stat`, 'utf8').split(') ')[1].split(' ')[0] === 'Z';
    } catch {
      return true; // gone
    }
  };
  const deadline = Date.now() + 5000;
  for (;;) {
    if (sleepDead()) break;
    if (Date.now() > deadline) assert.fail(`the backgrounded sleep ${pid} must be killed when the command ends`);
    await new Promise((res) => setTimeout(res, 100));
  }
});

test('coding runCommand: timeoutMs past the cap is an argument error, not a broken timer', async () => {
  const ws = workspace();
  const t0 = Date.now();
  fm.script = [
    reply(null, [['runCommand', { argv: ['sleep', '30'], timeoutMs: 3_000_000_000 }]]),
    reply('refused'),
  ];
  const r = await cli('Run a slow command.', ws);
  assert.equal(r.code, EXIT.ok, r.stderr);
  const ev = toolResults(r.stderr);
  assert.equal(ev[0].status, 'error');
  assert.match(String(ev[0].error), /timeoutMs: Too big: expected number to be <=3600000/);
  assert.ok(Date.now() - t0 < 5000, `the bad timeout must be refused before any spawn: ${Date.now() - t0} ms`);
});

// End-to-end: the scripted model reads the broken file, edits it, verifies
// with a command, and replies — the shape of the kind gocli acceptance
// (the agent's diff is what the verify Job checks).
test('coding end-to-end: read, edit, verify with runCommand, one-line answer', async () => {
  const ws = workspace();
  fm.script = [
    reply(null, [['readFile', { path: 'main.go' }]]),
    reply(null, [['editFile', { path: 'main.go', oldText: 'func Round(v float64) int { return 0 }', newText: 'func Round(v float64) int { return 42 }' }]]),
    reply(null, [['runCommand', { argv: ['grep', '-n', 'return 42', 'main.go'] }]]),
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

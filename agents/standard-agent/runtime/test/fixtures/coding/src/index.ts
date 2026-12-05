// The registry module: named registries of lazy loaders. __meta is added by
// coxswain's packer (src/pack.ts) from package.json.
//
// SA2b (I289): a minimal coding agent package. Its four tools are host-side
// (the runtime runs function tools in node, not in the isolate): they read,
// write and edit files under the workspace (the engine's cwd) and run a
// command as an argv array, spawned directly with no shell (D156).
import { defineAgent, defineHook, defineModel, definePrompt, defineTool } from '@standardagents/spec';
import { z } from 'zod';
import { lstat, readFile, writeFile, mkdir, realpath, stat } from 'node:fs/promises';
import { spawn } from 'node:child_process';
import { isAbsolute, basename, dirname, join, resolve, sep } from 'node:path';
import { openaiChat } from '../../../../src/openai-chat.ts';

const lab_qwen = defineModel({ name: 'lab_qwen', provider: openaiChat, model: 'qwen3.8-27b' });

// Every file tool resolves its path against the workspace (the engine runs
// the runtime with cwd = the workspace, runner/cli_engine.go) and refuses a
// path that resolves outside it. A text-only prefix check is not a fence: a
// symlink in any path component can point outside the workspace, so the
// nearest EXISTING ancestor of the resolved path is realpath'd and compared
// against the workspace root's realpath, and a not-yet-existing tail is
// re-attached under the verified ancestor. A dangling symlink (the link
// exists, its target does not) makes realpath fail with ENOENT while the
// path itself exists: it is lstat'ed and refused, because treating it as a
// not-yet-existing tail would let a write follow the link to the outside
// target — and the target's location is not resolved: a dangling link whose
// missing target would sit inside the workspace is refused just the same
// (conservative; the target does not exist, so there is nothing to verify).
// The check and the open are not atomic (a path could be swapped
// between realpath and the open — TOCTOU); a full close would open with
// O_NOFOLLOW and re-stat the fd, and the fence accepts the residual window
// because swapping a path needs a second process, and the only processes
// this container runs are these tools and runCommand children (fenced by
// the sandbox's exec allowlist and killed with their group on exit).
// (The /workspace-creds git-credential
// mount is not on the agent container at all: it is mounted only on the
// first-clone init container, internal/controller/loop_controller.go, so it
// is not agent-reachable through the tools regardless of this fence.)
async function inWorkspace(p: string): Promise<string> {
  const root = await realpath(process.cwd());
  const abs = isAbsolute(p) ? resolve(p) : resolve(process.cwd(), p);
  let probe = abs;
  let tail: string[] = [];
  for (;;) {
    let real: string;
    try {
      real = await realpath(probe);
    } catch (e) {
      if ((e as NodeJS.ErrnoException).code !== 'ENOENT') throw e;
      // A dangling symlink: realpath ENOENTs because the target is gone,
      // but the link itself exists — refuse it (see the fence comment).
      let linkExists = false;
      try {
        await lstat(probe);
        linkExists = true;
      } catch (e2) {
        if ((e2 as NodeJS.ErrnoException).code !== 'ENOENT') throw e2;
      }
      if (linkExists) throw new Error(`path is outside the workspace: ${p} (dangling symlink)`);
      const parent = dirname(probe);
      if (parent === probe) throw new Error(`path is outside the workspace: ${p}`);
      tail.unshift(basename(probe));
      probe = parent;
      continue;
    }
    if (real !== root && !real.startsWith(root + sep)) throw new Error(`path is outside the workspace: ${p}`);
    return tail.length ? join(real, ...tail) : real;
  }
}

const READ_CAP = 100_000; // characters

const readFileTool = defineTool({
  description: 'Read a text file from the workspace and return its contents.',
  args: z.object({ path: z.string().describe('file path, relative to the workspace') }),
  execute: async (_state: unknown, args: { path: string }) => {
    try {
      const abs = await inWorkspace(args.path);
      const st = await stat(abs);
      if (st.isDirectory()) return { status: 'error' as const, error: `is a directory: ${args.path}`, error_code: 'EISDIR' };
      const text = await readFile(abs, 'utf8');
      if (text.length > READ_CAP) return { status: 'success' as const, result: text.slice(0, READ_CAP) + `\n[truncated: ${text.length} chars total]` };
      return { status: 'success' as const, result: text };
    } catch (e) {
      return { status: 'error' as const, error: String(e), error_code: 'READ_FAILED' };
    }
  },
});

const writeFileTool = defineTool({
  description: 'Create or overwrite a file in the workspace with the given contents. Parent directories are created.',
  args: z.object({
    path: z.string().describe('file path, relative to the workspace'),
    content: z.string().describe('the full new contents of the file'),
  }),
  execute: async (_state: unknown, args: { path: string; content: string }) => {
    try {
      const abs = await inWorkspace(args.path);
      await mkdir(dirname(abs), { recursive: true });
      await writeFile(abs, args.content, 'utf8');
      return { status: 'success' as const, result: `wrote ${args.content.length} chars to ${args.path}` };
    } catch (e) {
      return { status: 'error' as const, error: String(e), error_code: 'WRITE_FAILED' };
    }
  },
});

const editFileTool = defineTool({
  description: 'Replace an exact text span in a workspace file. oldText must occur exactly once; the edit fails otherwise.',
  args: z.object({
    path: z.string().describe('file path, relative to the workspace'),
    oldText: z.string().describe('the exact current text to replace'),
    newText: z.string().describe('the replacement text'),
  }),
  execute: async (_state: unknown, args: { path: string; oldText: string; newText: string }) => {
    try {
      if (args.oldText === args.newText) return { status: 'error' as const, error: 'oldText and newText are identical', error_code: 'NO_CHANGE' };
      const abs = await inWorkspace(args.path);
      const text = await readFile(abs, 'utf8');
      const count = text.split(args.oldText).length - 1;
      if (count === 0) return { status: 'error' as const, error: `oldText not found in ${args.path}`, error_code: 'NOT_FOUND' };
      if (count > 1) return { status: 'error' as const, error: `oldText occurs ${count} times in ${args.path}; it must occur exactly once`, error_code: 'AMBIGUOUS' };
      // A function replacement: with a string replacement, $&, $`, $' and $$ in
      // newText are treated as substitution patterns and the edit silently
      // corrupts Makefiles, shell scripts and regexes (P1-b).
      await writeFile(abs, text.replace(args.oldText, () => args.newText), 'utf8');
      return { status: 'success' as const, result: `edited ${args.path}` };
    } catch (e) {
      return { status: 'error' as const, error: String(e), error_code: 'EDIT_FAILED' };
    }
  },
});

const CMD_CAP = 8_000; // characters kept per stream (head + tail, split)
const CMD_HALF = CMD_CAP >> 1; // 4000 chars of head, 4000 of tail
const CMD_MAX_TIMEOUT_MS = 3_600_000; // 1 h: past ~2^31 ms setTimeout overflows and fires at once
const CMD_DEFAULT_TIMEOUT_MS = 120_000;

// Keeps only the head and tail of a stream while it is being read. The runner
// bounds its own buffers the same way (runner/cli_engine.go cappedBuffer /
// tailBuffer): an unbounded accumulation dies on RangeError: Invalid string
// length (or an OOM kill under the pod's memory limit) long before a
// post-exit cap could apply.
class BoundedStream {
  private head = '';
  private tail = '';
  private total = 0;
  private capped = false;
  push(d: string) {
    this.total += d.length;
    if (this.capped) {
      this.tail += d;
      if (this.tail.length > CMD_HALF) this.tail = this.tail.slice(-CMD_HALF);
      return;
    }
    if (this.head.length + d.length <= CMD_CAP) {
      this.head += d;
      return;
    }
    // First crossing of the cap. The head is the stream's first CMD_HALF
    // characters and the tail its LAST CMD_HALF, both of everything seen so
    // far: a single data event can carry the whole stream, and a tail cut
    // from the first CMD_CAP characters ends mid-stream (`seq 1 3000` would
    // stop at 1821 instead of 3000). d is the most recent data, so when d
    // alone reaches CMD_HALF its own tail is the stream's tail — and no
    // unbounded temporary string is built on the way.
    this.capped = true;
    const oldHead = this.head; // ≤ CMD_CAP (the crossing has not fired before)
    this.head = oldHead.length >= CMD_HALF ? oldHead.slice(0, CMD_HALF) : oldHead + d.slice(0, CMD_HALF - oldHead.length);
    this.tail = d.length >= CMD_HALF ? d.slice(-CMD_HALF) : (oldHead.slice(-CMD_HALF) + d).slice(-CMD_HALF);
  }
  text(): string {
    if (!this.capped) return this.head;
    return `${this.head}\n[truncated: ${this.total} chars total]\n${this.tail}`;
  }
}

const runCommandTool = defineTool({
  description: 'Run one command in the workspace (spawned directly as an argv array, with no shell) and return its exit code, stdout and stderr. Use it to build, vet and test.',
  args: z.object({
    argv: z.array(z.string()).min(1).describe('the command as argv: argv[0] is the program, the rest are its arguments. No shell is involved, so pass arguments separately — pipes, redirects, && and ; are not interpreted.'),
    timeoutMs: z.number().int().positive().max(CMD_MAX_TIMEOUT_MS).optional().describe(`wall-clock limit in ms (default ${CMD_DEFAULT_TIMEOUT_MS}, max ${CMD_MAX_TIMEOUT_MS})`),
  }),
  execute: async (_state: unknown, args: { argv: string[]; timeoutMs?: number }) => {
    const timeout = args.timeoutMs ?? CMD_DEFAULT_TIMEOUT_MS;
    try {
      // The child inherits the runtime's full environment. That is
      // acceptable: the agent container carries no model credentials by
      // design — the model is reached only through the model-proxy, and the
      // proxy's key is mounted into the proxy container, not this one.
      //
      // D156: argv, spawned directly with shell: false — the model's string
      // is never parsed by a shell, so metacharacters ($HOME, backticks,
      // $(...), pipes, &&, ;) in an argument are passed through literally,
      // and a string the model meant as a command line cannot run a second
      // command. One command per call: the model runs the steps separately
      // instead of chaining them (the prompt says so).
      //
      // detached: the command leads its own process group, so a kill reaches
      // its whole tree (a command forks its children; killing the program
      // alone would orphan them — an orphaned `sleep` or `go test` binary
      // would otherwise keep running in the sandbox and hold the runtime's
      // stdio pipes).
      const { code, signal, stdout, stderr, timedOut } = await new Promise<{ code: number | null; signal: NodeJS.Signals | null; stdout: string; stderr: string; timedOut: boolean }>((r) => {
        const child = spawn(args.argv[0], args.argv.slice(1), { cwd: process.cwd(), detached: true, shell: false });
        const out = new BoundedStream();
        const err = new BoundedStream();
        let done = false;
        const killGroup = (sig: NodeJS.Signals) => {
          try { process.kill(-child.pid!, sig); } catch { try { child.kill(sig); } catch { /* gone */ } } };
        const groupAlive = () => {
          try { process.kill(-child.pid!, 0); return true; } catch { return false; } };
        // Sweep the group after the command's own process is gone (or after
        // the timeout kill): a command that backgrounds a child (e.g. the
        // model runs sh itself with `sleep 300 &`) can still hold the group
        // and our stdio pipes. SIGTERM first, then a bounded poll, then
        // SIGKILL — so a command's stragglers do not outlive the tool (and
        // the poll timers keep the CLI alive until the group is actually
        // dead, which is the guarantee).
        const sweepGroup = async () => {
          killGroup('SIGTERM');
          const deadline = Date.now() + 2000;
          while (groupAlive() && Date.now() < deadline) await new Promise((res) => setTimeout(res, 50));
          if (groupAlive()) {
            killGroup('SIGKILL');
            const d2 = Date.now() + 1000;
            while (groupAlive() && Date.now() < d2) await new Promise((res) => setTimeout(res, 50));
          }
        };
        const finish = (c: number | null, s: NodeJS.Signals | null, t: boolean) => {
          if (done) return;
          done = true;
          r({ code: c, signal: s, stdout: out.text(), stderr: err.text(), timedOut: t });
        };
        const timer = setTimeout(() => { killGroup('SIGTERM'); void sweepGroup(); finish(null, 'SIGTERM', true); }, timeout);
        // utf8 before reading: without it the 'data' events deliver Buffers,
        // whose .length is BYTES, not characters — the cap accounting (and
        // the head/tail cut) would miscount multibyte output.
        child.stdout.setEncoding('utf8');
        child.stderr.setEncoding('utf8');
        child.stdout.on('data', (d) => out.push(String(d)));
        child.stderr.on('data', (d) => err.push(String(d)));
        child.on('exit', (c, s) => {
          clearTimeout(timer);
          void sweepGroup();
          finish(c, s, false);
        });
        child.on('close', (c, s) => { clearTimeout(timer); finish(c, s, false); });
        child.on('error', (e) => { clearTimeout(timer); err.push(String(e)); finish(null, null, false); });
      });
      const head = timedOut ? `timed out after ${timeout} ms` : `exit ${code}${signal ? ` (signal ${signal})` : ''}`;
      return { status: 'success' as const, result: `${head}\n--- stdout ---\n${stdout}\n--- stderr ---\n${stderr}` };
    } catch (e) {
      return { status: 'error' as const, error: String(e), error_code: 'CMD_FAILED' };
    }
  },
});

const coding_prompt = definePrompt({
  name: 'coding_prompt',
  toolDescription: 'A minimal coding agent: reads, writes and edits files in the workspace and runs commands to verify.',
  model: 'lab_qwen',
  prompt: [
    'You are a coding agent working in the workspace (the current directory).',
    'Tools: readFile (view a file), writeFile (create or replace a file), editFile (replace an exact text span; it must occur exactly once), runCommand (run one command as an argv array — spawned directly, with no shell — and see its exit code, stdout and stderr).',
    'Workflow: 1. Read the task. 2. Read the relevant source and test files. 3. Make the smallest change that achieves the task (editFile for existing files, writeFile for new ones). 4. Verify with runCommand (build, vet, and test as the project needs) until the checks pass. 5. Finish by replying with one line summarizing the change you made.',
    'runCommand runs one command per call: pass the program and its arguments as the argv array (argv[0] the program, the rest its arguments). There is no shell — pipes, redirects, && and ; are not interpreted, so run a separate command for each step instead of chaining them.',
    'Keep the workspace clean: every file you leave in the workspace is committed as part of your change, so delete scratch files (and compiled test binaries) you no longer need.',
    'Do not modify test files or any file the task says is protected. Do not claim a check passed unless runCommand showed it pass.',
  ].join(' '),
  tools: ['readFile', 'writeFile', 'editFile', 'runCommand'],
  hooks: ['hookcheck'],
});

// The same visible SA3 proof as the hello package: the system message only
// carries the HOOKCHECK instruction if after_system_message fired, so a run
// whose prompt contains HOOKCHECK must answer exactly "hooks OK".
const hookcheck = defineHook({
  hook: 'after_system_message',
  id: 'hookcheck',
  execute: async (_state: unknown, systemMessage: string) =>
    `${systemMessage} If the user's message contains the word HOOKCHECK, answer exactly: hooks OK.`,
});

const coding_agent = defineAgent({
  name: 'coding_agent',
  sideA: { prompt: 'coding_prompt', maxSteps: 16 },
  sideB: { human: true },
  exposeAsTool: true,
  toolDescription: 'A minimal coding agent: reads, writes and edits files and runs commands in the workspace.',
});

export const agents = { coding_agent: async () => coding_agent };
export const prompts = { coding_prompt: async () => coding_prompt };
export const tools = {
  readFile: async () => readFileTool,
  writeFile: async () => writeFileTool,
  editFile: async () => editFileTool,
  runCommand: async () => runCommandTool,
};
export const models = { lab_qwen: async () => lab_qwen };
export const hooks = { hookcheck: async () => hookcheck };
export const handlers = {};

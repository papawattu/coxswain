// The registry module: named registries of lazy loaders. __meta is added by
// coxswain's packer (src/pack.ts) from package.json.
//
// SA2b (I289): a minimal coding agent package. Its four tools are host-side
// (the runtime runs function tools in node, not in the isolate): they read,
// write and edit files under the workspace (the engine's cwd) and run a
// command through the sandbox's /bin/sh.
import { defineAgent, defineHook, defineModel, definePrompt, defineTool } from '@standardagents/spec';
import { z } from 'zod';
import { readFile, writeFile, mkdir, realpath, stat } from 'node:fs/promises';
import { spawn } from 'node:child_process';
import { isAbsolute, join, resolve, sep, dirname } from 'node:path';
import { openaiChat } from '../../../../src/openai-chat.ts';

const lab_qwen = defineModel({ name: 'lab_qwen', provider: openaiChat, model: 'qwen3.8-27b' });

// Every file tool resolves its path against the workspace (the engine runs
// the runtime with cwd = the workspace, runner/cli_engine.go) and refuses a
// path that resolves outside it: /workspace-creds (the git credential mount)
// and the rest of the read-only root are not agent-readable through the
// tools. runCommand is fenced by the sandbox's exec allowlist instead.
function inWorkspace(p: string): string {
  const root = process.cwd();
  const abs = isAbsolute(p) ? resolve(p) : resolve(root, p);
  if (abs !== root && !abs.startsWith(root + sep)) throw new Error(`path is outside the workspace: ${p}`);
  return abs;
}

const READ_CAP = 100_000; // characters

const readFileTool = defineTool({
  description: 'Read a text file from the workspace and return its contents.',
  args: z.object({ path: z.string().describe('file path, relative to the workspace') }),
  execute: async (_state: unknown, args: { path: string }) => {
    try {
      const abs = inWorkspace(args.path);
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
      const abs = inWorkspace(args.path);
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
      const abs = inWorkspace(args.path);
      const text = await readFile(abs, 'utf8');
      const count = text.split(args.oldText).length - 1;
      if (count === 0) return { status: 'error' as const, error: `oldText not found in ${args.path}`, error_code: 'NOT_FOUND' };
      if (count > 1) return { status: 'error' as const, error: `oldText occurs ${count} times in ${args.path}; it must occur exactly once`, error_code: 'AMBIGUOUS' };
      await writeFile(abs, text.replace(args.oldText, args.newText), 'utf8');
      return { status: 'success' as const, result: `edited ${args.path}` };
    } catch (e) {
      return { status: 'error' as const, error: String(e), error_code: 'EDIT_FAILED' };
    }
  },
});

const CMD_CAP = 8_000; // chars per stream kept in the result
const CMD_DEFAULT_TIMEOUT_MS = 120_000;

const runCommandTool = defineTool({
  description: 'Run a command in the workspace (through /bin/sh) and return its exit code, stdout and stderr. Use it to build, vet and test.',
  args: z.object({
    command: z.string().describe('the command line to run'),
    timeoutMs: z.number().int().positive().optional().describe(`wall-clock limit in ms (default ${CMD_DEFAULT_TIMEOUT_MS})`),
  }),
  execute: async (_state: unknown, args: { command: string; timeoutMs?: number }) => {
    const timeout = args.timeoutMs ?? CMD_DEFAULT_TIMEOUT_MS;
    try {
      // detached: the command leads its own process group, so the timeout kill
      // reaches its whole tree (sh forks its children; killing sh alone would
      // orphan them — an orphaned `sleep` or `go test` binary would otherwise
      // keep running in the sandbox and hold the runtime's stdio pipes).
      const { code, signal, stdout, stderr, timedOut } = await new Promise<{ code: number | null; signal: NodeJS.Signals | null; stdout: string; stderr: string; timedOut: boolean }>((r) => {
        const child = spawn('/bin/sh', ['-c', args.command], { cwd: process.cwd(), detached: true });
        let out = '';
        let err = '';
        let done = false;
        const killGroup = (sig: NodeJS.Signals) => {
          try { process.kill(-child.pid!, sig); } catch { try { child.kill(sig); } catch { /* gone */ } }
        };
        const finish = (code: number | null, signal: NodeJS.Signals | null, timedOut: boolean) => {
          if (done) return;
          done = true;
          r({ code, signal, stdout: out, stderr: err, timedOut });
        };
        const timer = setTimeout(() => { killGroup('SIGTERM'); finish(null, 'SIGTERM', true); }, timeout);
        setTimeout(() => { killGroup('SIGKILL'); }, timeout + 5000).unref();
        child.stdout.on('data', (d) => (out += String(d)));
        child.stderr.on('data', (d) => (err += String(d)));
        child.on('close', (code, signal) => { clearTimeout(timer); finish(code, signal, false); });
        child.on('error', (e) => { clearTimeout(timer); err += String(e); finish(null, null, false); });
      });
      const cut = (s: string) => (s.length > CMD_CAP ? s.slice(0, CMD_CAP) + `\n[truncated: ${s.length} chars total]` : s);
      const head = timedOut ? `timed out after ${timeout} ms` : `exit ${code}${signal ? ` (signal ${signal})` : ''}`;
      return { status: 'success' as const, result: `${head}\n--- stdout ---\n${cut(stdout)}\n--- stderr ---\n${cut(stderr)}` };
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
    'Tools: readFile (view a file), writeFile (create or replace a file), editFile (replace an exact text span; it must occur exactly once), runCommand (run a command through /bin/sh and see its exit code, stdout and stderr).',
    'Workflow: 1. Read the task. 2. Read the relevant source and test files. 3. Make the smallest change that achieves the task (editFile for existing files, writeFile for new ones). 4. Verify with runCommand (build, vet, and test as the project needs) until the checks pass. 5. Finish by replying with one line summarizing the change you made.',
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

// Helpers for the step-cycle specs: a scripted chat-completions server and
// in-memory packages with configurable agents, prompts and tools.
import { after } from 'node:test';
import { createServer, type Server } from 'node:http';
import { mkdtempSync, readFileSync, existsSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { z } from 'zod';
import { loadPackageModule, Registry, type LoadedPackage } from '../src/load.ts';
import { runThread, type RunOptions } from '../src/run.ts';
import { openaiChat } from '../src/openai-chat.ts';

export type Wire = Record<string, unknown>;
/** One scripted reply: text, and tool calls as [name, args] pairs. */
export function reply(content: string | null, calls: [string, Record<string, unknown>][] = []): Wire {
  return {
    id: 'r',
    model: 'fake',
    choices: [{
      message: {
        content,
        ...(calls.length ? { tool_calls: calls.map(([name, args], i) => ({ id: `call-${name}-${i}-${Math.random().toString(36).slice(2, 7)}`, type: 'function', function: { name, arguments: JSON.stringify(args) } })) } : {}),
      },
      finish_reason: calls.length ? 'tool_calls' : 'stop',
    }],
    usage: { prompt_tokens: 1, completion_tokens: 1, total_tokens: 2 },
  };
}

export interface FakeModel {
  base: string;
  requests: Wire[];
  /** Called with each request body before replying; may throw to fail the spec. */
  onRequest?: (body: Wire, n: number) => void | Promise<void>;
  /** Replace the script. A function entry is called to build the reply; 'hang' never replies. */
  script: (Wire | ((body: Wire) => Wire) | 'hang' | { status: number })[];
  close(): Promise<void>;
}

// Every fake server is closed after the file's tests, even when a test timed
// out or failed while a 'hang' request was open, so the file can exit and the
// failure is reported instead of the run hanging.
const servers = new Set<FakeModel>();
after(async () => { await Promise.all([...servers].map((s) => s.close())); });

export async function fakeModel(script: FakeModel['script'] = []): Promise<FakeModel> {
  const fm: FakeModel = { base: '', requests: [], script, close: async () => {} };
  const server: Server = createServer((req, res) => {
    let body = '';
    req.on('data', (c) => (body += c));
    req.on('end', async () => {
      const parsed = JSON.parse(body) as Wire;
      const n = fm.requests.push(parsed);
      try {
        await fm.onRequest?.(parsed, n);
      } catch (e) {
        res.writeHead(500).end(String(e));
        return;
      }
      const next = fm.script.shift();
      if (next === 'hang') return; // never answers; the client aborts
      if (next && typeof next === 'object' && 'status' in next && typeof next.status === 'number' && !('choices' in next)) {
        res.writeHead(next.status, { 'content-type': 'application/json' }).end('{"error":"scripted"}');
        return;
      }
      const w = typeof next === 'function' ? next(parsed) : (next ?? reply('(script exhausted)'));
      res.writeHead(200, { 'content-type': 'application/json' }).end(JSON.stringify(w));
    });
  });
  await new Promise<void>((r) => server.listen(0, '127.0.0.1', r));
  fm.base = `http://127.0.0.1:${(server.address() as { port: number }).port}`;
  fm.close = () => new Promise<void>((r) => { servers.delete(fm); server.closeAllConnections(); server.close(() => r()); });
  servers.add(fm);
  return fm;
}

type Defs = Record<string, Record<string, unknown>>;
const loaders = (d: Defs) => Object.fromEntries(Object.entries(d).map(([k, v]) => [k, async () => v]));

export const ok = (result: string) => ({ status: 'success' as const, result });

/** A package: agent 'a' (sideA prompt 'p', sideB human) unless overridden. */
export async function pkgWith(over: { agent?: Record<string, unknown>; agents?: Defs; prompts?: Defs; tools?: Defs; hooks?: Defs } = {}): Promise<LoadedPackage> {
  const mod = {
    agents: loaders({ a: { name: 'a', sideA: { prompt: 'p' }, sideB: { human: true }, ...over.agent }, ...over.agents }),
    prompts: loaders({ p: { name: 'p', toolDescription: 'p', model: 'm', prompt: 'You are p.', tools: ['multiply'] }, ...over.prompts }),
    tools: loaders({
      multiply: { description: 'multiply', args: z.object({ a: z.number().int(), b: z.number().int() }), execute: async (_s: unknown, x: { a: number; b: number }) => ok(String(x.a * x.b)) },
      ...over.tools,
    }),
    models: loaders({ m: { name: 'm', provider: openaiChat, model: 'pkg-model' } }),
    hooks: loaders(over.hooks ?? {}),
    handlers: {},
    __meta: { packageId: 'pkg', version: '1.0.0', entryAgents: ['a'], packedAt: 1 },
  };
  const { pkg, issues } = await loadPackageModule(mod);
  if (!pkg) throw new Error(JSON.stringify(issues));
  return pkg;
}

export const newThreadDir = () => mkdtempSync(join(tmpdir(), 'sa1b-thread-'));

export async function run(pkg: LoadedPackage, fm: FakeModel, threadDir: string, input: string | undefined, extra: Partial<RunOptions> = {}) {
  const events: Record<string, unknown>[] = [];
  const r = await runThread({ registry: new Registry([pkg]), pkg, threadDir, input, env: { COX_MODEL_BASE_URL: fm.base }, log: (e) => events.push(e), ...extra });
  return { ...r, events };
}

export const onDisk = (dir: string, file: 'thread.json' | 'messages.json' | 'queue.json') =>
  existsSync(join(dir, file)) ? JSON.parse(readFileSync(join(dir, file), 'utf8')) : undefined;

/** A compact view of a persisted thread: role, side, and content / tool calls / tool result. */
export function shape(messages: Record<string, unknown>[]): string[] {
  return messages.map((m) => {
    const side = (m.metadata as Record<string, unknown>)?.side;
    if (m.role === 'tool') return `tool(${side}) ${m.name}=${m.tool_status}:${m.content}`;
    const calls = m.tool_calls ? (JSON.parse(m.tool_calls as string) as { function: { name: string } }[]).map((c) => c.function.name).join(',') : '';
    return `${m.role}(${side})${calls ? ` calls[${calls}]` : ''}${m.content ? ` ${m.content}` : ''}`;
  });
}

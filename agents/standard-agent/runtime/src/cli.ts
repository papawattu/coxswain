// The runtime CLI that the runner's CLIEngine runs (D152 (a); runner/cli_engine.go):
//
//   node runtime.mjs <bundle.mjs> <thread dir> [prompt]
//
// The prompt (the engine's ${COX_PROMPT}) is queued as a side-B message and
// the thread runs until it settles. stdout carries ONLY the answer (the
// engine's default "answer": "stdout"); progress is JSON lines on stderr. The
// model is reached only through COX_MODEL_BASE_URL (the Loop's model proxy).
//
// Exit codes (the engine maps any non-zero exit to EngineFailed; its own
// deadline is EngineTimeout):
//   0    the run settled idle with an answer (stop_on_response, stop_tool, session_stop, awaiting_human)
//   1    the run settled failed (step_error, session_fail, fatal_error, ...)
//   2    usage error, an invalid package, or nothing to run
//   3    the thread is already executing (Runtime §11: one flow per thread)
//   4    the run stopped on a safety limit (max_side_steps, max_session_turns, max_total_steps)
//   143  SIGTERM/SIGINT: the in-flight model call is aborted, the run settles idle/aborted, the lock is released
import { loadPackage, Registry } from './load.ts';
import { validatePackage } from './validate.ts';
import { errors } from './issues.ts';
import { runThread } from './run.ts';
import { ThreadBusyError } from './store.ts';

export const EXIT = { ok: 0, failed: 1, usage: 2, busy: 3, limit: 4, terminated: 143 } as const;
const LIMIT_REASONS = new Set(['max_side_steps', 'max_session_turns', 'max_total_steps']);

export interface CliIO {
  stdout: (s: string) => void;
  stderr: (s: string) => void;
}

export async function main(argv: string[], env: NodeJS.ProcessEnv, io: CliIO, signal?: AbortSignal): Promise<number> {
  const log = (ev: Record<string, unknown>) => io.stderr(`${JSON.stringify({ source: 'standard-agent-runtime', ...ev })}\n`);
  const [bundle, threadDir, prompt] = argv;
  if (!bundle || !threadDir) {
    io.stderr('usage: runtime.mjs <bundle.mjs> <thread dir> [prompt]\n');
    return EXIT.usage;
  }
  const loaded = await loadPackage(bundle);
  const issues = [...loaded.issues];
  if (loaded.pkg) issues.push(...validatePackage(loaded.pkg, new Registry([loaded.pkg])));
  for (const i of issues) log({ ev: 'definition_issue', ...i });
  if (!loaded.pkg || errors(issues).length) {
    log({ ev: 'invalid_package', errors: errors(issues).length });
    return EXIT.usage;
  }
  const pkg = loaded.pkg;
  try {
    const r = await runThread({
      registry: new Registry([pkg]),
      pkg,
      threadDir,
      input: prompt || undefined,
      env: { COX_MODEL_BASE_URL: env.COX_MODEL_BASE_URL, COX_MODEL: env.COX_MODEL },
      signal,
      log,
    });
    if (r.idleNoWork) {
      log({ ev: 'no_work', message: 'no prompt given and nothing is queued' });
      return EXIT.usage;
    }
    const reason = r.status.reason ?? '';
    if (reason === 'aborted' && signal?.aborted) return EXIT.terminated;
    if (r.status.state === 'failed') return EXIT.failed;
    if (LIMIT_REASONS.has(reason)) return EXIT.limit;
    io.stdout(`${r.answer ?? ''}\n`);
    return EXIT.ok;
  } catch (e) {
    if (e instanceof ThreadBusyError) {
      log({ ev: 'thread_busy', message: e.message });
      return EXIT.busy;
    }
    log({ ev: 'fatal', message: e instanceof Error ? e.message : String(e) });
    return EXIT.failed;
  }
}

if (import.meta.main) {
  const ac = new AbortController();
  for (const sig of ['SIGTERM', 'SIGINT'] as const) process.on(sig, () => ac.abort(new Error(sig)));
  const code = await main(process.argv.slice(2), process.env, { stdout: (s) => process.stdout.write(s), stderr: (s) => process.stderr.write(s) }, ac.signal);
  process.exitCode = code;
}

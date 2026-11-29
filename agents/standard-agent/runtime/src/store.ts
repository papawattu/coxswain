// The thread directory: everything a thread needs to survive a restart
// (Runtime §1 and §16 "persist messages/tool results before advancing", §9
// "durable queue", Execution State §4.3 "persist the status").
//
//   thread.json    ThreadRecord: identity, run status, counters
//   messages.json  Message[] in persistence order (spec Message shape)
//   queue.json     QueueItem[] in FIFO order
//   lock           the executor that owns the thread right now (§11)
//
// Every write is crash-safe: write a temp file, fsync it, rename it over the
// target, fsync the directory. A crash leaves the old or the new file, never
// a torn one.
import { closeSync, fsyncSync, mkdirSync, openSync, readFileSync, renameSync, unlinkSync, writeSync, existsSync } from 'node:fs';
import { hostname } from 'node:os';
import { join } from 'node:path';
import type { Message, ThreadStatus } from '@standardagents/spec';

export interface ThreadRecord {
  threadId: string;
  agentId: string;
  /** microseconds since the epoch */
  createdAt: number;
  status: ThreadStatus;
  counters: { stepCount: number; sideAStepCount: number; sideBStepCount: number; sessionTurns: number };
  /** The side whose turn is next ('a' or 'b'). */
  nextSide: 'a' | 'b';
  /** Index into messages.json where the current side turn began (context assembly, see context.ts). */
  turnStart: number;
}

export type QueueItem =
  | { kind: 'message'; message: Message }
  | { kind: 'tool'; id: string; name: string; args: Record<string, unknown> };

interface LockRecord {
  pid: number;
  host: string;
  /** /proc/<pid>/stat field 22 (start time in clock ticks); a reused pid has a different one. */
  procStart: string | null;
  flowId: string;
}

export class ThreadBusyError extends Error {
  readonly holder: LockRecord;
  constructor(holder: LockRecord) {
    super(`thread is already executing (flow ${holder.flowId}, pid ${holder.pid} on ${holder.host}); one flow per thread (Runtime §11)`);
    this.holder = holder;
  }
}

export function writeFileAtomic(path: string, data: string): void {
  const tmp = `${path}.tmp-${process.pid}`;
  const fd = openSync(tmp, 'w', 0o600);
  try {
    writeSync(fd, data);
    fsyncSync(fd);
  } finally {
    closeSync(fd);
  }
  renameSync(tmp, path);
  fsyncDir(join(path, '..'));
}

function fsyncDir(dir: string): void {
  const fd = openSync(dir, 'r');
  try {
    fsyncSync(fd);
  } finally {
    closeSync(fd);
  }
}

function readJSON<T>(path: string, fallback: T): T {
  if (!existsSync(path)) return fallback;
  return JSON.parse(readFileSync(path, 'utf8')) as T;
}

export function procStart(pid: number): string | null {
  try {
    // The comm field (2) can contain spaces; fields after the last ')' are fixed.
    const stat = readFileSync(`/proc/${pid}/stat`, 'utf8');
    return stat.slice(stat.lastIndexOf(')') + 2).split(' ')[19] ?? null;
  } catch {
    return null;
  }
}

/** Is the executor that wrote this lock still running? Same host, same pid, same process start. */
export function lockHolderAlive(l: LockRecord): boolean {
  if (l.host !== hostname()) return false;
  const start = procStart(l.pid);
  return start !== null && start === l.procStart;
}

export class ThreadStore {
  readonly dir: string;
  constructor(dir: string) {
    this.dir = dir;
    mkdirSync(dir, { recursive: true });
  }

  private p(name: string): string {
    return join(this.dir, name);
  }

  readThread(): ThreadRecord | null {
    return readJSON<ThreadRecord | null>(this.p('thread.json'), null);
  }
  writeThread(t: ThreadRecord): void {
    writeFileAtomic(this.p('thread.json'), JSON.stringify(t, null, 1));
  }
  readMessages(): Message[] {
    return readJSON<Message[]>(this.p('messages.json'), []);
  }
  writeMessages(m: readonly Message[]): void {
    writeFileAtomic(this.p('messages.json'), JSON.stringify(m, null, 1));
  }
  readQueue(): QueueItem[] {
    return readJSON<QueueItem[]>(this.p('queue.json'), []);
  }
  writeQueue(q: readonly QueueItem[]): void {
    writeFileAtomic(this.p('queue.json'), JSON.stringify(q, null, 1));
  }

  /** The lock record, if a lock exists. */
  readLock(): LockRecord | null {
    return readJSON<LockRecord | null>(this.p('lock'), null);
  }

  /**
   * Take the thread for one flow (Runtime §11). The lock file is created with
   * O_EXCL, so two executors cannot both win. A lock whose holder is gone is
   * stale: the caller recovers the thread (execution_lost) and calls again.
   * Returns 'stale' for a dead holder, or throws ThreadBusyError for a live one.
   */
  acquire(flowId: string): 'acquired' | 'stale' {
    const rec: LockRecord = { pid: process.pid, host: hostname(), procStart: procStart(process.pid), flowId };
    try {
      const fd = openSync(this.p('lock'), 'wx', 0o600);
      try {
        writeSync(fd, JSON.stringify(rec));
        fsyncSync(fd);
      } finally {
        closeSync(fd);
      }
      fsyncDir(this.dir);
      return 'acquired';
    } catch (e) {
      if ((e as NodeJS.ErrnoException).code !== 'EEXIST') throw e;
    }
    let holder: LockRecord | null;
    try {
      holder = this.readLock();
    } catch {
      holder = null; // a torn lock (crash between create and write) has no live holder
    }
    if (holder && lockHolderAlive(holder)) throw new ThreadBusyError(holder);
    return 'stale';
  }

  /** Remove a stale lock (after recovery) or our own lock (at the end of a flow). */
  release(): void {
    try {
      unlinkSync(this.p('lock'));
      fsyncDir(this.dir);
    } catch (e) {
      if ((e as NodeJS.ErrnoException).code !== 'ENOENT') throw e;
    }
  }
}

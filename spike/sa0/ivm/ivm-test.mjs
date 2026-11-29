// SA0 isolated-vm probe (Runtime §14.1, §14.4). Prints one JSON line per check.
import ivm from 'isolated-vm';
const out = (check, d) => console.log(JSON.stringify({ check, ...d }));
const HARDEN = `(() => {
  const thrower = function () { throw new EvalError('code generation from strings is disabled'); };
  for (const F of [Function, (async function(){}).constructor, (function*(){}).constructor, (async function*(){}).constructor])
    Object.defineProperty(F.prototype, 'constructor', { value: thrower });
  thrower.prototype = Function.prototype; // instanceof Function keeps working
  Object.defineProperty(globalThis, 'Function', { value: thrower, writable: false, configurable: false });
  for (const k of ['eval', 'SharedArrayBuffer', 'Atomics', 'WebAssembly', 'console']) delete globalThis[k];
})();`;
async function fresh({ memoryLimit = 32, harden = process.env.HARDEN === '1' } = {}) {
  const iso = new ivm.Isolate({ memoryLimit });
  const ctx = await iso.createContext();
  if (harden) await ctx.eval(HARDEN);
  return { iso, ctx };
}
const ev = async (code, o) => { const { iso, ctx } = await fresh(o); try { return await ctx.eval(code, { copy: true }); } catch (e) { return 'THREW ' + e.message; } finally { if (!iso.isDisposed) iso.dispose(); } };

out('versions', { node: process.version, ivm: (await import('isolated-vm/package.json', { with: { type: 'json' } })).default.version, execArgv: process.execArgv, uid: process.getuid() });

// fresh isolate per call: a top-level binding and an intrinsic mutation do not carry over
await ev('globalThis.leak = 1; Array.prototype.evil = 1; 1');
out('fresh', { second: await ev('JSON.stringify([typeof leak, typeof [].evil])'), hostArrayProtoEvil: typeof [].evil });

// globalThis contains only intrinsics
const names = JSON.parse(await ev('JSON.stringify(Object.getOwnPropertyNames(globalThis).sort())'));
const host = ['fetch','setTimeout','setInterval','console','process','require','module','Buffer','structuredClone','queueMicrotask','URL','TextEncoder'];
out('globals', { count: names.length, hostApisPresent: host.filter(h => names.includes(h)), names });

// memoryLimit -> 'memory'
{
  const { iso, ctx } = await fresh({ memoryLimit: 16 });
  let err;
  try { await ctx.eval('const a = []; for (;;) a.push(new Array(1e5).fill(1.5));'); } catch (e) { err = e.message; }
  out('memory', { error: err, disposed: iso.isDisposed, status: /memory limit/i.test(err ?? '') ? 'memory' : 'UNMAPPED' });
}

// terminate(): dispose() during a running eval; time to settle, 20 runs each
for (const [kind, code] of [['sync-tight-loop', 'for(;;){}'], ['microtask-loop', '(async()=>{for(;;){await null}})()'], ['promise-pending', 'new Promise(()=>{})']]) {
  const ms = [];
  for (let i = 0; i < 20; i++) {
    const { iso, ctx } = await fresh();
    const p = ctx.eval(code, { promise: true }).then(() => 'resolved', e => 'rejected: ' + e.message);
    await new Promise(r => setTimeout(r, 20));
    const t0 = performance.now();
    iso.dispose();
    const how = await p;
    ms.push(performance.now() - t0);
    if (i === 0) out('terminate-first', { kind, how });
  }
  out('terminate', { kind, runs: ms.length, maxMs: +Math.max(...ms).toFixed(3), meanMs: +(ms.reduce((a, b) => a + b) / ms.length).toFixed(3), under50: ms.filter(x => x < 50).length });
}

// eval / new Function / SharedArrayBuffer / Atomics / WebAssembly
const gen = {};
for (const [k, code] of Object.entries({
  eval: 'eval("1+1")', newFunction: 'new Function("return 1")()', FunctionCall: 'Function("return 1")()',
  ctorViaProto: '(function(){}).constructor("return 1")()', asyncCtor: '(async function(){}).constructor("return 1"); "made"',
  indirectEval: '(0,globalThis.eval)("1")', literalsStillWork: '[(x=>x*2)(21), (function(){return 1}).call(null), (()=>{}) instanceof Function, typeof console].join()', SharedArrayBuffer: 'typeof SharedArrayBuffer', Atomics: 'typeof Atomics', WebAssembly: 'typeof WebAssembly',
})) gen[k] = String(await ev(code));
out('codegen', gen);

// a bridged function works (the caller passes it in; Reference via applySync)
{
  const { iso, ctx } = await fresh();
  const seen = [];
  await ctx.global.set('report', new ivm.Reference((x) => { seen.push(x); return x * 2; }));
  const r = await ctx.eval('report.applySync(undefined, [21])');
  await ctx.global.set('hostAdd', new ivm.Callback((a, b) => a + b));
  const r2 = await ctx.eval('hostAdd(2, 3)');
  out('bridge', { referenceResult: r, hostSaw: seen, callbackResult: r2 });
  iso.dispose();
}

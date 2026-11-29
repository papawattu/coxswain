// SA0 minimal loop: load a packed agent bundle, run the prompt-backed step
// cycle (Runtime §3) for one inbound user message. Not SA1: no hooks, no
// queue durability, no validation beyond what define* does.
import { mkdirSync, writeFileSync, readFileSync, existsSync } from 'node:fs';
import { pathToFileURL } from 'node:url';
import { z } from 'zod';
import type { PackedExports, ProviderMessage, ProviderFactory } from '@standardagents/spec';

const [bundle, threadDir, userText] = process.argv.slice(2);
const pkg = (await import(pathToFileURL(bundle).href)) as PackedExports;
const entry = pkg.__meta.entryAgents[0];
const agent = await pkg.agents[entry]();
const side: any = agent.sideA;
const prompt = await pkg.prompts[side.prompt]();
const model = await pkg.models[prompt.model as string]();
const provider = (model.provider as ProviderFactory)({ apiKey: 'unused', baseUrl: process.env.COX_MODEL_BASE_URL });
const toolNames = (prompt.tools ?? []) as string[];
const tools = Object.fromEntries(await Promise.all(toolNames.map(async n => [n, await pkg.tools[n]()] as const)));
const providerTools = toolNames.map(n => ({
  type: 'function' as const,
  function: { name: n, description: tools[n].description, parameters: tools[n].args ? z.toJSONSchema(tools[n].args as any) as any : { type: 'object', properties: {} } },
}));

// Persistence: the thread's messages on the thread volume, written before advancing.
mkdirSync(threadDir, { recursive: true });
const logPath = `${threadDir}/messages.json`;
const history: ProviderMessage[] = existsSync(logPath) ? JSON.parse(readFileSync(logPath, 'utf8')) : [];
const persist = () => writeFileSync(logPath, JSON.stringify(history, null, 1));
const queue: ProviderMessage[] = [{ role: 'user', content: userText }];
const trace = (ev: string, d: unknown) => console.log(JSON.stringify({ ev, ...(d as object) }));

for (let step = 1; step <= (side.maxSteps ?? 10); step++) {
  history.push(...queue.splice(0)); persist();                              // 1 drain queue
  const messages: ProviderMessage[] = [{ role: 'system', content: String(prompt.prompt) }, ...history]; // 2 assemble
  trace('step', { step, contextMessages: messages.length });
  const res = await provider.generate({ model: model.model, messages, tools: providerTools }); // 3 call
  history.push({ role: 'assistant', content: res.content, toolCalls: res.toolCalls }); persist(); // 4 persist
  trace('response', { step, content: res.content, toolCalls: res.toolCalls, finishReason: res.finishReason, usage: res.usage });
  for (const call of res.toolCalls ?? []) {                                 // 5 tools, sequentially
    const t = tools[call.name];
    let out;
    try {
      if (!t) throw new Error(`unknown tool ${call.name}`);
      const args = t.args ? (t.args as any).parse(call.arguments) : undefined;
      out = await (t.execute as any)({}, args);
    } catch (e) { out = { status: 'error', error: String(e) }; }            // §5.2 errors are results
    history.push({ role: 'tool', toolCallId: call.id, toolName: call.name, content: out.status === 'success' ? out.result ?? '' : { type: 'error', error: out.error ?? '' } });
    persist();                                                              // 6 persist results
    trace('tool', { step, name: call.name, args: call.arguments, out });
  }
  if (side.stopOnResponse && !(res.toolCalls?.length)) { trace('stop', { step, reason: 'stopOnResponse' }); process.exit(0); } // 7 stop
}
trace('stop', { reason: 'maxSteps' }); process.exit(3);

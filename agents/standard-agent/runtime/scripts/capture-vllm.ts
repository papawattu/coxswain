// Capture real chat-completions response bytes for test/testdata (R49 I220:
// a spec parses the real component's output, copied byte for byte).
//
// Usage: COX_MODEL_BASE_URL=http://<proxy> COX_MODEL=<model> node scripts/capture-vllm.ts
// Sends two requests through the model proxy: the hello prompt with the
// multiply tool (expect a tool call), then the same thread with the tool's
// result (expect a final answer). Each response body is written unchanged to
// test/testdata/<name>.json, and the request body to <name>.request.json.
import { writeFileSync } from 'node:fs';
import type { ProviderMessage } from '@standardagents/spec';
import { toWireRequest } from '../src/openai-chat.ts';
import { modelBaseUrl, requestModelId } from '../src/model.ts';

const out = new URL('../test/testdata/', import.meta.url);
const url = `${modelBaseUrl(process.env)}/chat/completions`;
const model = requestModelId({ model: 'qwen4-35b-a3b-pool' }, process.env);
const tools = [{
  type: 'function' as const,
  function: {
    name: 'multiply',
    description: 'Multiply two integers and return the product.',
    parameters: { type: 'object', properties: { a: { type: 'integer', description: 'first factor' }, b: { type: 'integer', description: 'second factor' } }, required: ['a', 'b'] },
  },
}];
const messages: ProviderMessage[] = [
  { role: 'system', content: 'You are a calculator. Always call the multiply tool for multiplication, then answer with just the number.' },
  { role: 'user', content: 'What is 17 times 23?' },
];

async function capture(name: string): Promise<any> {
  const body = JSON.stringify(toWireRequest({ model, messages, tools }));
  const res = await fetch(url, { method: 'POST', headers: { 'content-type': 'application/json', authorization: 'Bearer unused' }, body });
  const text = await res.text();
  if (!res.ok) throw new Error(`${name}: ${res.status} ${text}`);
  writeFileSync(new URL(`${name}.request.json`, out), body);
  writeFileSync(new URL(`${name}.json`, out), text);
  console.log(`${name}: ${res.status}, ${text.length} bytes`);
  return JSON.parse(text);
}

const first = await capture('vllm-tool-call');
const call = first.choices[0].message.tool_calls?.[0];
if (!call) throw new Error('vllm-tool-call: the model did not call the tool');
const args = JSON.parse(call.function.arguments);
messages.push({ role: 'assistant', content: null, toolCalls: [{ id: call.id, name: call.function.name, arguments: args }] });
messages.push({ role: 'tool', toolCallId: call.id, toolName: call.function.name, content: String(args.a * args.b) });
await capture('vllm-final');

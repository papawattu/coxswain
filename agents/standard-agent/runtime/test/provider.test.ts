// Providers §1-§7: the openai-chat provider against a local HTTP server, and
// against the real vLLM response bytes captured in testdata/.
import { test, after } from 'node:test';
import assert from 'node:assert/strict';
import { createServer, type IncomingMessage, type ServerResponse } from 'node:http';
import { readFileSync, existsSync } from 'node:fs';
import { join } from 'node:path';
import { ProviderError } from '@standardagents/spec';
import type { ProviderRequest } from '@standardagents/spec';
import { openaiChat, codeForStatus } from '../src/openai-chat.ts';
import { TESTDATA } from './helpers.ts';

type Handler = (req: IncomingMessage, body: string, res: ServerResponse) => void;
let handler: Handler = (_q, _b, res) => res.end('{}');
const seen: { url?: string; headers?: Record<string, unknown>; body?: any }[] = [];
const server = createServer((req, res) => {
  let body = '';
  req.on('data', (c) => (body += c));
  req.on('end', () => {
    seen.push({ url: req.url, headers: req.headers, body: body ? JSON.parse(body) : undefined });
    handler(req, body, res);
  });
});
await new Promise<void>((r) => server.listen(0, '127.0.0.1', r));
const base = `http://127.0.0.1:${(server.address() as { port: number }).port}/v1`;
after(() => server.close());

const reply = (status: number, body: string, headers: Record<string, string> = {}): Handler => (_q, _b, res) => {
  res.writeHead(status, { 'content-type': 'application/json', ...headers });
  res.end(body);
};
const okBody = JSON.stringify({ id: 'r1', model: 'qwen', choices: [{ message: { content: 'hi' }, finish_reason: 'stop' }], usage: { prompt_tokens: 3, completion_tokens: 1, total_tokens: 4 } });
const req = (over: Partial<ProviderRequest> = {}): ProviderRequest => ({ model: 'qwen', messages: [{ role: 'user', content: 'hi' }], ...over });

test('Providers §1: the instance is a spec-version-1 LLMProviderInterface', () => {
  const p = openaiChat({ apiKey: '', baseUrl: base });
  assert.equal(p.name, 'openai-chat');
  assert.equal(p.specificationVersion, '1');
  assert.equal(typeof p.generate, 'function');
  assert.equal(typeof p.stream, 'function');
});

test('Providers §1.2: construction without a baseUrl fails (the runtime always passes the proxy)', () => {
  assert.throws(() => openaiChat({ apiKey: '' }), /baseUrl is required/);
});

test('Providers §2-§4: the request is translated to chat-completions and POSTed to {baseUrl}/chat/completions', async () => {
  handler = reply(200, okBody);
  seen.length = 0;
  await openaiChat({ apiKey: '', baseUrl: base }).generate(req({
    messages: [
      { role: 'system', content: 'sys' },
      { role: 'user', content: [{ type: 'text', text: 'look' }, { type: 'image', data: 'AAAA', mediaType: 'image/png' }] },
      { role: 'assistant', content: null, toolCalls: [{ id: 'c1', name: 'multiply', arguments: { a: 2, b: 3 } }] },
      { role: 'tool', toolCallId: 'c1', toolName: 'multiply', content: '6' },
      { role: 'tool', toolCallId: 'c2', toolName: 'x', content: { type: 'error', error: 'bad' } },
    ],
    tools: [{ type: 'function', function: { name: 'multiply', description: 'm', parameters: { type: 'object' } } }],
    toolChoice: { name: 'multiply' },
    parallelToolCalls: false,
    maxOutputTokens: 64,
    temperature: 0,
    stopSequences: ['END'],
    responseFormat: { type: 'json', schema: { type: 'object' } },
    providerOptions: { seed: 7 },
  }));
  const s = seen[0];
  assert.equal(s.url, '/v1/chat/completions');
  assert.equal(s.headers?.authorization, 'Bearer unused');
  assert.deepEqual(s.body, {
    model: 'qwen',
    messages: [
      { role: 'system', content: 'sys' },
      { role: 'user', content: [{ type: 'text', text: 'look' }, { type: 'image_url', image_url: { url: 'data:image/png;base64,AAAA' } }] },
      { role: 'assistant', content: null, tool_calls: [{ id: 'c1', type: 'function', function: { name: 'multiply', arguments: '{"a":2,"b":3}' } }] },
      { role: 'tool', tool_call_id: 'c1', content: '6' },
      { role: 'tool', tool_call_id: 'c2', content: 'Error: bad' },
    ],
    tools: [{ type: 'function', function: { name: 'multiply', description: 'm', parameters: { type: 'object' } } }],
    tool_choice: { type: 'function', function: { name: 'multiply' } },
    parallel_tool_calls: false,
    max_tokens: 64,
    temperature: 0,
    stop: ['END'],
    response_format: { type: 'json_schema', json_schema: { name: 'response', schema: { type: 'object' } } },
    seed: 7,
  });
});

test('Providers §1.2: defaultHeaders are forwarded and a fetch override carries the request', async () => {
  handler = reply(200, okBody);
  seen.length = 0;
  const calls: string[] = [];
  const viaFetch: typeof fetch = (u, init) => { calls.push(String(u)); return fetch(u, init); };
  await openaiChat({ apiKey: '', baseUrl: base, fetch: viaFetch, defaultHeaders: { 'x-loop': 'l1' } }).generate(req());
  assert.deepEqual(calls, [`${base}/chat/completions`]);
  assert.equal(seen[0].headers?.['x-loop'], 'l1');
});

test('Providers §5: the response maps content, tool calls, finish reason and usage', async () => {
  handler = reply(200, JSON.stringify({
    model: 'qwen',
    choices: [{ message: { content: null, reasoning_content: 'think', tool_calls: [{ id: 't1', type: 'function', function: { name: 'multiply', arguments: '{"a":17,"b":23}' } }] }, finish_reason: 'tool_calls' }],
    usage: { prompt_tokens: 10, completion_tokens: 5, total_tokens: 15 },
  }));
  const r = await openaiChat({ apiKey: '', baseUrl: base }).generate(req());
  assert.deepEqual(r, {
    content: null,
    reasoning: 'think',
    toolCalls: [{ id: 't1', name: 'multiply', arguments: { a: 17, b: 23 } }],
    finishReason: 'tool_calls',
    usage: { promptTokens: 10, completionTokens: 5, totalTokens: 15 },
    metadata: { model: 'qwen' },
  });
});

test('Providers §5: tool-call arguments that are not a JSON object are kept, not dropped', async () => {
  handler = reply(200, JSON.stringify({ choices: [{ message: { tool_calls: [{ id: 't1', function: { name: 'm', arguments: '{"a":' } }] }, finish_reason: 'tool_calls' }] }));
  const r = await openaiChat({ apiKey: '', baseUrl: base }).generate(req());
  assert.deepEqual(r.toolCalls, [{ id: 't1', name: 'm', arguments: {}, extraContent: { rawArguments: '{"a":' } }]);
});

// Providers §7 / §7.1
for (const [status, code, retryable] of [[429, 'rate_limit', true], [401, 'auth_error', false], [403, 'auth_error', false], [400, 'invalid_request', false], [404, 'invalid_request', false], [500, 'server_error', true], [503, 'server_error', true]] as const) {
  test(`Providers §7.1: HTTP ${status} is a ProviderError '${code}' (retryable ${retryable}) with origin provider:openai-chat`, async () => {
    handler = reply(status, '{"error":"no"}', status === 429 ? { 'retry-after': '7' } : {});
    const err = await openaiChat({ apiKey: '', baseUrl: base }).generate(req()).then(() => undefined, (e) => e);
    assert.ok(err instanceof ProviderError, `not a ProviderError: ${err}`);
    assert.equal(err.code, code);
    assert.equal(err.statusCode, status);
    assert.equal(err.isRetryable, retryable);
    assert.equal(err.origin, 'provider:openai-chat');
    if (status === 429) assert.equal(err.retryAfter, 7);
  });
}

test('Providers §7.1: a timeout is a ProviderError timeout', async () => {
  handler = () => {}; // never answers
  const err = await openaiChat({ apiKey: '', baseUrl: base, timeout: 50 }).generate(req()).then(() => undefined, (e) => e);
  assert.ok(err instanceof ProviderError);
  assert.equal(err.code, 'timeout');
  assert.equal(err.origin, 'provider:openai-chat');
});

test('Providers §7.1: a refused connection is a ProviderError unknown', async () => {
  const err = await openaiChat({ apiKey: '', baseUrl: 'http://127.0.0.1:1/v1' }).generate(req()).then(() => undefined, (e) => e);
  assert.ok(err instanceof ProviderError);
  assert.equal(err.code, 'unknown');
  assert.equal(err.origin, 'provider:openai-chat');
});

test('Providers §7: a 200 with a body that is not JSON, or without a message, is a ProviderError', async () => {
  handler = reply(200, '<html>');
  assert.equal((await openaiChat({ apiKey: '', baseUrl: base }).generate(req()).catch((e) => e)).code, 'unknown');
  handler = reply(200, '{"choices":[]}');
  assert.equal((await openaiChat({ apiKey: '', baseUrl: base }).generate(req()).catch((e) => e)).origin, 'provider:openai-chat');
});

test('Providers §7.1: codeForStatus', () => {
  assert.deepEqual([429, 401, 403, 408, 400, 422, 500, 502, 302].map(codeForStatus), ['rate_limit', 'auth_error', 'auth_error', 'timeout', 'invalid_request', 'invalid_request', 'server_error', 'server_error', 'unknown']);
});

// Real-output evidence (R49 I220): the bytes a real vLLM (qwen3.8-27b) returned
// through the coxswain model proxy, captured byte for byte by
// scripts/capture-vllm.ts. The replay serves those exact bytes.
for (const name of ['vllm-tool-call', 'vllm-final']) {
  test(`Providers §5: the real vLLM response ${name}.json parses`, async (t) => {
    const file = join(TESTDATA, `${name}.json`);
    if (!existsSync(file)) return t.skip(`SKIP: ${file} not captured`);
    const bytes = readFileSync(file, 'utf8');
    const expect = JSON.parse(readFileSync(join(TESTDATA, `${name}.expect.json`), 'utf8'));
    handler = reply(200, bytes);
    const r = await openaiChat({ apiKey: '', baseUrl: base }).generate(req());
    assert.deepEqual({ content: r.content, toolCalls: r.toolCalls, finishReason: r.finishReason, usage: r.usage }, expect);
  });
}

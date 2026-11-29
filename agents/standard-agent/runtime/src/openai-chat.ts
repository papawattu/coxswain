// An OpenAI chat-completions provider (Providers §1-§7). The spec mandates no
// wire API; this provider translates ProviderRequest to POST
// {baseUrl}/chat/completions and the reply back to ProviderResponse.
//
// The runtime constructs it with baseUrl = `${COX_MODEL_BASE_URL}/v1` (the
// Loop's model proxy) and sets request.model (see model.ts); the provider
// itself reads no environment.
import { ProviderError } from '@standardagents/spec';
import type {
  ContentPart,
  LLMProviderInterface,
  ProviderErrorCode,
  ProviderFactory,
  ProviderFinishReason,
  ProviderMessage,
  ProviderRequest,
  ProviderResponse,
  ProviderToolCallPart,
  ProviderToolResultContent,
} from '@standardagents/spec';

export const PROVIDER_NAME = 'openai-chat';
const ORIGIN = `provider:${PROVIDER_NAME}` as const;

function wirePart(p: ContentPart): Record<string, unknown> {
  switch (p.type) {
    case 'text':
      return { type: 'text', text: p.text };
    case 'image':
      return { type: 'image_url', image_url: { url: `data:${p.mediaType};base64,${p.data}`, ...(p.detail ? { detail: p.detail } : {}) } };
    case 'image_url':
      return { type: 'image_url', image_url: p.image_url };
    case 'file':
      return { type: 'file', file: { ...(p.filename ? { filename: p.filename } : {}), file_data: `data:${p.mediaType};base64,${p.data}` } };
  }
}

function toolResultText(c: ProviderToolResultContent): string {
  if (typeof c === 'string') return c;
  if (Array.isArray(c)) return c.map((p) => (p.type === 'text' ? p.text : `[${p.type}]`)).join('\n');
  return c.type === 'text' ? c.text : `Error: ${c.error}`;
}

export function toWireMessage(m: ProviderMessage): Record<string, unknown> {
  switch (m.role) {
    case 'system':
      return { role: 'system', content: m.content };
    case 'user':
      return { role: 'user', content: typeof m.content === 'string' ? m.content : m.content.map(wirePart) };
    case 'assistant':
      return {
        role: 'assistant',
        content: m.content ?? null,
        ...(m.toolCalls?.length
          ? { tool_calls: m.toolCalls.map((c) => ({ id: c.id, type: 'function', function: { name: c.name, arguments: JSON.stringify(c.arguments) } })) }
          : {}),
      };
    case 'tool':
      return { role: 'tool', tool_call_id: m.toolCallId, content: toolResultText(m.content) };
  }
}

export function toWireRequest(req: ProviderRequest): Record<string, unknown> {
  const body: Record<string, unknown> = { model: req.model, messages: req.messages.map(toWireMessage) };
  if (req.tools?.length) body.tools = req.tools.map((t) => ({ type: 'function', function: t.function }));
  if (req.toolChoice !== undefined) body.tool_choice = typeof req.toolChoice === 'string' ? req.toolChoice : { type: 'function', function: { name: req.toolChoice.name } };
  if (req.parallelToolCalls !== undefined) body.parallel_tool_calls = req.parallelToolCalls;
  if (req.maxOutputTokens !== undefined) body.max_tokens = req.maxOutputTokens;
  if (req.temperature !== undefined) body.temperature = req.temperature;
  if (req.topP !== undefined) body.top_p = req.topP;
  if (req.topK !== undefined) body.top_k = req.topK;
  if (req.stopSequences?.length) body.stop = req.stopSequences;
  if (req.responseFormat?.type === 'json') {
    body.response_format = req.responseFormat.schema
      ? { type: 'json_schema', json_schema: { name: 'response', schema: req.responseFormat.schema } }
      : { type: 'json_object' };
  }
  if (req.user !== undefined) body.user = req.user;
  return { ...body, ...(req.providerOptions ?? {}) };
}

function finishReason(raw: unknown, hasToolCalls: boolean): ProviderFinishReason {
  switch (raw) {
    case 'stop':
    case 'length':
    case 'tool_calls':
    case 'content_filter':
      return raw;
    case 'function_call':
      return 'tool_calls';
    case 'error':
      return 'error';
    default:
      return hasToolCalls ? 'tool_calls' : 'stop';
  }
}

function toolCall(t: { id: string; function: { name: string; arguments?: string } }): ProviderToolCallPart {
  const raw = t.function.arguments || '{}';
  try {
    const args = JSON.parse(raw);
    if (args && typeof args === 'object' && !Array.isArray(args)) return { id: t.id, name: t.function.name, arguments: args };
  } catch {
    // fall through
  }
  // Arguments that are not a JSON object are kept, not dropped, so the tool step can report them as an error result.
  return { id: t.id, name: t.function.name, arguments: {}, extraContent: { rawArguments: raw } };
}

export function fromWireResponse(j: any): ProviderResponse {
  const choice = j?.choices?.[0];
  if (!choice?.message) throw new ProviderError('the response has no choices[0].message', 'unknown', undefined, undefined, { origin: ORIGIN });
  const m = choice.message;
  const toolCalls: ProviderToolCallPart[] = (m.tool_calls ?? []).map(toolCall);
  return {
    content: m.content ?? null,
    reasoning: m.reasoning_content ?? m.reasoning ?? null,
    toolCalls,
    finishReason: finishReason(choice.finish_reason, toolCalls.length > 0),
    usage: {
      promptTokens: j.usage?.prompt_tokens ?? 0,
      completionTokens: j.usage?.completion_tokens ?? 0,
      totalTokens: j.usage?.total_tokens ?? (j.usage?.prompt_tokens ?? 0) + (j.usage?.completion_tokens ?? 0),
      ...(j.usage?.prompt_tokens_details?.cached_tokens !== undefined ? { cachedTokens: j.usage.prompt_tokens_details.cached_tokens } : {}),
    },
    ...(j.model ? { metadata: { model: j.model, ...(j.id ? { id: j.id } : {}) } } : {}),
  };
}

/** Providers §7.1: map an HTTP status to an error code. */
export function codeForStatus(status: number): ProviderErrorCode {
  if (status === 429) return 'rate_limit';
  if (status === 401 || status === 403) return 'auth_error';
  if (status === 408) return 'timeout';
  if (status >= 500) return 'server_error';
  if (status >= 400) return 'invalid_request';
  return 'unknown';
}

export const openaiChat: ProviderFactory = (config) => {
  if (!config.baseUrl) throw new Error(`${PROVIDER_NAME}: baseUrl is required (the runtime passes \${COX_MODEL_BASE_URL}/v1)`);
  const url = `${config.baseUrl.replace(/\/+$/, '')}/chat/completions`;
  // Providers §1.2: a fetch override MUST carry every request.
  const doFetch = config.fetch ?? fetch;

  const provider: LLMProviderInterface = {
    name: PROVIDER_NAME,
    specificationVersion: '1',
    async generate(req) {
      const signals = [req.signal, config.timeout ? AbortSignal.timeout(config.timeout) : undefined].filter((s): s is AbortSignal => !!s);
      let res: Response;
      try {
        res = await doFetch(url, {
          method: 'POST',
          headers: { ...(config.defaultHeaders ?? {}), 'content-type': 'application/json', authorization: `Bearer ${config.apiKey || 'unused'}` },
          body: JSON.stringify(toWireRequest(req)),
          signal: signals.length ? AbortSignal.any(signals) : undefined,
        });
      } catch (e) {
        const timedOut = e instanceof Error && e.name === 'TimeoutError';
        throw new ProviderError(`request to the model endpoint failed: ${e instanceof Error ? e.message : String(e)}`, timedOut ? 'timeout' : 'unknown', undefined, undefined, { origin: ORIGIN, cause: e });
      }
      const text = await res.text();
      if (!res.ok) {
        const ra = Number(res.headers.get('retry-after'));
        throw new ProviderError(`model endpoint returned ${res.status}: ${text.slice(0, 500)}`, codeForStatus(res.status), res.status, Number.isFinite(ra) && ra > 0 ? ra : undefined, { origin: ORIGIN });
      }
      let j: unknown;
      try {
        j = JSON.parse(text);
      } catch (e) {
        throw new ProviderError(`model endpoint returned a body that is not JSON: ${text.slice(0, 200)}`, 'unknown', res.status, undefined, { origin: ORIGIN, cause: e });
      }
      return fromWireResponse(j);
    },
    async stream() {
      // shortcut: generate only; SA1b adds stream if the step cycle needs it.
      throw new ProviderError(`${PROVIDER_NAME}: stream is not implemented`, 'invalid_request', undefined, undefined, { origin: ORIGIN });
    },
  };
  return provider;
};

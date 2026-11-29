// An OpenAI chat-completions provider (spec Models: a provider translates).
// Base URL is the Loop's model proxy (COX_MODEL_BASE_URL, bare, no /v1).
import type { ProviderFactory, ProviderRequest, ProviderResponse, ProviderMessage, LLMProviderInterface } from '@standardagents/spec';

function toWire(m: ProviderMessage): Record<string, unknown> {
  switch (m.role) {
    case 'system': return { role: 'system', content: m.content };
    case 'user': return { role: 'user', content: m.content };
    case 'assistant': return {
      role: 'assistant', content: m.content ?? null,
      ...(m.toolCalls?.length ? { tool_calls: m.toolCalls.map(c => ({ id: c.id, type: 'function', function: { name: c.name, arguments: JSON.stringify(c.arguments) } })) } : {}),
    };
    case 'tool': return { role: 'tool', tool_call_id: m.toolCallId, content: typeof m.content === 'string' ? m.content : JSON.stringify(m.content) };
  }
}

export const openaiChat: ProviderFactory = (config) => {
  const base = (config.baseUrl ?? process.env.COX_MODEL_BASE_URL ?? '').replace(/\/$/, '');
  const p: LLMProviderInterface = {
    name: 'openai-chat',
    specificationVersion: '1',
    async generate(req: ProviderRequest): Promise<ProviderResponse> {
      const body = {
        model: process.env.COX_MODEL ?? req.model, // the Loop picks the model; the package's id is a default
        messages: req.messages.map(toWire),
        ...(req.tools?.length ? { tools: req.tools.map(t => ({ type: 'function', function: t.function })), tool_choice: req.toolChoice ?? 'auto' } : {}),
        ...(req.maxOutputTokens ? { max_tokens: req.maxOutputTokens } : {}),
      };
      const r = await fetch(`${base}/v1/chat/completions`, {
        method: 'POST', signal: req.signal,
        headers: { 'content-type': 'application/json', authorization: `Bearer ${config.apiKey || 'unused'}` },
        body: JSON.stringify(body),
      });
      if (!r.ok) throw new Error(`model proxy ${r.status}: ${await r.text()}`);
      const j: any = await r.json();
      const c = j.choices[0];
      return {
        content: c.message.content ?? null,
        reasoning: c.message.reasoning_content ?? c.message.reasoning ?? null,
        toolCalls: (c.message.tool_calls ?? []).map((t: any) => ({ id: t.id, name: t.function.name, arguments: JSON.parse(t.function.arguments || '{}') })),
        finishReason: c.finish_reason === 'tool_calls' ? 'tool_calls' : c.finish_reason === 'length' ? 'length' : 'stop',
        usage: { promptTokens: j.usage?.prompt_tokens ?? 0, completionTokens: j.usage?.completion_tokens ?? 0, totalTokens: j.usage?.total_tokens ?? 0 },
      };
    },
    async stream() { throw new Error('stream not implemented in SA0'); },
  };
  return p;
};

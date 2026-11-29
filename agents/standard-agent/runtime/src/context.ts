// Context assembly (Runtime §4). Steps 1, 3, 5 and 7 are implemented here;
// steps 2, 4 and 6 are the hook positions, left as named no-op seams that
// SA3 (hooks) fills.
//
//   1 interpolate the system prompt           renderSystemPrompt
//   2 after_system_message                    hookSeam.after_system_message   (SA3)
//   3 stable snapshot of persisted history    snapshot
//   4 filter_messages, exactly once           hookSeam.filter_messages        (SA3)
//   5 transform to provider messages          toProviderMessages
//   6 prefilter_llm_history                   hookSeam.prefilter_llm_history  (SA3)
//   7 dispatch                                run.ts calls the provider with the result
import type { Message, ProviderMessage, ProviderSystemMessage, ProviderToolCallPart } from '@standardagents/spec';

/** The three request-context hook positions. SA3 replaces these identities with the registered hooks. */
export const hookSeam = {
  after_system_message: async (m: ProviderSystemMessage): Promise<ProviderSystemMessage> => m,
  filter_messages: async (snapshot: Message[]): Promise<Message[]> => snapshot,
  prefilter_llm_history: async (messages: ProviderMessage[]): Promise<ProviderMessage[]> => messages,
};

type Part = { type: 'text'; content: string } | { type: 'include'; prompt: string } | { type: 'env'; property: string };
export interface PromptLike { prompt: unknown; env?: Record<string, string> }

/**
 * Step 1 (and Prompts §2.4): render a prompt's content. Includes resolve
 * recursively (definition-time validation already rejected cycles; the depth
 * guard is a second line). An env part resolves through `env`, which applies
 * the Threads §2.3 precedence.
 */
export async function renderSystemPrompt(
  prompt: PromptLike,
  loadPrompt: (name: string) => PromptLike | undefined,
  env: (property: string) => Promise<string>,
  depth = 0,
): Promise<string> {
  if (depth > 32) throw new Error('prompt include depth exceeds 32 (a cycle?)');
  if (typeof prompt.prompt === 'string') return prompt.prompt;
  let out = '';
  for (const part of prompt.prompt as Part[]) {
    if (part.type === 'text') out += part.content;
    else if (part.type === 'env') out += await env(part.property);
    else {
      const inc = loadPrompt(part.prompt);
      if (!inc) throw new Error(`included prompt '${part.prompt}' is not defined`);
      out += await renderSystemPrompt(inc, loadPrompt, env, depth + 1);
    }
  }
  return out;
}

/** Step 3: the stable snapshot is a deep copy of what is persisted at this moment. */
export function snapshot(persisted: readonly Message[]): Message[] {
  return structuredClone(persisted) as Message[];
}

/** Which side wrote a stored message (kept in metadata.side; roles alone are perspective, not authorship). */
export function sideOf(m: Message): 'a' | 'b' {
  const s = (m.metadata as Record<string, unknown> | undefined)?.side;
  if (s === 'a' || s === 'b') return s;
  return m.role === 'user' ? 'b' : 'a';
}

export interface TransformOptions {
  /** The side whose context is being assembled. */
  side: 'a' | 'b';
  /** Index of the first message of the current side turn. */
  turnStart: number;
  /** Prompts §1.2 includeChat: include chat messages from before this turn. */
  includeChat: boolean;
  /** Prompts §1.2 includePastTools: include tool calls/results from before this turn. */
  includePastTools: boolean;
}

/**
 * Step 5: persisted messages to provider messages, from `side`'s perspective
 * (Runtime §4): the side's own turns are `assistant`, the opposite side's
 * turns are `user`, and the opposite side's tool calls are not visible.
 *
 * Coxswain interpretation of includeChat/includePastTools (both default
 * false): messages of the CURRENT side turn are always included (the inbound
 * message and this turn's steps), so a multi-step tool loop sees its own
 * results; the flags decide whether messages from EARLIER turns are included.
 */
export function toProviderMessages(snap: readonly Message[], o: TransformOptions): ProviderMessage[] {
  const out: ProviderMessage[] = [];
  snap.forEach((m, i) => {
    const current = i >= o.turnStart;
    const own = sideOf(m) === o.side;
    const isTool = m.role === 'tool' || !!m.tool_calls;
    if (!current && !(isTool ? o.includePastTools : o.includeChat)) return;
    if (m.role === 'system') return; // the rendered system prompt replaces stored system messages
    if (m.role === 'tool') {
      if (!own) return;
      out.push({
        role: 'tool',
        toolCallId: m.tool_call_id ?? '',
        toolName: m.name ?? '',
        content: m.tool_status === 'error' ? { type: 'error', error: m.content ?? '' } : (m.content ?? ''),
      });
      return;
    }
    if (own) {
      const calls: ProviderToolCallPart[] = m.tool_calls
        ? (JSON.parse(m.tool_calls) as { id: string; function: { name: string; arguments: string } }[]).map((c) => ({ id: c.id, name: c.function.name, arguments: JSON.parse(c.function.arguments || '{}') }))
        : [];
      if (!m.content && !calls.length) return;
      out.push({ role: 'assistant', content: m.content, ...(calls.length ? { toolCalls: calls } : {}) });
    } else if (m.content) {
      // the opposite side's text is a user turn; its tool calls are not visible
      out.push({ role: 'user', content: m.content });
    }
  });
  return out;
}

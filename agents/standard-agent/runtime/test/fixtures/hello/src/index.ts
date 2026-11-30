// The registry module: named registries of lazy loaders. __meta is added by
// coxswain's packer (src/pack.ts) from package.json.
import { defineAgent, defineHook, defineModel, definePrompt, defineTool } from '@standardagents/spec';
import { z } from 'zod';
import { openaiChat } from '../../../../src/openai-chat.ts';

const lab_qwen = defineModel({ name: 'lab_qwen', provider: openaiChat, model: 'qwen3.8-27b' });

const multiply = defineTool({
  description: 'Multiply two integers and return the product.',
  args: z.object({ a: z.number().int().describe('first factor'), b: z.number().int().describe('second factor') }),
  execute: async (_state: unknown, args: { a: number; b: number }) => ({ status: 'success' as const, result: String(args.a * args.b) }),
});

const hello_prompt = definePrompt({
  name: 'hello_prompt',
  toolDescription: 'Answers arithmetic questions using the multiply tool.',
  model: 'lab_qwen',
  prompt: 'You are a calculator. Always call the multiply tool for multiplication, then answer with just the number.',
  tools: ['multiply'],
  hooks: ['hookcheck'],
});

// A visible proof that the hook layer runs in the packed image: the system
// message only carries the HOOKCHECK instruction if after_system_message
// fired (SA3 kind evidence: a run whose prompt contains HOOKCHECK must
// answer exactly "hooks OK" — the word "contains" because the operator's
// phase prompt appends shared memory after the goal).
const hookcheck = defineHook({
  hook: 'after_system_message',
  id: 'hookcheck',
  execute: async (_state: unknown, systemMessage: string) =>
    `${systemMessage} If the user's message contains the word HOOKCHECK, answer exactly: hooks OK.`,
});

const hello_agent = defineAgent({
  name: 'hello_agent',
  sideA: { prompt: 'hello_prompt', maxSteps: 4 },
  sideB: { human: true },
  exposeAsTool: true,
  toolDescription: 'A calculator agent.',
});

export const agents = { hello_agent: async () => hello_agent };
export const prompts = { hello_prompt: async () => hello_prompt };
export const tools = { multiply: async () => multiply };
export const models = { lab_qwen: async () => lab_qwen };
export const hooks = { hookcheck: async () => hookcheck };
export const handlers = {};

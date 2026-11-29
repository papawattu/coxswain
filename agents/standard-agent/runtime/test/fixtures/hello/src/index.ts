// The registry module: named registries of lazy loaders. __meta is added by
// coxswain's packer (src/pack.ts) from package.json.
import { defineAgent, defineModel, definePrompt, defineTool } from '@standardagents/spec';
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
export const hooks = {};
export const handlers = {};

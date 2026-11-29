// The packed shape (Packaging): named registries of lazy loaders plus __meta.
import { defineAgent, defineModel, definePrompt, defineTool, type PackedExports, type PackedMeta } from '@standardagents/spec';
import { z } from 'zod';
import { openaiChat } from './openai-chat.js';

const model = defineModel({ name: 'lab_qwen', provider: openaiChat, model: 'qwen3.8-27b' });

const multiply = defineTool({
  description: 'Multiply two integers and return the product.',
  args: z.object({ a: z.number().int(), b: z.number().int() }),
  execute: async (_state: unknown, args: { a: number; b: number }) => ({ status: 'success', result: String(args.a * args.b) }),
} as any);

const prompt = definePrompt({
  name: 'hello_prompt',
  toolDescription: 'Answers arithmetic questions using the multiply tool.',
  model: 'lab_qwen',
  prompt: 'You are a calculator. Always call the multiply tool for multiplication, then answer with just the number.',
  tools: ['multiply'],
} as any);

const agent = defineAgent({
  name: 'hello_agent',
  sideA: { prompt: 'hello_prompt', stopOnResponse: true, maxSteps: 4 },
  sideB: { human: true },
  exposeAsTool: true,
  toolDescription: 'A calculator agent.',
} as any);

export const agents = { hello_agent: async () => agent };
export const prompts = { hello_prompt: async () => prompt };
export const tools = { multiply: async () => multiply };
export const models = { lab_qwen: async () => model };
export const hooks = {};
export const handlers = {};
export const __meta: PackedMeta = { packageId: 'standardagent-hello', version: '0.0.1', entryAgents: ['hello_agent'], packedAt: Date.now() };

// Compile-time check that the module has the packed shape.
const _shape: PackedExports = { agents, prompts, tools, models, hooks, handlers, __meta };
void _shape;

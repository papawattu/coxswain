// A scoped package with one entry agent (calc) and one internal agent
// (helper), for the qualified-name and visibility specs.
import { defineAgent, defineModel, definePrompt, defineTool } from '@standardagents/spec';
import { openaiChat } from '../../../../src/openai-chat.ts';

const m = defineModel({ name: 'm', provider: openaiChat, model: 'x' });
const p = definePrompt({ name: 'p', toolDescription: 'p', model: 'm', prompt: 'p', tools: ['add'] });
const add = defineTool({ description: 'add', execute: async () => ({ status: 'success', result: '0' }) });
const side = { prompt: 'p' } as const;

export const agents = {
  calc: async () => defineAgent({ name: 'calc', sideA: side, sideB: { human: true }, exposeAsTool: true, toolDescription: 'calc' }),
  helper: async () => defineAgent({ name: 'helper', sideA: side, sideB: { human: true } }),
};
export const prompts = { p: async () => p };
export const tools = { add: async () => add };
export const models = { m: async () => m };
export const hooks = {};
export const handlers = {};

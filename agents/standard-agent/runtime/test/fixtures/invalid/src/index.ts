// A package that loads but fails definition-time validation: the agent's
// side A names a prompt that is not defined (Agents §8 item 4).
export const agents = { broken: async () => ({ name: 'broken', sideA: { prompt: 'missing' }, sideB: { human: true } }) };
export const prompts = {};
export const tools = {};
export const models = {};
export const hooks = {};
export const handlers = {};

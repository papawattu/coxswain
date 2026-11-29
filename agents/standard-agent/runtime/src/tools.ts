// Function tools to the provider tool schema (Providers §4).
//
// A tool's `args` is a zod schema built by the zod copy bundled into the agent
// package, not the runtime's own copy. z.toJSONSchema reads the schema's
// internal definition, so the runtime's copy must understand the bundle's
// (both are zod 4); test/tools.test.ts proves that with a bundled fixture.
import { z } from 'zod';
import type { ProviderTool, ToolDefinition } from '@standardagents/spec';

const EMPTY_OBJECT = { type: 'object', properties: {}, additionalProperties: false };

export function argsJSONSchema(args: unknown): Record<string, unknown> {
  if (args === null || args === undefined) return EMPTY_OBJECT;
  const schema = z.toJSONSchema(args as z.ZodType, { io: 'input' }) as Record<string, unknown>;
  delete schema.$schema;
  return schema;
}

export function toProviderTool(name: string, def: Pick<ToolDefinition, 'description' | 'args'>): ProviderTool {
  return { type: 'function', function: { name, description: def.description, parameters: argsJSONSchema(def.args) } };
}

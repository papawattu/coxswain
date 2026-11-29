// Providers §4: function tools to the provider tool schema, across the bundle's own zod copy.
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { z } from 'zod';
import { loadPackage } from '../src/load.ts';
import { argsJSONSchema, toProviderTool } from '../src/tools.ts';
import { packFixture } from './helpers.ts';

test("Providers §4: a bundled tool's args (the bundle's zod copy) convert with the runtime's z.toJSONSchema", async () => {
  const { pkg } = await loadPackage(await packFixture('hello'));
  const multiply = pkg!.defs.tools.get('multiply')!;
  // Precondition: this really is a different zod copy from the runtime's. (zod 4's
  // instanceof matches by trait across copies, so compare the constructors.)
  assert.notEqual((multiply.args as object).constructor, z.ZodObject, 'the bundle shares the runtime zod; the cross-copy case is not being tested');
  assert.equal((multiply.args as object).constructor.name, z.ZodObject.name);
  assert.deepEqual(toProviderTool('multiply', multiply as never), {
    type: 'function',
    function: {
      name: 'multiply',
      description: 'Multiply two integers and return the product.',
      parameters: {
        type: 'object',
        properties: {
          a: { type: 'integer', description: 'first factor', minimum: Number.MIN_SAFE_INTEGER, maximum: Number.MAX_SAFE_INTEGER },
          b: { type: 'integer', description: 'second factor', minimum: Number.MIN_SAFE_INTEGER, maximum: Number.MAX_SAFE_INTEGER },
        },
        required: ['a', 'b'],
      },
    },
  });
});

test('Providers §4: a tool with no args gets an empty object schema', () => {
  assert.deepEqual(argsJSONSchema(null), { type: 'object', properties: {}, additionalProperties: false });
});

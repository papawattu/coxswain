// Packaging: Qualified Names and Visibility Rules.
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { loadPackage, Registry } from '../src/load.ts';
import { packFixture } from './helpers.ts';

async function registry() {
  const hello = (await loadPackage(await packFixture('hello'))).pkg!;
  const calc = (await loadPackage(await packFixture('calc'))).pkg!;
  return new Registry([hello, calc]);
}
const global = { type: 'global' } as const;
const inHello = { type: 'packed', packageId: 'standardagent-hello' } as const;
const inCalc = { type: 'packed', packageId: '@acme/standardagent-calc' } as const;

test('Visibility: packed code sees its own contents by local name', async () => {
  const r = await registry();
  assert.equal(r.resolve('tools', 'multiply', inHello)?.description, 'Multiply two integers and return the product.');
  assert.equal(r.resolve('agents', 'helper', inCalc)?.name, 'helper');
});

test('Visibility: packed code sees its own contents by its own qualified name', async () => {
  const r = await registry();
  assert.ok(r.resolve('prompts', 'standardagent-hello/hello_prompt', inHello));
});

test('Visibility: a local name never reaches into another package', async () => {
  const r = await registry();
  assert.equal(r.resolve('tools', 'add', inHello), undefined);
  assert.equal(r.resolve('agents', 'calc', inHello), undefined);
});

test('Visibility: global code sees entry agents by qualified name, never by local name', async () => {
  const r = await registry();
  assert.equal(r.resolve('agents', 'standardagent-hello/hello_agent', global)?.name, 'hello_agent');
  assert.equal(r.resolve('agents', 'hello_agent', global), undefined);
});

test('Visibility: global and other-package code do not see package internals', async () => {
  const r = await registry();
  assert.equal(r.resolve('tools', 'standardagent-hello/multiply', global), undefined);
  assert.equal(r.resolve('agents', '@acme/standardagent-calc/helper', global), undefined);
  assert.equal(r.resolve('prompts', '@acme/standardagent-calc/p', inHello), undefined);
});

test('Visibility: packed code sees another package\'s entry agents', async () => {
  const r = await registry();
  assert.equal(r.resolve('agents', '@acme/standardagent-calc/calc', inHello)?.name, 'calc');
});

test('Qualified Names: a scoped package id has a slash; the second slash ends it', async () => {
  const r = await registry();
  assert.equal(r.resolve('agents', '@acme/standardagent-calc/calc', global)?.__package.packageId, '@acme/standardagent-calc');
  // "@scope/name" has one slash and is unqualified: from global code it resolves to nothing.
  assert.equal(r.resolve('agents', '@acme/calc', global), undefined);
});

test('Qualified Names: an unknown package id resolves to nothing', async () => {
  const r = await registry();
  assert.equal(r.resolve('agents', 'nope/hello_agent', global), undefined);
});

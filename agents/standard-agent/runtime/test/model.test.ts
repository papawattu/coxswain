// How a ModelDefinition becomes a provider call in a Loop (src/model.ts).
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { createProvider, modelBaseUrl, requestModelId } from '../src/model.ts';

test('coxswain interpretation: COX_MODEL overrides the package model id', () => {
  assert.equal(requestModelId({ model: 'pkg-model' }, { COX_MODEL: 'loop-model' }), 'loop-model');
});

test('coxswain interpretation: without COX_MODEL the package model id is sent', () => {
  assert.equal(requestModelId({ model: 'pkg-model' }, {}), 'pkg-model');
  assert.equal(requestModelId({ model: 'pkg-model' }, { COX_MODEL: '' }), 'pkg-model');
});

test('the provider base URL is ${COX_MODEL_BASE_URL}/v1 (the variable is bare)', () => {
  assert.equal(modelBaseUrl({ COX_MODEL_BASE_URL: 'http://proxy:8080' }), 'http://proxy:8080/v1');
  assert.equal(modelBaseUrl({ COX_MODEL_BASE_URL: 'http://proxy:8080/' }), 'http://proxy:8080/v1');
});

test('no COX_MODEL_BASE_URL is an error, not a default endpoint', () => {
  assert.throws(() => modelBaseUrl({}), /COX_MODEL_BASE_URL is not set/);
});

test('createProvider passes the proxy URL and no key to any provider factory', () => {
  let got: unknown;
  createProvider({ provider: ((c: unknown) => { got = c; return {}; }) as never }, { COX_MODEL_BASE_URL: 'http://p:1' });
  assert.deepEqual(got, { apiKey: 'unused', baseUrl: 'http://p:1/v1' });
});

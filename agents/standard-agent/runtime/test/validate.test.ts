// Definition-time validation: Agents §8, Prompts §9 (+ §2.4, §3.4), Models §6,
// Tools `uses`, Packaging. Each spec asserts the exact code and path, so a
// check that stops firing, or fires on the wrong field, fails.
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { loadPackage, Registry } from '../src/load.ts';
import { validatePackage } from '../src/validate.ts';
import { issuesOf, packageModule, packFixture } from './helpers.ts';

const at = (issues: { code: string; path: string; severity: string }[]) => issues.map((i) => `${i.severity} ${i.code} @ ${i.path}`).sort();

test('a valid package has no issues (the baseline every other spec mutates)', async () => {
  assert.deepEqual(await issuesOf(packageModule()), []);
});

test('the packed hello fixture has no issues', async () => {
  const { pkg } = await loadPackage(await packFixture('hello'));
  assert.deepEqual(validatePackage(pkg!, new Registry([pkg!])), []);
});

test('Agents §8 SHOULD: every issue is reported in one pass as {code, severity, message, path}', async () => {
  const issues = await issuesOf(packageModule({
    agents: { a: { name: 'a', sideA: { human: true }, sideB: { human: true } } },
    prompts: { p: { name: 'p', toolDescription: '', model: 'gone', prompt: 'p' } },
  }));
  assert.ok(issues.length >= 3);
  for (const i of issues) assert.deepEqual(Object.keys(i).sort(), ['code', 'message', 'path', 'severity']);
});

// --- Agents §8 ---------------------------------------------------------------

test('Agents §8.1: both sides human is rejected', async () => {
  const i = await issuesOf(packageModule({ agents: { a: { name: 'a', sideA: { human: true }, sideB: { human: true } } } }));
  assert.deepEqual(at(i), ['error agent_both_sides_human @ agents.a.sideB']);
});

test('Agents §8.2: subagents on a human side is rejected', async () => {
  const i = await issuesOf(packageModule({ agents: { a: { name: 'a', sideA: { prompt: 'p' }, sideB: { human: true, subagents: [{ agent: 'a' }] } } } }));
  assert.ok(at(i).includes('error agent_subagents_on_human_side @ agents.a.sideB.subagents'));
});

test('Agents §8.3: a side with zero backings is rejected', async () => {
  const i = await issuesOf(packageModule({ agents: { a: { name: 'a', sideA: { prompt: 'p' }, sideB: {} } } }));
  assert.deepEqual(at(i), ['error agent_side_backing_missing @ agents.a.sideB']);
});

test('Agents §8.3: a side with more than one backing is rejected', async () => {
  const i = await issuesOf(packageModule({ agents: { a: { name: 'a', sideA: { prompt: 'p', handler: 'h' }, sideB: { human: true } } }, handlers: { h: { execute: async () => {} } } }));
  assert.deepEqual(at(i), ['error agent_side_backing_conflict @ agents.a.sideA']);
});

test('Agents §8.4: a prompt side referencing an undefined prompt is rejected', async () => {
  const i = await issuesOf(packageModule({ agents: { a: { name: 'a', sideA: { prompt: 'missing' }, sideB: { human: true } } } }));
  assert.deepEqual(at(i), ['error agent_prompt_undefined @ agents.a.sideA.prompt']);
});

test('Agents §8.4 / Packaging (PK1): a handler side referencing an undefined handler is rejected', async () => {
  const i = await issuesOf(packageModule({ agents: { a: { name: 'a', sideA: { prompt: 'p' }, sideB: { handler: 'missing' } } } }));
  assert.deepEqual(at(i), ['error agent_handler_undefined @ agents.a.sideB.handler']);
});

test('Agents §8.4: a handler that is defined passes', async () => {
  const i = await issuesOf(packageModule({ agents: { a: { name: 'a', sideA: { prompt: 'p' }, sideB: { handler: 'h' } } }, handlers: { h: { execute: async () => {} } } }));
  assert.deepEqual(i, []);
});

test('Agents §8.5: a relationship name on both sides is rejected', async () => {
  const i = await issuesOf(packageModule({
    agents: {
      a: { name: 'a', sideA: { prompt: 'p', subagents: [{ agent: 'c' }] }, sideB: { prompt: 'p', subagents: [{ agent: 'c' }] } },
      c: { name: 'c', sideA: { prompt: 'p' }, sideB: { human: true } },
    },
  }));
  assert.deepEqual(at(i), ['error subagent_relationship_duplicate @ agents.a.sideB.subagents[0].as']);
});

test('Agents §8.5: a relationship name colliding with a tool name is rejected', async () => {
  const i = await issuesOf(packageModule({
    agents: {
      a: { name: 'a', sideA: { prompt: 'p', subagents: [{ agent: 'c', as: 't' }] }, sideB: { human: true } },
      c: { name: 'c', sideA: { prompt: 'p' }, sideB: { human: true } },
    },
  }));
  assert.deepEqual(at(i), ['error subagent_relationship_tool_collision @ agents.a.sideA.subagents[0].as']);
});

test('Agents §8.5: a relationship name colliding with a reserved lifecycle tool is rejected', async () => {
  const i = await issuesOf(packageModule({
    agents: {
      a: { name: 'a', sideA: { prompt: 'p', subagents: [{ agent: 'c', as: 'subagent_create' }] }, sideB: { human: true } },
      c: { name: 'c', sideA: { prompt: 'p' }, sideB: { human: true } },
    },
  }));
  assert.deepEqual(at(i), ['error subagent_relationship_reserved_name @ agents.a.sideA.subagents[0].as']);
});

test('Agents (Subagents §2): a relationship to an agent that does not resolve is rejected', async () => {
  const i = await issuesOf(packageModule({ agents: { a: { name: 'a', sideA: { prompt: 'p', subagents: [{ agent: 'ghost' }] }, sideB: { human: true } } } }));
  assert.deepEqual(at(i), ['error subagent_agent_undefined @ agents.a.sideA.subagents[0].agent']);
});

test('Agents §8.6: maxSteps or a session binding on a non-prompt side is rejected', async () => {
  const i = await issuesOf(packageModule({
    agents: { a: { name: 'a', sideA: { prompt: 'p' }, sideB: { handler: 'h', maxSteps: 3, sessionStop: { name: 't' } } } },
    handlers: { h: { execute: async () => {} } },
  }));
  assert.deepEqual(at(i), [
    'error agent_side_option_invalid_for_backing @ agents.a.sideB.maxSteps',
    'error agent_side_option_invalid_for_backing @ agents.a.sideB.sessionStop',
  ]);
});

test('Agents §8.7: a session binding not in object form is rejected', async () => {
  const i = await issuesOf(packageModule({ agents: { a: { name: 'a', sideA: { prompt: 'p', sessionStop: 't' }, sideB: { human: true } } } }));
  assert.deepEqual(at(i), ['error agent_session_binding_legacy_string @ agents.a.sideA.sessionStop']);
});

test('Packaging: a registry key that differs from the definition name is rejected', async () => {
  const i = await issuesOf(packageModule({ agents: { a: { name: 'other', sideA: { prompt: 'p' }, sideB: { human: true } } } }));
  assert.deepEqual(at(i), ['error package_name_mismatch @ agents.a.name']);
});

// --- Prompts §9, §2.4, §3 ------------------------------------------------------

const prompt = (p: Record<string, unknown>) => packageModule({ prompts: { p: { name: 'p', toolDescription: 'p', model: 'm', prompt: 'p', tools: ['t'], ...p } } });

test('Prompts §9.1.1: name must be a non-empty string', async () => {
  assert.ok(at(await issuesOf(prompt({ name: '' }))).includes('error prompt_name_missing @ prompts.p.name'));
});

test('Prompts §9.1.2: toolDescription must be a non-empty string', async () => {
  assert.deepEqual(at(await issuesOf(prompt({ toolDescription: '' }))), ['error prompt_tool_description_missing @ prompts.p.toolDescription']);
});

test('Prompts §9.1.3: model must reference a defined model', async () => {
  assert.deepEqual(at(await issuesOf(prompt({ model: 'gone' }))), ['error prompt_model_undefined @ prompts.p.model']);
});

test('Prompts §9.1.4: prompt must be a string or a valid structured array', async () => {
  assert.deepEqual(at(await issuesOf(prompt({ prompt: 42 }))), ['error prompt_content_invalid @ prompts.p.prompt']);
  assert.deepEqual(at(await issuesOf(prompt({ prompt: [{ type: 'text' }] }))), ['error prompt_content_invalid @ prompts.p.prompt']);
  assert.deepEqual(await issuesOf(prompt({ prompt: [{ type: 'text', content: 'hi' }, { type: 'env', property: 'X' }] })), []);
});

test('Prompts §2.4: an include of an undefined prompt is rejected', async () => {
  assert.deepEqual(at(await issuesOf(prompt({ prompt: [{ type: 'include', prompt: 'gone' }] }))), ['error prompt_include_undefined @ prompts.p.prompt[0].prompt']);
});

test('Prompts §2.4: a circular include is rejected', async () => {
  const i = await issuesOf(packageModule({
    prompts: {
      p: { name: 'p', toolDescription: 'p', model: 'm', prompt: [{ type: 'include', prompt: 'q' }], tools: ['t'] },
      q: { name: 'q', toolDescription: 'q', model: 'm', prompt: [{ type: 'include', prompt: 'p' }] },
    },
  }));
  assert.deepEqual(at(i), ['error prompt_include_cycle @ prompts.p.prompt', 'error prompt_include_cycle @ prompts.q.prompt']);
});

test('Prompts §2.4: a non-circular include chain passes', async () => {
  const i = await issuesOf(packageModule({
    prompts: {
      p: { name: 'p', toolDescription: 'p', model: 'm', prompt: [{ type: 'include', prompt: 'q' }, { type: 'include', prompt: 'q' }], tools: ['t'] },
      q: { name: 'q', toolDescription: 'q', model: 'm', prompt: 'shared' },
    },
  }));
  assert.deepEqual(i, []);
});

test("Prompts §9.2.1: toolChoice must be 'auto', 'none' or 'required'", async () => {
  assert.deepEqual(at(await issuesOf(prompt({ toolChoice: 'always' }))), ['error prompt_tool_choice_invalid @ prompts.p.toolChoice']);
  assert.deepEqual(await issuesOf(prompt({ toolChoice: 'required' })), []);
});

test('Prompts §9.2.2: reasoning.level must be a number from 0 to 100', async () => {
  assert.deepEqual(at(await issuesOf(prompt({ reasoning: { level: 101 } }))), ['error prompt_reasoning_level_invalid @ prompts.p.reasoning.level']);
  assert.deepEqual(at(await issuesOf(prompt({ reasoning: { level: -1 } }))), ['error prompt_reasoning_level_invalid @ prompts.p.reasoning.level']);
  assert.deepEqual(await issuesOf(prompt({ reasoning: { level: 0 } })), []);
  assert.deepEqual(await issuesOf(prompt({ reasoning: { level: 100 } })), []);
});

test('Prompts §9.2.3: recentImageThreshold must be a positive integer', async () => {
  assert.deepEqual(at(await issuesOf(prompt({ recentImageThreshold: 0 }))), ['error prompt_recent_image_threshold_invalid @ prompts.p.recentImageThreshold']);
  assert.deepEqual(at(await issuesOf(prompt({ recentImageThreshold: 2.5 }))), ['error prompt_recent_image_threshold_invalid @ prompts.p.recentImageThreshold']);
  assert.deepEqual(await issuesOf(prompt({ recentImageThreshold: 3 })), []);
});

test('Prompts §3.4: a tools entry that declares a subagent relationship is rejected', async () => {
  assert.deepEqual(at(await issuesOf(prompt({ tools: [{ name: 't', agent: 'a' }] }))), ['error prompt_tool_relationship @ prompts.p.tools[0]']);
});

test('Prompts §3.4: a reserved lifecycle tool name in tools is rejected', async () => {
  assert.deepEqual(at(await issuesOf(prompt({ tools: ['subagents'] }))), ['error prompt_tool_relationship @ prompts.p.tools[0]']);
});

test('Prompts §3: a tools entry that names nothing callable is rejected (tool, prompt, or agent)', async () => {
  assert.deepEqual(at(await issuesOf(prompt({ tools: ['nope'] }))), ['error prompt_tool_undefined @ prompts.p.tools[0]']);
  // a sub-prompt, a handoff agent, and a configured tool all resolve
  assert.deepEqual(await issuesOf(prompt({ tools: ['p', 'a', { name: 't', env: { K: 'v' } }] })), []);
});

// --- Models §6 ---------------------------------------------------------------

const model = (m: Record<string, unknown>, extra: Record<string, Record<string, unknown>> = {}) => packageModule({ models: { m: { name: 'm', provider: () => ({}), model: 'x', ...m }, ...extra } });

test('Models §6.1: name must be non-empty and contain no spaces', async () => {
  assert.ok(at(await issuesOf(model({ name: 'm x' }))).includes('error model_name_invalid @ models.m.name'));
});

test('Models §6.1: name must be unique', async () => {
  assert.ok(at(await issuesOf(model({}, { m2: { name: 'm', provider: () => ({}), model: 'y' } }))).includes('error model_name_duplicate @ models.m2.name'));
});

test('Models §6.2: provider must be a provider factory function', async () => {
  assert.deepEqual(at(await issuesOf(model({ provider: 'openai' }))), ['error model_provider_invalid @ models.m.provider']);
});

test('Models §6.3: model must not be an empty string', async () => {
  assert.deepEqual(at(await issuesOf(model({ model: '' }))), ['error model_id_missing @ models.m.model']);
});

test('Models §6 SHOULD: a fallback that is not a defined model is a warning', async () => {
  assert.deepEqual(at(await issuesOf(model({ fallbacks: ['gone'] }))), ['warning model_fallback_undefined @ models.m.fallbacks[0]']);
  assert.deepEqual(await issuesOf(model({ fallbacks: ['m2'] }, { m2: { name: 'm2', provider: () => ({}), model: 'y' } })), []);
});

// --- Tools -------------------------------------------------------------------

const tool = (t: Record<string, unknown>, key = 't') => packageModule({ tools: { t: undefined, [key]: { description: 't', args: null, execute: async () => ({ status: 'success' }), ...t } }, prompts: { p: { name: 'p', toolDescription: 'p', model: 'm', prompt: 'p' } } });

test('Tools / Packaging (PK2): a uses target the package does not include is rejected', async () => {
  assert.deepEqual(at(await issuesOf(tool({ uses: ['p', 'ghost'] }))), ['error tool_uses_undefined @ tools.t.uses[1]']);
  assert.deepEqual(await issuesOf(tool({ uses: ['p', 'a', 't'] })), []);
});

test('Tools: uses must be an array of names', async () => {
  assert.deepEqual(at(await issuesOf(tool({ uses: 'p' }))), ['error tool_uses_invalid @ tools.t.uses']);
  assert.deepEqual(at(await issuesOf(tool({ uses: ['p', 42] }))), ['error tool_uses_invalid @ tools.t.uses']);
});

test("Tools: a tool name with '/' is rejected", async () => {
  assert.deepEqual(at(await issuesOf(tool({}, 'a/b'))), ['error tool_name_invalid @ tools.a/b']);
});

test('Prompts §3.4: a tool registered under a reserved lifecycle name is rejected', async () => {
  assert.deepEqual(at(await issuesOf(tool({}, 'subagent_message'))), ['error tool_name_reserved @ tools.subagent_message']);
});

test('Tools: a function tool without execute is rejected', async () => {
  assert.deepEqual(at(await issuesOf(tool({ execute: undefined }))), ['error tool_execute_missing @ tools.t.execute']);
});

test('Tools: args that cannot become a provider JSON Schema are rejected at definition time', async () => {
  assert.deepEqual(at(await issuesOf(tool({ args: { not: 'a zod schema' } }))), ['error tool_args_invalid @ tools.t.args']);
});

// --- Hooks (Hooks §1.2; Runtime §7 composition) ------------------------------

const hook = (h: Record<string, unknown>, key = 'h') => packageModule({ hooks: { [key]: { id: key, hook: 'after_system_message', execute: async () => null, ...h } } });

test('Hooks §1.2: a well-formed hook definition has no issues', async () => {
  assert.deepEqual(await issuesOf(hook({})), []);
  assert.deepEqual(await issuesOf(hook({}, 'another_hook')), []);
});

test('Hooks §1.1: the hook name must be a thread-scoped hook name', async () => {
  assert.deepEqual(at(await issuesOf(hook({ hook: 'user_client_attached' }))), ['error hook_name_invalid @ hooks.h.hook']);
  assert.deepEqual(at(await issuesOf(hook({ hook: 'not_a_hook' }))), ['error hook_name_invalid @ hooks.h.hook']);
  assert.deepEqual(await issuesOf(hook({ hook: 'filter_messages' })), []);
});

test('Hooks §1.2: id is required, snake_case, and must match the registry key', async () => {
  assert.deepEqual(at(await issuesOf(hook({ id: undefined }))), ['error hook_id_missing @ hooks.h.id']);
  assert.deepEqual(at(await issuesOf(hook({ id: 'CamelCase' }))), ['error hook_id_invalid @ hooks.h.id']);
  assert.deepEqual(at(await issuesOf(hook({ id: 'other_id' }, 'h'))), ['error package_name_mismatch @ hooks.h.id']);
});

test('Hooks §1.2: a hook id that differs from the registry key is rejected (ids are the canonical names)', async () => {
  const mod = packageModule({ hooks: { a: { id: 'shared', hook: 'filter_messages', execute: async () => null }, b: { id: 'shared', hook: 'prefilter_llm_history', execute: async () => null } } });
  assert.deepEqual(at(await issuesOf(mod)), [
    'error package_name_mismatch @ hooks.a.id',
    'error package_name_mismatch @ hooks.b.id',
  ]);
});

test('Hooks §1.2: execute is required', async () => {
  assert.deepEqual(at(await issuesOf(hook({ execute: undefined }))), ['error hook_execute_missing @ hooks.h.execute']);
});

test('Agents/Prompts: a hooks entry that does not resolve is rejected; a defined hook passes', async () => {
  const defined = packageModule({
    hooks: { ok: { id: 'ok', hook: 'filter_messages', execute: async () => null } },
    agents: { a: { name: 'a', sideA: { prompt: 'p' }, sideB: { human: true }, hooks: ['ok'] } },
  });
  assert.deepEqual(await issuesOf(defined), []);
  assert.deepEqual(
    at(await issuesOf(packageModule({ agents: { a: { name: 'a', sideA: { prompt: 'p' }, sideB: { human: true }, hooks: ['ghost'] } } }))),
    ['error hook_undefined @ agents.a.hooks[0]'],
  );
  assert.deepEqual(
    at(await issuesOf(packageModule({ prompts: { p: { name: 'p', toolDescription: 'p', model: 'm', prompt: 'p', tools: [], hooks: ['ghost'] } } }))),
    ['error hook_undefined @ prompts.p.hooks[0]'],
  );
});

test('Agents/Prompts: hooks must be an array of strings', async () => {
  assert.deepEqual(at(await issuesOf(packageModule({ agents: { a: { name: 'a', sideA: { prompt: 'p' }, sideB: { human: true }, hooks: 'ghost' } } }))), ['error hooks_invalid @ agents.a.hooks']);
  assert.deepEqual(at(await issuesOf(packageModule({ agents: { a: { name: 'a', sideA: { prompt: 'p' }, sideB: { human: true }, hooks: ['ok', 42] } } }))), ['error hooks_invalid @ agents.a.hooks']);
});

test('Agents/Prompts: a qualified own-package reference resolves (no false hook_undefined); an unknown package is rejected', async () => {
  // The runtime resolves hook references through the registry (Hooks §1.3):
  // the package's own hook is visible as 'ok' and as 'pkg/ok' (its own
  // packageId). Validation must use the same resolution — the old literal
  // key lookup flagged the resolvable qualified spelling.
  const qualified = packageModule({
    hooks: { ok: { id: 'ok', hook: 'filter_messages', execute: async () => null } },
    prompts: { p: { name: 'p', toolDescription: 'p', model: 'm', prompt: 'p', tools: [], hooks: ['pkg/ok'] } },
  });
  assert.deepEqual(await issuesOf(qualified), []);
  assert.deepEqual(
    at(await issuesOf(packageModule({
      hooks: { ok: { id: 'ok', hook: 'filter_messages', execute: async () => null } },
      prompts: { p: { name: 'p', toolDescription: 'p', model: 'm', prompt: 'p', tools: [], hooks: ['otherpkg/ok'] } },
    }))),
    ['error hook_undefined @ prompts.p.hooks[0]'],
  );
});

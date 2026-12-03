// Definition-time validation of one loaded package (Agents §8, Prompts §9 and
// §2.4/§3.4, Models §6, Tools `uses`, Packaging). Returns every issue in one
// pass (Agents §8 SHOULD). Validation runs on the loaded objects, not only in
// define*: a package can export plain objects that never went through define*.
//
// What the spec package's validateAgentDefinition covers, and what this adds:
//   covered:  Agents §8 items 1, 2, 3, 6, 7, and item 5's reserved names and
//             same-name-on-both-sides.
//   added:    item 4 (a side's prompt or handler must be defined), item 5's
//             collision with a tool name, subagent targets that do not
//             resolve, every Prompts and Models rule, Tools `uses` targets,
//             and the registry-key/definition-name checks.
import { RESERVED_RELATIONSHIP_NAMES, parseQualifiedName, validateAgentDefinition, validateToolName } from '@standardagents/spec';
import type { NamespaceContext } from '@standardagents/spec';
import type { Issue } from './issues.ts';
import type { Loaded, LoadedPackage, Registry } from './load.ts';
import { argsJSONSchema } from './tools.ts';
import { THREAD_HOOK_NAMES, USER_HOOK_NAMES } from './hooks.ts';

const RESERVED = new Set<string>(RESERVED_RELATIONSHIP_NAMES);
// Keys that only a SubagentRelationship has; on a prompt tools entry they mean
// the prompt is trying to declare a relationship (Prompts §3.4).
const RELATIONSHIP_KEYS = ['agent', 'as', 'maxInstances', 'parentCommunication', 'optional', 'immediate', 'hidden'];

type Push = (code: string, path: string, message: string, severity?: Issue['severity']) => void;

function isRecord(v: unknown): v is Record<string, unknown> {
  return typeof v === 'object' && v !== null && !Array.isArray(v);
}

function toolEntryName(entry: unknown): string | undefined {
  if (typeof entry === 'string') return entry;
  if (isRecord(entry) && typeof entry.name === 'string') return entry.name;
  return undefined;
}

export function validatePackage(pkg: LoadedPackage, registry: Registry): Issue[] {
  const issues: Issue[] = [];
  const push: Push = (code, path, message, severity = 'error') => issues.push({ code, severity, message, path });
  const ns: NamespaceContext = { type: 'packed', packageId: pkg.meta.packageId };
  const has = (kind: 'agents' | 'prompts' | 'tools' | 'models' | 'handlers' | 'hooks', name: string) => registry.resolve(kind, name, ns) !== undefined;
  const callable = (name: string) => has('tools', name) || has('prompts', name) || has('agents', name);

  // A registry key is the name other definitions use, so it must equal the definition's own name.
  for (const kind of ['agents', 'prompts', 'models'] as const) {
    for (const [key, def] of pkg.defs[kind]) {
      if (typeof def.name === 'string' && def.name !== key) {
        push('package_name_mismatch', `${kind}.${key}.name`, `registry key '${key}' differs from the definition's name '${def.name}'`);
      }
    }
  }

  for (const [key, def] of pkg.defs.agents) validateAgent(key, def, push, registry, ns, has);
  for (const [key, def] of pkg.defs.prompts) validatePrompt(key, def, push, pkg, has, callable);
  validateModels(pkg, push, has);
  for (const [key, def] of pkg.defs.tools) validateTool(key, def, push, callable);
  validateHooks(pkg, push);
  // Agents/Prompts: the hooks arrays reference defined hooks (a declared hook
  // that does not resolve fails composition closed at run time; say so here).
  // References resolve through the registry, exactly as the runtime does
  // (Hooks §1.3): a local id, or a qualified <packageId>/id visible from this
  // namespace. A package's own hooks are visible under both spellings; hooks
  // of other packages are never visible (Visibility Rules: non-entry
  // definitions), so a cross-package reference fails here and at run time
  // alike.
  const refs = (kind: 'agents' | 'prompts') => {
    for (const [key, def] of pkg.defs[kind]) {
      if (def.hooks === undefined) continue;
      if (!Array.isArray(def.hooks) || def.hooks.some((h) => typeof h !== 'string')) {
        push('hooks_invalid', `${kind}.${key}.hooks`, 'hooks must be an array of hook ids');
        continue;
      }
      (def.hooks as string[]).forEach((h, i) => {
        if (!has('hooks', h)) push('hook_undefined', `${kind}.${key}.hooks[${i}]`, `hook '${h}' is not defined in this package; composition fails closed (Hooks §1.3)`);
      });
    }
  };
  refs('agents');
  refs('prompts');
  return issues;
}

/** Hooks §1.2: id (snake_case, must equal the registry key), hook (a thread-scoped name), execute. */
function validateHooks(pkg: LoadedPackage, push: Push) {
  for (const [key, def] of pkg.defs.hooks) {
    const base = `hooks.${key}`;
    const hook = def.hook;
    if (typeof hook !== 'string' || !THREAD_HOOK_NAMES.includes(hook as (typeof THREAD_HOOK_NAMES)[number])) {
      push('hook_name_invalid', `${base}.hook`, `hook must be one of the thread-scoped hook names (Hooks §1.1)${USER_HOOK_NAMES.includes(hook as string) ? '; user-scoped hooks take a UserState and are not thread composition sources (Hooks §1.3)' : ''}`);
    }
    if (typeof def.id !== 'string' || !def.id) {
      push('hook_id_missing', `${base}.id`, 'id must be a non-empty string (Hooks §1.2)');
    } else if (!/^[a-z][a-z0-9_]*$/.test(def.id)) {
      push('hook_id_invalid', `${base}.id`, `id must be snake_case: '${def.id}' (Hooks §1.2)`);
    } else if (def.id !== key) {
      push('package_name_mismatch', `${base}.id`, `registry key '${key}' differs from the hook's id '${def.id}'`);
    }
    if (typeof def.execute !== 'function') push('hook_execute_missing', `${base}.execute`, 'a hook must have an execute function (Hooks §1.2)');
  }
}

function validateAgent(key: string, def: Loaded, push: Push, registry: Registry, ns: NamespaceContext, has: (k: 'prompts' | 'handlers' | 'tools', n: string) => boolean) {
  const base = `agents.${key}`;
  for (const i of validateAgentDefinition(def)) push(i.code, i.path ? `${base}.${i.path}` : base, i.message, i.severity);

  for (const sideKey of ['sideA', 'sideB'] as const) {
    const side = def[sideKey];
    if (!isRecord(side)) continue;
    // Agents §8 item 4 (and Packaging: a package MUST include the handlers its agents reference).
    if (typeof side.prompt === 'string' && side.prompt && !has('prompts', side.prompt)) {
      push('agent_prompt_undefined', `${base}.${sideKey}.prompt`, `prompt '${side.prompt}' is not defined in this package`);
    }
    if (typeof side.handler === 'string' && side.handler && !has('handlers', side.handler)) {
      push('agent_handler_undefined', `${base}.${sideKey}.handler`, `handler '${side.handler}' is not defined in this package`);
    }
    if (!Array.isArray(side.subagents)) continue;
    // The tool names this side's model sees, for Agents §8 item 5's tool-name collision.
    const prompt = typeof side.prompt === 'string' ? registry.resolve('prompts', side.prompt, ns) : undefined;
    const toolNames = new Set((Array.isArray(prompt?.tools) ? prompt.tools : []).map(toolEntryName).filter((n): n is string => !!n).map((n) => parseQualifiedName(n)[1]));
    side.subagents.forEach((rel: unknown, i: number) => {
      if (!isRecord(rel) || typeof rel.agent !== 'string' || !rel.agent) return; // the spec validator reports these
      const path = `${base}.${sideKey}.subagents[${i}]`;
      if (!registry.resolve('agents', rel.agent, ns)) {
        push('subagent_agent_undefined', `${path}.agent`, `agent '${rel.agent}' is not defined in this package or is not a visible entry agent`);
      }
      const relName = typeof rel.as === 'string' && rel.as ? rel.as : parseQualifiedName(rel.agent)[1];
      if (toolNames.has(relName)) {
        push('subagent_relationship_tool_collision', `${path}.as`, `relationship name '${relName}' collides with a tool of prompt '${String(side.prompt)}'`);
      }
    });
  }
}

function promptContentIssue(content: unknown): string | undefined {
  if (typeof content === 'string') return content ? undefined : 'prompt must not be empty';
  if (!Array.isArray(content)) return 'prompt must be a string or a structured array of parts';
  for (const [i, part] of content.entries()) {
    if (!isRecord(part)) return `part ${i} must be an object`;
    if (part.type === 'text' && typeof part.content === 'string') continue;
    if (part.type === 'include' && typeof part.prompt === 'string' && part.prompt) continue;
    if (part.type === 'env' && typeof part.property === 'string' && part.property) continue;
    return `part ${i} must be { type: 'text', content }, { type: 'include', prompt } or { type: 'env', property }`;
  }
  return undefined;
}

function validatePrompt(key: string, def: Loaded, push: Push, pkg: LoadedPackage, has: (k: 'models' | 'prompts', n: string) => boolean, callable: (n: string) => boolean) {
  const base = `prompts.${key}`;
  // Prompts §9.1
  if (typeof def.name !== 'string' || !def.name) push('prompt_name_missing', `${base}.name`, 'name must be a non-empty string');
  else if (def.name.includes('/')) push('prompt_name_invalid', `${base}.name`, "name cannot contain '/' (reserved for qualified names)");
  if (typeof def.toolDescription !== 'string' || !def.toolDescription) push('prompt_tool_description_missing', `${base}.toolDescription`, 'toolDescription must be a non-empty string');
  if (typeof def.model !== 'string' || !def.model) push('prompt_model_missing', `${base}.model`, 'model must name a defined model');
  else if (!has('models', def.model)) push('prompt_model_undefined', `${base}.model`, `model '${def.model}' is not defined in this package`);
  const contentIssue = promptContentIssue(def.prompt);
  if (contentIssue) push('prompt_content_invalid', `${base}.prompt`, contentIssue);
  else if (Array.isArray(def.prompt)) {
    // Prompts §2.4: includes resolve, and a cycle is rejected.
    def.prompt.forEach((part: Record<string, unknown>, i: number) => {
      if (part.type === 'include' && !has('prompts', part.prompt as string)) push('prompt_include_undefined', `${base}.prompt[${i}].prompt`, `included prompt '${String(part.prompt)}' is not defined`);
    });
    const cycle = includeCycle(key, pkg);
    if (cycle) push('prompt_include_cycle', `${base}.prompt`, `circular include: ${cycle.join(' -> ')}`);
  }
  // Prompts §9.2
  if (def.toolChoice !== undefined && !['auto', 'none', 'required'].includes(def.toolChoice as string)) {
    push('prompt_tool_choice_invalid', `${base}.toolChoice`, "toolChoice must be one of 'auto', 'none', 'required'");
  }
  const level = isRecord(def.reasoning) ? def.reasoning.level : undefined;
  if (level !== undefined && (typeof level !== 'number' || !Number.isFinite(level) || level < 0 || level > 100)) {
    push('prompt_reasoning_level_invalid', `${base}.reasoning.level`, 'reasoning.level must be a number from 0 to 100');
  }
  const rit = def.recentImageThreshold;
  if (rit !== undefined && (typeof rit !== 'number' || !Number.isInteger(rit) || rit <= 0)) {
    push('prompt_recent_image_threshold_invalid', `${base}.recentImageThreshold`, 'recentImageThreshold must be a positive integer');
  }
  // Prompts §3: every tools entry names something callable; §3.4: none declares a relationship.
  if (def.tools !== undefined && !Array.isArray(def.tools)) push('prompt_tools_invalid', `${base}.tools`, 'tools must be an array');
  (Array.isArray(def.tools) ? def.tools : []).forEach((entry: unknown, i: number) => {
    const path = `${base}.tools[${i}]`;
    const name = toolEntryName(entry);
    if (isRecord(entry) && RELATIONSHIP_KEYS.some((k) => k in entry)) {
      push('prompt_tool_relationship', path, 'a prompt tools entry cannot declare a subagent relationship; declare it on the agent side (Prompts §3.4)');
      return;
    }
    if (!name) {
      push('prompt_tool_invalid', path, 'a tools entry must be a name or an object with a name');
      return;
    }
    if (RESERVED.has(name)) {
      push('prompt_tool_relationship', path, `'${name}' is a reserved lifecycle tool; the runtime injects it from the side's subagents (Prompts §3.4)`);
      return;
    }
    if (!callable(name)) push('prompt_tool_undefined', path, `'${name}' is not a tool, prompt or agent visible from this package`);
  });
}

function includeCycle(start: string, pkg: LoadedPackage): string[] | undefined {
  const walk = (name: string, stack: string[]): string[] | undefined => {
    if (stack.includes(name)) return [...stack.slice(stack.indexOf(name)), name];
    const content = pkg.defs.prompts.get(name)?.prompt;
    if (!Array.isArray(content)) return undefined;
    for (const part of content) {
      if (isRecord(part) && part.type === 'include' && typeof part.prompt === 'string') {
        const found = walk(part.prompt, [...stack, name]);
        if (found) return found;
      }
    }
    return undefined;
  };
  const cycle = walk(start, []);
  // Report a cycle once, on the prompt where it starts.
  return cycle && cycle[0] === start ? cycle : undefined;
}

function validateModels(pkg: LoadedPackage, push: Push, has: (k: 'models', n: string) => boolean) {
  const seen = new Map<string, string>();
  for (const [key, def] of pkg.defs.models) {
    const base = `models.${key}`;
    // Models §6
    if (typeof def.name !== 'string' || !def.name || /\s/.test(def.name)) {
      push('model_name_invalid', `${base}.name`, 'name must be a non-empty string without spaces');
    } else if (seen.has(def.name)) {
      push('model_name_duplicate', `${base}.name`, `model name '${def.name}' is also used by models.${seen.get(def.name)}`);
    } else seen.set(def.name, key);
    if (typeof def.provider !== 'function') push('model_provider_invalid', `${base}.provider`, 'provider must be a provider factory function');
    if (typeof def.model !== 'string' || !def.model) push('model_id_missing', `${base}.model`, 'model must be a non-empty model identifier');
    // Models §6 SHOULD / §3.2: fallbacks reference defined models.
    (Array.isArray(def.fallbacks) ? def.fallbacks : []).forEach((f: unknown, i: number) => {
      if (typeof f !== 'string' || !has('models', f)) push('model_fallback_undefined', `${base}.fallbacks[${i}]`, `fallback '${String(f)}' is not a defined model`, 'warning');
    });
  }
}

function validateTool(key: string, def: Loaded, push: Push, callable: (n: string) => boolean) {
  const base = `tools.${key}`;
  try {
    validateToolName(key);
  } catch (e) {
    push('tool_name_invalid', base, e instanceof Error ? e.message : String(e));
  }
  if (RESERVED.has(key)) push('tool_name_reserved', base, `'${key}' is reserved for the injected lifecycle tools`);
  if (typeof def.execute !== 'function') push('tool_execute_missing', `${base}.execute`, 'a function tool must have an execute function');
  try {
    argsJSONSchema(def.args);
  } catch (e) {
    push('tool_args_invalid', `${base}.args`, `args cannot be converted to a provider JSON Schema: ${e instanceof Error ? e.message : String(e)}`);
  }
  if (def.uses === undefined) return;
  // Tools `uses` / Packaging: a package MUST include the tool dependencies its tools declare.
  if (!Array.isArray(def.uses) || def.uses.some((u) => typeof u !== 'string')) {
    push('tool_uses_invalid', `${base}.uses`, 'uses must be an array of tool, prompt or agent names');
    return;
  }
  def.uses.forEach((u: string, i: number) => {
    if (!callable(u)) push('tool_uses_undefined', `${base}.uses[${i}]`, `'${u}' is not a tool, prompt or agent this package includes or can see`);
  });
}

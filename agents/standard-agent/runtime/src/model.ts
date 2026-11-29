// How the runtime turns a ModelDefinition into a provider call in a Loop.
//
// Coxswain interpretation (SA0 finding, recorded for the conformance suite):
// a ModelDefinition's `model` is a fixed string in the package, but the Loop
// picks the model (COX_MODEL). When COX_MODEL is set, the runtime sends it as
// ProviderRequest.model in place of the package's id; when it is unset, the
// package's id is sent. The override is the runtime's, so it applies to any
// provider a package brings, not only openai-chat.
//
// Every provider is constructed with baseUrl `${COX_MODEL_BASE_URL}/v1` (the
// Loop's model proxy; the variable is bare, without /v1) and no key: the
// proxy holds the credential.
import type { ModelDefinition, ProviderFactory, ProviderInstance } from '@standardagents/spec';

export interface ModelEnv {
  COX_MODEL_BASE_URL?: string;
  COX_MODEL?: string;
}

export function modelBaseUrl(env: ModelEnv): string {
  const base = env.COX_MODEL_BASE_URL?.replace(/\/+$/, '');
  if (!base) throw new Error('COX_MODEL_BASE_URL is not set: the runtime reaches the model only through the Loop model proxy');
  return `${base}/v1`;
}

export function requestModelId(model: Pick<ModelDefinition, 'model'>, env: ModelEnv): string {
  return env.COX_MODEL || model.model;
}

export function createProvider(model: Pick<ModelDefinition, 'provider'>, env: ModelEnv): ProviderInstance {
  return (model.provider as ProviderFactory)({ apiKey: 'unused', baseUrl: modelBaseUrl(env) });
}

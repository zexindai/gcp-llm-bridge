import { validateHeaderValue } from 'node:http';

const modelId = /^[a-z0-9][a-z0-9._-]*\/[a-zA-Z0-9][a-zA-Z0-9._-]*$/;

function secret(env, name) {
  const value = env[name]?.trim();
  if (!value || /[<>\s]|change.?me|replace.?me|your[_-]|placeholder/i.test(value)) {
    throw new Error(`${name} must contain a real key, not an example placeholder`);
  }
  try { validateHeaderValue(name, value); }
  catch { throw new Error(`${name} is not a valid HTTP header value`); }
  return value;
}

function integer(env, name, fallback, max = 2_147_483_647) {
  const raw = env[name] ?? String(fallback);
  if (!/^\d+$/.test(raw) || Number(raw) < 1 || Number(raw) > max) {
    throw new Error(`${name} must be an integer between 1 and ${max}`);
  }
  return Number(raw);
}

// Convert the original single-project pair before validating all numbered entries.
function normalizeUpstreamEnv(env) {
  if (env.GOOGLE_API_KEY === undefined && env.UPSTREAM_URL === undefined) return env;
  if (['GOOGLE_API_KEY_1', 'GOOGLE_API_TYPE_1', 'GOOGLE_PROJECT_ID_1'].some(name => env[name] !== undefined)) {
    throw new Error('Use either numbered upstream 1 or the legacy GOOGLE_API_KEY and UPSTREAM_URL pair, not both');
  }
  const googleApiKey = secret(env, 'GOOGLE_API_KEY');
  if (!env.UPSTREAM_URL?.trim()) {
    throw new Error('UPSTREAM_URL is required; configure the Chat Completions URL for your Google Cloud project');
  }
  const legacy = /^https:\/\/aiplatform\.googleapis\.com(?::443)?\/v1\/projects\/([a-z0-9][a-z0-9-]*)\/locations\/global\/endpoints\/openapi\/chat\/completions$/.exec(env.UPSTREAM_URL.trim());
  if (!legacy) {
    throw new Error('UPSTREAM_URL must use the global aiplatform.googleapis.com Chat Completions endpoint without credentials or query parameters');
  }
  return { ...env, GOOGLE_API_TYPE_1: 'vertex', GOOGLE_PROJECT_ID_1: legacy[1], GOOGLE_API_KEY_1: googleApiKey };
}

function loadUpstreams(env) {
  const upstreams = {};
  for (const name of Object.keys(env)) {
    const id = /^GOOGLE_(?:API_KEY|PROJECT_ID|API_TYPE)_(\d+)$/.exec(name)?.[1];
    if (!id) continue;
    if (id.startsWith('0')) throw new Error(`${name} must use a positive number without leading zeros`);
    if (Object.hasOwn(upstreams, id)) continue;
    const apiType = env[`GOOGLE_API_TYPE_${id}`]?.trim() ?? 'vertex';
    const key = secret(env, `GOOGLE_API_KEY_${id}`);
    if (apiType === 'ai-studio') {
      // The Gemini Developer API determines the project from the API key.
      upstreams[id] = Object.freeze({ googleApiKey: key, apiType, upstreamUrl: null, projectId: null });
      continue;
    }
    if (apiType !== 'vertex') throw new Error(`GOOGLE_API_TYPE_${id} must be vertex or ai-studio`);
    const project = env[`GOOGLE_PROJECT_ID_${id}`]?.trim();
    if (!project || !/^[a-z0-9][a-z0-9-]*$/.test(project)) {
      throw new Error(`GOOGLE_PROJECT_ID_${id} must be a Google Cloud project ID`);
    }
    const upstreamUrl = new URL(`https://aiplatform.googleapis.com/v1/projects/${project}/locations/global/endpoints/openapi/chat/completions`);
    upstreams[id] = Object.freeze({ googleApiKey: key, upstreamUrl, apiType, projectId: project });
  }
  if (!upstreams[1]) throw new Error('GOOGLE_API_KEY_1 is required for the default upstream');
  return Object.freeze(upstreams);
}

export function loadConfig(env = process.env) {
  const upstreams = loadUpstreams(normalizeUpstreamEnv(env));
  const googleApiKeys = Object.freeze(Object.values(upstreams).map(entry => entry.googleApiKey));
  const keyNames = Object.keys(env).filter(name => /^BRIDGE_API_KEY_\d+$/.test(name)).sort();
  if (env.BRIDGE_API_KEY !== undefined) keyNames.unshift('BRIDGE_API_KEY');
  if (!keyNames.length) throw new Error('BRIDGE_API_KEY or at least one BRIDGE_API_KEY_<number> is required');
  for (const name of Object.keys(env)) {
    const retired = /^(BRIDGE_API_KEY(?:_\d+)?)_GEMINI_EMBEDDING_UPSTREAM$/.exec(name);
    if (retired) throw new Error(`${name} has been removed. Use ${retired[1]}_UPSTREAM for the entire key.`);
    const owner = /^(BRIDGE_API_KEY(?:_\d+)?)_(?:MODELS|UPSTREAM|FALLBACK_UPSTREAM)$/.exec(name)?.[1];
    if (owner && !keyNames.includes(owner)) throw new Error(`${name} requires its matching Bridge key`);
  }
  const clients = new Map();
  for (const name of keyNames) {
    const value = secret(env, name);
    if (value.length < 24) throw new Error(`${name} must be at least 24 characters`);
    if (googleApiKeys.includes(value)) throw new Error(`${name} must differ from every GOOGLE_API_KEY`);
    const upstreamId = env[`${name}_UPSTREAM`]?.trim() ?? '1';
    if (!Object.hasOwn(upstreams, upstreamId)) {
      throw new Error(`${name}_UPSTREAM must reference a configured Google upstream`);
    }
    const fallbackUpstreamId = env[`${name}_FALLBACK_UPSTREAM`]?.trim();
    if (fallbackUpstreamId !== undefined) {
      const primary = upstreams[upstreamId];
      const fallback = upstreams[fallbackUpstreamId];
      if (fallback?.apiType !== 'ai-studio' || primary.googleApiKey === fallback.googleApiKey) {
        throw new Error(`${name}_FALLBACK_UPSTREAM requires an AI Studio upstream with a distinct key`);
      }
    }
    const existing = clients.get(value);
    if (existing && (existing.upstreamId !== upstreamId || existing.fallbackUpstreamId !== fallbackUpstreamId)) {
      throw new Error(`${name} duplicates a Bridge key with a different upstream`);
    }
    const label = env[`${name}_NAME`]?.trim() ?? name;
    if (!label || label.length > 64 || /[\x00-\x1f\x7f]/.test(label)) throw new Error(`${name}_NAME must be a name of 1 to 64 characters`);
    const policyName = `${name}_MODELS`;
    let allowedModels = null;
    if (env[policyName] !== undefined) {
      allowedModels = [...new Set(env[policyName].split(',').map(model => model.trim()))].sort();
      if (!allowedModels.length || allowedModels.some(model => !modelId.test(model))) {
        throw new Error(`${policyName} must contain a nonempty comma-separated list of publisher/model IDs`);
      }
      Object.freeze(allowedModels);
    }
    if (clients.has(value) && JSON.stringify(clients.get(value).allowedModels) !== JSON.stringify(allowedModels)) {
      throw new Error(`${name} duplicates a Bridge key with a different model policy`);
    }
    if (!existing) clients.set(value, Object.freeze({ key: value, name, label, allowedModels, upstreamId, fallbackUpstreamId }));
  }
  const bridgeClients = Object.freeze([...clients.values()]);
  const bridgeApiKeys = Object.freeze(bridgeClients.map(client => client.key));
  const models = [...new Set((env.AVAILABLE_MODELS ?? 'google/gemini-4-argon').split(',').map(s => s.trim()).filter(Boolean))];
  if (!models.length || models.some(model => !modelId.test(model))) {
    throw new Error('AVAILABLE_MODELS must contain comma-separated publisher/model IDs');
  }
  const searchModel = env.SEARCH_MODEL?.trim();
  if (env.SEARCH_MODEL !== undefined && (!searchModel || !modelId.test(searchModel))) {
    throw new Error('SEARCH_MODEL must be a publisher/model ID');
  }
  const embeddingLocation = env.EMBEDDING_LOCATION?.trim() ?? 'us-central1';
  if (!/^[a-z]+-[a-z]+[1-9]\d*$/.test(embeddingLocation)) {
    throw new Error('EMBEDDING_LOCATION must be a Google Cloud region such as us-central1');
  }
  const usageDb = env.USAGE_DB?.trim() ?? 'data/usage.sqlite';
  if (!usageDb) throw new Error('USAGE_DB must be a database file path');
  const usageTimezone = env.USAGE_TIMEZONE?.trim() ?? 'UTC';
  try { new Intl.DateTimeFormat('en', { timeZone: usageTimezone }); }
  catch { throw new Error('USAGE_TIMEZONE must be a valid timezone'); }
  return Object.freeze({
    bridgeApiKey: bridgeApiKeys[0], bridgeApiKeys, bridgeClients, ...upstreams[1], upstreams, googleApiKeys,
    models: Object.freeze(models), searchModel,
    usageDb, usageTimezone, embeddingLocation,
    port: integer(env, 'PORT', 4000, 65535),
    connectTimeoutMs: integer(env, 'CONNECT_TIMEOUT_MS', 10_000),
    idleTimeoutMs: integer(env, 'IDLE_TIMEOUT_MS', 600_000),
  });
}

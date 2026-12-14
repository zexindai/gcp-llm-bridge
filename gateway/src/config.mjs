import { readFileSync, statSync } from 'node:fs';
import { validateHeaderValue } from 'node:http';
import { dirname, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';

const moduleDir = dirname(fileURLToPath(import.meta.url));
const repoRoot = resolve(moduleDir, '../..');
const defaultConfigDir = resolve(repoRoot, 'config');

export const SLOT_NAME_RE = /^[a-z0-9][a-z0-9._-]{0,63}$/;
export const ENV_NAME_RE = /^[A-Z][A-Z0-9_]*$/;
export const MODEL_ID_RE = /^[a-z0-9][a-z0-9._-]{0,63}(?:\/[a-zA-Z0-9][a-zA-Z0-9._-]{0,127})?$/;
export const QUALIFIED_MODEL_ID_RE = /^[a-z0-9][a-z0-9._-]{0,63}\/[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}$/;
export const PREFIX_RE = /^[a-z0-9][a-z0-9._-]{0,31}\/$/;
export const PRICING_NAME_RE = /^[a-z0-9][a-z0-9._-]{0,63}$/;

const PROJECT_ID_RE = /^[a-z0-9][a-z0-9-]*$/;
const EMBEDDING_LOCATION_RE = /^[a-z]+-[a-z]+[1-9]\d*$/;
const PLACEHOLDER_RE = /change.?me|replace.?me|your[_-]|placeholder/i;
const ENV_FILE_KEY_RE = /^[A-Za-z_][A-Za-z0-9_]*$/;
const RESERVED_UPSTREAM_SLOTS = new Set(['none', 'legacy-gcp']);
const MAX_JSON_DEPTH = 128;

const plainObject = value => value !== null && typeof value === 'object' && !Array.isArray(value);

function assertAllowedKeys(obj, allowed, context) {
  for (const key of Object.keys(obj)) {
    if (!allowed.has(key)) throw new Error(`${context} contains unknown field "${key}"`);
  }
}

/**
 * Parse a JSON string strictly, rejecting duplicate object keys at any nesting depth.
 */
export function parseStrictJSON(text, label = 'JSON') {
  if (typeof text !== 'string') throw new Error(`${label} must be text`);
  let parsed;
  try {
    parsed = JSON.parse(text);
  } catch (err) {
    throw new Error(`${label} is invalid JSON: ${err.message}`);
  }
  assertNoDuplicateKeys(text, label);
  return parsed;
}

function assertNoDuplicateKeys(text, label) {
  let i = 0;
  const len = text.length;
  const skipWs = () => {
    while (i < len) {
      const c = text.charCodeAt(i);
      if (c === 0x20 || c === 0x09 || c === 0x0a || c === 0x0d) i++;
      else break;
    }
  };
  const readString = () => {
    const start = i;
    i++; // opening quote (already syntax-checked by JSON.parse)
    while (i < len && text.charCodeAt(i) !== 0x22) {
      if (text.charCodeAt(i) === 0x5c) i += 2;
      else i += 1;
    }
    i++; // closing quote
    return JSON.parse(text.slice(start, i));
  };
  const scanValue = depth => {
    if (depth > MAX_JSON_DEPTH) throw new Error(`${label} exceeds maximum nesting depth`);
    skipWs();
    const ch = text.charCodeAt(i);
    if (ch === 0x7b) { // '{'
      i++;
      skipWs();
      if (text.charCodeAt(i) === 0x7d) { i++; return; }
      const seen = new Set();
      while (i < len) {
        skipWs();
        const key = readString();
        if (seen.has(key)) throw new Error(`${label} contains duplicate JSON key "${key}"`);
        seen.add(key);
        skipWs();
        i++; // ':'
        scanValue(depth + 1);
        skipWs();
        if (text.charCodeAt(i) === 0x2c) { i++; continue; }
        i++; // '}'
        return;
      }
    } else if (ch === 0x5b) { // '['
      i++;
      skipWs();
      if (text.charCodeAt(i) === 0x5d) { i++; return; }
      while (i < len) {
        scanValue(depth + 1);
        skipWs();
        if (text.charCodeAt(i) === 0x2c) { i++; continue; }
        i++; // ']'
        return;
      }
    } else if (ch === 0x22) { // '"'
      readString();
    } else {
      while (i < len) {
        const c = text.charCodeAt(i);
        if (c === 0x2c || c === 0x5d || c === 0x7d || c === 0x20 || c === 0x09 || c === 0x0a || c === 0x0d) break;
        i++;
      }
    }
  };
  scanValue(0);
}

function validateClientSecret(env, name) {
  const value = env[name]?.trim();
  if (!value || /[<>\s]/.test(value) || PLACEHOLDER_RE.test(value)) {
    throw new Error(`${name} must contain a real client key, not an example placeholder`);
  }
  if (value.length < 24) {
    throw new Error(`${name} must be at least 24 characters`);
  }
  try { validateHeaderValue(name, value); }
  catch { throw new Error(`${name} is not a valid HTTP header value`); }
  return value;
}

function parsePositiveInt(env, name, fallback, max = 2_147_483_647) {
  const raw = env[name] ?? String(fallback);
  if (!/^\d+$/.test(raw) || Number(raw) < 1 || Number(raw) > max) {
    throw new Error(`${name} must be an integer between 1 and ${max}`);
  }
  return Number(raw);
}

function checkIntRange(value, min, max, label) {
  if (!Number.isSafeInteger(value) || value < min || value > max) {
    throw new Error(`${label} must be an integer between ${min} and ${max}`);
  }
  return value;
}

/**
 * Parse a .env file strictly without mutating process.env.
 */
export function loadEnvFile(path) {
  const stat = statSync(path);
  if (stat.isDirectory()) throw new Error(`${path} is a directory`);
  const text = readFileSync(path, 'utf8');
  const out = {};
  const lines = text.split(/\r?\n/);
  for (let idx = 0; idx < lines.length; idx++) {
    let line = lines[idx].trim();
    if (!line || line.startsWith('#')) continue;
    if (line.startsWith('export ')) line = line.slice('export '.length).trim();
    const eq = line.indexOf('=');
    if (eq <= 0) throw new Error(`${path}:${idx + 1}: expected KEY=VALUE`);
    const key = line.slice(0, eq).trim();
    if (!ENV_FILE_KEY_RE.test(key)) throw new Error(`${path}:${idx + 1}: invalid env key "${key}"`);
    let val = line.slice(eq + 1).trim();
    if (val.length >= 2 && val.startsWith("'") && val.endsWith("'")) {
      val = val.slice(1, -1);
    } else if (val.length >= 2 && val.startsWith('"') && val.endsWith('"')) {
      val = unescapeDoubleQuoted(val.slice(1, -1), `${path}:${idx + 1}`);
    } else if (val.startsWith("'") || val.startsWith('"')) {
      throw new Error(`${path}:${idx + 1}: unterminated quoted value`);
    } else {
      const commentIdx = val.indexOf(' #');
      if (commentIdx >= 0) val = val.slice(0, commentIdx).trim();
    }
    out[key] = val;
  }
  return out;
}

function unescapeDoubleQuoted(inner, ctx) {
  let res = '';
  for (let i = 0; i < inner.length; i++) {
    if (inner[i] !== '\\') { res += inner[i]; continue; }
    if (i + 1 >= inner.length) throw new Error(`${ctx}: unterminated escape sequence`);
    const next = inner[++i];
    if (next === 'n') res += '\n';
    else if (next === 'r') res += '\r';
    else if (next === 't') res += '\t';
    else if (next === '\\' || next === '"') res += next;
    else res += `\\${next}`;
  }
  return res;
}

function validateBilling(slot, raw) {
  if (raw === undefined) return Object.freeze({ mode: 'payg', pricing: null });
  if (!plainObject(raw)) throw new Error(`upstream "${slot}" billing must be an object`);
  assertAllowedKeys(raw, new Set(['mode', 'pricing']), `upstream "${slot}" billing`);
  if (!['payg', 'subscription', 'free'].includes(raw.mode)) {
    throw new Error(`upstream "${slot}" invalid billing.mode "${raw.mode}"`);
  }
  let pricing = null;
  if (raw.pricing !== undefined) {
    if (raw.mode !== 'payg') {
      throw new Error(`upstream "${slot}" billing.pricing is only valid with billing.mode payg`);
    }
    if (typeof raw.pricing !== 'string' || !PRICING_NAME_RE.test(raw.pricing) || raw.pricing.includes('..')) {
      throw new Error(`upstream "${slot}" invalid billing.pricing "${raw.pricing}"`);
    }
    pricing = raw.pricing;
  }
  return Object.freeze({ mode: raw.mode, pricing });
}

function validateUpstreamsMap(rawUpstreams) {
  if (!plainObject(rawUpstreams) || Object.keys(rawUpstreams).length === 0) {
    throw new Error('config.json must define at least one upstream');
  }
  const map = new Map();
  const order = Object.keys(rawUpstreams).sort();
  for (const slot of order) {
    if (!SLOT_NAME_RE.test(slot) || slot.includes('..') || RESERVED_UPSTREAM_SLOTS.has(slot)) {
      throw new Error(`invalid upstream slot name "${slot}"`);
    }
    const item = rawUpstreams[slot];
    if (!plainObject(item)) throw new Error(`upstream "${slot}" must be an object`);
    assertAllowedKeys(item, new Set([
      'vendor', 'protocol', 'auth', 'project_id', 'embedding_location',
      'visibility', 'billing', 'max_concurrency', 'max_body_bytes', 'max_text_chars',
    ]), `upstream "${slot}"`);
    if (!['shared', 'personal'].includes(item.visibility)) {
      throw new Error(`upstream "${slot}" visibility must be shared or personal`);
    }
    if (!plainObject(item.auth)) throw new Error(`upstream "${slot}" missing auth configuration`);
    assertAllowedKeys(item.auth, new Set(['type', 'secret_env', 'provider', 'app']), `upstream "${slot}".auth`);
    const billing = validateBilling(slot, item.billing);

    let entry;
    if (item.protocol === 'ai-platform') {
      if (item.vendor !== 'google') throw new Error(`upstream "${slot}" ai-platform requires vendor google`);
      if (item.auth.type !== 'api_key') throw new Error(`upstream "${slot}" requires auth.type api_key`);
      if (item.auth.provider !== undefined || item.auth.app !== undefined) throw new Error(`upstream "${slot}" api_key auth cannot set oauth fields`);
      if (typeof item.auth.secret_env !== 'string' || !ENV_NAME_RE.test(item.auth.secret_env)) {
        throw new Error(`upstream "${slot}" requires valid uppercase auth.secret_env`);
      }
      if (item.max_concurrency !== undefined || item.max_body_bytes !== undefined || item.max_text_chars !== undefined) {
        throw new Error(`upstream "${slot}" does not accept siwc limits`);
      }
      if (typeof item.project_id !== 'string' || !PROJECT_ID_RE.test(item.project_id) || item.project_id.length > 128) {
        throw new Error(`upstream "${slot}" requires a valid GCP project_id`);
      }
      const embeddingLocation = item.embedding_location ?? 'us-central1';
      if (typeof embeddingLocation !== 'string' || !EMBEDDING_LOCATION_RE.test(embeddingLocation)) {
        throw new Error(`upstream "${slot}" invalid embedding_location`);
      }
      entry = {
        slot, vendor: item.vendor, protocol: item.protocol, visibility: item.visibility, billing,
        auth: Object.freeze({ type: 'api_key', secretEnv: item.auth.secret_env }),
        projectId: item.project_id, embeddingLocation,
      };
    } else if (item.protocol === 'ai-studio') {
      if (item.vendor !== 'google') throw new Error(`upstream "${slot}" ai-studio requires vendor google`);
      if (item.auth.type !== 'api_key') throw new Error(`upstream "${slot}" requires auth.type api_key`);
      if (item.auth.provider !== undefined || item.auth.app !== undefined) throw new Error(`upstream "${slot}" api_key auth cannot set oauth fields`);
      if (typeof item.auth.secret_env !== 'string' || !ENV_NAME_RE.test(item.auth.secret_env)) {
        throw new Error(`upstream "${slot}" requires valid uppercase auth.secret_env`);
      }
      if (item.project_id !== undefined || item.embedding_location !== undefined) {
        throw new Error(`upstream "${slot}" ai-studio cannot set project_id or embedding_location`);
      }
      if (item.max_concurrency !== undefined || item.max_body_bytes !== undefined || item.max_text_chars !== undefined) {
        throw new Error(`upstream "${slot}" does not accept siwc limits`);
      }
      entry = {
        slot, vendor: item.vendor, protocol: item.protocol, visibility: item.visibility, billing,
        auth: Object.freeze({ type: 'api_key', secretEnv: item.auth.secret_env }),
      };
    } else if (item.protocol === 'siwc-responses') {
      if (item.vendor !== 'openai') throw new Error(`upstream "${slot}" siwc-responses requires vendor openai`);
      if (item.auth.type !== 'oauth') throw new Error(`upstream "${slot}" requires auth.type oauth`);
      if (item.auth.secret_env !== undefined) throw new Error(`upstream "${slot}" oauth cannot set auth.secret_env`);
      if (item.auth.provider !== 'openai-siwc') throw new Error(`upstream "${slot}" requires auth.provider openai-siwc`);
      if (typeof item.auth.app !== 'string' || !SLOT_NAME_RE.test(item.auth.app) || item.auth.app.includes('..')) {
        throw new Error(`upstream "${slot}" requires valid auth.app`);
      }
      if (item.project_id !== undefined || item.embedding_location !== undefined) {
        throw new Error(`upstream "${slot}" cannot set project_id or embedding_location`);
      }
      const maxConcurrency = item.max_concurrency !== undefined ? checkIntRange(item.max_concurrency, 1, 16, `upstream "${slot}" max_concurrency`) : 4;
      const maxBodyBytes = item.max_body_bytes !== undefined ? checkIntRange(item.max_body_bytes, 1024, 20 * 1024 * 1024, `upstream "${slot}" max_body_bytes`) : 20 * 1024 * 1024;
      const maxTextChars = item.max_text_chars !== undefined ? checkIntRange(item.max_text_chars, 1, 200_000, `upstream "${slot}" max_text_chars`) : 200_000;
      entry = {
        slot, vendor: item.vendor, protocol: item.protocol, visibility: item.visibility, billing,
        auth: Object.freeze({ type: 'oauth', provider: item.auth.provider, app: item.auth.app }),
        maxConcurrency, maxBodyBytes, maxTextChars,
      };
    } else {
      throw new Error(`upstream "${slot}" has unsupported protocol "${item.protocol}"`);
    }
    map.set(slot, Object.freeze(entry));
  }
  return { map, order: Object.freeze(order) };
}

function validateFallbackCompatibility(clientId, primary, fallback) {
  if (primary.slot === fallback.slot) {
    throw new Error(`client "${clientId}" fallback cannot be the same as upstream "${primary.slot}"`);
  }
  if (primary.protocol === 'ai-platform' || primary.protocol === 'ai-studio') {
    if (fallback.protocol !== 'ai-studio') {
      throw new Error(`client "${clientId}" ${primary.protocol} upstream "${primary.slot}" can only fallback to an ai-studio upstream`);
    }
    return;
  }
  throw new Error(`client "${clientId}" upstream "${primary.slot}" (${primary.protocol}) does not support fallback`);
}

function validateClientsMap(rawClients, upstreams, env, requireClientKeys) {
  if (!plainObject(rawClients) || Object.keys(rawClients).length === 0) {
    throw new Error('config.json must define at least one client');
  }

  const seenSecrets = new Set();
  const clients = [];
  const clientsById = new Map();

  for (const clientId of Object.keys(rawClients)) {
    if (!SLOT_NAME_RE.test(clientId) || clientId.includes('..')) {
      throw new Error(`invalid client_id "${clientId}"`);
    }
    const item = rawClients[clientId];
    if (!plainObject(item)) throw new Error(`client "${clientId}" must be an object`);
    assertAllowedKeys(item, new Set(['key_env', 'label', 'allow_personal', 'search_model', 'routes']), `client "${clientId}"`);
    if (typeof item.key_env !== 'string' || !ENV_NAME_RE.test(item.key_env)) {
      throw new Error(`client "${clientId}" requires valid uppercase key_env`);
    }
    if (item.key_env.startsWith('UPSTREAM_') || item.key_env.startsWith('GOOGLE_API_KEY')) {
      throw new Error(`client "${clientId}" key_env "${item.key_env}" cannot reference an upstream secret env`);
    }
    let key = null;
    if (requireClientKeys) {
      key = validateClientSecret(env, item.key_env);
      if (seenSecrets.has(key)) {
        throw new Error(`client "${clientId}" (${item.key_env}) duplicates another client's key`);
      }
      seenSecrets.add(key);
    }

    const label = item.label ?? clientId;
    if (typeof label !== 'string' || !label.length || label.length > 64 || /[\x00-\x1f\x7f]/.test(label)) {
      throw new Error(`client "${clientId}" label must be 1 to 64 printable characters`);
    }
    if (item.allow_personal !== undefined && typeof item.allow_personal !== 'boolean') {
      throw new Error(`client "${clientId}" allow_personal must be a boolean`);
    }
    const allowPersonal = item.allow_personal === true;

    if (!Array.isArray(item.routes) || item.routes.length === 0) {
      throw new Error(`client "${clientId}" routes must be a non-empty array`);
    }

    const seenModels = new Set();
    const seenPrefixes = new Set();
    const validatedRoutes = [];

    for (let idx = 0; idx < item.routes.length; idx++) {
      const rule = item.routes[idx];
      const ctx = `client "${clientId}" routes[${idx}]`;
      if (!plainObject(rule)) throw new Error(`${ctx} must be an object`);
      assertAllowedKeys(rule, new Set(['models', 'model_prefix', 'strip_prefix', 'upstream', 'fallback']), ctx);

      const hasModels = rule.models !== undefined;
      const hasPrefix = rule.model_prefix !== undefined;
      if (hasModels === hasPrefix) {
        throw new Error(`${ctx} must set exactly one of models or model_prefix`);
      }
      if (typeof rule.upstream !== 'string' || !upstreams.has(rule.upstream)) {
        throw new Error(`${ctx} references unknown upstream "${rule.upstream}"`);
      }
      const primary = upstreams.get(rule.upstream);
      let fallbackSlot = null;
      if (rule.fallback !== undefined) {
        if (typeof rule.fallback !== 'string' || !upstreams.has(rule.fallback)) {
          throw new Error(`${ctx} references unknown fallback "${rule.fallback}"`);
        }
        const fb = upstreams.get(rule.fallback);
        validateFallbackCompatibility(clientId, primary, fb);
        fallbackSlot = rule.fallback;
      }

      if (!allowPersonal) {
        if (primary.visibility === 'personal') {
          throw new Error(`client "${clientId}" cannot access personal upstream "${primary.slot}" without allow_personal: true`);
        }
        if (fallbackSlot && upstreams.get(fallbackSlot).visibility === 'personal') {
          throw new Error(`client "${clientId}" cannot fallback to personal upstream "${fallbackSlot}" without allow_personal: true`);
        }
      }

      if (hasModels) {
        if (rule.strip_prefix !== undefined) throw new Error(`${ctx} strip_prefix is only valid with model_prefix`);
        if (!Array.isArray(rule.models) || rule.models.length === 0) {
          throw new Error(`${ctx} models must be a non-empty array`);
        }
        const models = [];
        for (const model of rule.models) {
          if (typeof model !== 'string' || !MODEL_ID_RE.test(model)) {
            throw new Error(`${ctx} invalid model ID "${model}"`);
          }
          if (primary.vendor === 'google' && !QUALIFIED_MODEL_ID_RE.test(model)) {
            throw new Error(`${ctx} Google model "${model}" must use publisher/model format`);
          }
          if (seenModels.has(model)) {
            throw new Error(`client "${clientId}" defines duplicate model "${model}" across routes`);
          }
          seenModels.add(model);
          models.push(model);
        }
        validatedRoutes.push(Object.freeze({
          kind: 'models',
          models: Object.freeze(models),
          upstream: rule.upstream,
          fallback: fallbackSlot,
        }));
      } else {
        if (typeof rule.model_prefix !== 'string' || !PREFIX_RE.test(rule.model_prefix)) {
          throw new Error(`${ctx} model_prefix must match publisher/ format`);
        }
        if (rule.strip_prefix !== undefined && typeof rule.strip_prefix !== 'boolean') {
          throw new Error(`${ctx} strip_prefix must be a boolean`);
        }
        if (seenPrefixes.has(rule.model_prefix)) {
          throw new Error(`client "${clientId}" defines duplicate model_prefix "${rule.model_prefix}"`);
        }
        seenPrefixes.add(rule.model_prefix);
        validatedRoutes.push(Object.freeze({
          kind: 'prefix',
          modelPrefix: rule.model_prefix,
          stripPrefix: rule.strip_prefix === true,
          upstream: rule.upstream,
          fallback: fallbackSlot,
        }));
      }
    }

    let searchModel = null;
    if (item.search_model !== undefined) {
      if (typeof item.search_model !== 'string' || !QUALIFIED_MODEL_ID_RE.test(item.search_model)) {
        throw new Error(`client "${clientId}" search_model must be a publisher/model ID`);
      }
      const matched = resolveRouteRule(validatedRoutes, item.search_model);
      if (!matched) {
        throw new Error(`client "${clientId}" search_model "${item.search_model}" is not allowed by client routes`);
      }
      const searchUp = upstreams.get(matched.upstream);
      if (searchUp.protocol !== 'ai-platform' && searchUp.protocol !== 'ai-studio') {
        throw new Error(`client "${clientId}" search_model must route to a Google upstream`);
      }
      searchModel = item.search_model;
    }

    const clientCfg = Object.freeze({
      clientId,
      keyEnv: item.key_env,
      key,
      label,
      allowPersonal,
      searchModel,
      routes: Object.freeze(validatedRoutes),
    });
    clients.push(clientCfg);
    clientsById.set(clientId, clientCfg);
  }

  return { clients: Object.freeze(clients), clientsById };
}

function resolveRouteRule(routes, model) {
  for (const rule of routes) {
    if (rule.kind === 'models' && rule.models.includes(model)) return rule;
  }
  let best = null;
  for (const rule of routes) {
    if (rule.kind !== 'prefix') continue;
    if (!model.startsWith(rule.modelPrefix) || model.length <= rule.modelPrefix.length) continue;
    if (!best || rule.modelPrefix.length > best.modelPrefix.length) best = rule;
  }
  return best;
}

function loadJSONFile(path, label) {
  let raw;
  try {
    raw = readFileSync(path, 'utf8');
  } catch (err) {
    throw new Error(`unable to read ${label} (${path}): ${err.message}`);
  }
  return parseStrictJSON(raw, label);
}

function validateConfigDoc(raw, env, requireClientKeys) {
  if (!plainObject(raw)) throw new Error('config.json root must be an object');
  assertAllowedKeys(raw, new Set(['version', 'upstreams', 'clients']), 'config.json');
  if (raw.version !== 1) throw new Error('config.json version must be 1');

  const { map: upstreams, order: upstreamOrder } = validateUpstreamsMap(raw.upstreams);
  const { clients, clientsById } = validateClientsMap(raw.clients, upstreams, env, requireClientKeys);
  return { upstreams, upstreamOrder, clients, clientsById };
}

/**
 * Load and Fail-Fast validate gateway runtime configuration and unified config.json.
 * Never reads or holds upstream static API keys or OAuth credentials.
 */
export function loadConfig(env = process.env, opts = {}) {
  const requireClientKeys = opts.requireClientKeys !== false;

  const configFile = env.CONFIG_FILE?.trim() || resolve(repoRoot, 'config.json');
  const codexModelsFile = env.CODEX_MODELS_FILE?.trim() || resolve(defaultConfigDir, 'codex/models.json');

  let rawConfig;
  if (opts.config) {
    rawConfig = opts.config;
  } else if (opts.upstreams || opts.routes) {
    if (opts.upstreams?.version !== undefined && opts.routes?.version !== undefined && opts.upstreams.version !== opts.routes.version) {
      throw new Error('config.json version mismatch between test fixtures');
    }
    rawConfig = {
      version: opts.upstreams?.version ?? opts.routes?.version ?? 1,
      upstreams: opts.upstreams?.upstreams,
      clients: opts.routes?.clients,
    };
  } else {
    rawConfig = loadJSONFile(configFile, 'config.json');
  }

  const rawCodexModels = opts.codexModels ?? parseStrictJSON(readFileSync(codexModelsFile, 'utf8'), 'codex models.json');
  if (!plainObject(rawCodexModels) || !Array.isArray(rawCodexModels.models)) {
    throw new Error('codex models.json must contain a models array');
  }

  const { upstreams, upstreamOrder, clients, clientsById } = validateConfigDoc(rawConfig, env, requireClientKeys);

  const authSocket = env.AUTH_SOCKET?.trim() || '/run/llm-bridge-auth/app.sock';
  if (!authSocket) throw new Error('AUTH_SOCKET must be a non-empty socket path');

  const listenHost = env.LISTEN_HOST?.trim() || '0.0.0.0';
  if (/[\x00-\x20\x7f]/.test(listenHost)) throw new Error('LISTEN_HOST contains invalid characters');

  const usageDb = env.USAGE_DB?.trim() || 'data/usage.sqlite';
  if (!usageDb) throw new Error('USAGE_DB must be a database file path');

  const usageTimezone = env.USAGE_TIMEZONE?.trim() || 'UTC';
  try { new Intl.DateTimeFormat('en', { timeZone: usageTimezone }); }
  catch { throw new Error('USAGE_TIMEZONE must be a valid timezone'); }

  const pricingDir = env.PRICING_DIR?.trim() || resolve(defaultConfigDir, 'pricing');
  if (!pricingDir) throw new Error('PRICING_DIR must be a valid directory path');

  const bridgeApiKeys = Object.freeze(clients.map(c => c.key).filter(Boolean));

  return Object.freeze({
    port: parsePositiveInt(env, 'PORT', 4000, 65535),
    listenHost,
    authSocket,
    usageDb,
    usageTimezone,
    pricingDir,
    connectTimeoutMs: parsePositiveInt(env, 'CONNECT_TIMEOUT_MS', 10_000),
    idleTimeoutMs: parsePositiveInt(env, 'IDLE_TIMEOUT_MS', 600_000),
    upstreams,
    upstreamOrder,
    clients,
    clientsById,
    bridgeApiKeys,
    codexModels: Object.freeze(structuredClone(rawCodexModels)),
  });
}

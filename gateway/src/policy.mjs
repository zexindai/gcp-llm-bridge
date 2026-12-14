import { embeddingModels } from './embeddings.mjs';

const SAFE_REQUESTED_MODEL_RE = /^[a-z0-9][a-z0-9._-]{0,63}(?:\/[a-zA-Z0-9][a-zA-Z0-9._-]{0,127})?$/;

/**
 * Create the runtime routing and visibility policy engine from validated gateway config.
 */
export function createPolicy(config) {
  const clientIndex = new Map();

  for (const client of config.clients) {
    const exact = new Map();
    const prefixes = [];
    const staticModels = [];
    const dynamicRules = [];

    for (const rule of client.routes) {
      const upstream = config.upstreams.get(rule.upstream);
      const fallback = rule.fallback ? config.upstreams.get(rule.fallback) : null;

      if (rule.kind === 'models') {
        for (const model of rule.models) {
          const match = Object.freeze({
            clientId: client.clientId,
            canonicalModel: model,
            upstreamSlot: upstream.slot,
            upstream,
            fallbackSlot: fallback?.slot ?? null,
            fallback,
            upstreamModel: model,
            ruleType: 'models',
            modelPrefix: null,
            stripPrefix: false,
          });
          exact.set(model, match);
          staticModels.push({ model, upstreamSlot: upstream.slot, protocol: upstream.protocol });
        }
      } else {
        const compiled = {
          rule,
          upstream,
          fallback,
        };
        prefixes.push(compiled);
        if (upstream.protocol === 'siwc-responses') {
          dynamicRules.push(compiled);
        }
      }
    }

    prefixes.sort((a, b) => b.rule.modelPrefix.length - a.rule.modelPrefix.length);
    clientIndex.set(client.clientId, { client, exact, prefixes, staticModels, dynamicRules });
  }

  function resolve(clientId, requestedModel) {
    const entry = clientIndex.get(clientId);
    if (!entry || typeof requestedModel !== 'string' || !SAFE_REQUESTED_MODEL_RE.test(requestedModel)) {
      return null;
    }
    const exactMatch = entry.exact.get(requestedModel);
    if (exactMatch) return exactMatch;

    for (const { rule, upstream, fallback } of entry.prefixes) {
      if (!requestedModel.startsWith(rule.modelPrefix)) continue;
      if (requestedModel.length <= rule.modelPrefix.length) continue;
      const upstreamModel = rule.stripPrefix ? requestedModel.slice(rule.modelPrefix.length) : requestedModel;
      if (!upstreamModel || !SAFE_REQUESTED_MODEL_RE.test(upstreamModel)) return null;
      return Object.freeze({
        clientId,
        canonicalModel: requestedModel,
        upstreamSlot: upstream.slot,
        upstream,
        fallbackSlot: fallback?.slot ?? null,
        fallback,
        upstreamModel,
        ruleType: 'prefix',
        modelPrefix: rule.modelPrefix,
        stripPrefix: rule.stripPrefix,
      });
    }
    return null;
  }

  function staticModelsForClient(clientId) {
    const entry = clientIndex.get(clientId);
    if (!entry) return [];
    return entry.staticModels.map(item => item.model);
  }

  async function listClientModels(clientId, authTransport, { log, requestId } = {}) {
    const entry = clientIndex.get(clientId);
    if (!entry) return [];

    const out = [];
    const seen = new Set();
    const slotCatalogCache = new Map();

    const addStatic = model => {
      if (seen.has(model)) return;
      seen.add(model);
      out.push({ id: model, object: 'model', owned_by: model.includes('/') ? model.split('/')[0] : 'llm-bridge' });
    };

    for (const rule of entry.client.routes) {
      const upstream = config.upstreams.get(rule.upstream);
      if (rule.kind === 'models') {
        for (const model of rule.models) addStatic(model);
        continue;
      }
      if (upstream.protocol !== 'siwc-responses' || !authTransport) continue;

      let catalogPromise = slotCatalogCache.get(upstream.slot);
      if (!catalogPromise) {
        catalogPromise = authTransport.listModels(upstream.slot, { requestId }).catch(err => {
          log?.({
            event: 'dynamic_models_unavailable',
            ...(requestId ? { request_id: requestId } : {}),
            client_id: clientId,
            upstream: upstream.slot,
            code: err?.code ?? 'upstream_unavailable',
          });
          return null;
        });
        slotCatalogCache.set(upstream.slot, catalogPromise);
      }
      const catalog = await catalogPromise;
      if (!Array.isArray(catalog)) continue;

      for (const item of catalog) {
        if (!item || typeof item.slug !== 'string' || !item.slug) continue;
        let canonical;
        if (rule.stripPrefix) {
          canonical = `${rule.modelPrefix}${item.slug}`;
        } else if (item.slug.startsWith(rule.modelPrefix) && item.slug.length > rule.modelPrefix.length) {
          canonical = item.slug;
        } else {
          continue;
        }
        const resolved = resolve(clientId, canonical);
        if (!resolved || resolved.upstreamSlot !== upstream.slot) continue;
        if (seen.has(canonical)) continue;
        seen.add(canonical);
        out.push({ id: canonical, object: 'model', owned_by: upstream.vendor });
      }
    }

    return out;
  }

  async function codexCatalogForClient(clientId, authTransport, opts = {}) {
    const models = await listClientModels(clientId, authTransport, opts);
    const visible = new Set(models.map(item => item.id));
    return {
      models: config.codexModels.models.filter(model => {
        if (!visible.has(model.slug) || Object.hasOwn(embeddingModels, model.slug)) return false;
        return Boolean(resolve(clientId, model.slug));
      }),
    };
  }

  function policyMatrix(clientFilter = null) {
    const rows = [];
    for (const client of config.clients) {
      if (clientFilter && client.clientId !== clientFilter && client.label !== clientFilter) continue;
      for (const rule of client.routes) {
        const primary = config.upstreams.get(rule.upstream);
        const fb = rule.fallback ? config.upstreams.get(rule.fallback) : null;
        const match = rule.kind === 'models'
          ? rule.models.join(', ')
          : `${rule.modelPrefix}*${rule.stripPrefix ? ' (strip prefix)' : ''}`;
        rows.push({
          client_id: client.clientId,
          label: client.label,
          key_env: client.keyEnv,
          allow_personal: client.allowPersonal,
          search_model: client.searchModel,
          match_type: rule.kind,
          match,
          models: rule.models ? [...rule.models] : null,
          model_prefix: rule.modelPrefix ?? null,
          strip_prefix: rule.stripPrefix === true,
          upstream: primary.slot,
          protocol: primary.protocol,
          visibility: primary.visibility,
          billing_mode: primary.billing.mode,
          pricing: primary.billing.pricing,
          fallback: fb?.slot ?? null,
          fallback_visibility: fb?.visibility ?? null,
        });
      }
    }
    return rows;
  }

  return Object.freeze({
    resolve,
    staticModelsForClient,
    listClientModels,
    codexCatalogForClient,
    policyMatrix,
  });
}

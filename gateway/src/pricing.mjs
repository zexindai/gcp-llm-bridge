import { readFileSync } from 'node:fs';
import { resolve } from 'node:path';
import { MODEL_ID_RE, PRICING_NAME_RE, parseStrictJSON } from './config.mjs';
import { embeddingModels } from './embeddings.mjs';

const RATE_DECIMALS = 9n;
const RATE_SCALE = 10n ** RATE_DECIMALS;
const AMOUNT_DECIMALS = 15n;
const MICRO_DOLLAR_UNIT = 10n ** (AMOUNT_DECIMALS - 6n); // 1e9 units = $0.000001
const TOKEN_PARTS = ['input', 'cache_hit', 'cache_write', 'output'];
const plainObject = value => value !== null && typeof value === 'object' && !Array.isArray(value);

function parseISODate(value, label = 'date') {
  if (typeof value !== 'string' || !/^\d{4}-\d{2}-\d{2}$/.test(value)
      || Number.isNaN(Date.parse(value)) || new Date(value).toISOString().slice(0, 10) !== value) {
    throw new Error(`${label} must be YYYY-MM-DD`);
  }
  return value;
}

/**
 * Parse a non-negative decimal rate into integer units scaled by 10^9 without float rounding.
 */
export function parseDecimalRate(raw, label = 'rate') {
  const str = typeof raw === 'number' && Number.isFinite(raw) ? String(raw) : typeof raw === 'string' ? raw.trim() : '';
  const m = /^(\d+)(?:\.(\d+))?$/.exec(str);
  if (!m) throw new Error(`${label} must be a non-negative decimal number or string`);
  const intPart = m[1];
  const fracPart = m[2] ?? '';
  if (fracPart.length > Number(RATE_DECIMALS)) {
    throw new Error(`${label} exceeds ${RATE_DECIMALS} decimal places`);
  }
  return BigInt(intPart) * RATE_SCALE + BigInt(fracPart.padEnd(Number(RATE_DECIMALS), '0'));
}

/**
 * Format an integer USD amount (scaled by 10^15) as an exact canonical decimal string.
 */
export function formatExactDecimal(amount15n) {
  if (amount15n === null || amount15n === undefined) return null;
  const scale = 10n ** AMOUNT_DECIMALS;
  const neg = amount15n < 0n ? '-' : '';
  const abs = amount15n < 0n ? -amount15n : amount15n;
  const whole = abs / scale;
  const frac = (abs % scale).toString().padStart(Number(AMOUNT_DECIMALS), '0').replace(/0+$/, '');
  return frac ? `${neg}${whole}.${frac}` : `${neg}${whole}`;
}

/**
 * Format an integer USD amount (scaled by 10^15) for table display ($0.123456, <$0.000001, or 未定价).
 */
export function formatMoney(amount15n) {
  if (amount15n === null || amount15n === undefined) return '未定价';
  if (amount15n > 0n && amount15n < MICRO_DOLLAR_UNIT) return '<$0.000001';
  const roundedMicro = (amount15n + MICRO_DOLLAR_UNIT / 2n) / MICRO_DOLLAR_UNIT;
  const dollars = roundedMicro / 1_000_000n;
  const cents6 = (roundedMicro % 1_000_000n).toString().padStart(6, '0');
  return `$${dollars}.${cents6}`;
}

/**
 * Load and validate a multi-vendor USD pricing snapshot JSON file.
 */
export function loadPricingFile(path) {
  const data = parseStrictJSON(readFileSync(path, 'utf8'), `pricing file (${path})`);
  if (!plainObject(data)) throw new Error(`pricing file (${path}) must be a JSON object`);
  if (data.currency !== 'USD') throw new Error(`pricing file (${path}) currency must be USD`);
  if (!Number.isSafeInteger(data.unit_tokens) || data.unit_tokens <= 0) {
    throw new Error(`pricing file (${path}) unit_tokens must be a positive integer`);
  }
  parseISODate(data.verified_at, `pricing file (${path}) verified_at`);
  if (!plainObject(data.models)) throw new Error(`pricing file (${path}) models must be an object`);

  const parsed = new Map();
  for (const [model, periods] of Object.entries(data.models)) {
    if (!MODEL_ID_RE.test(model) || !Array.isArray(periods) || periods.length === 0) {
      throw new Error(`pricing file (${path}) invalid model "${model}" or empty intervals`);
    }
    const entries = periods.map((item, idx) => {
      if (!plainObject(item)) throw new Error(`pricing file (${path}) ${model}[${idx}] must be an object`);
      const from = parseISODate(item.from, `${model}[${idx}].from`);
      const until = item.until !== undefined && item.until !== null ? parseISODate(item.until, `${model}[${idx}].until`) : null;
      if (until !== null && until <= from) {
        throw new Error(`pricing file (${path}) ${model}[${idx}] until must be after from`);
      }
      const rates = {};
      for (const part of TOKEN_PARTS) {
        if (part === 'cache_write' && item.cache_write === undefined) {
          rates.cache_write = 0n;
          continue;
        }
        rates[part] = parseDecimalRate(item[part], `${model}[${idx}].${part}`);
      }
      return { from, until, rates };
    });
    entries.sort((a, b) => a.from.localeCompare(b.from));
    for (let i = 1; i < entries.length; i++) {
      const prev = entries[i - 1];
      const curr = entries[i];
      if (prev.until === null || curr.from < prev.until) {
        throw new Error(`pricing file (${path}) overlapping price intervals for ${model}`);
      }
    }
    parsed.set(model, entries);
  }

  return {
    path,
    metadata: {
      verified_at: data.verified_at,
      currency: data.currency,
      unit_tokens: data.unit_tokens,
      location: data.location ?? null,
      tier: data.tier ?? null,
      sources: Array.isArray(data.sources) ? data.sources : [],
      notes: Array.isArray(data.notes) ? data.notes : [],
    },
    unitTokens: BigInt(data.unit_tokens),
    models: parsed,
  };
}

export function rateForDay(pricing, model, day) {
  if (!pricing) return null;
  const entries = pricing.models.get(model);
  if (!entries) return null;
  for (const entry of entries) {
    if (entry.from <= day && (entry.until === null || day < entry.until)) {
      return entry.rates;
    }
  }
  return null;
}

function emptyCostMap() {
  return { input: 0n, cache_hit: 0n, cache_write: 0n, output: 0n, total: 0n };
}

function emptyTokensMap() {
  return { input: 0, cache_hit: 0, cache_write: 0, output: 0 };
}

function billingInfoForUpstream(upstreamSlot, upstreamsMap) {
  if (upstreamSlot === 'none') {
    return { mode: 'unrouted', pricingProfile: null };
  }
  if (upstreamSlot === 'legacy-gcp') {
    return { mode: 'payg', pricingProfile: 'gcp-global-standard' };
  }
  const cfg = upstreamsMap.get(upstreamSlot);
  if (!cfg) {
    return { mode: 'payg', pricingProfile: null };
  }
  return { mode: cfg.billing.mode, pricingProfile: cfg.billing.pricing ?? null };
}

function computePartCost15(tokens, rate9n, unitTokens) {
  if (!tokens || rate9n === 0n) return 0n;
  const num = BigInt(tokens) * rate9n * (10n ** (AMOUNT_DECIMALS - RATE_DECIMALS));
  return (num + unitTokens / 2n) / unitTokens;
}

/**
 * Build a Usage v2 + BigInt cost report separating PAYG, subscription, free, and unrouted buckets.
 */
export function buildCostReport({
  snapshot,
  clients,
  upstreams,
  pricingDir,
  overridePricesPath = null,
  period = {},
  clientFilter = null,
  modelFilter = null,
  upstreamFilter = null,
  nonzero = false,
}) {
  const loadedProfiles = new Map();
  let overridePricing = null;
  if (overridePricesPath) {
    overridePricing = loadPricingFile(overridePricesPath);
    loadedProfiles.set('__override__', overridePricing);
  }

  const resolvePricing = profileName => {
    if (overridePricing) return overridePricing;
    if (!profileName) return null;
    if (!PRICING_NAME_RE.test(profileName) || profileName.includes('..')) {
      throw new Error(`Invalid pricing profile name "${profileName}"`);
    }
    if (!loadedProfiles.has(profileName)) {
      loadedProfiles.set(profileName, loadPricingFile(resolve(pricingDir, `${profileName}.json`)));
    }
    return loadedProfiles.get(profileName);
  };

  const clientById = new Map(clients.map(c => [c.clientId, c]));
  const selectedClients = clients.filter(c => !clientFilter || c.clientId === clientFilter || c.label === clientFilter);
  if (clientFilter && selectedClients.length === 0) {
    throw new Error(`没有匹配的客户端：${clientFilter}`);
  }

  const selectedClientIds = new Set(selectedClients.map(c => c.clientId));
  const grouped = new Map();

  const ensureGroup = (clientId, model, upstreamSlot) => {
    const k = `${clientId}\0${model}\0${upstreamSlot}`;
    let g = grouped.get(k);
    if (g) return g;
    const clientCfg = clientById.get(clientId);
    const billing = billingInfoForUpstream(upstreamSlot, upstreams);
    g = {
      client_id: clientId,
      label: clientCfg?.label ?? clientId,
      model,
      upstream: upstreamSlot,
      billing_mode: billing.mode,
      pricing_profile: overridePricing ? '__override__' : billing.pricingProfile,
      requests: 0,
      successes: 0,
      failures: 0,
      interrupted: 0,
      upstream_requests: 0,
      usage_reports: 0,
      tokens: emptyTokensMap(),
      knownCost: emptyCostMap(),
      unpricedDays: new Set(),
      ratesApplied: new Set(),
    };
    grouped.set(k, g);
    return g;
  };

  if (!nonzero) {
    for (const c of selectedClients) {
      for (const rule of c.routes) {
        if (rule.kind !== 'models') continue;
        if (upstreamFilter && rule.upstream !== upstreamFilter) continue;
        for (const m of rule.models) {
          if (modelFilter && m !== modelFilter) continue;
          if (rule.upstream && upstreams.get(rule.upstream)?.protocol === 'ai-platform' && m === 'google/gemini-embedding-2') continue;
          ensureGroup(c.clientId, m, rule.upstream);
        }
      }
    }
  }

  for (const row of snapshot.rows) {
    if (!selectedClientIds.has(row.client_id)) continue;
    if (modelFilter && row.model !== modelFilter) continue;
    if (upstreamFilter && row.upstream !== upstreamFilter) continue;

    const g = ensureGroup(row.client_id, row.model, row.upstream);
    g.requests += row.requests;
    g.successes += row.successes;
    g.failures += row.failures;
    g.interrupted += row.interrupted;
    g.upstream_requests += row.upstream_requests;
    g.usage_reports += row.usage_reports;

    const rowTokens = {
      input: Math.max(row.input_tokens - row.cached_input_tokens, 0),
      cache_hit: row.cached_input_tokens,
      cache_write: row.cache_write_input_tokens,
      output: row.output_tokens_with_reasoning,
    };
    for (const part of TOKEN_PARTS) g.tokens[part] += rowTokens[part];

    if (g.billing_mode !== 'payg') continue;

    const hasTokens = TOKEN_PARTS.some(part => rowTokens[part] > 0);
    if (!hasTokens) continue;

    const pricing = resolvePricing(g.pricing_profile);
    const rates = rateForDay(pricing, row.model, row.day);
    if (!rates) {
      g.unpricedDays.add(row.day);
      continue;
    }

    g.ratesApplied.add(TOKEN_PARTS.map(p => formatExactDecimal(rates[p] * (10n ** (AMOUNT_DECIMALS - RATE_DECIMALS)))).join(','));
    for (const part of TOKEN_PARTS) {
      g.knownCost[part] += computePartCost15(rowTokens[part], rates[part], pricing.unitTokens);
    }
  }

  const coverage = snapshot.hourly_coverage;
  const incompleteHour = Boolean(coverage && period.hour && coverage.complete !== true);

  const finalizedRows = [];
  for (const g of grouped.values()) {
    const hasTokens = TOKEN_PARTS.some(part => g.tokens[part] > 0);
    if (nonzero && !hasTokens && g.requests === 0) continue;

    const requestsWithoutUsage = g.upstream_requests - g.usage_reports;
    const unpricedDays = [...g.unpricedDays].sort();
    const isPayg = g.billing_mode === 'payg';
    const pricingComplete = isPayg ? unpricedDays.length === 0 : null;
    const usageComplete = requestsWithoutUsage === 0;
    if (isPayg) {
      g.knownCost.total = TOKEN_PARTS.reduce((acc, part) => acc + g.knownCost[part], 0n);
    }

    let status;
    if (g.billing_mode === 'subscription') status = 'subscription';
    else if (g.billing_mode === 'free') status = 'free';
    else if (g.billing_mode === 'unrouted') status = 'unrouted';
    else if (!pricingComplete) status = 'unpriced_payg';
    else if (incompleteHour) status = 'incomplete_hour';
    else if (!usageComplete) status = 'incomplete_usage';
    else status = 'estimated';

    const serializedKnown = isPayg
      ? Object.fromEntries([...TOKEN_PARTS, 'total'].map(p => [p, formatExactDecimal(g.knownCost[p])]))
      : null;

    finalizedRows.push({
      client_id: g.client_id,
      label: g.label,
      model: g.model,
      upstream: g.upstream,
      billing_mode: g.billing_mode,
      pricing_profile: g.pricing_profile === '__override__' ? overridePricesPath : g.pricing_profile,
      requests: g.requests,
      upstream_requests: g.upstream_requests,
      usage_reports: g.usage_reports,
      requests_without_usage: requestsWithoutUsage,
      usage_complete: usageComplete,
      pricing_complete: pricingComplete,
      unpriced_days: unpricedDays,
      status,
      tokens: g.tokens,
      known_cost_usd: serializedKnown,
      estimated_cost_usd: isPayg && pricingComplete ? serializedKnown.total : null,
      _knownCostBigInt: isPayg ? g.knownCost : null,
      _pricingComplete: pricingComplete,
    });
  }

  finalizedRows.sort((a, b) =>
    a.client_id.localeCompare(b.client_id)
    || a.upstream.localeCompare(b.upstream)
    || a.model.localeCompare(b.model)
  );

  if (modelFilter && finalizedRows.length === 0) {
    throw new Error(`没有匹配的模型用量：${modelFilter}`);
  }
  if (upstreamFilter && finalizedRows.length === 0) {
    throw new Error(`没有匹配的上游用量：${upstreamFilter}`);
  }

  const summarizeBucket = (rows, label, id = null) => {
    const paygRows = rows.filter(r => r.billing_mode === 'payg');
    const subRows = rows.filter(r => r.billing_mode === 'subscription');
    const freeRows = rows.filter(r => r.billing_mode === 'free');
    const unroutedRows = rows.filter(r => r.billing_mode === 'unrouted');

    const sumTokens = list => {
      const out = emptyTokensMap();
      for (const r of list) {
        for (const p of TOKEN_PARTS) out[p] += r.tokens[p];
      }
      return out;
    };

    const paygCost = emptyCostMap();
    for (const r of paygRows) {
      for (const p of [...TOKEN_PARTS, 'total']) paygCost[p] += r._knownCostBigInt[p];
    }
    const paygPricingComplete = paygRows.every(r => r._pricingComplete);
    const paygKnownSerialized = Object.fromEntries([...TOKEN_PARTS, 'total'].map(p => [p, formatExactDecimal(paygCost[p])]));

    return {
      ...(id ? { client_id: id } : {}),
      label,
      requests: rows.reduce((s, r) => s + r.requests, 0),
      upstream_requests: rows.reduce((s, r) => s + r.upstream_requests, 0),
      requests_without_usage: rows.reduce((s, r) => s + r.requests_without_usage, 0),
      tokens: sumTokens(rows),
      payg: {
        requests: paygRows.reduce((s, r) => s + r.requests, 0),
        requests_without_usage: paygRows.reduce((s, r) => s + r.requests_without_usage, 0),
        tokens: sumTokens(paygRows),
        known_cost_usd: paygKnownSerialized,
        estimated_cost_usd: paygPricingComplete ? paygKnownSerialized.total : null,
        pricing_complete: paygPricingComplete,
        _knownCostBigInt: paygCost,
      },
      subscription: {
        requests: subRows.reduce((s, r) => s + r.requests, 0),
        requests_without_usage: subRows.reduce((s, r) => s + r.requests_without_usage, 0),
        tokens: sumTokens(subRows),
      },
      free: {
        requests: freeRows.reduce((s, r) => s + r.requests, 0),
        requests_without_usage: freeRows.reduce((s, r) => s + r.requests_without_usage, 0),
        tokens: sumTokens(freeRows),
      },
      unrouted_requests: unroutedRows.reduce((s, r) => s + r.requests, 0),
    };
  };

  const clientSummaries = selectedClients.map(c =>
    summarizeBucket(finalizedRows.filter(r => r.client_id === c.clientId), c.label, c.clientId)
  );
  const totals = summarizeBucket(finalizedRows, '全部');

  const pricingMetadata = [...loadedProfiles.entries()].map(([profile, loaded]) => ({
    profile,
    ...loaded.metadata,
  }));

  return {
    generated_at: new Date().toISOString(),
    started_at: snapshot.started_at,
    hourly_started_at: snapshot.hourly_started_at,
    timezone: snapshot.timezone,
    period,
    currency: 'USD',
    hourly_coverage: snapshot.hourly_coverage,
    hourly_legacy_requests: snapshot.hourly_legacy_requests,
    pricing: pricingMetadata,
    rows: finalizedRows,
    clients: clientSummaries,
    totals,
  };
}

export function stripInternalBigInts(report) {
  const cleanBucket = b => {
    const copy = { ...b, payg: { ...b.payg } };
    delete copy.payg._knownCostBigInt;
    return copy;
  };
  return {
    ...report,
    rows: report.rows.map(r => {
      const copy = { ...r };
      delete copy._knownCostBigInt;
      delete copy._pricingComplete;
      return copy;
    }),
    clients: report.clients.map(cleanBucket),
    totals: cleanBucket(report.totals),
  };
}

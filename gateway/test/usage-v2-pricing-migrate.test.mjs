import test from 'node:test';
import assert from 'node:assert/strict';
import { createHash } from 'node:crypto';
import http from 'node:http';
import { once } from 'node:events';
import { mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs';
import { DatabaseSync } from 'node:sqlite';
import { tmpdir } from 'node:os';
import { dirname, join, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';
import { loadConfig } from '../src/config.mjs';
import { legacyUsageKeyId, migrateUsageDatabase, runMigrateCLI } from '../src/migrate-usage-cli.mjs';
import { buildCostReport, formatMoney, loadPricingFile, stripInternalBigInts } from '../src/pricing.mjs';
import { createBridgeServer } from '../src/relay.mjs';
import { normalizeUsage, UsageStore } from '../src/usage.mjs';
import { runUsageCLI } from '../src/usage-cli.mjs';

const testDir = dirname(fileURLToPath(import.meta.url));
const pricingDir = resolve(testDir, '../../config/pricing');
const codexModelsFile = resolve(testDir, '../../config/codex/models.json');

const UPSTREAMS = {
  version: 1,
  upstreams: {
    'google-ai-platform': {
      vendor: 'google',
      protocol: 'ai-platform',
      auth: { type: 'api_key', secret_env: 'UPSTREAM_GOOGLE_AI_PLATFORM_KEY' },
      project_id: 'proj-usage',
      visibility: 'shared',
      billing: { mode: 'payg', pricing: 'gcp-global-standard' },
    },
    'google-ai-studio-unpriced': {
      vendor: 'google',
      protocol: 'ai-studio',
      auth: { type: 'api_key', secret_env: 'UPSTREAM_GOOGLE_AI_STUDIO_KEY_1' },
      visibility: 'shared',
      billing: { mode: 'payg' },
    },
    'chatgpt-personal': {
      vendor: 'openai',
      protocol: 'siwc-responses',
      auth: { type: 'oauth', provider: 'openai-siwc', app: 'chatgpt-oauth' },
      visibility: 'personal',
      billing: { mode: 'subscription' },
    },
    'free-tier-studio': {
      vendor: 'google',
      protocol: 'ai-studio',
      auth: { type: 'api_key', secret_env: 'UPSTREAM_GOOGLE_AI_STUDIO_KEY_2' },
      visibility: 'shared',
      billing: { mode: 'free' },
    },
  },
};

const ROUTES = {
  version: 1,
  clients: {
    selfuse: {
      key_env: 'CLIENT_KEY_SELFUSE',
      label: 'selfuse',
      allow_personal: true,
      routes: [
        { models: ['google/gemini-4-argon', 'google/gemini-4-neon'], upstream: 'google-ai-platform' },
        { models: ['google/gemini-embedding-001'], upstream: 'google-ai-studio-unpriced' },
        { models: ['google/gemini-4-hydrogen'], upstream: 'free-tier-studio' },
        { model_prefix: 'chatgpt/', strip_prefix: true, upstream: 'chatgpt-personal' },
      ],
    },
    shared: {
      key_env: 'CLIENT_KEY_SHARED',
      label: 'shared',
      allow_personal: false,
      routes: [
        { models: ['google/gemini-4-argon'], upstream: 'google-ai-platform' },
      ],
    },
  },
};

test('Usage v2 preserves history across client key rotation and hides internal upstream in GET /v1/usage', async t => {
  const dir = mkdtempSync(join(tmpdir(), 'gw-usage-v2-'));
  const dbPath = join(dir, 'usage.sqlite');
  t.after(() => rmSync(dir, { recursive: true, force: true }));

  const oldSecret = 'client-selfuse-old-secret-1234567890';
  const newSecret = 'client-selfuse-new-secret-0987654321';
  const sharedSecret = 'client-shared-secret-1234567890abcdef';

  const s1 = new UsageStore(dbPath, { timezone: 'UTC' });
  s1.record({
    clientId: 'selfuse',
    upstream: 'google-ai-platform',
    route: '/v1/chat/completions',
    model: 'google/gemini-4-argon',
    success: true,
    interrupted: false,
    upstreamCalled: true,
    usage: normalizeUsage({ prompt_tokens: 1000, completion_tokens: 250, prompt_tokens_details: { cached_tokens: 200 }, cache_creation_input_tokens: 50, total_tokens: 1250 }),
    at: new Date('2026-12-05T10:15:00Z'),
  });
  s1.close();

  // Reopen after rotating CLIENT_KEY_SELFUSE -> continuity preserved under client_id='selfuse'
  const s2 = new UsageStore(dbPath, { timezone: 'UTC' });
  t.after(() => s2.close());
  s2.record({
    clientId: 'selfuse',
    upstream: 'chatgpt-personal',
    route: '/v1/responses',
    model: 'chatgpt/gpt-5.2-codex',
    success: true,
    interrupted: false,
    upstreamCalled: true,
    usage: normalizeUsage({ input_tokens: 400, output_tokens: 100, total_tokens: 500 }),
    at: new Date('2026-12-05T10:45:00Z'),
  });

  const cfg = loadConfig(
    { CLIENT_KEY_SELFUSE: newSecret, CLIENT_KEY_SHARED: sharedSecret, AUTH_SOCKET: join(dir, 'unused.sock') },
    { upstreams: UPSTREAMS, routes: ROUTES, codexModels: { models: [] } }
  );
  const gw = createBridgeServer(cfg, { log: () => {}, usageStore: s2 });
  gw.listen(0, '127.0.0.1');
  await once(gw, 'listening');
  t.after(() => new Promise(r => { gw.close(r); gw.closeAllConnections(); }));

  // Old secret must be 401
  const oldAuth = await fetch(`http://127.0.0.1:${gw.address().port}/v1/usage`, {
    headers: { authorization: `Bearer ${oldSecret}` },
  });
  assert.equal(oldAuth.status, 401);

  // New secret sees full cumulative totals AND zero exposure of internal upstream names
  const usageRes = await fetch(`http://127.0.0.1:${gw.address().port}/v1/usage?date=2026-12-05`, {
    headers: { authorization: `Bearer ${newSecret}` },
  });
  assert.equal(usageRes.status, 200);
  const bodyText = await usageRes.text();
  for (const secretSlot of ['google-ai-platform', 'google-ai-studio-unpriced', 'chatgpt-personal', 'free-tier-studio']) {
    assert.ok(!bodyText.includes(secretSlot), `GET /v1/usage leaked internal upstream ${secretSlot}`);
  }
  assert.ok(!bodyText.includes('"upstream":'), 'GET /v1/usage leaked upstream field');

  const body = JSON.parse(bodyText);
  assert.equal(body.client_id, 'selfuse');
  assert.equal(body.totals.requests, 2);
  assert.equal(body.totals.token_breakdown.input_tokens, 1200); // 1000-200 + 400
  assert.equal(body.totals.token_breakdown.cached_input_tokens, 200);
  assert.equal(body.totals.token_breakdown.cache_write_input_tokens, 50);
  assert.equal(body.totals.token_breakdown.output_tokens, 350);

  // Timezone mismatch rejected
  assert.throws(() => new UsageStore(dbPath, { timezone: 'Europe/Berlin', readOnly: true }), /USAGE_TIMEZONE differs/);
});

test('BigInt pricing computes exact USD across date transitions and keeps subscription/free separate from PAYG', () => {
  const store = new UsageStore(':memory:', { timezone: 'UTC' });
  try {
    // 2026-11-30 (promo rate for argon: input=2, cache_hit=0.1, output=10 per 1M)
    store.record({
      clientId: 'selfuse',
      upstream: 'google-ai-platform',
      route: '/v1/responses',
      model: 'google/gemini-4-argon',
      success: true,
      interrupted: false,
      upstreamCalled: true,
      usage: normalizeUsage({ prompt_tokens: 1_000_000, completion_tokens: 100_000, prompt_tokens_details: { cached_tokens: 100 } }),
      at: new Date('2026-11-30T12:00:00Z'),
    });
    // 2026-12-01 (standard rate for argon: input=4, cache_hit=0.2, output=20 per 1M)
    store.record({
      clientId: 'selfuse',
      upstream: 'google-ai-platform',
      route: '/v1/responses',
      model: 'google/gemini-4-argon',
      success: true,
      interrupted: false,
      upstreamCalled: true,
      usage: normalizeUsage({ prompt_tokens: 500_000, completion_tokens: 100_000 }),
      at: new Date('2026-12-01T12:00:00Z'),
    });
    // Subscription usage on chatgpt-personal: must NOT pollute PAYG cost or completeness
    store.record({
      clientId: 'selfuse',
      upstream: 'chatgpt-personal',
      route: '/v1/responses',
      model: 'chatgpt/gpt-5.2-codex',
      success: true,
      interrupted: false,
      upstreamCalled: true,
      usage: normalizeUsage({ input_tokens: 250_000, output_tokens: 50_000 }),
      at: new Date('2026-12-01T12:00:00Z'),
    });
    // Free tier usage
    store.record({
      clientId: 'selfuse',
      upstream: 'free-tier-studio',
      route: '/v1/chat/completions',
      model: 'google/gemini-4-hydrogen',
      success: true,
      interrupted: false,
      upstreamCalled: true,
      usage: normalizeUsage({ prompt_tokens: 50_000, completion_tokens: 10_000 }),
      at: new Date('2026-12-01T12:00:00Z'),
    });

    const cfg = loadConfig(
      { CLIENT_KEY_SELFUSE: 'x'.repeat(24), CLIENT_KEY_SHARED: 'y'.repeat(24) },
      { upstreams: UPSTREAMS, routes: ROUTES, codexModels: { models: [] } }
    );
    const snapshot = store.queryDetailed({ clientIds: ['selfuse', 'shared'] });
    const report = stripInternalBigInts(buildCostReport({
      snapshot,
      clients: cfg.clients,
      upstreams: cfg.upstreams,
      pricingDir,
      nonzero: true,
    }));

    const argonRow = report.rows.find(r => r.model === 'google/gemini-4-argon');
    // Nov: (999,900*2 + 100*0.1 + 100,000*10)/1e6 = 1.9998 + 0.00001 + 1 = 2.99981
    // Dec: (500,000*4 + 100,000*20)/1e6 = 2 + 2 = 4
    // Total = 6.99981 exactly
    assert.equal(argonRow.estimated_cost_usd, '6.99981');
    assert.equal(argonRow.known_cost_usd.cache_hit, '0.00001');
    assert.equal(argonRow.pricing_complete, true);

    const subRow = report.rows.find(r => r.upstream === 'chatgpt-personal');
    assert.equal(subRow.billing_mode, 'subscription');
    assert.equal(subRow.status, 'subscription');
    assert.equal(subRow.estimated_cost_usd, null);
    assert.equal(subRow.tokens.input, 250_000);

    const selfuseSummary = report.clients.find(c => c.client_id === 'selfuse');
    assert.equal(selfuseSummary.payg.pricing_complete, true);
    assert.equal(selfuseSummary.payg.estimated_cost_usd, '6.99981');
    assert.equal(selfuseSummary.subscription.tokens.input, 250_000);
    assert.equal(selfuseSummary.free.tokens.input, 50_000);

    // Now add tokens to unpriced PAYG upstream -> triggers unpriced_payg (NOT $0)
    store.record({
      clientId: 'selfuse',
      upstream: 'google-ai-studio-unpriced',
      route: '/v1/embeddings',
      model: 'google/gemini-embedding-001',
      success: true,
      interrupted: false,
      upstreamCalled: true,
      usage: normalizeUsage({ prompt_tokens: 10_000, completion_tokens: 0 }),
      at: new Date('2026-12-01T12:00:00Z'),
    });
    const unpricedSnapshot = store.queryDetailed({ clientIds: ['selfuse'] });
    const unpricedReport = stripInternalBigInts(buildCostReport({
      snapshot: unpricedSnapshot,
      clients: cfg.clients,
      upstreams: cfg.upstreams,
      pricingDir,
      nonzero: true,
    }));
    const embedRow = unpricedReport.rows.find(r => r.upstream === 'google-ai-studio-unpriced');
    assert.equal(embedRow.status, 'unpriced_payg');
    assert.equal(embedRow.estimated_cost_usd, null);
    assert.equal(unpricedReport.totals.payg.pricing_complete, false);
    assert.equal(unpricedReport.totals.payg.estimated_cost_usd, null);
    assert.equal(unpricedReport.totals.payg.known_cost_usd.total, '6.99981');

    // Verify sub-microdollar formatting
    assert.equal(formatMoney(500_000n), '<$0.000001');
    assert.equal(formatMoney(null), '未定价');
  } finally {
    store.close();
  }
});

test('usage-cli.mjs and migrate-usage-cli.mjs preserve legacy hourly + pre-hourly daily deltas and reconcile totals', () => {
  const dir = mkdtempSync(join(tmpdir(), 'gw-migrate-'));
  try {
    const oldDbPath = join(dir, 'old-usage.sqlite');
    const newDbPath = join(dir, 'new-usage.sqlite');
    const oldEnvPath = join(dir, 'old.env');
    const mapPath = join(dir, 'map.json');
    const configPath = join(dir, 'config.json');

    const oldKeyA1 = 'legacy-selfuse-key-alpha-1234567890';
    const oldKeyA2 = 'legacy-selfuse-key-beta-0987654321';
    const oldKeyIdA1 = legacyUsageKeyId(oldKeyA1);
    const oldKeyIdA2 = legacyUsageKeyId(oldKeyA2);
    // Double-check exact hash compatibility with legacy gcp-llm-bridge formula
    assert.equal(oldKeyIdA1, createHash('sha256').update('gcp-bridge-usage-v1\0').update(oldKeyA1).digest('hex'));

    // Build synthetic legacy v1 gcp-llm-bridge usage.sqlite
    const oldDb = new DatabaseSync(oldDbPath);
    oldDb.exec(`
      CREATE TABLE metadata (name TEXT PRIMARY KEY, value TEXT NOT NULL);
      CREATE TABLE usage (
        key_id TEXT NOT NULL, day TEXT NOT NULL, route TEXT NOT NULL, model TEXT NOT NULL,
        requests INTEGER NOT NULL DEFAULT 0, successes INTEGER NOT NULL DEFAULT 0,
        failures INTEGER NOT NULL DEFAULT 0, interrupted INTEGER NOT NULL DEFAULT 0,
        upstream_requests INTEGER NOT NULL DEFAULT 0, usage_reports INTEGER NOT NULL DEFAULT 0,
        input_tokens INTEGER NOT NULL DEFAULT 0, cached_input_tokens INTEGER NOT NULL DEFAULT 0,
        output_tokens INTEGER NOT NULL DEFAULT 0, reasoning_output_tokens INTEGER NOT NULL DEFAULT 0,
        total_tokens INTEGER NOT NULL DEFAULT 0, first_request_at TEXT NOT NULL, last_request_at TEXT NOT NULL,
        PRIMARY KEY (key_id, day, route, model)
      );
      CREATE TABLE usage_hourly (
        key_id TEXT NOT NULL, hour TEXT NOT NULL, local_hour TEXT NOT NULL, day TEXT NOT NULL, route TEXT NOT NULL, model TEXT NOT NULL,
        requests INTEGER NOT NULL DEFAULT 0, successes INTEGER NOT NULL DEFAULT 0,
        failures INTEGER NOT NULL DEFAULT 0, interrupted INTEGER NOT NULL DEFAULT 0,
        upstream_requests INTEGER NOT NULL DEFAULT 0, usage_reports INTEGER NOT NULL DEFAULT 0,
        input_tokens INTEGER NOT NULL DEFAULT 0, cached_input_tokens INTEGER NOT NULL DEFAULT 0,
        output_tokens INTEGER NOT NULL DEFAULT 0, reasoning_output_tokens INTEGER NOT NULL DEFAULT 0,
        total_tokens INTEGER NOT NULL DEFAULT 0, first_request_at TEXT NOT NULL, last_request_at TEXT NOT NULL,
        PRIMARY KEY (key_id, hour, route, model)
      );
    `);
    oldDb.prepare('INSERT INTO metadata VALUES (?, ?)').run('started_at', '2026-11-24T00:00:00.000Z');
    oldDb.prepare('INSERT INTO metadata VALUES (?, ?)').run('timezone', 'UTC');
    oldDb.prepare('INSERT INTO metadata VALUES (?, ?)').run('hourly_started_at', '2026-12-01T10:00:00.000Z');

    // Day 2026-11-25: pre-hourly ONLY (1000 input, 200 output)
    oldDb.prepare(`INSERT INTO usage VALUES (?, '2026-11-25', '/v1/responses', 'google/gemini-4-argon',
      2, 2, 0, 0, 2, 2, 1000, 0, 200, 0, 1200, '2026-11-25T05:00:00Z', '2026-11-25T06:00:00Z')`).run(oldKeyIdA1);

    // Day 2026-12-01: mixed pre-hourly (600 input) + post-hourly (400 input from another rotated key mapped to same selfuse!)
    oldDb.prepare(`INSERT INTO usage VALUES (?, '2026-12-01', '/v1/responses', 'google/gemini-4-argon',
      3, 3, 0, 0, 3, 3, 600, 0, 100, 0, 700, '2026-12-01T02:00:00Z', '2026-12-01T09:00:00Z')`).run(oldKeyIdA1);
    oldDb.prepare(`INSERT INTO usage VALUES (?, '2026-12-01', '/v1/responses', 'google/gemini-4-argon',
      1, 1, 0, 0, 1, 1, 400, 0, 50, 0, 450, '2026-12-01T12:10:00Z', '2026-12-01T12:10:00Z')`).run(oldKeyIdA2);
    oldDb.prepare(`INSERT INTO usage_hourly VALUES (?, '2026-12-01T12:00:00.000Z', '2026-12-01T12+00:00', '2026-12-01', '/v1/responses', 'google/gemini-4-argon',
      1, 1, 0, 0, 1, 1, 400, 0, 50, 0, 450, '2026-12-01T12:10:00Z', '2026-12-01T12:10:00Z')`).run(oldKeyIdA2);
    oldDb.close();

    writeFileSync(oldEnvPath, `BRIDGE_API_KEY=${oldKeyA1}\nBRIDGE_API_KEY_1=${oldKeyA2}\n`);
    writeFileSync(mapPath, JSON.stringify({ BRIDGE_API_KEY: 'selfuse', BRIDGE_API_KEY_1: 'selfuse' }));
    writeFileSync(configPath, JSON.stringify({ version: 1, upstreams: UPSTREAMS.upstreams, clients: ROUTES.clients }));

    const result = migrateUsageDatabase({
      fromPath: oldDbPath,
      toPath: newDbPath,
      mapPath,
      legacyEnvPath: oldEnvPath,
    });
    assert.equal(result.migrated_hourly_rows, 1);
    assert.equal(result.migrated_legacy_daily_rows, 2);
    assert.equal(result.totals.input_tokens, 2000);
    assert.equal(result.totals.output_tokens, 350);

    // Add live v2 usage after cutover
    const liveStore = new UsageStore(newDbPath, { timezone: 'UTC' });
    liveStore.record({
      clientId: 'selfuse',
      upstream: 'chatgpt-personal',
      route: '/v1/responses',
      model: 'chatgpt/gpt-5.2-codex',
      success: true,
      interrupted: false,
      upstreamCalled: true,
      usage: normalizeUsage({ input_tokens: 100, output_tokens: 25, total_tokens: 125 }),
      at: new Date('2026-12-02T08:00:00Z'),
    });
    const publicSummary = liveStore.summary('selfuse');
    assert.equal(publicSummary.totals.input_tokens, 2100);
    assert.equal(publicSummary.hourly_legacy_requests, 5); // 2 + 3 pre-hourly requests
    assert.equal(publicSummary.hourly.length, 2); // 1 migrated hour + 1 live hour
    liveStore.close();

    // Run usage-cli.mjs --cost --json against migrated + live DB
    const stdout = [];
    const stderr = [];
    const cliCode = runUsageCLI(['--cost', '--json', '--client', 'selfuse'], {
      env: {
        CONFIG_FILE: configPath,
        CODEX_MODELS_FILE: codexModelsFile,
        PRICING_DIR: pricingDir,
        USAGE_DB: newDbPath,
        USAGE_TIMEZONE: 'UTC',
      },
      stdout: s => stdout.push(s),
      stderr: s => stderr.push(s),
    });
    assert.equal(cliCode, 0, stderr.join('\n'));
    const cliReport = JSON.parse(stdout.join('\n'));
    const legacyRow = cliReport.rows.find(r => r.upstream === 'legacy-gcp' && r.model === 'google/gemini-4-argon');
    assert.equal(legacyRow.tokens.input, 2000);
    // Nov 25: (1000*2 + 200*10)/1e6 = 0.004
    // Dec 01: (1000*4 + 150*20)/1e6 = 0.007
    // Total: 0.011
    assert.equal(legacyRow.estimated_cost_usd, '0.011');
    assert.equal(cliReport.totals.payg.estimated_cost_usd, '0.011');
    assert.equal(cliReport.totals.subscription.tokens.input, 100);

    // Run human-readable table mode as well
    const tableOut = [];
    assert.equal(runUsageCLI(['--cost', '--nonzero'], {
      env: {
        CONFIG_FILE: configPath,
        CODEX_MODELS_FILE: codexModelsFile,
        PRICING_DIR: pricingDir,
        USAGE_DB: newDbPath,
        USAGE_TIMEZONE: 'UTC',
      },
      stdout: s => tableOut.push(s),
      stderr: s => stderr.push(s),
    }), 0);
    assert.match(tableOut.join('\n'), /legacy-gcp/);
    assert.match(tableOut.join('\n'), /\$0\.011000/);

    // Verify CLI migrate tool entry
    const forceDbPath = join(dir, 'cli-migrated.sqlite');
    const migOut = [];
    assert.equal(runMigrateCLI([
      '--from', oldDbPath,
      '--to', forceDbPath,
      '--map', mapPath,
      '--legacy-env', oldEnvPath,
    ], { stdout: s => migOut.push(s), stderr: s => stderr.push(s) }), 0);
    assert.equal(JSON.parse(migOut.join('\n')).ok, true);
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

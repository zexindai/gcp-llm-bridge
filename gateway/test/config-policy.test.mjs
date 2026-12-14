import test from 'node:test';
import assert from 'node:assert/strict';
import { loadConfig, parseStrictJSON } from '../src/config.mjs';
import { createPolicy } from '../src/policy.mjs';
import { runPolicyCLI } from '../src/policy-cli.mjs';

const TEST_UPSTREAMS = {
  version: 1,
  upstreams: {
    'google-ai-platform': {
      vendor: 'google',
      protocol: 'ai-platform',
      auth: { type: 'api_key', secret_env: 'UPSTREAM_GOOGLE_AI_PLATFORM_KEY' },
      project_id: 'test-project-123',
      embedding_location: 'us-central1',
      visibility: 'shared',
      billing: { mode: 'payg', pricing: 'gcp-global-standard' },
    },
    'google-ai-studio-1': {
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
      max_concurrency: 4,
    },
  },
};

const TEST_ROUTES = {
  version: 1,
  clients: {
    selfuse: {
      key_env: 'CLIENT_KEY_SELFUSE',
      label: 'selfuse',
      allow_personal: true,
      search_model: 'google/gemini-4-hydrogen',
      routes: [
        {
          models: ['google/gemini-4-argon', 'google/gemini-4-hydrogen', 'deepseek-ai/deepseek-v4.1-flash-1017-maas'],
          upstream: 'google-ai-platform',
          fallback: 'google-ai-studio-1',
        },
        {
          models: ['google/gemini-embedding-001', 'google/gemini-embedding-2'],
          upstream: 'google-ai-studio-1',
        },
        {
          model_prefix: 'chatgpt/',
          strip_prefix: true,
          upstream: 'chatgpt-personal',
        },
      ],
    },
    shared: {
      key_env: 'CLIENT_KEY_SHARED',
      label: 'shared',
      allow_personal: false,
      routes: [
        {
          models: ['google/gemini-4-argon'],
          upstream: 'google-ai-platform',
        },
      ],
    },
  },
};

const TEST_CODEX = {
  models: [
    { slug: 'google/gemini-4-argon', display_name: 'Gemini 4 Argon' },
    { slug: 'google/gemini-4-hydrogen', display_name: 'Gemini 4 Hydrogen' },
  ],
};

const validEnv = {
  CLIENT_KEY_SELFUSE: 'client-selfuse-secret-1234567890abcdef',
  CLIENT_KEY_SHARED: 'client-shared-secret-1234567890abcdef',
};

test('parseStrictJSON rejects duplicate keys including unicode escapes', () => {
  assert.deepEqual(parseStrictJSON('{"a":{"b":1},"c":[true]}'), { a: { b: 1 }, c: [true] });
  assert.throws(() => parseStrictJSON('{"a":1,"a":2}'), /duplicate JSON key "a"/);
  assert.throws(() => parseStrictJSON('{"a":1,"\\u0061":2}'), /duplicate JSON key "a"/);
  assert.throws(() => parseStrictJSON('{"x":{"k":1,"k":2}}'), /duplicate JSON key "k"/);
});

test('gateway loads cleanly with ZERO upstream secrets in env and rejects invalid client secrets', () => {
  // Note validEnv deliberately has NO UPSTREAM_* secrets.
  const cfg = loadConfig(validEnv, { upstreams: TEST_UPSTREAMS, routes: TEST_ROUTES, codexModels: TEST_CODEX });
  assert.equal(cfg.listenHost, '0.0.0.0');
  assert.equal(cfg.port, 4000);
  assert.deepEqual(cfg.bridgeApiKeys, [validEnv.CLIENT_KEY_SELFUSE, validEnv.CLIENT_KEY_SHARED]);
  assert.equal(cfg.clientsById.get('selfuse').searchModel, 'google/gemini-4-hydrogen');

  // BIND_IP from Compose should NOT override internal LISTEN_HOST
  const withBindIp = loadConfig({ ...validEnv, BIND_IP: '127.0.0.1' }, { upstreams: TEST_UPSTREAMS, routes: TEST_ROUTES, codexModels: TEST_CODEX });
  assert.equal(withBindIp.listenHost, '0.0.0.0');

  for (const badKey of ['', 'short-key', 'replace-me-with-24-chars-long', 'has space in secret 123456', 'bad\r\nheader123456789012']) {
    assert.throws(
      () => loadConfig({ ...validEnv, CLIENT_KEY_SHARED: badKey }, { upstreams: TEST_UPSTREAMS, routes: TEST_ROUTES, codexModels: TEST_CODEX }),
      /CLIENT_KEY_SHARED/
    );
  }
  assert.throws(
    () => loadConfig({ ...validEnv, CLIENT_KEY_SHARED: validEnv.CLIENT_KEY_SELFUSE }, { upstreams: TEST_UPSTREAMS, routes: TEST_ROUTES, codexModels: TEST_CODEX }),
    /duplicates another client's key/
  );
});

test('personal subscription hard guard rejects direct or fallback personal upstreams when allow_personal !== true', () => {
  const directPersonal = structuredClone(TEST_ROUTES);
  directPersonal.clients.shared.routes.push({ model_prefix: 'chatgpt/', strip_prefix: true, upstream: 'chatgpt-personal' });
  assert.throws(
    () => loadConfig(validEnv, { upstreams: TEST_UPSTREAMS, routes: directPersonal, codexModels: TEST_CODEX }),
    /cannot access personal upstream "chatgpt-personal" without allow_personal: true/
  );

  // Even a Google personal upstream could not be used as fallback without allow_personal
  const upstreamsPersonalStudio = structuredClone(TEST_UPSTREAMS);
  upstreamsPersonalStudio.upstreams['google-ai-studio-1'].visibility = 'personal';
  const fallbackPersonal = structuredClone(TEST_ROUTES);
  fallbackPersonal.clients.shared.routes = [{ models: ['google/gemini-4-argon'], upstream: 'google-ai-platform', fallback: 'google-ai-studio-1' }];
  assert.throws(
    () => loadConfig(validEnv, { upstreams: upstreamsPersonalStudio, routes: fallbackPersonal, codexModels: TEST_CODEX }),
    /cannot fallback to personal upstream "google-ai-studio-1"/
  );
});

test('routes and upstreams schema validations enforce compatibility and unambiguity', () => {
  // Fallback to ai-platform or siwc-responses is forbidden
  const badFallback = structuredClone(TEST_ROUTES);
  badFallback.clients.selfuse.routes[0].fallback = 'chatgpt-personal';
  assert.throws(() => loadConfig(validEnv, { upstreams: TEST_UPSTREAMS, routes: badFallback, codexModels: TEST_CODEX }), /can only fallback to an ai-studio/);

  const selfFallback = structuredClone(TEST_ROUTES);
  selfFallback.clients.selfuse.routes[1].fallback = 'google-ai-studio-1';
  assert.throws(() => loadConfig(validEnv, { upstreams: TEST_UPSTREAMS, routes: selfFallback, codexModels: TEST_CODEX }), /cannot be the same as upstream/);

  // Duplicate model across routes in same client
  const dupModel = structuredClone(TEST_ROUTES);
  dupModel.clients.selfuse.routes[1].models.push('google/gemini-4-argon');
  assert.throws(() => loadConfig(validEnv, { upstreams: TEST_UPSTREAMS, routes: dupModel, codexModels: TEST_CODEX }), /duplicate model/);

  // Duplicate prefix across routes in same client
  const dupPrefix = structuredClone(TEST_ROUTES);
  dupPrefix.clients.selfuse.routes.push({ model_prefix: 'chatgpt/', upstream: 'chatgpt-personal' });
  assert.throws(() => loadConfig(validEnv, { upstreams: TEST_UPSTREAMS, routes: dupPrefix, codexModels: TEST_CODEX }), /duplicate model_prefix/);

  // billing.pricing only allowed with payg
  const badBilling = structuredClone(TEST_UPSTREAMS);
  badBilling.upstreams['chatgpt-personal'].billing = { mode: 'subscription', pricing: 'openai' };
  assert.throws(() => loadConfig(validEnv, { upstreams: badBilling, routes: TEST_ROUTES, codexModels: TEST_CODEX }), /only valid with billing.mode payg/);

  // Reserved upstream slot name
  const reservedUp = structuredClone(TEST_UPSTREAMS);
  reservedUp.upstreams.none = structuredClone(TEST_UPSTREAMS.upstreams['google-ai-studio-1']);
  assert.throws(() => loadConfig(validEnv, { upstreams: reservedUp, routes: TEST_ROUTES, codexModels: TEST_CODEX }), /invalid upstream slot name/);

  // search_model must be allowed by client's routes
  const badSearch = structuredClone(TEST_ROUTES);
  badSearch.clients.shared.search_model = 'google/gemini-4-hydrogen';
  assert.throws(() => loadConfig(validEnv, { upstreams: TEST_UPSTREAMS, routes: badSearch, codexModels: TEST_CODEX }), /not allowed by client routes/);
});

test('policy resolves exact matches over prefixes, strips prefixes, and rejects unsafe targets', () => {
  const mixedRoutes = structuredClone(TEST_ROUTES);
  mixedRoutes.clients.selfuse.routes = [
    { models: ['chatgpt/pinned-static'], upstream: 'google-ai-studio-1' },
    { model_prefix: 'chatgpt/', strip_prefix: true, upstream: 'chatgpt-personal' },
    { model_prefix: 'openai/', strip_prefix: false, upstream: 'chatgpt-personal' },
  ];
  const up = structuredClone(TEST_UPSTREAMS);
  delete up.upstreams['google-ai-platform'];
  const routesOnly = { version: 1, clients: { selfuse: { key_env: 'CLIENT_KEY_SELFUSE', allow_personal: true, routes: mixedRoutes.clients.selfuse.routes } } };
  const cfg = loadConfig(validEnv, { upstreams: up, routes: routesOnly, codexModels: TEST_CODEX });
  const policy = createPolicy(cfg);

  const exact = policy.resolve('selfuse', 'chatgpt/pinned-static');
  assert.equal(exact.upstreamSlot, 'google-ai-studio-1');
  assert.equal(exact.upstreamModel, 'chatgpt/pinned-static');

  const stripped = policy.resolve('selfuse', 'chatgpt/gpt-5.2-codex');
  assert.equal(stripped.upstreamSlot, 'chatgpt-personal');
  assert.equal(stripped.upstreamModel, 'gpt-5.2-codex');
  assert.equal(stripped.canonicalModel, 'chatgpt/gpt-5.2-codex');

  const kept = policy.resolve('selfuse', 'openai/gpt-5');
  assert.equal(kept.modelPrefix, 'openai/');
  assert.equal(kept.stripPrefix, false);
  assert.equal(kept.upstreamModel, 'openai/gpt-5');

  for (const unsafe of ['', 'chatgpt/', 'chatgpt/../admin', 'chatgpt/gpt?x=1', 'chatgpt/gpt%2f', 'chatgpt/gpt 5']) {
    assert.equal(policy.resolve('selfuse', unsafe), null);
  }
});

test('policy-cli.mjs and loadConfig handle unified config.json cleanly and reject malformed root schemas', async () => {
  const { mkdtempSync, writeFileSync, rmSync } = await import('node:fs');
  const { join } = await import('node:path');
  const { tmpdir } = await import('node:os');
  const dir = mkdtempSync(join(tmpdir(), 'policy-cli-'));
  try {
    const configFile = join(dir, 'config.json');
    const unifiedDoc = {
      version: 1,
      upstreams: TEST_UPSTREAMS.upstreams,
      clients: TEST_ROUTES.clients,
    };
    writeFileSync(configFile, JSON.stringify(unifiedDoc));

    assert.throws(
      () => loadConfig(validEnv, { config: { ...unifiedDoc, extra: true }, codexModels: TEST_CODEX }),
      /unknown field "extra"/
    );
    assert.throws(
      () => loadConfig(validEnv, { config: { version: 1, clients: TEST_ROUTES.clients }, codexModels: TEST_CODEX }),
      /define at least one upstream/
    );
    assert.throws(
      () => loadConfig(validEnv, { config: { version: 1, upstreams: TEST_UPSTREAMS.upstreams }, codexModels: TEST_CODEX }),
      /define at least one client/
    );

    const out = [];
    const err = [];
    const code = runPolicyCLI(['--json'], {
      env: { CONFIG_FILE: configFile },
      stdout: line => out.push(line),
      stderr: line => err.push(line),
    });
    assert.equal(code, 0, err.join('\n'));
    const doc = JSON.parse(out.join('\n'));
    assert.equal(doc.upstreams.length, 3);
    assert.equal(doc.routes.length, 4);

    const tableOut = [];
    const code2 = runPolicyCLI(['--client', 'shared'], {
      env: { CONFIG_FILE: configFile },
      stdout: line => tableOut.push(line),
      stderr: line => err.push(line),
    });
    assert.equal(code2, 0);
    assert.match(tableOut.join('\n'), /google-ai-platform/);
    assert.doesNotMatch(tableOut.join('\n'), /chatgpt-personal/);
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

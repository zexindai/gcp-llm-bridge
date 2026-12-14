import test from 'node:test';
import assert from 'node:assert/strict';
import http from 'node:http';
import { once } from 'node:events';
import { mkdtempSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { gzipSync, gunzipSync } from 'node:zlib';
import { loadConfig } from '../src/config.mjs';
import { sealProviderState, openProviderState, providerCallId, restoreProviderCall } from '../src/provider-state.mjs';
import { createBridgeServer } from '../src/relay.mjs';
import { fromChatResponse, toChatRequest } from '../src/responses.mjs';
import { UsageStore } from '../src/usage.mjs';

const NEON = 'google/gemini-4-neon';
const HYDROGEN = 'google/gemini-4-hydrogen';
const ARGON = 'google/gemini-4-argon';
const DEEPSEEK = 'deepseek-ai/deepseek-v4.1-flash-1017-maas';

const ENV = {
  CLIENT_KEY_SELFUSE: 'client-selfuse-secret-1234567890abcdef',
  CLIENT_KEY_SHARED: 'client-shared-secret-1234567890abcdef',
};

const UPSTREAMS = {
  version: 1,
  upstreams: {
    'google-ai-platform': {
      vendor: 'google',
      protocol: 'ai-platform',
      auth: { type: 'api_key', secret_env: 'UPSTREAM_GOOGLE_AI_PLATFORM_KEY' },
      project_id: 'proj-alpha',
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
      search_model: HYDROGEN,
      routes: [
        {
          models: [ARGON, HYDROGEN, NEON, DEEPSEEK],
          upstream: 'google-ai-platform',
          fallback: 'google-ai-studio-1',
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
          models: [ARGON],
          upstream: 'google-ai-platform',
        },
      ],
    },
  },
};

const CODEX_MODELS = {
  models: [
    { slug: ARGON, display_name: 'Argon' },
    { slug: HYDROGEN, display_name: 'Hydrogen' },
    { slug: NEON, display_name: 'Neon' },
  ],
};

async function startUDSAuth(t, handler) {
  const dir = mkdtempSync(join(tmpdir(), 'gw-google-test-'));
  const socketPath = join(dir, 'app.sock');
  const calls = [];
  const server = http.createServer(async (req, res) => {
    const chunks = [];
    for await (const c of req) chunks.push(c);
    const bytes = Buffer.concat(chunks);
    let jsonBody = null;
    if (bytes.length > 0 && req.headers['content-type']?.includes('json')) {
      try {
        const plain = req.headers['content-encoding'] === 'gzip' ? gunzipSync(bytes) : bytes;
        jsonBody = JSON.parse(plain.toString('utf8'));
      } catch { /* keep raw bytes */ }
    }
    const call = { method: req.method, url: req.url, headers: req.headers, bytes, jsonBody };
    calls.push(call);
    await handler(call, req, res, calls.length);
  });
  server.listen(socketPath);
  await once(server, 'listening');
  t.after(async () => {
    await new Promise(resolve => { server.close(resolve); server.closeAllConnections(); });
    rmSync(dir, { recursive: true, force: true });
  });
  return { socketPath, calls, server };
}

async function startGateway(t, socketPath, { diagnostics = false, usageStore } = {}) {
  const logs = [];
  const config = loadConfig({ ...ENV, AUTH_SOCKET: socketPath }, { upstreams: UPSTREAMS, routes: ROUTES, codexModels: CODEX_MODELS });
  const gw = createBridgeServer(config, {
    log: e => logs.push(e),
    reasoningDiagnosticsEnabled: () => diagnostics,
    usageStore,
  });
  gw.listen(0, '127.0.0.1');
  await once(gw, 'listening');
  t.after(() => new Promise(resolve => { gw.close(resolve); gw.closeAllConnections(); }));
  return { port: gw.address().port, logs, config };
}

test('Google Chat Completions forwards over real UDS with ZERO auth headers, keeps gzip bytes, and falls back on 401/403/429', async t => {
  const authMock = await startUDSAuth(t, (call, _req, res, n) => {
    // Assert gateway never forwards any auth credentials or spoofed vendor headers.
    for (const forbidden of ['authorization', 'x-goog-api-key', 'x-api-key', 'proxy-authorization']) {
      assert.equal(call.headers[forbidden], undefined, `header ${forbidden} leaked to auth.sock`);
    }
    if (n === 1) {
      res.writeHead(401, { 'content-type': 'application/json', 'retry-after': '12' });
      res.end('{"error":{"message":"quota"}}');
      return;
    }
    res.writeHead(200, { 'content-type': 'application/json' });
    res.end(JSON.stringify({
      model: 'gemini-4-neon',
      choices: [{ index: 0, finish_reason: 'stop', message: { role: 'assistant', content: '你好 🐈' } }],
      usage: { prompt_tokens: 10, completion_tokens: 4, total_tokens: 14 },
    }));
  });

  const usageStore = new UsageStore(':memory:');
  t.after(() => usageStore.close());
  const gw = await startGateway(t, authMock.socketPath, { diagnostics: true, usageStore });

  const body = { model: NEON, messages: [{ role: 'user', content: '巴黎 🐈' }], [ENV.CLIENT_KEY_SELFUSE]: true };
  const compressed = gzipSync(JSON.stringify(body));
  const res = await fetch(`http://127.0.0.1:${gw.port}/v1/chat/completions`, {
    method: 'POST',
    headers: {
      authorization: `Bearer ${ENV.CLIENT_KEY_SELFUSE}`,
      'x-goog-api-key': 'spoofed-client-header',
      'content-type': 'application/json',
      'content-encoding': 'gzip',
      'x-request-id': 'spoofed-client-req',
    },
    body: compressed,
  });

  assert.equal(res.status, 200);
  const reply = await res.json();
  assert.equal(reply.choices[0].message.content, '你好 🐈');

  const [primaryCall, fallbackCall] = authMock.calls;
  assert.equal(primaryCall.url, '/v1/egress/google-ai-platform/chat/completions');
  assert.deepEqual(primaryCall.bytes, compressed);
  assert.notEqual(primaryCall.headers['x-request-id'], 'spoofed-client-req');

  assert.equal(fallbackCall.url, '/v1/egress/google-ai-studio-1/openai/chat/completions');
  assert.equal(fallbackCall.headers['content-encoding'], undefined);
  assert.equal(fallbackCall.jsonBody.model, 'gemini-4-neon');

  // Diagnostics redacted client secret and usage attributed exact fallback upstream.
  const diag = JSON.stringify(gw.logs.filter(l => l.event === 'reasoning_diagnostic'));
  assert.ok(!diag.includes(ENV.CLIENT_KEY_SELFUSE));
  const reqLog = gw.logs.find(l => l.route === '/v1/chat/completions');
  assert.equal(reqLog.upstream, 'google-ai-studio-1');
  assert.equal(reqLog.fallback_from, 'google-ai-platform');
  assert.equal(reqLog.fallback_status, 401);

  const detailed = usageStore.queryDetailed({ clientIds: ['selfuse'] });
  assert.equal(detailed.rows.length, 1);
  assert.equal(detailed.rows[0].upstream, 'google-ai-studio-1');
  assert.equal(detailed.rows[0].model, NEON);
  assert.equal(detailed.rows[0].input_tokens, 10);
});

test('Google Responses SSE/JSON translation, search override, thought signature seal, and codex catalog', async t => {
  const authMock = await startUDSAuth(t, (call, _req, res) => {
    if (call.url === '/v1/upstreams/chatgpt-personal/models') {
      res.writeHead(401, { 'content-type': 'application/json' });
      res.end('{"error":{"code":"not_connected","action":"authorize"}}');
      return;
    }
    if (call.url === '/v1/egress/google-ai-platform/chat/completions' && call.jsonBody?.stream) {
      res.writeHead(200, { 'content-type': 'text/event-stream' });
      res.write(`data: ${JSON.stringify({
        choices: [{
          index: 0,
          delta: {
            tool_calls: [{
              index: 0,
              id: 'call_patch_1',
              type: 'function',
              function: { name: 'apply_patch', arguments: JSON.stringify({ input: '*** Begin Patch\n*** End Patch' }) },
              extra_content: { google: { thought_signature: 'sig-opaque-xyz' } },
            }],
          },
          finish_reason: 'tool_calls',
        }],
        usage: { prompt_tokens: 15, completion_tokens: 5, total_tokens: 28, completion_tokens_details: { reasoning_tokens: 8 } },
      })}\n\n`);
      res.end('data: [DONE]\n\n');
      return;
    }
    if (call.url === '/v1/egress/google-ai-platform/chat/completions') {
      res.writeHead(429, { 'content-type': 'application/json', 'retry-after': '5' });
      res.end('{"error":{"message":"rate"}}');
      return;
    }
    if (call.url === '/v1/egress/google-ai-studio-1/models/gemini-4-hydrogen:generateContent') {
      res.writeHead(200, { 'content-type': 'application/json' });
      res.end(JSON.stringify({
        candidates: [{
          finishReason: 'STOP',
          content: { parts: [{ text: 'Search answer' }] },
          groundingMetadata: { webSearchQueries: ['node 24'], groundingChunks: [{ web: { uri: 'https://nodejs.org/', title: 'Node.js' } }] },
        }],
        usageMetadata: { promptTokenCount: 8, cachedContentTokenCount: 2, candidatesTokenCount: 4, thoughtsTokenCount: 6, totalTokenCount: 20 },
      }));
      return;
    }
    res.writeHead(500).end('{}');
  });

  const usageStore = new UsageStore(':memory:');
  t.after(() => usageStore.close());
  const gw = await startGateway(t, authMock.socketPath, { usageStore });

  // 1. /v1/codex/models works even when chatgpt-personal is disconnected
  const codexRes = await fetch(`http://127.0.0.1:${gw.port}/v1/codex/models?client_version=1.2.3`, {
    headers: { authorization: `Bearer ${ENV.CLIENT_KEY_SHARED}` },
  });
  assert.equal(codexRes.status, 200);
  assert.deepEqual((await codexRes.json()).models.map(m => m.slug), [ARGON]);
  const badCodex = await fetch(`http://127.0.0.1:${gw.port}/v1/codex/models?client_version=bad!`, {
    headers: { authorization: `Bearer ${ENV.CLIENT_KEY_SHARED}` },
  });
  assert.equal(badCodex.status, 400);

  // 2. /v1/responses SSE stream with apply_patch + AES-256-GCM thought signature + no reasoning double count
  const sseRes = await fetch(`http://127.0.0.1:${gw.port}/v1/responses`, {
    method: 'POST',
    headers: { authorization: `Bearer ${ENV.CLIENT_KEY_SELFUSE}`, 'content-type': 'application/json' },
    body: JSON.stringify({
      model: HYDROGEN,
      stream: true,
      tools: [{ type: 'custom', name: 'apply_patch' }],
      input: 'edit',
    }),
  });
  assert.equal(sseRes.status, 200);
  const sseText = await sseRes.text();
  assert.match(sseText, /event: response\.custom_tool_call_input\.done/);
  assert.match(sseText, /event: response\.completed/);
  const completedPayload = JSON.parse(sseText.split('event: response.completed\ndata: ')[1].split('\n\n')[0]);
  assert.equal(completedPayload.response.usage.output_tokens, 13);
  const ctc = completedPayload.response.output.find(i => i.type === 'custom_tool_call');
  assert.ok(ctc.encrypted_content.startsWith('gcp1_'));
  assert.deepEqual(
    openProviderState(ctc.encrypted_content, { key: ENV.CLIENT_KEY_SELFUSE, model: HYDROGEN, callId: 'call_patch_1', name: 'apply_patch' }),
    { google: { thought_signature: 'sig-opaque-xyz' } }
  );
  // Also verify replay restores provider state without leaking or failing
  const replayed = toChatRequest({
    model: HYDROGEN,
    input: [{ role: 'user', content: 'edit' }, ctc, { type: 'custom_tool_call_output', call_id: ctc.call_id, output: 'ok' }],
  }, ENV.CLIENT_KEY_SELFUSE);
  assert.deepEqual(replayed.chat.messages[1].tool_calls[0].extra_content, { google: { thought_signature: 'sig-opaque-xyz' } });

  // 3. /v1/alpha/search overrides model -> search_model (HYDROGEN), falls back to AI Studio :generateContent
  const searchRes = await fetch(`http://127.0.0.1:${gw.port}/v1/alpha/search`, {
    method: 'POST',
    headers: { authorization: `Bearer ${ENV.CLIENT_KEY_SELFUSE}`, 'content-type': 'application/json' },
    body: JSON.stringify({ model: DEEPSEEK, input: 'node 24 release' }),
  });
  assert.equal(searchRes.status, 200);
  const searchJson = await searchRes.json();
  assert.equal(searchJson.results[0].url, 'https://nodejs.org/');

  // 4. Unauthorized model returns 403 and records upstream="none", upstream_requests=0
  const denied = await fetch(`http://127.0.0.1:${gw.port}/v1/chat/completions`, {
    method: 'POST',
    headers: { authorization: `Bearer ${ENV.CLIENT_KEY_SHARED}`, 'content-type': 'application/json' },
    body: JSON.stringify({ model: NEON, messages: [{ role: 'user', content: 'hi' }] }),
  });
  assert.equal(denied.status, 403);
  const sharedUsage = usageStore.queryDetailed({ clientIds: ['shared'] });
  assert.equal(sharedUsage.rows[0].upstream, 'none');
  assert.equal(sharedUsage.rows[0].upstream_requests, 0);

  // 5. /healthz checks storage readability
  assert.equal((await fetch(`http://127.0.0.1:${gw.port}/healthz`)).status, 200);
  usageStore.close();
  assert.equal((await fetch(`http://127.0.0.1:${gw.port}/healthz`)).status, 503);
});

test('client disconnect cancels pending UDS request to auth immediately', async t => {
  let abortedOnAuth = false;
  let upstreamStarted;
  const startedPromise = new Promise(resolve => { upstreamStarted = resolve; });

  const authMock = await startUDSAuth(t, (_call, _req, res) => {
    res.on('close', () => {
      if (!res.writableEnded) abortedOnAuth = true;
    });
    upstreamStarted();
    // Hang response until client aborts
  });
  const gw = await startGateway(t, authMock.socketPath);

  const ac = new AbortController();
  const reqPromise = fetch(`http://127.0.0.1:${gw.port}/v1/chat/completions`, {
    method: 'POST',
    headers: { authorization: `Bearer ${ENV.CLIENT_KEY_SHARED}`, 'content-type': 'application/json' },
    body: JSON.stringify({ model: ARGON, messages: [{ role: 'user', content: 'hang' }] }),
    signal: ac.signal,
  }).catch(() => {});

  await startedPromise;
  ac.abort();
  await reqPromise;
  await new Promise(r => setTimeout(r, 40));
  assert.equal(abortedOnAuth, true);
});

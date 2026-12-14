import test from 'node:test';
import assert from 'node:assert/strict';
import http from 'node:http';
import { once } from 'node:events';
import { mkdtempSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { loadConfig } from '../src/config.mjs';
import { createBridgeServer } from '../src/relay.mjs';
import { UsageStore } from '../src/usage.mjs';

const ENV = {
  CLIENT_KEY_LAB: 'client-lab-secret-1234567890abcdef',
  CLIENT_KEY_SHARED: 'client-shared-secret-1234567890abcdef',
};

const UPSTREAMS = {
  version: 1,
  upstreams: {
    'google-ai-platform': {
      vendor: 'google',
      protocol: 'ai-platform',
      auth: { type: 'api_key', secret_env: 'UPSTREAM_GOOGLE_AI_PLATFORM_KEY' },
      project_id: 'proj-embed',
      embedding_location: 'us-central1',
      visibility: 'shared',
    },
    'google-ai-studio-1': {
      vendor: 'google',
      protocol: 'ai-studio',
      auth: { type: 'api_key', secret_env: 'UPSTREAM_GOOGLE_AI_STUDIO_KEY_1' },
      visibility: 'shared',
    },
    'google-ai-studio-2': {
      vendor: 'google',
      protocol: 'ai-studio',
      auth: { type: 'api_key', secret_env: 'UPSTREAM_GOOGLE_AI_STUDIO_KEY_2' },
      visibility: 'shared',
    },
  },
};

const ROUTES = {
  version: 1,
  clients: {
    lab: {
      key_env: 'CLIENT_KEY_LAB',
      routes: [
        {
          models: ['google/gemini-embedding-001', 'google/gemini-embedding-2'],
          upstream: 'google-ai-studio-1',
          fallback: 'google-ai-studio-2',
        },
        {
          models: ['google/text-embedding-005'],
          upstream: 'google-ai-platform',
        },
      ],
    },
    shared: {
      key_env: 'CLIENT_KEY_SHARED',
      routes: [
        {
          models: ['google/gemini-embedding-001', 'google/gemini-embedding-2'],
          upstream: 'google-ai-platform',
          fallback: 'google-ai-studio-1',
        },
      ],
    },
  },
};

async function startFixture(t, handler) {
  const dir = mkdtempSync(join(tmpdir(), 'gw-embed-test-'));
  const socketPath = join(dir, 'app.sock');
  const calls = [];
  const authSrv = http.createServer(async (req, res) => {
    const chunks = [];
    for await (const c of req) chunks.push(c);
    const body = JSON.parse(Buffer.concat(chunks).toString('utf8'));
    const entry = { url: req.url, headers: req.headers, body };
    calls.push(entry);
    await handler(entry, res, calls.length);
  });
  authSrv.listen(socketPath);
  await once(authSrv, 'listening');

  const usageStore = new UsageStore(':memory:');
  const logs = [];
  const cfg = loadConfig({ ...ENV, AUTH_SOCKET: socketPath }, { upstreams: UPSTREAMS, routes: ROUTES, codexModels: { models: [] } });
  const gw = createBridgeServer(cfg, { log: e => logs.push(e), usageStore });
  gw.listen(0, '127.0.0.1');
  await once(gw, 'listening');

  t.after(async () => {
    usageStore.close();
    await new Promise(r => { gw.close(r); gw.closeAllConnections(); });
    await new Promise(r => { authSrv.close(r); authSrv.closeAllConnections(); });
    rmSync(dir, { recursive: true, force: true });
  });

  return {
    port: gw.address().port,
    calls,
    logs,
    usageStore,
    post: (body, key = ENV.CLIENT_KEY_LAB, route = '/v1/embeddings') =>
      fetch(`http://127.0.0.1:${gw.address().port}${route}`, {
        method: 'POST',
        headers: { authorization: `Bearer ${key}`, 'content-type': 'application/json' },
        body: JSON.stringify(body),
      }),
  };
}

test('AI Studio embeddings execute countTokens then embedContent, handle fallback, and encode base64', async t => {
  const f = await startFixture(t, (call, res) => {
    for (const bad of ['authorization', 'x-goog-api-key']) {
      assert.equal(call.headers[bad], undefined);
    }
    if (call.url === '/v1/egress/google-ai-studio-1/models/gemini-embedding-001:countTokens') {
      res.writeHead(200, { 'content-type': 'application/json' });
      res.end(JSON.stringify({ totalTokens: 7 }));
      return;
    }
    if (call.url === '/v1/egress/google-ai-studio-1/models/gemini-embedding-001:embedContent') {
      res.writeHead(429, { 'content-type': 'application/json', 'retry-after': '3' });
      res.end('{"error":{"message":"rate limit"}}');
      return;
    }
    if (call.url === '/v1/egress/google-ai-studio-2/models/gemini-embedding-001:embedContent') {
      res.writeHead(200, { 'content-type': 'application/json' });
      res.end(JSON.stringify({
        embedding: { values: [1.5, -2.25] },
      }));
      return;
    }
    res.writeHead(404).end('{}');
  });

  const res = await f.post({
    model: 'google/gemini-embedding-001',
    input: ['hello world'],
    dimensions: 2,
    encoding_format: 'base64',
  });
  assert.equal(res.status, 200);
  const doc = await res.json();
  assert.equal(doc.usage.prompt_tokens, 7);
  const decoded = Buffer.from(doc.data[0].embedding, 'base64');
  assert.equal(decoded.readFloatLE(0), 1.5);
  assert.equal(decoded.readFloatLE(4), -2.25);

  assert.deepEqual(f.calls.map(c => c.url), [
    '/v1/egress/google-ai-studio-1/models/gemini-embedding-001:countTokens',
    '/v1/egress/google-ai-studio-1/models/gemini-embedding-001:embedContent',
    '/v1/egress/google-ai-studio-2/models/gemini-embedding-001:embedContent',
  ]);
  const detailed = f.usageStore.queryDetailed({ clientIds: ['lab'] });
  assert.equal(detailed.rows[0].upstream, 'google-ai-studio-2');
  assert.equal(detailed.rows[0].input_tokens, 7);
});

test('AI Platform embeddings use :predict, reject unsupported gemini-embedding-2, and fallback 001 to AI Studio', async t => {
  const f = await startFixture(t, (call, res) => {
    if (call.url === '/v1/egress/google-ai-platform/embeddings/models/text-embedding-005:predict') {
      res.writeHead(200, { 'content-type': 'application/json' });
      res.end(JSON.stringify({
        predictions: [{ embeddings: { values: [0.25, 0.5], statistics: { token_count: 5, truncated: false } } }],
      }));
      return;
    }
    if (call.url === '/v1/egress/google-ai-platform/embeddings/models/gemini-embedding-001:predict') {
      res.writeHead(403, { 'content-type': 'application/json' });
      res.end(JSON.stringify({ error: { message: `bad ${ENV.CLIENT_KEY_SHARED}` } }));
      return;
    }
    if (call.url === '/v1/egress/google-ai-studio-1/models/gemini-embedding-001:countTokens') {
      res.writeHead(200, { 'content-type': 'application/json' }).end('{"totalTokens":4}');
      return;
    }
    if (call.url === '/v1/egress/google-ai-studio-1/models/gemini-embedding-001:embedContent') {
      res.writeHead(200, { 'content-type': 'application/json' });
      res.end('{"embedding":{"values":[0.1,0.2]},"usageMetadata":{"promptTokenCount":4}}');
      return;
    }
    res.writeHead(404).end('{}');
  });

  // 1. text-embedding-005 via /v1/embedding alias
  const r1 = await f.post({ model: 'text-embedding-005', input: 'abc', dimensions: 2 }, ENV.CLIENT_KEY_LAB, '/v1/embedding');
  assert.equal(r1.status, 200);
  assert.equal((await r1.json()).data[0].embedding[1], 0.5);

  // 2. shared key assigning gemini-embedding-2 to ai-platform rejects locally with 403
  const r2 = await f.post({ model: 'google/gemini-embedding-2', input: 'abc' }, ENV.CLIENT_KEY_SHARED);
  assert.equal(r2.status, 403);

  // 3. shared key gemini-embedding-001 falls back from ai-platform 403 to ai-studio-1
  const r3 = await f.post({ model: 'google/gemini-embedding-001', input: 'abc', dimensions: 2 }, ENV.CLIENT_KEY_SHARED);
  assert.equal(r3.status, 200);
  const sharedUsage = f.usageStore.queryDetailed({ clientIds: ['shared'] });
  assert.equal(sharedUsage.rows.find(r => r.upstream === 'google-ai-studio-1').input_tokens, 4);
});

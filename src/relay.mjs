import { chatTransport } from './chat-transport.mjs';
import http from 'node:http';
import https from 'node:https';
import { createHash, randomUUID, timingSafeEqual } from 'node:crypto';
import { pipeline } from 'node:stream';
import { reasoningObserver } from './reasoning-diagnostics.mjs';
import { relayResponses } from './responses-relay.mjs';
import { json, redact } from './utils.mjs';
import { ResponsesError } from './responses-error.mjs';
import { readAuthorizedChatBody } from './model-access.mjs';
import { normalizeUsage, usageKeyId, usagePeriod } from './usage.mjs';
import { usageObserver } from './usage-observer.mjs';
import { embeddingModels, relayEmbeddings, supportsModel } from './embeddings.mjs';
import codexModels from '../config/codex/models.json' with { type: 'json' };

const requestHeaders = ['content-type', 'accept', 'content-length', 'content-encoding', 'accept-encoding'];
const responseHeaders = ['content-type', 'content-length', 'content-encoding', 'content-language', 'retry-after', 'cache-control', 'vary'];
const hopHeaders = new Set(['connection', 'keep-alive', 'proxy-authenticate', 'proxy-authorization', 'te', 'trailer', 'transfer-encoding', 'upgrade']);
const catalogPath = '/v1/codex/models';
const routes = new Map([['/healthz', 'GET'], ['/v1/models', 'GET'], ['/v1/usage', 'GET'], [catalogPath, 'GET'], ['/v1/chat/completions', 'POST'], ['/v1/responses', 'POST'], ['/v1/alpha/search', 'POST'], ['/v1/embeddings', 'POST'], ['/v1/embedding', 'POST']]);
const meteredRoutes = new Set(['/v1/chat/completions', '/v1/responses', '/v1/alpha/search', '/v1/embeddings', '/v1/embedding']);
const digest = value => createHash('sha256').update(value).digest();

function catalogQueryAllowed(url) {
  const params = new URL(url, 'http://bridge.invalid').searchParams;
  const versions = params.getAll('client_version');
  return [...params.keys()].every(name => name === 'client_version')
    && versions.length <= 1
    && versions.every(value => value.length <= 64 && /^\d+\.\d+\.\d+(?:[-+][0-9A-Za-z.-]+)?$/.test(value));
}

function selectHeaders(headers, names) {
  const excluded = new Set([...hopHeaders, ...(headers.connection ?? '').toLowerCase().split(',').map(s => s.trim())]);
  return Object.fromEntries(names.filter(name => headers[name] !== undefined && !excluded.has(name)).map(name => [name, headers[name]]));
}

function error(res, status, code, param = null) {
  const messages = {
    invalid_api_key: 'A valid bridge Bearer key is required.',
    not_found: 'Route not found.', method_not_allowed: 'Method not allowed.',
    query_not_allowed: 'Query parameters are not supported.',
    invalid_connection_headers: 'Connection-specific content headers are not supported.',
    model_not_allowed: 'This Bridge key cannot access the requested model.',
    invalid_request: 'model is required.', invalid_json: 'Request body must be valid JSON.',
    body_too_large: 'Request JSON body exceeds the 64 MiB limit.',
    unsupported_encoding: 'Unsupported request encoding.', unsupported_media_type: 'Content-Type must be application/json.',
    request_aborted: 'The request was interrupted.',
    usage_unavailable: 'Usage statistics are unavailable.',
    upstream_error: 'Upstream rejected the request.',
    upstream_network_error: 'Unable to reach upstream.',
    upstream_timeout: 'Upstream connection or idle timeout.',
    upstream_stream_error: 'Upstream response was interrupted.',
    upstream_protocol_error: 'Unsupported upstream response.',
  };
  json(res, status, { error: { message: messages[code], type: status >= 500 ? 'api_connection_error' : 'invalid_request_error', param, code } });
}

// Tests inject only the transport; production configuration always validates the Google URL.
export function createBridgeServer(config, { request = https.request, log = entry => process.stdout.write(`${JSON.stringify(entry)}\n`), reasoningDiagnosticsEnabled = () => false, usageStore } = {}) {
  const bridgeApiKeys = config.bridgeApiKeys ?? [config.bridgeApiKey];
  const clients = config.bridgeClients ?? bridgeApiKeys.map(key => ({ key, allowedModels: null }));
  const expectedAuth = clients.map(({ key, name = 'BRIDGE_API_KEY', label = name, allowedModels: models,
    upstreamId = '1', fallbackUpstreamId }) => {
    const upstream = config.upstreams?.[upstreamId] ?? (upstreamId === '1' ? config : null);
    if (!upstream) throw new Error(`Missing upstream configuration for ${name}`);
    const allowedModels = models ? new Set(models) : null;
    const visibleModels = config.models.filter(id => (!allowedModels || allowedModels.has(id))
      && supportsModel(upstream.apiType, id));
    return { key, name, label, keyId: usageKeyId(key), hash: digest(`Bearer ${key}`), allowedModels,
      upstreamId, relayConfig: Object.freeze({ ...config, ...upstream, fallbackUpstreamId }),
      catalog: { models: codexModels.models.filter(model => visibleModels.includes(model.slug)) },
      modelsList: Buffer.from(JSON.stringify({ object: 'list', data: visibleModels.map(id => ({ id, object: 'model', owned_by: id.split('/')[0] })) })),
    };
  });
  const server = http.createServer({ headersTimeout: 30_000, requestTimeout: 300_000 }, async (req, res) => {
    const start = performance.now();
    const requestId = randomUUID();
    const path = req.url.split('?')[0];
    const route = routes.has(path) ? path : 'unmatched';
    let fault;
    let faultParam;
    let model;
    let searchModel;
    let fallback;
    let client;
    let tokenUsage = null;
    const setUsage = value => { tokenUsage = normalizeUsage(value) ?? tokenUsage; };
    const setModel = name => { if (config.models.includes(name) || Object.hasOwn(embeddingModels, name ?? '')) model = name; };
    let logged = false;
    let diagnosticLog;
    const timings = {};
    const mark = stage => {
      if (timings[stage] !== undefined) return timings[stage];
      const elapsed_ms = Math.round((performance.now() - start) * 1000) / 1000;
      timings[stage] = elapsed_ms;
      diagnosticLog?.('stage_timing', { stage, elapsed_ms });
      return elapsed_ms;
    };
    req.once('end', () => mark('request_body'));
    res.setHeader('x-request-id', requestId);
    const record = () => {
      if (logged) return;
      logged = true;
      log({ request_id: requestId, route, ...(model ? { model } : {}), status: res.headersSent ? res.statusCode : 499,
        ...(client ? { key_name: client.name, key_label: client.label } : {}),
        ...(timings.upstream_request !== undefined ? { upstream_id: fallback?.upstream_id ?? client.upstreamId } : {}),
        ...(fallback ? { fallback_from: client.upstreamId, fallback_status: fallback.status, fallback_action: fallback.action } : {}),
        ...(searchModel ? { search_model: searchModel } : {}),
        duration_ms: Math.round(performance.now() - start),
        timings_ms: { ...timings }, ...(fault ? { fault } : {}), ...(faultParam ? { fault_param: faultParam } : {}),
        ...(!res.writableFinished ? { interrupted: true } : {}) });
      if (client && meteredRoutes.has(path) && usageStore) {
        try {
          usageStore.record({ keyId: client.keyId, route: path, model: searchModel ?? model ?? 'unknown',
            success: res.statusCode >= 200 && res.statusCode < 300 && res.writableFinished && !fault,
            interrupted: !res.writableFinished, upstream: timings.upstream_request !== undefined, usage: tokenUsage });
        } catch { log({ event: 'usage_write_failed', request_id: requestId, key_name: client.name }); }
      }
    };
    res.once('finish', record);
    res.once('close', () => queueMicrotask(record));
    const reject = (status, code) => { req.resume(); error(res, status, code); };
    if (!routes.has(path)) return reject(404, 'not_found');
    if (req.method !== routes.get(path)) {
      res.setHeader('allow', routes.get(path));
      return reject(405, 'method_not_allowed');
    }
    if (req.url !== path && !(path === catalogPath && catalogQueryAllowed(req.url))
        && !(path === '/v1/usage' && usagePeriod(req.url))) return reject(400, 'query_not_allowed');
    if (path === '/healthz') { req.resume(); return json(res, 200, { status: 'ok' }); }
    const providedAuth = digest(req.headers.authorization ?? '');
    // Compare every digest, including after a match, so key position does not affect the scan.
    for (const candidate of expectedAuth) {
      if (timingSafeEqual(candidate.hash, providedAuth)) client = candidate;
    }
    if (!client) {
      res.setHeader('www-authenticate', 'Bearer realm="gcp-llm-bridge"');
      return reject(401, 'invalid_api_key');
    }
    const { key: bridgeApiKey, allowedModels, relayConfig } = client;
    if (path === '/v1/usage') {
      req.resume();
      if (!usageStore) return error(res, 503, 'usage_unavailable');
      try { return json(res, 200, { key_name: client.name, label: client.label, ...usageStore.summary(client.keyId, usagePeriod(req.url)) }); }
      catch { return error(res, 503, 'usage_unavailable'); }
    }
    if (path === '/v1/models') {
      req.resume();
      return json(res, 200, client.modelsList);
    }
    if (path === catalogPath) {
      req.resume();
      return json(res, 200, client.catalog);
    }
    const nominated = (req.headers.connection ?? '').toLowerCase().split(',').map(s => s.trim());
    if (nominated.some(name => requestHeaders.includes(name))) return reject(400, 'invalid_connection_headers');
    const headers = selectHeaders(req.headers, requestHeaders);
    headers['content-type'] ??= 'application/json';
    headers['x-goog-api-key'] = relayConfig.googleApiKey;
    const diagnostic = reasoningDiagnosticsEnabled();
    diagnosticLog = diagnostic ? (event, details) => {
      // Defense in depth for field names/model IDs in diagnostic metadata.
      const serialized = redact(JSON.stringify({ event, request_id: requestId, ...details }), ...bridgeApiKeys, ...(config.googleApiKeys ?? [config.googleApiKey]));
      log(JSON.parse(serialized));
    } : undefined;
    if (diagnostic) diagnosticLog('incoming_request', {
      method: req.method, path: route, header_names: Object.keys(req.headers).slice(0, 64),
      authorization: 'Bearer [redacted]',
    });

    const onFallback = (status, action) => { fallback = { upstream_id: relayConfig.fallbackUpstreamId, status, action }; };
    if (path === '/v1/embedding' || path === '/v1/embeddings') {
      void relayEmbeddings(req, res, relayConfig, { request, allowedModels, setModel, setUsage,
        onFallback,
        setFault: code => { fault ??= code; }, mark });
      return;
    }
    // AI Studio as primary is restricted to Gemini embeddings.
    if (relayConfig.apiType === 'ai-studio') {
      req.resume();
      fault = 'model_not_allowed';
      return error(res, 403, fault, 'model');
    }
    if (path === '/v1/responses' || path === '/v1/alpha/search') {
      void relayResponses(req, res, relayConfig, { request, bridgeApiKey, allowedModels, onFallback, setFault: (code, param) => {
        fault ??= code;
        if (typeof param === 'string' && param.length <= 160 && /^(input|tools|instructions|model|tool_choice|temperature|top_p|top_logprobs|user)(\[\d+\]|\.(content|text|call_id|name|namespace|arguments|input|output|type|role|tools|image_url|detail|encrypted_content))*$/.test(param)) faultParam = param;
      }, diagnosticLog: diagnostic ? diagnosticLog : undefined, mark,
        setModel, setUsage,
        setSearchModel: name => { searchModel = name; },
        search: path === '/v1/alpha/search' });
      return;
    }

    let upstream;
    let observer;
    let stopped = false;
    const stop = () => {
      req.unpipe(upstream);
      if (observer) { req.unpipe(observer); observer.unpipe(upstream); observer.destroy(); }
      transport.stop();
    };
    const fail = (status, code, param = null) => {
      if (stopped) return;
      stopped = true;
      fault = code;
      faultParam = param;
      stop();
      req.resume();
      if (res.headersSent) res.destroy();
      else error(res, status, code, param);
    };
    const cancel = () => {
      if (stopped || res.writableFinished) return;
      stopped = true;
      fault ??= 'client_disconnected';
      stop();
    };
    req.once('aborted', cancel);
    req.once('error', cancel);
    res.once('close', cancel);
    const transport = chatTransport(relayConfig, { request, mark, onFallback,
      onError: err => err instanceof ResponsesError ? fail(err.status, err.code, err.param) : fail(502, 'upstream_network_error') });
    try {
      const { bytes, chat } = allowedModels || relayConfig.fallbackUpstreamId
        ? await readAuthorizedChatBody(req, allowedModels, setModel) : {};
      if (stopped) return;
      const write = target => {
        upstream = target;
        if (diagnostic) {
          observer = reasoningObserver(details => diagnosticLog('reasoning_diagnostic', details), req.headers['content-encoding'], { includeRequestShape: true });
          observer.once('error', () => fail(502, 'upstream_network_error'));
          observer.pipe(upstream);
        }
        const destination = observer ?? upstream;
        if (bytes !== undefined) destination.end(bytes);
        else req.pipe(destination);
      };
      transport.send({ headers, write, chat }, (response, retry) => {
        if (stopped) { response.destroy(); return; }
        const status = response.statusCode;
        if (diagnostic) {
          const contentType = response.headers['content-type'] ?? '';
          diagnosticLog('upstream_headers', { status, elapsed_ms: mark('upstream_headers'),
            response_kind: contentType.includes('text/event-stream') ? 'sse' : contentType.includes('application/json') ? 'json' : 'other' });
        }
        response.once('data', () => {
          const elapsed_ms = mark('upstream_first_chunk');
          if (diagnostic) diagnosticLog('upstream_first_chunk', { elapsed_ms });
        });
        const connectionNames = (response.headers.connection ?? '').toLowerCase().split(',').map(s => s.trim());
        if (status < 200 || status > 599 || connectionNames.includes('content-encoding')) {
          response.resume();
          return fail(502, 'upstream_protocol_error');
        }
        if (retry && status >= 400) {
          if (response.headers['retry-after'] && !connectionNames.includes('retry-after')) res.setHeader('retry-after', response.headers['retry-after']);
          return fail(status, 'upstream_error');
        }
        res.writeHead(status, selectHeaders(response.headers, responseHeaders));
        res.flushHeaders();
        response.once('aborted', () => fail(502, 'upstream_stream_error'));
        const meter = usageStore ? usageObserver(response.headers, { onUsage: setUsage, onModel: setModel,
          onFault: () => { fault ??= 'upstream_stream_error'; } }) : undefined;
        pipeline(...(meter ? [response, meter, res] : [response, res]), err => {
          if (err) fail(502, 'upstream_stream_error');
        });
      });
    } catch (err) {
      if (err instanceof ResponsesError) fail(err.status, err.code, err.param);
      else fail(502, 'upstream_network_error');
    }
  });
  // Idle limit, not a total generation deadline. Incoming upload has a separate 5-minute limit.
  server.setTimeout(Math.min(config.idleTimeoutMs + 30_000, 2_147_483_647));
  return server;
}

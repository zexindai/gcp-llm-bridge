import http from 'node:http';
import { createHash, randomUUID, timingSafeEqual } from 'node:crypto';
import { pipeline } from 'node:stream';
import { createAuthTransport, createGoogleChatTransport } from './auth-transport.mjs';
import { embeddingModels, relayEmbeddings } from './embeddings.mjs';
import { readAuthorizedChatBody } from './model-access.mjs';
import { createPolicy } from './policy.mjs';
import { reasoningObserver } from './reasoning-diagnostics.mjs';
import { ResponsesError } from './responses-error.mjs';
import { relayResponses } from './responses-relay.mjs';
import { normalizeUsage, usagePeriod } from './usage.mjs';
import { usageObserver } from './usage-observer.mjs';
import { json, redact } from './utils.mjs';

const requestHeaders = ['content-type', 'accept', 'content-length', 'content-encoding', 'accept-encoding'];
const responseHeaders = ['content-type', 'content-length', 'content-encoding', 'content-language', 'retry-after', 'cache-control', 'vary', 'x-upstream-request-id'];
const hopHeaders = new Set(['connection', 'keep-alive', 'proxy-authenticate', 'proxy-authorization', 'te', 'trailer', 'transfer-encoding', 'upgrade']);
const catalogPath = '/v1/codex/models';
const routes = new Map([
  ['/healthz', 'GET'],
  ['/v1/models', 'GET'],
  ['/v1/usage', 'GET'],
  [catalogPath, 'GET'],
  ['/v1/chat/completions', 'POST'],
  ['/v1/responses', 'POST'],
  ['/v1/alpha/search', 'POST'],
  ['/v1/embeddings', 'POST'],
  ['/v1/embedding', 'POST'],
]);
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
    not_found: 'Route not found.',
    method_not_allowed: 'Method not allowed.',
    query_not_allowed: 'Query parameters are not supported.',
    invalid_connection_headers: 'Connection-specific content headers are not supported.',
    model_not_allowed: 'This Bridge key cannot access the requested model.',
    unsupported_protocol: 'This endpoint does not support the assigned upstream protocol.',
    invalid_request: 'model is required.',
    invalid_json: 'Request body must be valid JSON.',
    body_too_large: 'Request JSON body exceeds the 64 MiB limit.',
    unsupported_encoding: 'Unsupported request encoding.',
    unsupported_media_type: 'Content-Type must be application/json.',
    request_aborted: 'The request was interrupted.',
    usage_unavailable: 'Usage statistics are unavailable.',
    upstream_error: 'Upstream rejected the request.',
    upstream_network_error: 'Unable to reach upstream.',
    upstream_timeout: 'Upstream connection or idle timeout.',
    upstream_stream_error: 'Upstream response was interrupted.',
    upstream_protocol_error: 'Unsupported upstream response.',
  };
  json(res, status, {
    error: {
      message: messages[code] ?? 'Request failed.',
      type: status >= 500 ? 'api_connection_error' : 'invalid_request_error',
      param,
      code,
    },
  });
}

/**
 * Create the zero-upstream-secret Node.js gateway HTTP server.
 */
export function createBridgeServer(config, {
  request = http.request,
  log = entry => process.stdout.write(`${JSON.stringify(entry)}\n`),
  reasoningDiagnosticsEnabled = () => false,
  usageStore,
} = {}) {
  const policy = createPolicy(config);
  const authTransport = createAuthTransport(config, { request });
  const expectedAuth = config.clients.map(client => ({
    ...client,
    hash: digest(`Bearer ${client.key}`),
  }));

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
    let actualUpstream = null;
    let upstreamRequestId = null;
    let tokenUsage = null;
    const setUsage = value => { tokenUsage = normalizeUsage(value) ?? tokenUsage; };
    const setModel = name => {
      if (typeof name === 'string' && client && policy.resolve(client.clientId, name)) {
        model = name;
      }
    };
    const setUpstream = slot => {
      if (typeof slot === 'string' && config.upstreams.has(slot)) actualUpstream = slot;
    };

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
      const upstreamCalled = timings.upstream_request !== undefined;
      log({
        request_id: requestId,
        route,
        ...(model ? { model } : {}),
        status: res.headersSent ? res.statusCode : 499,
        ...(client ? { client_id: client.clientId, key_label: client.label } : {}),
        ...(upstreamCalled && actualUpstream ? { upstream: actualUpstream } : {}),
        ...(upstreamRequestId ? { upstream_request_id: upstreamRequestId } : {}),
        ...(fallback ? { fallback_from: fallback.from, fallback_to: fallback.to, fallback_status: fallback.status, fallback_action: fallback.action } : {}),
        ...(searchModel ? { search_model: searchModel } : {}),
        duration_ms: Math.round(performance.now() - start),
        timings_ms: { ...timings },
        ...(fault ? { fault } : {}),
        ...(faultParam ? { fault_param: faultParam } : {}),
        ...(!res.writableFinished ? { interrupted: true } : {}),
      });
      if (client && meteredRoutes.has(path) && usageStore) {
        try {
          usageStore.record({
            clientId: client.clientId,
            upstream: upstreamCalled ? (actualUpstream ?? 'none') : 'none',
            route: path,
            model: searchModel ?? model ?? 'unknown',
            success: res.statusCode >= 200 && res.statusCode < 300 && res.writableFinished && !fault,
            interrupted: !res.writableFinished,
            upstreamCalled,
            usage: tokenUsage,
          });
        } catch {
          log({ event: 'usage_write_failed', request_id: requestId, client_id: client.clientId });
        }
      }
    };
    res.once('finish', record);
    res.once('close', () => queueMicrotask(record));

    const reject = (status, code, param = null) => { req.resume(); error(res, status, code, param); };
    if (!routes.has(path)) return reject(404, 'not_found');
    if (req.method !== routes.get(path)) {
      res.setHeader('allow', routes.get(path));
      return reject(405, 'method_not_allowed');
    }
    if (req.url !== path && !(path === catalogPath && catalogQueryAllowed(req.url))
        && !(path === '/v1/usage' && usagePeriod(req.url))) {
      return reject(400, 'query_not_allowed');
    }

    if (path === '/healthz') {
      req.resume();
      if (usageStore) {
        try { usageStore.checkReadable(); }
        catch { return json(res, 503, { status: 'error', code: 'usage_unavailable' }); }
      }
      return json(res, 200, { status: 'ok' });
    }

    const providedAuth = digest(req.headers.authorization ?? '');
    // Compare every digest, including after a match, so key position does not affect the scan.
    for (const candidate of expectedAuth) {
      if (timingSafeEqual(candidate.hash, providedAuth)) client = candidate;
    }
    if (!client) {
      res.setHeader('www-authenticate', 'Bearer realm="llm-bridge"');
      return reject(401, 'invalid_api_key');
    }

    if (path === '/v1/usage') {
      req.resume();
      if (!usageStore) return error(res, 503, 'usage_unavailable');
      try {
        return json(res, 200, {
          client_id: client.clientId,
          label: client.label,
          ...usageStore.summary(client.clientId, usagePeriod(req.url)),
        });
      } catch {
        return error(res, 503, 'usage_unavailable');
      }
    }

    if (path === '/v1/models') {
      req.resume();
      const data = await policy.listClientModels(client.clientId, authTransport, { log, requestId });
      return json(res, 200, { object: 'list', data });
    }

    if (path === catalogPath) {
      req.resume();
      const catalog = await policy.codexCatalogForClient(client.clientId, authTransport, { log, requestId });
      return json(res, 200, catalog);
    }

    const nominated = (req.headers.connection ?? '').toLowerCase().split(',').map(s => s.trim());
    if (nominated.some(name => requestHeaders.includes(name))) return reject(400, 'invalid_connection_headers');

    const diagnostic = reasoningDiagnosticsEnabled();
    diagnosticLog = diagnostic ? (event, details) => {
      const serialized = redact(JSON.stringify({ event, request_id: requestId, ...details }), ...(config.bridgeApiKeys ?? []));
      log(JSON.parse(serialized));
    } : undefined;
    if (diagnostic) {
      diagnosticLog('incoming_request', {
        method: req.method,
        path: route,
        header_names: Object.keys(req.headers).slice(0, 64),
        authorization: 'Bearer [redacted]',
      });
    }

    const onFallback = (fromSlot) => (status, action, toSlot) => {
      actualUpstream = toSlot;
      fallback = { from: fromSlot, to: toSlot, status, action };
    };

    if (path === '/v1/embedding' || path === '/v1/embeddings') {
      void relayEmbeddings(req, res, config, {
        client,
        policy,
        authTransport,
        requestId,
        setModel,
        setUpstream,
        setUsage,
        onFallback: (status, action, toSlot) => {
          const fromSlot = fallback?.to ?? actualUpstream;
          onFallback(fromSlot)(status, action, toSlot);
        },
        setFault: code => { fault ??= code; },
        mark,
      });
      return;
    }

    if (path === '/v1/responses' || path === '/v1/alpha/search') {
      void relayResponses(req, res, config, {
        client,
        policy,
        authTransport,
        requestId,
        setUpstream,
        setUpstreamRequestId: id => { upstreamRequestId = id; },
        onFallback: (status, action, toSlot) => {
          const fromSlot = fallback?.to ?? actualUpstream;
          onFallback(fromSlot)(status, action, toSlot);
        },
        setFault: (code, param) => {
          fault ??= code;
          if (typeof param === 'string' && param.length <= 160 && /^(input|tools|instructions|model|tool_choice|temperature|top_p|top_logprobs|user)(\[\d+\]|\.(content|text|call_id|name|namespace|arguments|input|output|type|role|tools|image_url|detail|encrypted_content))*$/.test(param)) {
            faultParam = param;
          }
        },
        diagnosticLog,
        mark,
        setModel,
        setUsage,
        setSearchModel: name => { searchModel = name; },
        search: path === '/v1/alpha/search',
      });
      return;
    }

    // POST /v1/chat/completions
    let upstream;
    let observer;
    let transport;
    let stopped = false;
    const stop = () => {
      req.unpipe(upstream);
      if (observer) { req.unpipe(observer); observer.unpipe(upstream); observer.destroy(); }
      transport?.stop();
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

    try {
      const { bytes, chat } = await readAuthorizedChatBody(req, null, () => {});
      if (stopped) return;

      const routeMatch = policy.resolve(client.clientId, chat?.model);
      if (!routeMatch) {
        return fail(typeof chat?.model === 'string' && chat.model.length ? 403 : 400,
          typeof chat?.model === 'string' && chat.model.length ? 'model_not_allowed' : 'invalid_request',
          'model');
      }
      setModel(routeMatch.canonicalModel);
      if (Object.hasOwn(embeddingModels, routeMatch.canonicalModel)) {
        return fail(403, 'model_not_allowed', 'model');
      }
      if (routeMatch.upstream.protocol === 'siwc-responses') {
        return fail(400, 'unsupported_protocol', 'model');
      }

      const headers = selectHeaders(req.headers, requestHeaders);
      headers['content-type'] ??= 'application/json';
      actualUpstream = routeMatch.upstreamSlot;

      transport = createGoogleChatTransport(authTransport, {
        routeMatch,
        requestId,
        mark,
        onFallback: onFallback(routeMatch.upstreamSlot),
        onError: err => err instanceof ResponsesError ? fail(err.status, err.code, err.param) : fail(502, 'upstream_network_error'),
      });

      const write = target => {
        upstream = target;
        if (diagnostic) {
          observer = reasoningObserver(details => diagnosticLog('reasoning_diagnostic', details), req.headers['content-encoding'], { includeRequestShape: true });
          observer.once('error', () => fail(502, 'upstream_network_error'));
          observer.pipe(upstream);
        }
        const destination = observer ?? upstream;
        destination.end(bytes);
      };

      transport.send({ headers, rawBytes: bytes, chat, write }, (response, retry) => {
        if (stopped) { response.destroy(); return; }
        const status = response.statusCode;
        if (diagnostic) {
          const contentType = response.headers['content-type'] ?? '';
          diagnosticLog('upstream_headers', {
            status,
            elapsed_ms: mark('upstream_headers'),
            response_kind: contentType.includes('text/event-stream') ? 'sse' : contentType.includes('application/json') ? 'json' : 'other',
          });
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
          if (response.headers['retry-after'] && !connectionNames.includes('retry-after')) {
            res.setHeader('retry-after', response.headers['retry-after']);
          }
          response.resume();
          return fail(status, 'upstream_error');
        }
        res.writeHead(status, selectHeaders(response.headers, responseHeaders));
        res.flushHeaders();
        response.once('aborted', () => fail(502, 'upstream_stream_error'));
        const meter = usageStore
          ? usageObserver(response.headers, {
              onUsage: setUsage,
              // Keep canonical routed model name when upstream returns unprefixed model ID.
              onModel: () => {},
              onFault: () => { fault ??= 'upstream_stream_error'; },
            })
          : undefined;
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

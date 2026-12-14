import { StringDecoder } from 'node:string_decoder';
import { createGoogleChatTransport } from './auth-transport.mjs';
import { BODY_LIMIT, readBody, parseJSON } from './body.mjs';
import { embeddingModels } from './embeddings.mjs';
import { reasoningFields, requestShape } from './reasoning-diagnostics.mjs';
import { ResponsesError, ResponsesStream, fromChatResponse, toChatRequest } from './responses.mjs';
import { toSearchRequest, fromSearchResponse, studioSearchCompletion } from './search.mjs';
import { json, object, redact } from './utils.mjs';

const EVENT_LIMIT = 8 * 1024 * 1024;
const SAFE_REQUEST_ID_RE = /^[A-Za-z0-9._:-]{1,128}$/;

const SIWC_ERROR_MESSAGES = {
  busy: 'Upstream subscription concurrency limit reached; retry later.',
  invalid_request: 'Invalid request payload for Responses upstream.',
  invalid_arguments: 'Unsupported request parameter for Responses upstream.',
  forbidden_header: 'Forbidden request header rejected by upstream auth.',
  payload_too_large: 'Request body exceeds the upstream size limit.',
  model_not_available: 'Requested model is not available on this subscription account.',
  not_connected: 'Subscription upstream is not connected; authorize via admin.',
  plan_not_authorized: 'Subscription plan is not authorized for direct API access.',
  subscription_sharing_usage_limit_exceeded: 'Subscription usage limit reached.',
  subscription_sharing_usage_unavailable: 'Subscription usage service temporarily unavailable.',
  subscription_sharing_user_unavailable: 'Subscription user validation temporarily unavailable.',
  subscription_sharing_user_not_eligible: 'Subscription account is not eligible for sharing access.',
  subscription_sharing_invalid_user: 'Subscription user rejected by upstream.',
  upstream_unavailable: 'Upstream subscription service is temporarily unavailable.',
  upstream_unauthorized: 'Upstream authentication rejected.',
  upstream_forbidden: 'Upstream access forbidden.',
  upstream_rate_limited: 'Upstream rate limit exceeded.',
  refresh_uncertain: 'OAuth refresh state is uncertain; reauthorization required.',
};

// Parse SSE by lines, not TCP chunks: UTF-8, CRLF, comments and multiline data
// may all span arbitrary chunk boundaries. Limits also cover unterminated frames.
export async function* chatEvents(source, onFirstChunk) {
  const decoder = new StringDecoder('utf8');
  let fragments = [];
  let lineBytes = 0;
  let lines = [];
  let eventSize = 0;
  let total = 0;
  let skipLF = false;
  let firstChunk = true;
  const append = value => {
    if (!value) return;
    lineBytes += Buffer.byteLength(value);
    if (lineBytes + eventSize > EVENT_LIMIT) throw new ResponsesError('Upstream SSE event is too large.', null, 'upstream_protocol_error', 502);
    fragments.push(value);
  };
  const line = (value, bytes = 0) => {
    if (!value) {
      const data = lines.length ? lines.join('\n') : undefined;
      lines = []; eventSize = 0;
      return data;
    }
    eventSize += bytes;
    if (eventSize > EVENT_LIMIT) throw new ResponsesError('Upstream SSE event is too large.', null, 'upstream_protocol_error', 502);
    if (value === 'data' || value.startsWith('data:')) lines.push(value === 'data' ? '' : value.slice(5).replace(/^ /, ''));
  };
  const extract = function* (text) {
    let start = 0;
    for (let index = 0; index < text.length; index++) {
      const char = text[index];
      if (skipLF) {
        skipLF = false;
        if (char === '\n') { start = index + 1; continue; }
      }
      if (char !== '\r' && char !== '\n') continue;
      append(text.slice(start, index));
      const data = line(fragments.join(''), lineBytes);
      fragments = [];
      lineBytes = 0;
      skipLF = char === '\r';
      start = index + 1;
      if (data !== undefined) yield data;
    }
    append(text.slice(start));
  };
  for await (const chunk of source) {
    if (firstChunk) { firstChunk = false; onFirstChunk?.(); }
    total += chunk.length;
    if (total > BODY_LIMIT) throw new ResponsesError('Upstream stream is too large.', null, 'upstream_protocol_error', 502);
    yield* extract(decoder.write(chunk));
  }
  yield* extract(decoder.end());
  if (fragments.length) line(fragments.join(''), lineBytes);
  const data = line('');
  if (data !== undefined) yield data;
}

// Parse SSE frames while preserving raw SSE event text for zero-translation passthrough.
async function* sseRawFrames(source, onFirstChunk) {
  const decoder = new StringDecoder('utf8');
  let fragments = [];
  let lineBytes = 0;
  let rawLines = [];
  let dataLines = [];
  let eventName = 'message';
  let eventSize = 0;
  let total = 0;
  let skipLF = false;
  let firstChunk = true;

  const append = value => {
    if (!value) return;
    lineBytes += Buffer.byteLength(value);
    if (lineBytes + eventSize > EVENT_LIMIT) throw new ResponsesError('Upstream SSE event is too large.', null, 'upstream_protocol_error', 502);
    fragments.push(value);
  };
  const pushLine = (value, bytes = 0) => {
    if (!value) {
      if (!rawLines.length) return undefined;
      const frame = {
        rawText: `${rawLines.join('\n')}\n\n`,
        eventName,
        data: dataLines.length ? dataLines.join('\n') : null,
      };
      rawLines = [];
      dataLines = [];
      eventName = 'message';
      eventSize = 0;
      return frame;
    }
    eventSize += bytes;
    if (eventSize > EVENT_LIMIT) throw new ResponsesError('Upstream SSE event is too large.', null, 'upstream_protocol_error', 502);
    rawLines.push(value);
    if (value.startsWith(':')) return undefined;
    if (value === 'event' || value.startsWith('event:')) {
      eventName = value === 'event' ? '' : value.slice(6).replace(/^ /, '');
    } else if (value === 'data' || value.startsWith('data:')) {
      dataLines.push(value === 'data' ? '' : value.slice(5).replace(/^ /, ''));
    }
    return undefined;
  };
  const extract = function* (text) {
    let start = 0;
    for (let index = 0; index < text.length; index++) {
      const char = text[index];
      if (skipLF) {
        skipLF = false;
        if (char === '\n') { start = index + 1; continue; }
      }
      if (char !== '\r' && char !== '\n') continue;
      append(text.slice(start, index));
      const frame = pushLine(fragments.join(''), lineBytes);
      fragments = [];
      lineBytes = 0;
      skipLF = char === '\r';
      start = index + 1;
      if (frame !== undefined) yield frame;
    }
    append(text.slice(start));
  };

  for await (const chunk of source) {
    if (firstChunk) { firstChunk = false; onFirstChunk?.(); }
    total += chunk.length;
    if (total > BODY_LIMIT) throw new ResponsesError('Upstream stream is too large.', null, 'upstream_protocol_error', 502);
    yield* extract(decoder.write(chunk));
  }
  yield* extract(decoder.end());
  if (fragments.length) pushLine(fragments.join(''), lineBytes);
  const frame = pushLine('');
  if (frame !== undefined) yield frame;
}

function waitDrain(res) {
  return new Promise((resolve, reject) => {
    const cleanup = () => { res.off('drain', drain); res.off('close', close); };
    const drain = () => { cleanup(); resolve(); };
    const close = () => { cleanup(); reject(new Error('Client disconnected')); };
    res.once('drain', drain); res.once('close', close);
  });
}

async function writeChunk(res, text) {
  if (res.destroyed) throw new Error('Client disconnected');
  if (!res.write(text)) await waitDrain(res);
}

async function writeEvents(res, stream) {
  for (const event of stream.drain()) {
    await writeChunk(res, `event: ${event.type}\ndata: ${JSON.stringify(event)}\n\n`);
  }
}

function headerUpstreamRequestId(headers) {
  const val = headers['x-upstream-request-id'];
  return typeof val === 'string' && SAFE_REQUEST_ID_RE.test(val) ? val : null;
}

function checkUpstreamHeaders(response) {
  const connectionNames = (response.headers.connection ?? '').toLowerCase().split(',').map(name => name.trim());
  if (response.statusCode < 200 || response.statusCode > 599 || (response.statusCode >= 300 && response.statusCode < 400)
      || connectionNames.some(name => ['content-type', 'content-encoding'].includes(name))
      || (response.headers['content-encoding'] && response.headers['content-encoding'] !== 'identity')) {
    throw new ResponsesError('Unsupported upstream response.', null, 'upstream_protocol_error', 502);
  }
  return connectionNames;
}

function buildSanitizedSIWCError(bytes, status, bridgeApiKeys) {
  let code = status >= 500 ? 'upstream_error' : 'invalid_request';
  let action = status >= 500 ? 'retry_later' : 'fix_request';
  let message;
  let upstreamRequestId;
  try {
    const rawText = redact(bytes.toString('utf8'), ...bridgeApiKeys);
    const parsed = JSON.parse(rawText);
    const errObj = parsed?.error ?? parsed;
    if (typeof errObj?.code === 'string' && /^[a-z0-9_.-]{1,80}$/.test(errObj.code)) code = errObj.code;
    if (typeof errObj?.action === 'string' && /^[a-z0-9_.-]{1,80}$/.test(errObj.action)) action = errObj.action;
    if (typeof errObj?.message === 'string' && errObj.message) message = errObj.message.slice(0, 2048);
    if (typeof errObj?.upstream_request_id === 'string' && SAFE_REQUEST_ID_RE.test(errObj.upstream_request_id)) {
      upstreamRequestId = errObj.upstream_request_id;
    }
  } catch { /* Fall back to generic message when error body is not JSON. */ }

  return {
    message: message ?? SIWC_ERROR_MESSAGES[code] ?? 'Upstream rejected the Responses request.',
    type: status >= 500 ? 'api_connection_error' : 'invalid_request_error',
    param: null,
    code,
    action,
    ...(upstreamRequestId ? { upstream_request_id: upstreamRequestId } : {}),
  };
}

export async function relayResponses(req, res, config, {
  client,
  policy,
  authTransport,
  requestId,
  onFallback,
  setFault,
  setUpstream,
  setUpstreamRequestId,
  diagnosticLog,
  mark = () => {},
  setModel = () => {},
  setSearchModel = () => {},
  setUsage = () => {},
  search = false,
}) {
  let rejectPending;
  let stream;
  let activeTransport = null;
  let stopped = false;

  const stop = () => {
    activeTransport?.stop();
    rejectPending?.(new Error('Request stopped'));
  };
  const cancel = () => {
    if (stopped || res.writableFinished) return;
    stopped = true;
    setFault('client_disconnected');
    stop();
  };
  req.once('aborted', cancel);
  req.once('error', cancel);
  res.once('close', cancel);
  res.once('error', cancel);

  const fail = async err => {
    if (stopped) return;
    stopped = true;
    const known = err instanceof ResponsesError;
    const status = known ? err.status : 502;
    const code = known ? err.code : stream ? 'upstream_stream_error' : 'upstream_network_error';
    const message = known ? err.message : stream ? 'Upstream response was interrupted.' : 'Unable to reach upstream.';
    setFault(code, known ? err.param : null);
    stop();
    if (res.headersSent) {
      if (stream && !res.destroyed) {
        stream.fail(code, message);
        try { await writeEvents(res, stream); res.end(); } catch { res.destroy(); }
      } else {
        res.destroy();
      }
    } else {
      req.resume();
      json(res, status, { error: { message, type: status >= 500 ? 'api_connection_error' : 'invalid_request_error', param: known ? err.param : null, code } });
    }
  };

  try {
    const encoding = req.headers['content-encoding'];
    if (encoding && encoding !== 'identity') {
      throw new ResponsesError('The Responses endpoint requires an uncompressed JSON request.', null, 'unsupported_encoding', 415);
    }
    const type = req.headers['content-type']?.split(';')[0].trim().toLowerCase();
    if (type && type !== 'application/json') {
      throw new ResponsesError('Content-Type must be application/json.', null, 'unsupported_media_type', 415);
    }

    const originalBody = parseJSON(await readBody(req));
    const body = search ? toSearchRequest(originalBody) : originalBody;
    if (stopped) return;
    if (!object(body)) throw new ResponsesError('Expected a JSON object.', null);
    if (typeof body.model !== 'string' || !body.model.length) throw new ResponsesError('model is required.', 'model');

    let routeMatch = policy.resolve(client.clientId, body.model);
    if (!routeMatch) {
      throw new ResponsesError('This Bridge key cannot access the requested model.', 'model', 'model_not_allowed', 403);
    }
    setModel(routeMatch.canonicalModel);

    if (search) {
      if (client.searchModel) {
        body.model = client.searchModel;
        const overrideMatch = policy.resolve(client.clientId, body.model);
        if (!overrideMatch) {
          setSearchModel(body.model);
          throw new ResponsesError('This Bridge key cannot access the requested model.', 'model', 'model_not_allowed', 403);
        }
        setSearchModel(overrideMatch.canonicalModel);
        routeMatch = overrideMatch;
      }
      if (routeMatch.upstream.protocol !== 'ai-platform' && routeMatch.upstream.protocol !== 'ai-studio') {
        throw new ResponsesError('Search is only supported for Google upstreams.', 'model', 'unsupported_protocol', 400);
      }
    } else if (Object.hasOwn(embeddingModels, routeMatch.canonicalModel)) {
      throw new ResponsesError('Use /v1/embeddings for embedding models.', 'model', 'model_not_allowed', 403);
    }

    // Branch A: OpenAI SIWC Responses native passthrough via auth's app.sock.
    if (routeMatch.upstream.protocol === 'siwc-responses') {
      if (body.stream !== undefined && typeof body.stream !== 'boolean') {
        throw new ResponsesError('stream must be a boolean.', 'stream');
      }
      const clientStream = body.stream === true;
      const outboundBody = { ...body, model: routeMatch.upstreamModel };
      const payloadBytes = Buffer.from(JSON.stringify(outboundBody));

      setUpstream?.(routeMatch.upstreamSlot);
      const response = await new Promise((resolve, reject) => {
        rejectPending = reject;
        activeTransport = authTransport.openEgress(routeMatch.upstreamSlot, '/v1/responses', {
          headers: {
            'content-type': 'application/json',
            'content-length': String(payloadBytes.length),
            'accept-encoding': 'identity',
            accept: clientStream ? 'text/event-stream' : 'application/json',
            ...(requestId ? { 'x-request-id': requestId } : {}),
          },
          write: target => target.end(payloadBytes),
          mark,
          onError: err => {
            if (rejectPending) rejectPending(err);
            else void fail(err);
          },
          onResponse: value => {
            value.once('error', () => {
              if (!stopped) void fail(new ResponsesError('Upstream response was interrupted.', null, 'upstream_stream_error', 502));
            });
            resolve(value);
          },
        });
      });
      rejectPending = undefined;
      if (stopped) { response.destroy(); return; }

      const connectionNames = checkUpstreamHeaders(response);
      const upstreamReqId = headerUpstreamRequestId(response.headers);
      if (upstreamReqId) {
        setUpstreamRequestId?.(upstreamReqId);
        res.setHeader('x-upstream-request-id', upstreamReqId);
      }

      if (diagnosticLog) {
        diagnosticLog('upstream_headers', {
          status: response.statusCode,
          elapsed_ms: mark('upstream_headers'),
          response_kind: response.headers['content-type']?.includes('text/event-stream') ? 'sse' : 'json',
        });
      }

      if (response.statusCode >= 400) {
        const errBytes = await readBody(response, { upstream: true, onFirstChunk: () => mark('upstream_first_chunk') });
        if (stopped) return;
        const sanitizedError = buildSanitizedSIWCError(errBytes, response.statusCode, config.bridgeApiKeys ?? []);
        setFault(sanitizedError.code);
        if (response.headers['retry-after'] && !connectionNames.includes('retry-after')) {
          res.setHeader('retry-after', response.headers['retry-after']);
        }
        stopped = true;
        activeTransport?.stop();
        json(res, response.statusCode, { error: sanitizedError });
        return;
      }

      if (clientStream) {
        if (!response.headers['content-type']?.toLowerCase().includes('text/event-stream')) {
          throw new ResponsesError('Expected an upstream SSE response.', null, 'upstream_protocol_error', 502);
        }
        res.writeHead(200, {
          'content-type': 'text/event-stream; charset=utf-8',
          'cache-control': 'no-store',
          'x-accel-buffering': 'no',
          ...(upstreamReqId ? { 'x-upstream-request-id': upstreamReqId } : {}),
        });
        res.flushHeaders();

        let textSeen = false;
        let completed = false;
        let terminalErrorSeen = false;
        for await (const frame of sseRawFrames(response, () => mark('upstream_first_chunk'))) {
          if (stopped) return;
          if (frame.data && frame.data !== '[DONE]') {
            try {
              const parsed = JSON.parse(frame.data);
              const kind = parsed?.type ?? frame.eventName;
              if (kind === 'response.output_text.delta' && !textSeen) {
                textSeen = true;
                mark('first_text');
              } else if (kind === 'response.completed') {
                setUsage(parsed?.response?.usage ?? parsed?.usage);
                if (parsed?.response?.status === 'completed') completed = true;
              } else if (kind === 'response.failed' || kind === 'error') {
                terminalErrorSeen = true;
                setFault(parsed?.error?.code ?? parsed?.response?.error?.code ?? 'upstream_stream_error');
              } else if (kind === 'response.incomplete') {
                terminalErrorSeen = true;
                setFault('response_incomplete');
              }
            } catch { /* Pass through non-JSON/comment SSE frames untouched. */ }
          }
          await writeChunk(res, frame.rawText);
        }
        if (stopped) return;
        if (!completed && !terminalErrorSeen) {
          setFault('upstream_stream_error');
          await writeChunk(res, `event: error\ndata: ${JSON.stringify({ type: 'error', error: { code: 'upstream_stream_error', message: 'Upstream SSE stream ended before completion.' } })}\n\n`);
        }
        res.end();
      } else {
        const rawOut = await readBody(response, { upstream: true, onFirstChunk: () => mark('upstream_first_chunk') });
        const parsed = parseJSON(rawOut, true);
        if (!object(parsed)) throw new ResponsesError('Upstream returned an invalid response object.', null, 'upstream_protocol_error', 502);
        setUsage(parsed.usage);
        if (parsed.status === 'failed' || parsed.status === 'incomplete') {
          setFault(parsed.error?.code ?? (parsed.status === 'incomplete' ? 'response_incomplete' : 'response_failed'));
        }
        if (Array.isArray(parsed.output) && parsed.output.some(item => item?.content?.some?.(p => p?.type === 'output_text' && p.text))) {
          mark('first_text');
        }
        if (stopped) return;
        json(res, 200, rawOut);
      }

      stopped = true;
      stop();
      return;
    }

    // Branch B: Google AI Platform / AI Studio stateless Responses translation.
    const { chat, customTools, toolNames } = toChatRequest(body, client.key);
    if (diagnosticLog) {
      const fields = reasoningFields(chat);
      diagnosticLog('reasoning_diagnostic', { inspection: 'ok', fields, request_shape: requestShape(chat), present: Object.keys(fields).length > 0 });
    }

    const transport = createGoogleChatTransport(authTransport, {
      routeMatch,
      requestId,
      mark,
      onFallback: (status, action, fallbackSlot) => {
        setUpstream?.(fallbackSlot);
        onFallback?.(status, action, fallbackSlot);
      },
      onError: err => {
        if (rejectPending) rejectPending(err);
        else void fail(err);
      },
    });
    activeTransport = transport;
    setUpstream?.(routeMatch.upstreamSlot);

    const bytes = Buffer.from(JSON.stringify(chat));
    const headers = {
      'content-type': 'application/json',
      'content-length': String(bytes.length),
      'accept-encoding': 'identity',
      accept: chat.stream ? 'text/event-stream' : 'application/json',
      ...(requestId ? { 'x-request-id': requestId } : {}),
    };

    const { response, retry } = await new Promise((resolve, reject) => {
      rejectPending = reject;
      transport.send({ headers, rawBytes: bytes, chat, search, write: target => target.end(bytes) }, (value, didFallback) => {
        value.once('error', () => {
          if (!stopped) void fail(new ResponsesError('Upstream response was interrupted.', null, 'upstream_stream_error', 502));
        });
        resolve({ response: value, retry: didFallback });
      });
    });
    rejectPending = undefined;
    if (stopped) { response.destroy(); return; }

    const connectionNames = checkUpstreamHeaders(response);
    if (diagnosticLog) {
      diagnosticLog('upstream_headers', {
        status: response.statusCode,
        elapsed_ms: mark('upstream_headers'),
        response_kind: response.headers['content-type']?.includes('text/event-stream') ? 'sse' : 'json',
      });
    }

    if (response.statusCode >= 400) {
      const errBytes = await readBody(response, { upstream: true, onFirstChunk: () => mark('upstream_first_chunk') });
      let error;
      try {
        const parsed = JSON.parse(redact(errBytes.toString('utf8'), ...(config.bridgeApiKeys ?? [])));
        setUsage(parsed?.usage);
        error = (Array.isArray(parsed) && parsed.length === 1 ? parsed[0] : parsed).error;
      } catch { /* Do not forward HTML or arbitrary upstream bodies. */ }
      if (!error || typeof error.message !== 'string') {
        error = { message: 'Upstream rejected the request.', type: 'api_error', param: null, code: 'upstream_error' };
      }
      if (stopped) return;
      if (response.headers['retry-after'] && !connectionNames.includes('retry-after')) {
        res.setHeader('retry-after', response.headers['retry-after']);
      }
      stopped = true;
      json(res, response.statusCode, { error });
      return;
    }

    if (chat.stream) {
      if (!response.headers['content-type']?.toLowerCase().includes('text/event-stream')) {
        throw new ResponsesError('Expected an upstream SSE response.', null, 'upstream_protocol_error', 502);
      }
      stream = new ResponsesStream(body, customTools, toolNames, client.key);
      res.writeHead(200, { 'content-type': 'text/event-stream; charset=utf-8', 'cache-control': 'no-store', 'x-accel-buffering': 'no' });
      res.flushHeaders();
      await writeEvents(res, stream);
      let textSeen = false;
      for await (const data of chatEvents(response, () => mark('upstream_first_chunk'))) {
        if (stopped) return;
        if (data === '[DONE]') break;
        if (!data) continue;
        const parsed = parseJSON(data, true);
        setUsage(parsed?.usage);
        stream.push(parsed);
        if (stream.message && !textSeen) { textSeen = true; mark('first_text'); }
        await writeEvents(res, stream);
      }
      if (stopped) return;
      stream.finish();
      await writeEvents(res, stream);
      res.end();
    } else {
      const payload = parseJSON(await readBody(response, { upstream: true, onFirstChunk: () => mark('upstream_first_chunk') }), true);
      const useStudioSearch = search && (routeMatch.upstream.protocol === 'ai-studio' || retry);
      const parsed = useStudioSearch ? studioSearchCompletion(payload) : payload;
      setUsage(parsed?.usage);
      const result = fromChatResponse(parsed, body, customTools, toolNames, client.key);
      if (stopped) return;
      if (result.output.some(item => item.content?.some(part => part.type === 'output_text' && part.text))) mark('first_text');
      json(res, 200, search ? fromSearchResponse(result) : result);
    }

    stopped = true;
    stop();
  } catch (err) {
    await fail(err);
  }
}

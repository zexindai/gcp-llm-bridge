import { parseJSON, readBody } from './body.mjs';
import { assertModelAllowed } from './model-access.mjs';
import { ResponsesError } from './responses-error.mjs';
import { json, object, redact } from './utils.mjs';

export const embeddingModels = Object.freeze({
  'google/gemini-embedding-001': 3072,
  'google/gemini-embedding-2': 3072,
  'google/text-multilingual-embedding-002': 768,
  'google/text-embedding-005': 768,
});

const geminiTokenLimits = new Map([
  ['google/gemini-embedding-001', 2048],
  ['google/gemini-embedding-2', 8192],
]);

export function supportsModel(apiType, model) {
  return apiType === 'ai-studio' ? geminiTokenLimits.has(model) : model !== 'google/gemini-embedding-2';
}

export function toEmbeddingRequest(body, allowedModels = null, setModel = () => {}) {
  if (!object(body)) throw new ResponsesError('Request body must be an object.');
  if (typeof body.model !== 'string' || !body.model) throw new ResponsesError('model is required.', 'model');
  const model = body.model.includes('/') ? body.model : `google/${body.model}`;
  setModel(model);
  assertModelAllowed(model, allowedModels);
  if (!Object.hasOwn(embeddingModels, model)) throw new ResponsesError('Unsupported embedding model.', 'model');
  for (const field of Object.keys(body)) {
    if (!['model', 'input', 'dimensions', 'encoding_format', 'user'].includes(field)) {
      throw new ResponsesError('Unsupported embedding request field.', field);
    }
  }
  const inputs = typeof body.input === 'string' ? [body.input] : body.input;
  if (!Array.isArray(inputs) || inputs.length < 1 || inputs.length > 32
      || inputs.some(value => typeof value !== 'string' || !value.trim())) {
    throw new ResponsesError('input must be a nonempty string or an array of 1–32 nonempty strings; token arrays are not supported.', 'input');
  }
  if (body.dimensions !== undefined && (!Number.isInteger(body.dimensions) || body.dimensions < 1 || body.dimensions > embeddingModels[model])) {
    throw new ResponsesError(`dimensions must be an integer from 1 to ${embeddingModels[model]}.`, 'dimensions');
  }
  const encoding = body.encoding_format ?? 'float';
  if (!['float', 'base64'].includes(encoding)) throw new ResponsesError('encoding_format must be float or base64.', 'encoding_format');
  if (body.user !== undefined && typeof body.user !== 'string') throw new ResponsesError('user must be a string.', 'user');
  return { model, inputs, dimensions: body.dimensions, encoding };
}

export async function relayEmbeddings(req, res, config, { request, allowedModels, setModel, setUsage, setFault, mark, onFallback }) {
  let upstream;
  let incoming;
  let connectTimer;
  let rejectPending;
  let transportError;
  let stopped = false;
  const cleanup = () => { clearTimeout(connectTimer); upstream?.destroy(); incoming?.destroy(); };
  const cancel = () => {
    if (stopped || res.writableFinished) return;
    stopped = true;
    setFault('client_disconnected');
    rejectPending?.(new Error('Client disconnected'));
    cleanup();
  };
  req.once('aborted', cancel);
  req.once('error', cancel);
  res.once('close', cancel);
  res.once('error', cancel);
  let inputTokens = 0;
  try {
    const type = req.headers['content-type']?.split(';')[0].trim().toLowerCase();
    if (type && type !== 'application/json') throw new ResponsesError('Content-Type must be application/json.', null, 'unsupported_media_type', 415);
    if (req.headers['content-encoding'] && req.headers['content-encoding'] !== 'identity') {
      throw new ResponsesError('The embedding endpoint requires an uncompressed JSON request.', null, 'unsupported_encoding', 415);
    }
    const { model, inputs, dimensions, encoding } = toEmbeddingRequest(parseJSON(await readBody(req)), allowedModels, setModel);
    if (stopped) return;
    const studio = config.apiType === 'ai-studio';
    if (!supportsModel(config.apiType, model)) {
      throw new ResponsesError('Embedding model unavailable on the assigned upstream.', 'model', 'model_not_allowed', 403);
    }
    let endpoint;
    if (studio) {
      endpoint = `https://generativelanguage.googleapis.com/v1beta/models/${model.slice(7)}`;
    } else {
      const location = config.embeddingLocation ?? 'us-central1';
      endpoint = `https://${location}-aiplatform.googleapis.com/v1/projects/${config.projectId}/locations/${location}/publishers/google/models/${model.slice(7)}`;
    }
    let apiKey = config.googleApiKey;
    let fallback = config.upstreams?.[config.fallbackUpstreamId];
    const post = async (action, payload) => {
      if (stopped) throw new Error('Client disconnected');
      const url = new URL(`${endpoint}:${action}`);
      const bytes = Buffer.from(JSON.stringify(payload));
      const response = await new Promise((resolve, reject) => {
        rejectPending = reject;
        const fail = err => { transportError = err; reject(err); cleanup(); };
        mark('upstream_request');
        upstream = request(url, { method: 'POST', headers: {
          'content-type': 'application/json', 'content-length': bytes.length, 'accept-encoding': 'identity',
          accept: 'application/json', 'x-goog-api-key': apiKey,
        } }, value => {
          incoming = value;
          value.once('error', () => {});
          clearTimeout(connectTimer);
          mark('upstream_headers');
          resolve(value);
        });
        connectTimer = setTimeout(() => fail(new ResponsesError('Upstream connection timed out.', null, 'upstream_timeout', 504)), config.connectTimeoutMs);
        connectTimer.unref();
        upstream.once('socket', socket => {
          const connected = () => { clearTimeout(connectTimer); mark('upstream_connected'); };
          if (!socket.connecting) connected();
          else socket.once(socket.encrypted ? 'secureConnect' : 'connect', connected);
        });
        upstream.once('finish', () => mark('upstream_sent'));
        upstream.setTimeout(config.idleTimeoutMs, () => fail(new ResponsesError('Upstream idle timeout.', null, 'upstream_timeout', 504)));
        upstream.once('error', reject);
        upstream.once('upgrade', (_value, socket) => { socket.destroy(); fail(new ResponsesError('Unsupported upstream response.', null, 'upstream_protocol_error', 502)); });
        upstream.end(bytes);
      });
      if (stopped) { response.destroy(); throw new Error('Client disconnected'); }
      const status = response.statusCode;
      const connection = (response.headers.connection ?? '').toLowerCase().split(',').map(value => value.trim());
      if (status < 200 || status >= 300 && status < 400 || status > 599
          || connection.some(value => ['content-type', 'content-encoding'].includes(value))
          || response.headers['content-encoding'] && response.headers['content-encoding'] !== 'identity') {
        throw new ResponsesError('Unsupported upstream response.', null, 'upstream_protocol_error', 502);
      }
      const responseBytes = await readBody(response, { upstream: true, onFirstChunk: () => mark('upstream_first_chunk') });
      rejectPending = undefined;
      // Only replay the rejected operation. Keep completed items and the
      // current item's successful count, and switch at most once per batch.
      if (!stopped && studio && fallback && [401, 403, 429].includes(status)) {
        apiKey = fallback.googleApiKey;
        fallback = undefined;
        onFallback(status, action);
        return post(action, payload);
      }
      if (status >= 400) {
        let message = 'Upstream rejected the embedding request.';
        try {
          const error = parseJSON(responseBytes, true)?.error;
          if (typeof error?.message === 'string') message = redact(error.message, ...(config.googleApiKeys ?? [config.googleApiKey]), ...(config.bridgeApiKeys ?? [config.bridgeApiKey])).slice(0, 2048);
        } catch { /* Do not forward arbitrary upstream error bodies. */ }
        if (response.headers['retry-after'] && !connection.includes('retry-after')) res.setHeader('retry-after', response.headers['retry-after']);
        throw new ResponsesError(message, null, 'upstream_error', status);
      }
      return parseJSON(responseBytes, true);
    };
    const data = [];
    const output = dimensions === undefined ? {} : { outputDimensionality: dimensions };
    for (const text of inputs) {
      let tokens;
      let values;
      if (studio) {
        const content = { parts: [{ text }] };
        // Check the limit before embedding. 001 also needs this count because
        // embedContent omits usageMetadata. Never charge the preflight alone.
        const count = (await post('countTokens', { contents: [content] }))?.totalTokens;
        if (!Number.isSafeInteger(count) || count < 0) {
          throw new ResponsesError('Invalid upstream token count.', null, 'upstream_protocol_error', 502);
        }
        if (count > geminiTokenLimits.get(model)) {
          throw new ResponsesError('Input exceeds the embedding model token limit.', 'input');
        }
        const parsed = await post('embedContent', { content, ...output });
        tokens = parsed?.usageMetadata?.promptTokenCount ?? (parsed?.embedding ? count : undefined);
        values = parsed?.embedding?.values;
      } else {
        const parsed = await post('predict', { instances: [{ content: text }], parameters: { autoTruncate: false, ...output } });
        const prediction = parsed?.predictions?.[0]?.embeddings;
        tokens = prediction?.statistics?.token_count;
        if (Array.isArray(parsed?.predictions) && parsed.predictions.length === 1 && prediction?.statistics?.truncated !== true) {
          values = prediction?.values;
        }
      }
      if (!Number.isSafeInteger(tokens) || tokens < 0) {
        throw new ResponsesError('Upstream omitted embedding token usage.', null, 'upstream_protocol_error', 502);
      }
      inputTokens += tokens;
      setUsage({ prompt_tokens: inputTokens, completion_tokens: 0, total_tokens: inputTokens });
      if (!Array.isArray(values) || values.length !== (dimensions ?? embeddingModels[model])
          || values.some(value => typeof value !== 'number' || !Number.isFinite(value) || !Number.isFinite(Math.fround(value)))) {
        throw new ResponsesError('Upstream returned an invalid embedding.', null, 'upstream_protocol_error', 502);
      }
      let embedding = values;
      if (encoding === 'base64') {
        const buffer = Buffer.alloc(values.length * 4);
        values.forEach((value, index) => buffer.writeFloatLE(value, index * 4));
        embedding = buffer.toString('base64');
      }
      data.push({ object: 'embedding', index: data.length, embedding });
    }
    if (stopped) return;
    stopped = true;
    json(res, 200, { object: 'list', model, data, usage: { prompt_tokens: inputTokens, total_tokens: inputTokens } });
  } catch (err) {
    if (stopped) return;
    stopped = true;
    err = transportError ?? err;
    const known = err instanceof ResponsesError;
    const status = known ? err.status : 502;
    const code = known ? err.code : 'upstream_network_error';
    setFault(code);
    req.resume();
    if (res.headersSent) res.destroy();
    else json(res, status, { error: { message: known ? err.message : 'Unable to reach upstream.',
      type: status >= 500 ? 'api_connection_error' : 'invalid_request_error', code, param: known ? err.param : null } });
  } finally {
    rejectPending = undefined;
    cleanup();
  }
}

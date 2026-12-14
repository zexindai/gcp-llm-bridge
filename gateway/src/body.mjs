import { ResponsesError } from './responses-error.mjs';

export const BODY_LIMIT = 64 * 1024 * 1024;

export function readBody(source, { upstream = false, onFirstChunk } = {}) {
  const tooLarge = () => new ResponsesError(`${upstream ? 'Upstream' : 'Request'} JSON body exceeds the 64 MiB limit.`, null,
    upstream ? 'upstream_protocol_error' : 'body_too_large', upstream ? 502 : 413);
  if (Number(source.headers?.['content-length']) > BODY_LIMIT) {
    source.resume();
    return Promise.reject(tooLarge());
  }
  return new Promise((resolve, reject) => {
    let chunks = [];
    let size = 0;
    let firstChunk = true;
    const cleanup = () => {
      source.off('data', data); source.off('end', end); source.off('error', error); source.off('aborted', aborted);
      chunks = [];
    };
    const error = err => { cleanup(); reject(err); };
    const aborted = () => error(new ResponsesError(upstream ? 'Upstream response was interrupted.' : 'The request was interrupted.', null,
      upstream ? 'upstream_stream_error' : 'request_aborted', upstream ? 502 : 400));
    const data = chunk => {
      if (firstChunk) { firstChunk = false; onFirstChunk?.(); }
      size += chunk.length;
      if (size > BODY_LIMIT) {
        error(tooLarge());
        source.resume();
      } else chunks.push(chunk);
    };
    const end = () => { const body = Buffer.concat(chunks); cleanup(); resolve(body); };
    source.on('data', data); source.once('end', end); source.once('error', error); source.once('aborted', aborted);
  });
}

export function parseJSON(value, upstream = false) {
  try { return JSON.parse(typeof value === 'string' ? value : value.toString('utf8')); }
  catch { throw new ResponsesError(upstream ? 'Upstream returned invalid JSON.' : 'Request body must be valid JSON.', null,
    upstream ? 'upstream_protocol_error' : 'invalid_json', upstream ? 502 : 400); }
}

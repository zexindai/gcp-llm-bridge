import { promisify } from 'node:util';
import { gunzip, inflate, brotliDecompress } from 'node:zlib';
import { BODY_LIMIT, readBody, parseJSON } from './body.mjs';
import { ResponsesError } from './responses-error.mjs';

const decoders = new Map([
  ['gzip', promisify(gunzip)], ['deflate', promisify(inflate)], ['br', promisify(brotliDecompress)],
]);

export function assertModelAllowed(model, allowedModels) {
  if (!allowedModels) return;
  if (typeof model !== 'string' || !model.length) throw new ResponsesError('model is required.', 'model');
  if (!allowedModels.has(model)) throw new ResponsesError('This Bridge key cannot access the requested model.', 'model', 'model_not_allowed', 403);
}

// Restricted Chat requests must be checked before any bytes reach Google.
// Inspect a bounded decoded copy, then forward the original bytes and headers.
export async function readAuthorizedChatBody(req, allowedModels, onModel = () => {}) {
  const type = req.headers['content-type']?.split(';')[0].trim().toLowerCase();
  if (type && type !== 'application/json') throw new ResponsesError('Content-Type must be application/json.', null, 'unsupported_media_type', 415);
  const encoding = (req.headers['content-encoding'] ?? 'identity').trim().toLowerCase();
  const decode = decoders.get(encoding);
  if (encoding !== 'identity' && !decode) throw new ResponsesError('Unsupported request encoding.', null, 'unsupported_encoding', 415);
  const bytes = await readBody(req);
  let decoded = bytes;
  if (decode) {
    try { decoded = await decode(bytes, { maxOutputLength: BODY_LIMIT }); }
    catch (err) {
      if (err.code === 'ERR_BUFFER_TOO_LARGE') throw new ResponsesError('Request JSON body exceeds the 64 MiB limit.', null, 'body_too_large', 413);
      throw new ResponsesError('Invalid compressed JSON request.', null, 'invalid_json');
    }
  }
  const chat = parseJSON(decoded);
  onModel(chat?.model);
  assertModelAllowed(chat?.model, allowedModels);
  return { bytes, chat };
}

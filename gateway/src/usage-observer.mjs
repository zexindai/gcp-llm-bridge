import { Transform } from 'node:stream';
import { StringDecoder } from 'node:string_decoder';
import { createGunzip, createInflate, createBrotliDecompress } from 'node:zlib';

const LIMIT = 4 * 1024 * 1024;
const DECODE_LIMIT = 64 * 1024 * 1024;

// Inspect a bounded copy without changing any bytes sent to the client.
export function usageObserver(headers, { onUsage, onModel, onFault = () => {} }) {
  const sse = headers['content-type']?.toLowerCase().includes('text/event-stream');
  const utf8 = new StringDecoder('utf8');
  let buffer = '';
  let data = [];
  let eventBytes = 0;
  let decodedBytes = 0;
  let disabled = false;
  let flush;
  let pendingWrite;
  let decoderDone = false;
  const releaseWrite = () => { const callback = pendingWrite; pendingWrite = undefined; callback?.(); };
  const encoding = (headers['content-encoding'] ?? 'identity').toLowerCase();
  const decoder = encoding === 'gzip' ? createGunzip() : encoding === 'deflate' ? createInflate()
    : encoding === 'br' ? createBrotliDecompress() : null;
  if (!decoder && encoding !== 'identity') disabled = true;
  const parse = text => {
    if (!text || text === '[DONE]') return;
    try {
      const value = JSON.parse(text);
      if (value?.usage) onUsage(value.usage);
      if (typeof value?.model === 'string') onModel(value.model);
      if (value?.error) onFault();
    } catch { /* Usage inspection must not interfere with the raw relay. */ }
  };
  const line = value => {
    if (value.endsWith('\r')) value = value.slice(0, -1);
    if (!value) { parse(data.join('\n')); data = []; eventBytes = 0; }
    else if (value === 'data' || value.startsWith('data:')) {
      eventBytes += Buffer.byteLength(value);
      if (eventBytes > LIMIT) { disabled = true; data = []; buffer = ''; return; }
      data.push(value === 'data' ? '' : value.slice(5).replace(/^ /, ''));
    }
  };
  const inspect = bytes => {
    if (disabled) return;
    decodedBytes += bytes.length;
    if (decodedBytes > DECODE_LIMIT) {
      disabled = true; buffer = ''; data = []; decoder?.destroy(); return;
    }
    buffer += utf8.write(bytes);
    if (sse) {
      let end;
      while (!disabled && (end = buffer.indexOf('\n')) !== -1) {
        const value = buffer.slice(0, end); buffer = buffer.slice(end + 1); line(value);
      }
    }
    if (Buffer.byteLength(buffer) > LIMIT) { disabled = true; buffer = ''; data = []; }
  };
  const finish = () => {
    if (!disabled) {
      buffer += utf8.end();
      if (sse) { if (buffer) line(buffer); line(''); }
      else parse(buffer);
    }
    const callback = flush; flush = undefined; callback?.();
  };
  decoder?.on('data', inspect);
  decoder?.once('end', () => { decoderDone = true; finish(); });
  const decodingFailed = () => { disabled = true; decoderDone = true; releaseWrite(); finish(); };
  decoder?.once('error', decodingFailed);
  decoder?.once('close', () => { if (!decoderDone) decodingFailed(); });
  return new Transform({
    transform(chunk, _encoding, callback) {
      this.push(chunk);
      if (decoder && !decoder.destroyed && !disabled) { pendingWrite = callback; decoder.write(chunk, releaseWrite); }
      else { if (!decoder) inspect(chunk); callback(); }
    },
    flush(callback) {
      if (decoder && !decoder.destroyed && !decoderDone && !disabled) { flush = callback; decoder.end(); }
      else { finish(); callback(); }
    },
    destroy(error, callback) { decoder?.destroy(); callback(error); },
  });
}

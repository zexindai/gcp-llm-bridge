import { ResponsesError } from './responses-error.mjs';
import { studioSearchRequest } from './search.mjs';

const studioModels = new Set(['google/gemini-4-hydrogen', 'google/gemini-4-neon', 'google/gemini-4-carbon']);

// Keep the public model ID for authorization, tool signatures, logs and usage.
// Only the Google Developer API request uses the unprefixed model ID.
function studioRequest(chat, key, search) {
  if (!studioModels.has(chat?.model)) return null;
  const model = chat.model.slice('google/'.length);
  if (search) return studioSearchRequest(chat, model, key);
  // The OpenAI-compatible Studio endpoint rejects Vertex's embedded search
  // option. Never silently remove a requested tool or switch to another model.
  if (chat.web_search_options != null) return null;
  return {
    url: new URL('https://generativelanguage.googleapis.com/v1beta/openai/chat/completions'),
    headers: { authorization: `Bearer ${key}` },
    body: { ...chat, model },
  };
}

// One transport per Bridge request. A rejected primary is discarded before
// sending any headers or SSE events downstream. No retries after output starts.
export function chatTransport(config, { request, mark, onFallback, onError }) {
  let active;
  let incoming;
  let timer;
  let stopped = false;
  const stop = () => {
    stopped = true;
    clearTimeout(timer);
    active?.destroy();
    incoming?.destroy();
  };

  function send({ headers, write, chat, search = false }, onResponse) {
    const backup = config.upstreams?.[config.fallbackUpstreamId];
    function attempt(url, outgoingHeaders, upload, retry) {
      if (stopped) return;
      mark('upstream_request');
      const req = request(url, { method: 'POST', headers: outgoingHeaders }, res => {
        if (stopped || req !== active) { res.destroy(); return; }
        clearTimeout(timer);
        const status = res.statusCode;
        if (!retry && backup && [401, 403, 429].includes(status)) {
          try {
            const next = studioRequest(chat, backup.googleApiKey, search);
            if (next) {
              const bytes = Buffer.from(JSON.stringify(next.body));
              active = undefined;
              res.destroy();
              req.destroy();
              onFallback(status, search ? 'generateContent' : 'chat/completions');
              attempt(next.url, {
                ...next.headers, 'content-type': 'application/json', 'content-length': bytes.length,
                'accept-encoding': 'identity', accept: chat.stream ? 'text/event-stream' : 'application/json',
              }, target => target.end(bytes), true);
              return;
            }
          } catch (err) {
            res.destroy();
            onError(err);
            return;
          }
        }
        incoming = res;
        mark('upstream_headers');
        onResponse(res, retry);
      });
      active = req;
      const fail = err => { if (!stopped && active === req) onError(err); };
      const timeout = () => fail(new ResponsesError('Upstream connection or idle timeout.', null, 'upstream_timeout', 504));
      timer = setTimeout(timeout, config.connectTimeoutMs);
      timer.unref();
      req.once('socket', socket => {
        const connected = () => {
          if (stopped || active !== req) return;
          clearTimeout(timer);
          mark('upstream_connected');
        };
        if (!socket.connecting) connected();
        else socket.once(socket.encrypted ? 'secureConnect' : 'connect', connected);
      });
      req.once('finish', () => mark('upstream_sent'));
      req.setTimeout(config.idleTimeoutMs, timeout);
      req.once('error', fail);
      req.once('upgrade', (_response, socket) => {
        socket.destroy();
        fail(new ResponsesError('Unsupported upstream response.', null, 'upstream_protocol_error', 502));
      });
      upload(req);
    }
    attempt(config.upstreamUrl, headers, write, false);
  }
  return { send, stop };
}

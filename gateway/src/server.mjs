import { loadConfig } from './config.mjs';
import { createBridgeServer } from './relay.mjs';
import { UsageStore } from './usage.mjs';

let config;
try { config = loadConfig(); }
catch (err) { console.error(`Configuration error: ${err.message}`); process.exit(1); }

let diagnosticUntil = 0;
let usageStore;
try { usageStore = new UsageStore(config.usageDb, { timezone: config.usageTimezone }); }
catch { console.error('Unable to initialize usage database. Check USAGE_DB, USAGE_TIMEZONE and storage permissions.'); process.exit(1); }

const server = createBridgeServer(config, {
  usageStore,
  reasoningDiagnosticsEnabled: () => Date.now() < diagnosticUntil,
});

// Runtime-only toggle: off by default, expires after 10 minutes, reset on restart.
process.on('SIGUSR2', () => {
  const enabled = Date.now() >= diagnosticUntil;
  diagnosticUntil = enabled ? Date.now() + 600_000 : 0;
  console.log(JSON.stringify({
    event: 'reasoning_diagnostics',
    enabled,
    ...(enabled ? { expires_at: new Date(diagnosticUntil).toISOString() } : {}),
  }));
});

server.once('error', () => {
  console.error('Server failed to listen. Check LISTEN_HOST, PORT and port availability.');
  process.exitCode = 1;
});

server.listen(config.port, config.listenHost, () => {
  console.log(JSON.stringify({ event: 'listening', host: config.listenHost, port: config.port }));
});

for (const signal of ['SIGINT', 'SIGTERM']) {
  process.once(signal, () => {
    server.close(() => { usageStore.close(); process.exit(0); });
    setTimeout(() => { server.closeAllConnections(); process.exit(0); }, 15_000).unref();
  });
}

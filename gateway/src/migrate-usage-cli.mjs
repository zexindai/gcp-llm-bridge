import { createHash } from 'node:crypto';
import { existsSync, readFileSync, rmSync } from 'node:fs';
import { DatabaseSync } from 'node:sqlite';
import { pathToFileURL } from 'node:url';
import { parseArgs } from 'node:util';
import { SLOT_NAME_RE, loadEnvFile, parseStrictJSON } from './config.mjs';
import { SCHEMA_VERSION } from './usage.mjs';

const LEGACY_COUNTERS = [
  'requests',
  'successes',
  'failures',
  'interrupted',
  'upstream_requests',
  'usage_reports',
  'input_tokens',
  'cached_input_tokens',
  'output_tokens',
  'reasoning_output_tokens',
  'total_tokens',
];

export function legacyUsageKeyId(key) {
  return createHash('sha256').update('gcp-bridge-usage-v1\0').update(key).digest('hex');
}

function buildKeyMapping(mapFile, legacyEnvFile) {
  const raw = parseStrictJSON(readFileSync(mapFile, 'utf8'), `mapping file (${mapFile})`);
  if (!raw || typeof raw !== 'object' || Array.isArray(raw)) {
    throw new Error('Mapping file must be a JSON object');
  }
  const legacyEnv = legacyEnvFile ? loadEnvFile(legacyEnvFile) : null;
  const keyIdToClient = new Map();

  const addMapping = (keyId, clientId) => {
    if (typeof clientId !== 'string' || !SLOT_NAME_RE.test(clientId) || clientId.includes('..')) {
      throw new Error(`Invalid target client_id "${clientId}" in mapping file`);
    }
    const existing = keyIdToClient.get(keyId);
    if (existing && existing !== clientId) {
      throw new Error(`Conflicting mapping for legacy key_id ${keyId}`);
    }
    keyIdToClient.set(keyId, clientId);
  };

  const hasStructured = Object.hasOwn(raw, 'env_to_client') || Object.hasOwn(raw, 'key_id_to_client');
  if (hasStructured) {
    if (raw.env_to_client) {
      if (!legacyEnv) throw new Error('--legacy-env is required when mapping uses env_to_client');
      for (const [envName, clientId] of Object.entries(raw.env_to_client)) {
        const keyVal = legacyEnv[envName]?.trim();
        if (!keyVal) throw new Error(`Legacy env variable "${envName}" is missing or empty in ${legacyEnvFile}`);
        addMapping(legacyUsageKeyId(keyVal), clientId);
      }
    }
    if (raw.key_id_to_client) {
      for (const [keyId, clientId] of Object.entries(raw.key_id_to_client)) {
        if (!/^[0-9a-f]{64}$/.test(keyId)) throw new Error(`Invalid legacy key_id hex "${keyId}"`);
        addMapping(keyId, clientId);
      }
    }
  } else {
    for (const [sourceKey, clientId] of Object.entries(raw)) {
      if (/^[0-9a-f]{64}$/.test(sourceKey)) {
        addMapping(sourceKey, clientId);
      } else {
        if (!legacyEnv) throw new Error(`--legacy-env is required to resolve env key "${sourceKey}"`);
        const keyVal = legacyEnv[sourceKey]?.trim();
        if (!keyVal) throw new Error(`Legacy env variable "${sourceKey}" is missing or empty in ${legacyEnvFile}`);
        addMapping(legacyUsageKeyId(keyVal), clientId);
      }
    }
  }

  return keyIdToClient;
}

/**
 * One-time read-only migration from frozen gcp-llm-bridge usage.sqlite to Usage v2 schema.
 */
export function migrateUsageDatabase({
  fromPath,
  toPath,
  mapPath,
  legacyEnvPath = null,
  legacyUpstream = 'legacy-gcp',
  allowUnmapped = false,
  force = false,
}) {
  if (!fromPath || !toPath || !mapPath) {
    throw new Error('fromPath, toPath, and mapPath are required');
  }
  if (!SLOT_NAME_RE.test(legacyUpstream) || legacyUpstream.includes('..')) {
    throw new Error(`Invalid legacyUpstream name "${legacyUpstream}"`);
  }
  if (existsSync(toPath)) {
    if (!force) throw new Error(`Target database ${toPath} already exists (pass --force to overwrite)`);
    for (const suffix of ['', '-wal', '-shm']) rmSync(`${toPath}${suffix}`, { force: true });
  }

  const keyIdToClient = buildKeyMapping(mapPath, legacyEnvPath);
  const src = new DatabaseSync(fromPath, { readOnly: true });

  let dst = null;
  try {
    const tables = new Set(
      src.prepare("SELECT name FROM sqlite_master WHERE type = 'table'").all().map(r => r.name)
    );
    if (!tables.has('metadata') || !tables.has('usage')) {
      throw new Error('Source database is missing required gcp-llm-bridge usage/metadata tables');
    }

    const meta = Object.fromEntries(src.prepare('SELECT name, value FROM metadata').all().map(r => [r.name, r.value]));
    if (!meta.started_at || !meta.timezone) {
      throw new Error('Source metadata is missing started_at or timezone');
    }
    const timezone = meta.timezone;
    const hourFormatter = new Intl.DateTimeFormat('en-CA', {
      timeZone: timezone, year: 'numeric', month: '2-digit', day: '2-digit',
      hour: '2-digit', minute: '2-digit', second: '2-digit', hourCycle: 'h23', timeZoneName: 'longOffset',
    });

    const dailyRows = src.prepare(`SELECT key_id, day, route, model, ${LEGACY_COUNTERS.join(', ')}, first_request_at, last_request_at FROM usage`).all();
    const hourlyRows = tables.has('usage_hourly')
      ? src.prepare(`SELECT key_id, hour, local_hour, day, route, model, ${LEGACY_COUNTERS.join(', ')}, first_request_at, last_request_at FROM usage_hourly`).all()
      : [];

    const unmapped = new Set();
    for (const row of [...dailyRows, ...hourlyRows]) {
      if (!keyIdToClient.has(row.key_id)) unmapped.add(row.key_id);
    }
    if (unmapped.size > 0 && !allowUnmapped) {
      throw new Error(`Unmapped legacy key_id(s): ${[...unmapped].join(', ')} (add to mapping or pass --allow-unmapped)`);
    }

    // Create target database directly so we preserve source metadata (started_at, timezone, hourly_started_at).
    const counterDefs = [
      'requests INTEGER NOT NULL DEFAULT 0',
      'successes INTEGER NOT NULL DEFAULT 0',
      'failures INTEGER NOT NULL DEFAULT 0',
      'interrupted INTEGER NOT NULL DEFAULT 0',
      'upstream_requests INTEGER NOT NULL DEFAULT 0',
      'usage_reports INTEGER NOT NULL DEFAULT 0',
      'input_tokens INTEGER NOT NULL DEFAULT 0',
      'cached_input_tokens INTEGER NOT NULL DEFAULT 0',
      'cache_write_input_tokens INTEGER NOT NULL DEFAULT 0',
      'output_tokens INTEGER NOT NULL DEFAULT 0',
      'reasoning_output_tokens INTEGER NOT NULL DEFAULT 0',
      'total_tokens INTEGER NOT NULL DEFAULT 0',
    ].join(', ');

    dst = new DatabaseSync(toPath);
    dst.exec(`PRAGMA journal_mode = WAL; PRAGMA synchronous = FULL;
      CREATE TABLE metadata (name TEXT PRIMARY KEY, value TEXT NOT NULL);
      CREATE TABLE usage_buckets (
        client_id TEXT NOT NULL, hour_utc TEXT NOT NULL, local_hour TEXT NOT NULL, day TEXT NOT NULL,
        upstream TEXT NOT NULL, route TEXT NOT NULL, model TEXT NOT NULL,
        ${counterDefs}, first_request_at TEXT NOT NULL, last_request_at TEXT NOT NULL,
        PRIMARY KEY (client_id, hour_utc, upstream, route, model)
      );
      CREATE INDEX idx_usage_buckets_client_day ON usage_buckets (client_id, day);
      CREATE INDEX idx_usage_buckets_local_hour ON usage_buckets (local_hour);
      CREATE TABLE legacy_daily_usage (
        client_id TEXT NOT NULL, day TEXT NOT NULL, upstream TEXT NOT NULL, route TEXT NOT NULL, model TEXT NOT NULL,
        ${counterDefs}, first_request_at TEXT NOT NULL, last_request_at TEXT NOT NULL,
        PRIMARY KEY (client_id, day, upstream, route, model)
      );
      CREATE INDEX idx_legacy_daily_client_day ON legacy_daily_usage (client_id, day);`);

    const insertMeta = dst.prepare('INSERT INTO metadata VALUES (?, ?)');
    insertMeta.run('schema_version', SCHEMA_VERSION);
    insertMeta.run('started_at', meta.started_at);
    insertMeta.run('timezone', timezone);
    if (meta.hourly_started_at) insertMeta.run('hourly_started_at', meta.hourly_started_at);

    const allCountersWithWrite = [
      ...LEGACY_COUNTERS.slice(0, 8),
      'cache_write_input_tokens',
      ...LEGACY_COUNTERS.slice(8),
    ];

    const insertBucket = dst.prepare(`
      INSERT INTO usage_buckets (client_id, hour_utc, local_hour, day, upstream, route, model, ${allCountersWithWrite.join(', ')}, first_request_at, last_request_at)
      VALUES (${Array(7 + allCountersWithWrite.length + 2).fill('?').join(', ')})
      ON CONFLICT (client_id, hour_utc, upstream, route, model) DO UPDATE SET
        ${allCountersWithWrite.map(n => `${n} = ${n} + excluded.${n}`).join(', ')},
        first_request_at = MIN(first_request_at, excluded.first_request_at),
        last_request_at = MAX(last_request_at, excluded.last_request_at)`);

    const insertLegacyDaily = dst.prepare(`
      INSERT INTO legacy_daily_usage (client_id, day, upstream, route, model, ${allCountersWithWrite.join(', ')}, first_request_at, last_request_at)
      VALUES (${Array(5 + allCountersWithWrite.length + 2).fill('?').join(', ')})`);

    const sourceTotals = Object.fromEntries(LEGACY_COUNTERS.map(c => [c, 0]));
    const dailyMap = new Map();
    const hourlySumMap = new Map();

    const addCounters = (map, key, row) => {
      let acc = map.get(key);
      if (!acc) {
        acc = {
          clientId: keyIdToClient.get(row.key_id),
          day: row.day,
          route: row.route,
          model: row.model,
          firstRequestAt: row.first_request_at,
          lastRequestAt: row.last_request_at,
          counters: Object.fromEntries(LEGACY_COUNTERS.map(c => [c, 0])),
        };
        map.set(key, acc);
      }
      for (const c of LEGACY_COUNTERS) acc.counters[c] += row[c];
      if (row.first_request_at < acc.firstRequestAt) acc.firstRequestAt = row.first_request_at;
      if (row.last_request_at > acc.lastRequestAt) acc.lastRequestAt = row.last_request_at;
    };

    for (const row of dailyRows) {
      const clientId = keyIdToClient.get(row.key_id);
      if (!clientId) continue;
      for (const c of LEGACY_COUNTERS) sourceTotals[c] += row[c];
      addCounters(dailyMap, `${clientId}\0${row.day}\0${row.route}\0${row.model}`, row);
    }

    dst.exec('BEGIN IMMEDIATE');
    try {
      for (const row of hourlyRows) {
        const clientId = keyIdToClient.get(row.key_id);
        if (!clientId) continue;
        let localHour = row.local_hour;
        if (!localHour) {
          const parts = Object.fromEntries(hourFormatter.formatToParts(new Date(row.hour)).map(p => [p.type, p.value]));
          const offset = parts.timeZoneName.replace(/^GMT/, '') || '+00:00';
          localHour = `${parts.year}-${parts.month}-${parts.day}T${parts.hour}${offset}`;
        }
        insertBucket.run(
          clientId, row.hour, localHour, row.day, legacyUpstream, row.route, row.model,
          row.requests, row.successes, row.failures, row.interrupted, row.upstream_requests, row.usage_reports,
          row.input_tokens, row.cached_input_tokens, 0,
          row.output_tokens, row.reasoning_output_tokens, row.total_tokens,
          row.first_request_at, row.last_request_at,
        );
        addCounters(hourlySumMap, `${clientId}\0${row.day}\0${row.route}\0${row.model}`, row);
      }

      let legacyDeltaRows = 0;
      for (const [key, daily] of dailyMap.entries()) {
        const hourly = hourlySumMap.get(key);
        const delta = {};
        let nonZero = false;
        for (const c of LEGACY_COUNTERS) {
          const d = daily.counters[c] - (hourly ? hourly.counters[c] : 0);
          if (d < 0) throw new Error(`Legacy hourly sum exceeded daily sum for ${key} (${c}: ${d})`);
          if (d > 0) nonZero = true;
          delta[c] = d;
        }
        if (!nonZero) continue;
        legacyDeltaRows++;
        insertLegacyDaily.run(
          daily.clientId, daily.day, legacyUpstream, daily.route, daily.model,
          delta.requests, delta.successes, delta.failures, delta.interrupted, delta.upstream_requests, delta.usage_reports,
          delta.input_tokens, delta.cached_input_tokens, 0,
          delta.output_tokens, delta.reasoning_output_tokens, delta.total_tokens,
          daily.firstRequestAt, daily.lastRequestAt,
        );
      }

      const targetTotals = dst.prepare(`
        SELECT ${LEGACY_COUNTERS.map(c => `COALESCE(SUM(${c}), 0) AS ${c}`).join(', ')}
        FROM (
          SELECT ${LEGACY_COUNTERS.join(', ')} FROM usage_buckets
          UNION ALL
          SELECT ${LEGACY_COUNTERS.join(', ')} FROM legacy_daily_usage
        )`).get();

      for (const c of LEGACY_COUNTERS) {
        if (targetTotals[c] !== sourceTotals[c]) {
          throw new Error(`Reconciliation mismatch on ${c}: source=${sourceTotals[c]} target=${targetTotals[c]}`);
        }
      }

      dst.exec('COMMIT');
      return {
        timezone,
        started_at: meta.started_at,
        hourly_started_at: meta.hourly_started_at ?? null,
        migrated_hourly_rows: hourlyRows.filter(r => keyIdToClient.has(r.key_id)).length,
        migrated_legacy_daily_rows: legacyDeltaRows,
        unmapped_skipped_key_ids: [...unmapped],
        totals: targetTotals,
      };
    } catch (err) {
      dst.exec('ROLLBACK');
      throw err;
    }
  } catch (err) {
    dst?.close();
    for (const suffix of ['', '-wal', '-shm']) rmSync(`${toPath}${suffix}`, { force: true });
    throw err;
  } finally {
    src.close();
    try { dst?.close(); } catch { /* already closed on error */ }
  }
}

export function runMigrateCLI(argv = process.argv.slice(2), {
  stdout = s => process.stdout.write(`${s}\n`),
  stderr = s => process.stderr.write(`${s}\n`),
} = {}) {
  let opts;
  try {
    opts = parseArgs({
      args: argv,
      options: {
        from: { type: 'string' },
        to: { type: 'string' },
        map: { type: 'string' },
        'legacy-env': { type: 'string' },
        'legacy-upstream': { type: 'string', default: 'legacy-gcp' },
        'allow-unmapped': { type: 'boolean', default: false },
        force: { type: 'boolean', default: false },
      },
      strict: true,
    }).values;
    if (!opts.from || !opts.to || !opts.map) throw new Error();
  } catch {
    stderr('Usage: node src/migrate-usage-cli.mjs --from OLD_USAGE.sqlite --to NEW_USAGE.sqlite --map MAP.json [--legacy-env OLD.env] [--legacy-upstream legacy-gcp] [--allow-unmapped] [--force]');
    return 1;
  }

  try {
    const summary = migrateUsageDatabase({
      fromPath: opts.from,
      toPath: opts.to,
      mapPath: opts.map,
      legacyEnvPath: opts['legacy-env'] ?? null,
      legacyUpstream: opts['legacy-upstream'],
      allowUnmapped: opts['allow-unmapped'],
      force: opts.force,
    });
    stdout(JSON.stringify({ ok: true, ...summary }, null, 2));
    return 0;
  } catch (err) {
    stderr(`Migration failed: ${err.message}`);
    return 1;
  }
}

if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) {
  process.exitCode = runMigrateCLI();
}

import { chmodSync, mkdirSync } from 'node:fs';
import { dirname } from 'node:path';
import { DatabaseSync } from 'node:sqlite';

export const SCHEMA_VERSION = '2';

export const USAGE_COUNTERS = Object.freeze([
  'requests',
  'successes',
  'failures',
  'interrupted',
  'upstream_requests',
  'usage_reports',
  'input_tokens',
  'cached_input_tokens',
  'cache_write_input_tokens',
  'output_tokens',
  'reasoning_output_tokens',
  'total_tokens',
]);

const OUTPUT_WITH_REASONING_EXPR = 'output_tokens + MIN(reasoning_output_tokens, MAX(total_tokens - input_tokens - output_tokens, 0))';
const count = value => (Number.isSafeInteger(value) && value >= 0 ? value : 0);

function tokenBreakdown(row) {
  return {
    token_breakdown: {
      input_tokens: Math.max(row.input_tokens - row.cached_input_tokens, 0),
      cached_input_tokens: row.cached_input_tokens,
      cache_write_input_tokens: row.cache_write_input_tokens,
      output_tokens: row.output_tokens_with_reasoning,
    },
    ...row,
  };
}

/**
 * Normalize provider-reported usage counters into unified Usage v2 fields.
 */
export function normalizeUsage(value) {
  if (!value || typeof value !== 'object') return null;
  const input = value.prompt_tokens ?? value.input_tokens;
  const output = value.completion_tokens ?? value.output_tokens;
  if (![input, output, value.total_tokens].some(n => Number.isSafeInteger(n) && n >= 0)) return null;
  const cached = count(value.prompt_tokens_details?.cached_tokens ?? value.input_tokens_details?.cached_tokens ?? value.prompt_cache_hit_tokens);
  const cacheWrite = count(value.cache_creation_input_tokens ?? value.cache_write_input_tokens ?? value.prompt_tokens_details?.cache_write_tokens ?? value.input_tokens_details?.cache_write_tokens);
  const reasoning = count(value.completion_tokens_details?.reasoning_tokens ?? value.output_tokens_details?.reasoning_tokens);
  return {
    input_tokens: count(input),
    cached_input_tokens: cached,
    cache_write_input_tokens: cacheWrite,
    output_tokens: count(output),
    reasoning_output_tokens: reasoning,
    total_tokens: Number.isSafeInteger(value.total_tokens) && value.total_tokens >= 0 ? value.total_tokens : count(input) + count(output),
  };
}

/**
 * Parse and validate /v1/usage query period parameters.
 */
export function usagePeriod(url) {
  const params = new URL(url, 'http://bridge.invalid').searchParams;
  if (!params.size) return {};
  if (params.size !== 1) return null;
  const [[name, value]] = params;
  if (name === 'date' && /^\d{4}-\d{2}-\d{2}$/.test(value)
      && !Number.isNaN(Date.parse(value)) && new Date(value).toISOString().slice(0, 10) === value) {
    return { date: value };
  }
  if (name === 'month' && /^\d{4}-(0[1-9]|1[0-2])$/.test(value)) {
    return { month: value };
  }
  if (name === 'hour' && /^\d{4}-\d{2}-\d{2}T([01]\d|2[0-3])(?:[+-](?:0\d|1[0-3]):[0-5]\d|[+-]14:00)?$/.test(value)) {
    const day = value.slice(0, 10);
    if (!Number.isNaN(Date.parse(day)) && new Date(day).toISOString().slice(0, 10) === day) {
      return { hour: value };
    }
  }
  return null;
}

/**
 * Single-hourly-bucket Usage v2 store backed by node:sqlite.
 */
export class UsageStore {
  constructor(path, { timezone = 'UTC', readOnly = false } = {}) {
    this.path = path;
    this.timezone = timezone;
    this.closed = false;
    this.hourFormatter = new Intl.DateTimeFormat('en-CA', {
      timeZone: timezone,
      year: 'numeric',
      month: '2-digit',
      day: '2-digit',
      hour: '2-digit',
      minute: '2-digit',
      second: '2-digit',
      hourCycle: 'h23',
      timeZoneName: 'longOffset',
    });

    if (!readOnly && path !== ':memory:') mkdirSync(dirname(path), { recursive: true, mode: 0o700 });
    this.db = new DatabaseSync(path, { readOnly });
    this.db.exec('PRAGMA busy_timeout = 5000;');

    const counterDefs = USAGE_COUNTERS.map(name => `${name} INTEGER NOT NULL DEFAULT 0`).join(', ');
    if (!readOnly) {
      this.db.exec(`PRAGMA journal_mode = WAL; PRAGMA synchronous = FULL;
        CREATE TABLE IF NOT EXISTS metadata (name TEXT PRIMARY KEY, value TEXT NOT NULL);
        CREATE TABLE IF NOT EXISTS usage_buckets (
          client_id TEXT NOT NULL,
          hour_utc TEXT NOT NULL,
          local_hour TEXT NOT NULL,
          day TEXT NOT NULL,
          upstream TEXT NOT NULL,
          route TEXT NOT NULL,
          model TEXT NOT NULL,
          ${counterDefs},
          first_request_at TEXT NOT NULL,
          last_request_at TEXT NOT NULL,
          PRIMARY KEY (client_id, hour_utc, upstream, route, model)
        );
        CREATE INDEX IF NOT EXISTS idx_usage_buckets_client_day ON usage_buckets (client_id, day);
        CREATE INDEX IF NOT EXISTS idx_usage_buckets_local_hour ON usage_buckets (local_hour);
        CREATE TABLE IF NOT EXISTS legacy_daily_usage (
          client_id TEXT NOT NULL,
          day TEXT NOT NULL,
          upstream TEXT NOT NULL,
          route TEXT NOT NULL,
          model TEXT NOT NULL,
          ${counterDefs},
          first_request_at TEXT NOT NULL,
          last_request_at TEXT NOT NULL,
          PRIMARY KEY (client_id, day, upstream, route, model)
        );
        CREATE INDEX IF NOT EXISTS idx_legacy_daily_client_day ON legacy_daily_usage (client_id, day);`);

      const nowIso = new Date().toISOString();
      this.db.prepare('INSERT OR IGNORE INTO metadata VALUES (?, ?)').run('schema_version', SCHEMA_VERSION);
      this.db.prepare('INSERT OR IGNORE INTO metadata VALUES (?, ?)').run('started_at', nowIso);
      this.db.prepare('INSERT OR IGNORE INTO metadata VALUES (?, ?)').run('timezone', timezone);
      this.db.prepare('INSERT OR IGNORE INTO metadata VALUES (?, ?)').run('hourly_started_at', nowIso);
      if (path !== ':memory:') chmodSync(path, 0o600);

      this.insertBucket = this.db.prepare(`
        INSERT INTO usage_buckets (client_id, hour_utc, local_hour, day, upstream, route, model, ${USAGE_COUNTERS.join(', ')}, first_request_at, last_request_at)
        VALUES (${Array(7 + USAGE_COUNTERS.length + 2).fill('?').join(', ')})
        ON CONFLICT (client_id, hour_utc, upstream, route, model) DO UPDATE SET
          ${USAGE_COUNTERS.map(name => `${name} = ${name} + excluded.${name}`).join(', ')},
          first_request_at = MIN(first_request_at, excluded.first_request_at),
          last_request_at = MAX(last_request_at, excluded.last_request_at)`);
    }

    const version = this.db.prepare("SELECT value FROM metadata WHERE name = 'schema_version'").get()?.value;
    if (version !== SCHEMA_VERSION) {
      this.db.close();
      throw new Error(`Unsupported usage database schema_version "${version ?? 'missing'}" (expected v2)`);
    }
    const storedTimezone = this.db.prepare("SELECT value FROM metadata WHERE name = 'timezone'").get()?.value;
    if (storedTimezone !== timezone) {
      this.db.close();
      throw new Error('USAGE_TIMEZONE differs from the existing usage database');
    }
    this.startedAt = this.db.prepare("SELECT value FROM metadata WHERE name = 'started_at'").get().value;
    this.hourlyStartedAt = this.db.prepare("SELECT value FROM metadata WHERE name = 'hourly_started_at'").get()?.value ?? null;
  }

  checkReadable() {
    this.db.prepare("SELECT value FROM metadata WHERE name = 'schema_version'").get();
  }

  hourBucket(at) {
    const parts = Object.fromEntries(this.hourFormatter.formatToParts(at).map(part => [part.type, part.value]));
    const day = `${parts.year}-${parts.month}-${parts.day}`;
    const offset = parts.timeZoneName.replace(/^GMT/, '') || '+00:00';
    const hourUtc = new Date(at.getTime() - Number(parts.minute) * 60_000 - Number(parts.second) * 1000 - at.getUTCMilliseconds()).toISOString();
    return { day, hourUtc, localHour: `${day}T${parts.hour}${offset}` };
  }

  hourlyCoverage(period = {}) {
    let complete = null;
    if (period.hour && this.hourlyStartedAt) {
      complete = period.hour.length > 13
        ? Date.parse(`${period.hour.slice(0, 13)}:00:00${period.hour.slice(13)}`) >= Date.parse(this.hourlyStartedAt)
        : period.hour > this.hourBucket(new Date(this.hourlyStartedAt)).localHour.slice(0, 13);
    }
    return { started_at: this.hourlyStartedAt, complete };
  }

  record({ clientId, upstream = 'none', route, model = 'unknown', success, interrupted, upstreamCalled, usage, at = new Date() }) {
    const { day, hourUtc, localHour } = this.hourBucket(at);
    const values = {
      requests: 1,
      successes: Number(Boolean(success)),
      failures: Number(!success),
      interrupted: Number(Boolean(interrupted)),
      upstream_requests: Number(Boolean(upstreamCalled)),
      usage_reports: Number(Boolean(usage)),
      ...usage,
    };
    const timestamp = at.toISOString();
    const amounts = USAGE_COUNTERS.map(name => count(values[name]));
    this.db.exec('BEGIN IMMEDIATE');
    try {
      this.insertBucket.run(clientId, hourUtc, localHour, day, upstream, route, model, ...amounts, timestamp, timestamp);
      this.db.exec('COMMIT');
    } catch (err) {
      this.db.exec('ROLLBACK');
      throw err;
    }
  }

  /**
   * Public per-client /v1/usage summary. Intentionally never exposes internal upstream slot names.
   */
  summary(clientId, period = {}) {
    const bucketWhere = ['client_id = ?'];
    const bucketArgs = [clientId];
    const dailyWhere = ['client_id = ?'];
    const dailyArgs = [clientId];

    if (period.date) {
      bucketWhere.push('day = ?');
      bucketArgs.push(period.date);
      dailyWhere.push('day = ?');
      dailyArgs.push(period.date);
    }
    if (period.month) {
      bucketWhere.push('day LIKE ?');
      bucketArgs.push(`${period.month}-%`);
      dailyWhere.push('day LIKE ?');
      dailyArgs.push(`${period.month}-%`);
    }
    if (period.hour) {
      bucketWhere.push(period.hour.length > 13 ? 'local_hour = ?' : 'substr(local_hour, 1, 13) = ?');
      bucketArgs.push(period.hour);
    }

    const sums = [
      ...USAGE_COUNTERS.map(name => `COALESCE(SUM(${name}), 0) AS ${name}`),
      `COALESCE(SUM(${OUTPUT_WITH_REASONING_EXPR}), 0) AS output_tokens_with_reasoning`,
    ].join(', ');

    const selectCols = ['client_id', 'day', 'route', 'model', ...USAGE_COUNTERS].join(', ');
    const sourceSQL = period.hour
      ? `SELECT ${selectCols} FROM usage_buckets WHERE ${bucketWhere.join(' AND ')}`
      : `SELECT ${selectCols} FROM usage_buckets WHERE ${bucketWhere.join(' AND ')}
         UNION ALL
         SELECT ${selectCols} FROM legacy_daily_usage WHERE ${dailyWhere.join(' AND ')}`;
    const sourceArgs = period.hour ? bucketArgs : [...bucketArgs, ...dailyArgs];

    this.db.exec('BEGIN');
    try {
      const totals = tokenBreakdown(this.db.prepare(`SELECT ${sums} FROM (${sourceSQL})`).get(...sourceArgs));
      totals.requests_without_usage = totals.upstream_requests - totals.usage_reports;
      const daily = this.db.prepare(`SELECT day, ${sums} FROM (${sourceSQL}) GROUP BY day ORDER BY day`).all(...sourceArgs).map(tokenBreakdown);
      const models = this.db.prepare(`SELECT model, ${sums} FROM (${sourceSQL}) GROUP BY model ORDER BY model`).all(...sourceArgs).map(tokenBreakdown);
      const routes = this.db.prepare(`SELECT route, ${sums} FROM (${sourceSQL}) GROUP BY route ORDER BY route`).all(...sourceArgs).map(tokenBreakdown);
      const hourly = this.hourlyStartedAt
        ? this.db.prepare(`SELECT hour_utc AS hour, local_hour, ${sums} FROM usage_buckets WHERE ${bucketWhere.join(' AND ')} GROUP BY hour_utc, local_hour ORDER BY hour_utc`)
          .all(...bucketArgs).map(tokenBreakdown)
        : [];
      this.db.exec('COMMIT');

      return {
        started_at: this.startedAt,
        timezone: this.timezone,
        period,
        totals,
        daily,
        models,
        routes,
        hourly,
        hourly_coverage: this.hourlyCoverage(period),
        hourly_legacy_requests: period.hour ? null : totals.requests - hourly.reduce((sum, row) => sum + row.requests, 0),
      };
    } catch (err) {
      this.db.exec('ROLLBACK');
      throw err;
    }
  }

  /**
   * Operator-only multi-dimensional query returning (client_id, day, upstream, route, model).
   */
  queryDetailed({ clientIds, period = {}, model, upstream } = {}) {
    const buildFilter = isBucket => {
      const clauses = [];
      const args = [];
      if (Array.isArray(clientIds) && clientIds.length) {
        clauses.push(`client_id IN (${clientIds.map(() => '?').join(', ')})`);
        args.push(...clientIds);
      } else if (Array.isArray(clientIds)) {
        clauses.push('1 = 0');
      }
      if (period.date) { clauses.push('day = ?'); args.push(period.date); }
      if (period.month) { clauses.push('day LIKE ?'); args.push(`${period.month}-%`); }
      if (isBucket && period.hour) {
        clauses.push(period.hour.length > 13 ? 'local_hour = ?' : 'substr(local_hour, 1, 13) = ?');
        args.push(period.hour);
      }
      if (model) { clauses.push('model = ?'); args.push(model); }
      if (upstream) { clauses.push('upstream = ?'); args.push(upstream); }
      return {
        whereSQL: clauses.length ? `WHERE ${clauses.join(' AND ')}` : '',
        args,
      };
    };

    const bf = buildFilter(true);
    const df = buildFilter(false);
    const selectCols = ['client_id', 'day', 'upstream', 'route', 'model', ...USAGE_COUNTERS].join(', ');
    const sums = [
      ...USAGE_COUNTERS.map(name => `COALESCE(SUM(${name}), 0) AS ${name}`),
      `COALESCE(SUM(${OUTPUT_WITH_REASONING_EXPR}), 0) AS output_tokens_with_reasoning`,
    ].join(', ');

    const combinedSQL = period.hour
      ? `SELECT ${selectCols} FROM usage_buckets ${bf.whereSQL}`
      : `SELECT ${selectCols} FROM usage_buckets ${bf.whereSQL}
         UNION ALL
         SELECT ${selectCols} FROM legacy_daily_usage ${df.whereSQL}`;
    const combinedArgs = period.hour ? bf.args : [...bf.args, ...df.args];

    this.db.exec('BEGIN');
    try {
      const rows = this.db.prepare(`
        SELECT client_id, day, upstream, route, model, ${sums}
        FROM (${combinedSQL})
        GROUP BY client_id, day, upstream, route, model
        ORDER BY client_id, day, upstream, model, route`).all(...combinedArgs).map(tokenBreakdown);
      const legacyCount = period.hour
        ? 0
        : this.db.prepare(`SELECT COALESCE(SUM(requests), 0) AS cnt FROM legacy_daily_usage ${df.whereSQL}`).get(...df.args).cnt;
      this.db.exec('COMMIT');

      return {
        started_at: this.startedAt,
        hourly_started_at: this.hourlyStartedAt,
        timezone: this.timezone,
        period,
        hourly_coverage: this.hourlyCoverage(period),
        hourly_legacy_requests: period.hour ? null : legacyCount,
        rows,
      };
    } catch (err) {
      this.db.exec('ROLLBACK');
      throw err;
    }
  }

  close() {
    if (this.closed) return;
    this.closed = true;
    this.db.close();
  }
}

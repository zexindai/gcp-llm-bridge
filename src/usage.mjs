import { createHash } from 'node:crypto';
import { mkdirSync, chmodSync } from 'node:fs';
import { dirname } from 'node:path';
import { DatabaseSync } from 'node:sqlite';

const counters = ['requests', 'successes', 'failures', 'interrupted', 'upstream_requests', 'usage_reports',
  'input_tokens', 'output_tokens', 'total_tokens', 'cached_input_tokens', 'reasoning_output_tokens'];
const count = value => Number.isSafeInteger(value) && value >= 0 ? value : 0;

function tokenBreakdown(row) {
  return { token_breakdown: {
    input_tokens: Math.max(row.input_tokens - row.cached_input_tokens, 0),
    cached_input_tokens: row.cached_input_tokens,
    output_tokens: row.output_tokens_with_reasoning,
  }, ...row };
}

export function usageKeyId(key) {
  return createHash('sha256').update('gcp-bridge-usage-v1\0').update(key).digest('hex');
}

export function normalizeUsage(value) {
  if (!value || typeof value !== 'object') return null;
  const input = value.prompt_tokens ?? value.input_tokens;
  const output = value.completion_tokens ?? value.output_tokens;
  if (![input, output, value.total_tokens].some(n => Number.isSafeInteger(n) && n >= 0)) return null;
  return { input_tokens: count(input), output_tokens: count(output),
    total_tokens: Number.isSafeInteger(value.total_tokens) && value.total_tokens >= 0 ? value.total_tokens : count(input) + count(output),
    cached_input_tokens: count(value.prompt_tokens_details?.cached_tokens ?? value.input_tokens_details?.cached_tokens ?? value.prompt_cache_hit_tokens),
    reasoning_output_tokens: count(value.completion_tokens_details?.reasoning_tokens ?? value.output_tokens_details?.reasoning_tokens) };
}

export function usagePeriod(url) {
  const params = new URL(url, 'http://bridge.invalid').searchParams;
  if (!params.size) return {};
  if (params.size !== 1) return null;
  const [[name, value]] = params;
  if (name === 'date' && /^\d{4}-\d{2}-\d{2}$/.test(value)
      && !Number.isNaN(Date.parse(value)) && new Date(value).toISOString().slice(0, 10) === value) return { date: value };
  if (name === 'month' && /^\d{4}-(0[1-9]|1[0-2])$/.test(value)) return { month: value };
  if (name === 'hour' && /^\d{4}-\d{2}-\d{2}T([01]\d|2[0-3])(?:[+-](?:0\d|1[0-3]):[0-5]\d|[+-]14:00)?$/.test(value)) {
    const day = value.slice(0, 10);
    if (!Number.isNaN(Date.parse(day)) && new Date(day).toISOString().slice(0, 10) === day) return { hour: value };
  }
  return null;
}

export class UsageStore {
  constructor(path, { timezone = 'UTC', readOnly = false } = {}) {
    this.timezone = timezone;
    this.hourFormatter = new Intl.DateTimeFormat('en-CA', { timeZone: timezone, year: 'numeric', month: '2-digit', day: '2-digit',
      hour: '2-digit', minute: '2-digit', second: '2-digit', hourCycle: 'h23', timeZoneName: 'longOffset' });
    if (!readOnly && path !== ':memory:') mkdirSync(dirname(path), { recursive: true, mode: 0o700 });
    this.db = new DatabaseSync(path, { readOnly });
    this.db.exec('PRAGMA busy_timeout = 5000;');
    if (!readOnly) {
      this.db.exec(`PRAGMA journal_mode = WAL; PRAGMA synchronous = FULL;
        CREATE TABLE IF NOT EXISTS metadata (name TEXT PRIMARY KEY, value TEXT NOT NULL);
        CREATE TABLE IF NOT EXISTS usage (
          key_id TEXT NOT NULL, day TEXT NOT NULL, route TEXT NOT NULL, model TEXT NOT NULL,
          ${counters.map(name => `${name} INTEGER NOT NULL DEFAULT 0`).join(', ')},
          first_request_at TEXT NOT NULL, last_request_at TEXT NOT NULL,
          PRIMARY KEY (key_id, day, route, model));
        CREATE TABLE IF NOT EXISTS usage_hourly (
          key_id TEXT NOT NULL, hour TEXT NOT NULL, local_hour TEXT NOT NULL, day TEXT NOT NULL, route TEXT NOT NULL, model TEXT NOT NULL,
          ${counters.map(name => `${name} INTEGER NOT NULL DEFAULT 0`).join(', ')},
          first_request_at TEXT NOT NULL, last_request_at TEXT NOT NULL,
          PRIMARY KEY (key_id, hour, route, model));`);
      this.db.prepare('INSERT OR IGNORE INTO metadata VALUES (?, ?)').run('started_at', new Date().toISOString());
      this.db.prepare('INSERT OR IGNORE INTO metadata VALUES (?, ?)').run('timezone', timezone);
      const establishedTimezone = this.db.prepare("SELECT value FROM metadata WHERE name = 'timezone'").get().value;
      if (establishedTimezone !== timezone) { this.db.close(); throw new Error('USAGE_TIMEZONE differs from the existing usage database'); }
      this.db.prepare('INSERT OR IGNORE INTO metadata VALUES (?, ?)').run('hourly_started_at', new Date().toISOString());
      if (path !== ':memory:') chmodSync(path, 0o600);
      this.insert = this.db.prepare(`INSERT INTO usage (key_id, day, route, model, ${counters.join(', ')}, first_request_at, last_request_at)
        VALUES (${Array(4 + counters.length + 2).fill('?').join(', ')})
        ON CONFLICT (key_id, day, route, model) DO UPDATE SET
          ${counters.map(name => `${name} = ${name} + excluded.${name}`).join(', ')},
          last_request_at = excluded.last_request_at`);
      this.insertHourly = this.db.prepare(`INSERT INTO usage_hourly (key_id, hour, local_hour, day, route, model, ${counters.join(', ')}, first_request_at, last_request_at)
        VALUES (${Array(6 + counters.length + 2).fill('?').join(', ')})
        ON CONFLICT (key_id, hour, route, model) DO UPDATE SET
          ${counters.map(name => `${name} = ${name} + excluded.${name}`).join(', ')},
          last_request_at = excluded.last_request_at`);
    }
    const storedTimezone = this.db.prepare("SELECT value FROM metadata WHERE name = 'timezone'").get()?.value;
    if (storedTimezone !== timezone) {
      this.db.close();
      throw new Error('USAGE_TIMEZONE differs from the existing usage database');
    }
    this.startedAt = this.db.prepare("SELECT value FROM metadata WHERE name = 'started_at'").get().value;
    this.hourlyStartedAt = this.db.prepare("SELECT value FROM metadata WHERE name = 'hourly_started_at'").get()?.value ?? null;
  }

  hourBucket(at) {
    const parts = Object.fromEntries(this.hourFormatter.formatToParts(at).map(part => [part.type, part.value]));
    const day = `${parts.year}-${parts.month}-${parts.day}`;
    const offset = parts.timeZoneName.replace(/^GMT/, '') || '+00:00';
    const hour = new Date(at.getTime() - Number(parts.minute) * 60_000 - Number(parts.second) * 1000 - at.getUTCMilliseconds()).toISOString();
    return { day, hour, localHour: `${day}T${parts.hour}${offset}` };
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

  record({ keyId, route, model = 'unknown', success, interrupted, upstream, usage, at = new Date() }) {
    const { day, hour, localHour } = this.hourBucket(at);
    const values = { requests: 1, successes: Number(success), failures: Number(!success), interrupted: Number(interrupted),
      upstream_requests: Number(upstream), usage_reports: Number(Boolean(usage)), ...usage };
    const timestamp = at.toISOString();
    const amounts = counters.map(name => count(values[name]));
    this.db.exec('BEGIN IMMEDIATE');
    try {
      this.insert.run(keyId, day, route, model, ...amounts, timestamp, timestamp);
      this.insertHourly.run(keyId, hour, localHour, day, route, model, ...amounts, timestamp, timestamp);
      this.db.exec('COMMIT');
    } catch (err) { this.db.exec('ROLLBACK'); throw err; }
  }

  summary(keyId, period = {}) {
    const where = ['key_id = ?'];
    const args = [keyId];
    if (period.date) { where.push('day = ?'); args.push(period.date); }
    if (period.month) { where.push('day LIKE ?'); args.push(period.month + '-%'); }
    if (period.hour) { where.push(period.hour.length > 13 ? 'local_hour = ?' : 'substr(local_hour, 1, 13) = ?'); args.push(period.hour); }
    const filter = where.join(' AND ');
    const table = period.hour ? 'usage_hourly' : 'usage';
    if (period.hour && !this.hourlyStartedAt) throw new Error('Hourly usage has not been enabled');
    // Gemini may report thoughts separately; other providers include them in output.
    // Only add reported reasoning that is not already included in reported output.
    const outputWithReasoning = 'output_tokens + MIN(reasoning_output_tokens, MAX(total_tokens - input_tokens - output_tokens, 0))';
    const sums = [...counters.map(name => `COALESCE(SUM(${name}), 0) AS ${name}`),
      `COALESCE(SUM(${outputWithReasoning}), 0) AS output_tokens_with_reasoning`].join(', ');
    this.db.exec('BEGIN');
    try {
      const totals = tokenBreakdown(this.db.prepare(`SELECT ${sums} FROM ${table} WHERE ${filter}`).get(...args));
      totals.requests_without_usage = totals.upstream_requests - totals.usage_reports;
      const daily = this.db.prepare(`SELECT day, ${sums} FROM ${table} WHERE ${filter} GROUP BY day ORDER BY day`).all(...args).map(tokenBreakdown);
      const models = this.db.prepare(`SELECT model, ${sums} FROM ${table} WHERE ${filter} GROUP BY model ORDER BY model`).all(...args).map(tokenBreakdown);
      const routes = this.db.prepare(`SELECT route, ${sums} FROM ${table} WHERE ${filter} GROUP BY route ORDER BY route`).all(...args).map(tokenBreakdown);
      const hourly = this.hourlyStartedAt ? this.db.prepare(`SELECT hour, local_hour, ${sums} FROM usage_hourly WHERE ${filter}
        GROUP BY hour, local_hour ORDER BY hour`).all(...args).map(tokenBreakdown) : [];
      this.db.exec('COMMIT');
      return { key_id: keyId, started_at: this.startedAt, timezone: this.timezone, period, totals, daily, models, routes, hourly,
        hourly_coverage: this.hourlyCoverage(period),
        hourly_legacy_requests: period.hour ? null : totals.requests - hourly.reduce((sum, row) => sum + row.requests, 0) };
    } catch (err) { this.db.exec('ROLLBACK'); throw err; }
  }

  close() { this.db.close(); }
}

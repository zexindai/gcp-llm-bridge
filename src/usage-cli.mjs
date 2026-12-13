import { loadConfig } from './config.mjs';
import { UsageStore, usageKeyId, usagePeriod } from './usage.mjs';
import { parseArgs } from 'node:util';

let options;
let period;
try {
  options = parseArgs({ options: { date: { type: 'string' }, month: { type: 'string' }, hour: { type: 'string' }, json: { type: 'boolean', default: false } } }).values;
  if (['date', 'month', 'hour'].filter(name => options[name] !== undefined).length > 1) throw new Error();
  period = options.date !== undefined ? usagePeriod(`/v1/usage?date=${encodeURIComponent(options.date)}`)
    : options.month !== undefined ? usagePeriod(`/v1/usage?month=${encodeURIComponent(options.month)}`)
    : options.hour !== undefined ? usagePeriod(`/v1/usage?hour=${encodeURIComponent(options.hour)}`) : {};
  if (!period) throw new Error();
} catch {
  console.error('Usage: node src/usage-cli.mjs [--date YYYY-MM-DD | --month YYYY-MM | --hour YYYY-MM-DDTHH] [--json]');
  process.exit(1);
}
try {
  const config = loadConfig();
  const store = new UsageStore(config.usageDb, { timezone: config.usageTimezone, readOnly: true });
  const keys = config.bridgeClients.map(client => ({ key_name: client.name, label: client.label,
    ...store.summary(usageKeyId(client.key), period) }));
  if (options.json) console.log(JSON.stringify({ keys }, null, 2));
  else {
    if (period.hour) {
      console.log(`小时：${period.hour}（${config.usageTimezone}）；小时统计启用于 ${keys[0]?.hourly_coverage.started_at}`);
      if (keys.some(row => row.hourly_coverage.complete !== true)) console.log('该小时历史不完整：仅返回启用小时统计后记录的部分，不能视为完整消耗。');
    }
    console.table(keys.map(row => ({ Key: row.label,
      '输入': row.totals.token_breakdown.input_tokens.toLocaleString('en-US'),
      '缓存命中': row.totals.token_breakdown.cached_input_tokens.toLocaleString('en-US'),
      '输出': row.totals.token_breakdown.output_tokens.toLocaleString('en-US'),
    })));
    console.log('单位：tokens。输入不含缓存命中；输出包含思考，避免重复计算。');
    const missing = keys.reduce((sum, row) => sum + row.totals.requests_without_usage, 0);
    if (missing) console.log(`有 ${missing} 个上游请求未报告 token，未计入以上 token 数。`);
  }
  store.close();
} catch {
  console.error('Unable to read usage statistics. Check database configuration and permissions.');
  process.exitCode = 1;
}

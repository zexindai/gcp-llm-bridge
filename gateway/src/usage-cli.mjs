import { parseArgs } from 'node:util';
import { pathToFileURL } from 'node:url';
import { loadConfig } from './config.mjs';
import { formatTable } from './policy-cli.mjs';
import { buildCostReport, formatMoney, stripInternalBigInts } from './pricing.mjs';
import { UsageStore, usagePeriod } from './usage.mjs';

const STATUS_LABELS = {
  estimated: '已估算',
  unpriced_payg: '未定价(PAYG)',
  incomplete_usage: '缺用量报告',
  incomplete_hour: '小时历史不完整',
  subscription: '订阅消耗',
  free: '免费层',
  unrouted: '未进上游',
};

const BILLING_LABELS = {
  payg: '按量(payg)',
  subscription: '订阅(sub)',
  free: '免费(free)',
  unrouted: '未路由',
};

function printTokenReport(report, stdout) {
  stdout(`范围：${Object.keys(report.period).length ? JSON.stringify(report.period) : '全部累计'}；时区：${report.timezone}；单位：tokens`);
  if (report.hourly_coverage && report.period.hour) {
    stdout(`小时统计启用时间：${report.hourly_coverage.started_at}`);
    if (report.hourly_coverage.complete !== true) {
      stdout('该小时历史不完整：仅返回启用小时统计后记录的部分，不能视为完整消耗。');
    }
  }
  if (report.hourly_legacy_requests > 0) {
    stdout(`提示：包含 ${report.hourly_legacy_requests} 条早期仅有日汇总的迁移历史请求。`);
  }

  const clientHeaders = ['Client', 'Label', '请求', '输入(未缓存)', '缓存命中', '缓存写入', '输出(含思考)'];
  const clientRows = report.clients.map(c => [
    c.client_id,
    c.label,
    c.requests.toLocaleString('en-US'),
    c.tokens.input.toLocaleString('en-US'),
    c.tokens.cache_hit.toLocaleString('en-US'),
    c.tokens.cache_write.toLocaleString('en-US'),
    c.tokens.output.toLocaleString('en-US'),
  ]);
  clientRows.push([
    'TOTAL',
    report.totals.label,
    report.totals.requests.toLocaleString('en-US'),
    report.totals.tokens.input.toLocaleString('en-US'),
    report.totals.tokens.cache_hit.toLocaleString('en-US'),
    report.totals.tokens.cache_write.toLocaleString('en-US'),
    report.totals.tokens.output.toLocaleString('en-US'),
  ]);
  stdout(formatTable(clientHeaders, clientRows));

  if (report.rows.length > 0) {
    stdout('');
    const detailHeaders = ['Client', '模型', '上游', '计费', '请求', '输入', '缓存命中', '输出'];
    const detailRows = report.rows.map(r => [
      r.label,
      r.model,
      r.upstream,
      BILLING_LABELS[r.billing_mode] ?? r.billing_mode,
      r.requests.toLocaleString('en-US'),
      r.tokens.input.toLocaleString('en-US'),
      r.tokens.cache_hit.toLocaleString('en-US'),
      r.tokens.output.toLocaleString('en-US'),
    ]);
    stdout(formatTable(detailHeaders, detailRows));
  }

  stdout('单位：tokens。输入不含缓存命中；输出包含思考，避免重复计算。');
  if (report.totals.requests_without_usage > 0) {
    stdout(`有 ${report.totals.requests_without_usage} 个上游请求未报告 token，未计入以上 token 数。`);
  }
}

function printCostReport(report, stdout) {
  stdout(`范围：${Object.keys(report.period).length ? JSON.stringify(report.period) : '全部累计'}；时区：${report.timezone}；单位：tokens / USD`);
  if (report.pricing.length > 0) {
    stdout(`价格表：${report.pricing.map(p => `${p.profile} (核对日 ${p.verified_at})`).join(', ')}`);
  }
  if (report.hourly_coverage && report.period.hour) {
    stdout(`小时统计启用时间：${report.hourly_coverage.started_at}`);
    if (report.hourly_coverage.complete !== true) {
      stdout('该小时历史不完整：以下仅为启用小时统计后已记录的部分，无法还原此前消耗。');
    }
  }

  const rowHeaders = ['Client', '模型', '上游', '计费', '输入', '缓存命中', '输出', '已知按量费', '状态'];
  const tableRows = report.rows.map(r => {
    const isPayg = r.billing_mode === 'payg';
    const costText = isPayg
      ? (r.pricing_complete ? formatMoney(r._knownCostBigInt.total) : `${formatMoney(r._knownCostBigInt.total)}*`)
      : '-';
    const statusText = !r.usage_complete && r.billing_mode !== 'unrouted'
      ? `${STATUS_LABELS[r.status] ?? r.status}(缺${r.requests_without_usage}次用量)`
      : (STATUS_LABELS[r.status] ?? r.status);
    return [
      r.label,
      r.model,
      r.upstream,
      BILLING_LABELS[r.billing_mode] ?? r.billing_mode,
      r.tokens.input.toLocaleString('en-US'),
      r.tokens.cache_hit.toLocaleString('en-US'),
      r.tokens.output.toLocaleString('en-US'),
      costText,
      statusText,
    ];
  });
  stdout(formatTable(rowHeaders, tableRows));
  stdout('');

  const summaryHeaders = ['Client', 'PAYG 已知费用', 'PAYG 估算合计', '订阅消耗 Token', '免费层 Token'];
  const summaryRows = [...report.clients, report.totals].map(item => [
    item.label,
    formatMoney(item.payg._knownCostBigInt.total),
    item.payg.pricing_complete ? formatMoney(item.payg._knownCostBigInt.total) : '未定价',
    (item.subscription.tokens.input + item.subscription.tokens.cache_hit + item.subscription.tokens.output).toLocaleString('en-US'),
    (item.free.tokens.input + item.free.tokens.cache_hit + item.free.tokens.output).toLocaleString('en-US'),
  ]);
  stdout(formatTable(summaryHeaders, summaryRows));

  if (!report.totals.payg.pricing_complete) {
    stdout('注(*)：未定价的按量(PAYG)模型或日期未按零元处理；已知费用仅为已能计算部分。');
  }
  if (report.totals.requests_without_usage > 0) {
    stdout(`另有 ${report.totals.requests_without_usage} 个上游请求未报告 token，费用未包含。`);
  }
  stdout('订阅(subscription)与免费(free)上游仅统计 token，不触发缺价告警，也不计入按量(PAYG)费用合计。');
  stdout('价格快照不会自动联网更新；费率变化后请更新 config/pricing/*.json 或使用 --prices 指定新文件。');
}

export function runUsageCLI(argv = process.argv.slice(2), {
  env = process.env,
  stdout = s => process.stdout.write(`${s}\n`),
  stderr = s => process.stderr.write(`${s}\n`),
} = {}) {
  let options;
  let period;
  try {
    options = parseArgs({
      args: argv,
      options: {
        date: { type: 'string' },
        month: { type: 'string' },
        hour: { type: 'string' },
        client: { type: 'string' },
        key: { type: 'string' },
        model: { type: 'string' },
        upstream: { type: 'string' },
        nonzero: { type: 'boolean', default: false },
        json: { type: 'boolean', default: false },
        cost: { type: 'boolean', default: false },
        prices: { type: 'string' },
      },
      strict: true,
    }).values;
    if (['date', 'month', 'hour'].filter(name => options[name] !== undefined).length > 1) {
      throw new Error('Specify at most one of --date, --month, or --hour');
    }
    period = options.date !== undefined ? usagePeriod(`/v1/usage?date=${encodeURIComponent(options.date)}`)
      : options.month !== undefined ? usagePeriod(`/v1/usage?month=${encodeURIComponent(options.month)}`)
      : options.hour !== undefined ? usagePeriod(`/v1/usage?hour=${encodeURIComponent(options.hour)}`)
      : {};
    if (!period) throw new Error('Invalid period format');
  } catch {
    stderr('Usage: node src/usage-cli.mjs [--date YYYY-MM-DD | --month YYYY-MM | --hour YYYY-MM-DDTHH] [--client ID] [--model MODEL] [--upstream SLOT] [--nonzero] [--cost] [--prices PATH] [--json]');
    return 1;
  }

  let store;
  try {
    const config = loadConfig(env, { requireClientKeys: false });
    store = new UsageStore(config.usageDb, { timezone: config.usageTimezone, readOnly: true });
    const clientFilter = options.client ?? options.key ?? null;
    const selected = clientFilter
      ? config.clients.filter(c => c.clientId === clientFilter || c.label === clientFilter)
      : config.clients;
    if (clientFilter && selected.length === 0) {
      throw new Error(`没有匹配的客户端：${clientFilter}`);
    }

    const snapshot = store.queryDetailed({
      clientIds: selected.map(c => c.clientId),
      period,
      model: options.model ?? null,
      upstream: options.upstream ?? null,
    });

    const report = buildCostReport({
      snapshot,
      clients: config.clients,
      upstreams: config.upstreams,
      pricingDir: config.pricingDir,
      overridePricesPath: options.cost ? (options.prices ?? null) : null,
      period,
      clientFilter,
      modelFilter: options.model ?? null,
      upstreamFilter: options.upstream ?? null,
      nonzero: options.nonzero,
    });

    if (options.json) {
      stdout(JSON.stringify(stripInternalBigInts(report), null, 2));
    } else if (options.cost) {
      printCostReport(report, stdout);
    } else {
      printTokenReport(report, stdout);
    }
    return 0;
  } catch (err) {
    stderr(`查询失败：${err.message}`);
    return 1;
  } finally {
    store?.close();
  }
}

if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) {
  process.exitCode = runUsageCLI();
}

#!/usr/bin/env python3
"""Read per-key/per-model Bridge usage and estimate costs without model calls."""
import argparse
from datetime import date, datetime, timezone
from decimal import Decimal, InvalidOperation
import json
import os
from pathlib import Path
import re
import subprocess
import sys
import unicodedata

DEFAULT_PRICES = Path(__file__).resolve().parents[1] / 'config/pricing/gcp-global-standard.json'
PARTS = ('input', 'cache_hit', 'output')

# This runs inside the existing container. Only counts, aliases and stable key IDs
# leave the container; credentials are used only to resolve the current aliases.
NODE_QUERY = r'''
import { loadConfig } from './src/config.mjs';
import { UsageStore, usageKeyId } from './src/usage.mjs';
const period = JSON.parse(process.argv[2]);
const config = loadConfig();
const store = new UsageStore(config.usageDb, { timezone: config.usageTimezone, readOnly: true });
try {
  const conditions = ['key_id = ?'];
  if (period.date) conditions.push('day = ?');
  if (period.month) conditions.push('day LIKE ?');
  if (period.hour && !store.hourlyStartedAt) throw new Error('Hourly usage has not been enabled');
  if (period.hour) conditions.push(period.hour.length > 13 ? 'local_hour = ?' : 'substr(local_hour, 1, 13) = ?');
  const table = period.hour ? 'usage_hourly' : 'usage';
  const statement = store.db.prepare(`SELECT day, model, route, requests, upstream_requests, usage_reports,
    input_tokens, cached_input_tokens, output_tokens, reasoning_output_tokens, total_tokens
    FROM ${table} WHERE ${conditions.join(' AND ')} ORDER BY day, model, route`);
  store.db.exec('BEGIN');
  const keys = config.bridgeClients.map(client => {
    const args = [usageKeyId(client.key)];
    if (period.date) args.push(period.date);
    if (period.month) args.push(period.month + '-%');
    if (period.hour) args.push(period.hour);
    return { key_name: client.name, label: client.label, key_id: usageKeyId(client.key),
      allowed_models: client.allowedModels ?? config.models, rows: statement.all(...args) };
  });
  store.db.exec('COMMIT');
  console.log(JSON.stringify({ started_at: store.startedAt, timezone: store.timezone, keys,
    hourly_coverage: period.hour ? store.hourlyCoverage(period) : null }));
} catch { console.error('Unable to query the usage database.'); process.exitCode = 1; }
finally { store.close(); }
'''


def iso_date(value):
    if not re.fullmatch(r'\d{4}-\d{2}-\d{2}', value):
        raise ValueError('日期须为 YYYY-MM-DD')
    return date.fromisoformat(value)


def iso_hour(value):
    if not re.fullmatch(r'\d{4}-\d{2}-\d{2}T([01]\d|2[0-3])(?:[+-](?:0\d|1[0-3]):[0-5]\d|[+-]14:00)?', value):
        raise ValueError('小时须为 YYYY-MM-DDTHH，可附加 +01:00 等时区偏移')
    iso_date(value[:10])
    return value


def load_prices(path):
    data = json.loads(Path(path).read_text())
    if data.get('currency') != 'USD' or data.get('unit_tokens') != 1000000:
        raise ValueError('价格文件必须使用 USD / 每百万 token')
    if data.get('location') != 'global' or data.get('tier') != 'standard':
        raise ValueError('当前脚本仅支持 Global Standard 价格')
    iso_date(data['verified_at'])
    if not isinstance(data.get('models'), dict):
        raise ValueError('价格文件缺少 models')
    parsed = {}
    for model, periods in data['models'].items():
        if not re.fullmatch(r'[a-z0-9][a-z0-9._-]*/[a-zA-Z0-9][a-zA-Z0-9._-]*', model) or not periods:
            raise ValueError('价格文件模型 ID 或价格区间无效')
        entries = []
        for item in periods:
            start = iso_date(item['from'])
            end = iso_date(item['until']) if item.get('until') else None
            rates = {part: Decimal(str(item[part])) for part in PARTS}
            if (end is not None and end <= start) or any(not n.is_finite() or n < 0 for n in rates.values()):
                raise ValueError('价格区间或单价无效')
            entries.append({'from': start, 'until': end, 'rates': rates})
        entries.sort(key=lambda item: item['from'])
        for previous, current in zip(entries, entries[1:]):
            if previous['until'] is None or current['from'] < previous['until']:
                raise ValueError('价格区间重叠：' + model)
        parsed[model] = entries
    return data, parsed


def rate_for(prices, model, day):
    day = iso_date(day)
    for entry in prices.get(model, []):
        if entry['from'] <= day and (entry['until'] is None or day < entry['until']):
            return entry['rates']
    return None


def query_usage(container, period):
    command = ['docker', 'exec', '-i', '-w', '/app', container,
               'node', '--input-type=module', '-', json.dumps(period)]
    result = subprocess.run(command, input=NODE_QUERY, text=True, capture_output=True, timeout=30)
    if result.returncode:
        raise RuntimeError('读取用量失败；请检查 Docker 权限、容器名、数据库及 Bridge 版本')
    return json.loads(result.stdout)


def token_parts(row):
    fields = ('input_tokens', 'cached_input_tokens', 'output_tokens', 'reasoning_output_tokens', 'total_tokens')
    if any(type(row.get(field)) is not int or row[field] < 0 for field in fields):
        raise ValueError('数据库 token 计数无效')
    added_reasoning = min(row['reasoning_output_tokens'], max(row['total_tokens'] - row['input_tokens'] - row['output_tokens'], 0))
    return {'input': max(row['input_tokens'] - row['cached_input_tokens'], 0),
            'cache_hit': row['cached_input_tokens'], 'output': row['output_tokens'] + added_reasoning}


def empty_row(key, model):
    return {'key_name': key['key_name'], 'label': key['label'], 'model': model,
            'requests': 0, 'upstream_requests': 0, 'usage_reports': 0,
            'tokens': dict.fromkeys(PARTS, 0), 'known_cost_usd': dict.fromkeys(PARTS, Decimal(0)),
            'unpriced_days': set(), 'rates_applied': set()}


def finalize(row):
    row['known_cost_usd']['total'] = sum(row['known_cost_usd'][part] for part in PARTS)
    row['requests_without_usage'] = row['upstream_requests'] - row['usage_reports']
    row['pricing_complete'] = not row['unpriced_days']
    row['usage_complete'] = row['requests_without_usage'] == 0
    row['estimated_cost_usd'] = row['known_cost_usd']['total'] if row['pricing_complete'] else None
    row['unpriced_days'] = sorted(row['unpriced_days'])
    row['rates_applied'] = [{'input': rates[0], 'cache_hit': rates[1], 'output': rates[2]}
                            for rates in sorted(row['rates_applied'])]
    return row


def aggregate(rows, label):
    known = {part: sum((row['known_cost_usd'][part] for row in rows), Decimal(0)) for part in (*PARTS, 'total')}
    pricing_complete = all(row['pricing_complete'] for row in rows)
    return {'label': label, 'tokens': {part: sum(row['tokens'][part] for row in rows) for part in PARTS},
            'known_cost_usd': known, 'estimated_cost_usd': known['total'] if pricing_complete else None,
            'pricing_complete': pricing_complete, 'usage_complete': all(row['usage_complete'] for row in rows),
            'requests_without_usage': sum(row['requests_without_usage'] for row in rows)}


def build_report(snapshot, price_metadata, prices, period=None, key_filter=None, model_filter=None, nonzero=False):
    keys = [key for key in snapshot['keys'] if key_filter is None or key_filter in (key['label'], key['key_name'])]
    if not keys:
        raise ValueError('没有匹配的 Key 名称')
    output = []
    key_totals = []
    for key in keys:
        models = set(key['allowed_models']) | {row['model'] for row in key['rows']}
        if model_filter is not None:
            models &= {model_filter}
        grouped = {model: empty_row(key, model) for model in sorted(models)}
        for stored in key['rows']:
            if stored['model'] not in grouped:
                continue
            row = grouped[stored['model']]
            tokens = token_parts(stored)
            for field in ('requests', 'upstream_requests', 'usage_reports'):
                row[field] += stored[field]
            for part in PARTS:
                row['tokens'][part] += tokens[part]
            rates = rate_for(prices, stored['model'], stored['day'])
            if rates is None:
                if any(tokens.values()): row['unpriced_days'].add(stored['day'])
                continue
            row['rates_applied'].add(tuple(rates[part] for part in PARTS))
            for part in PARTS:
                row['known_cost_usd'][part] += Decimal(tokens[part]) * rates[part] / 1000000
        finished = [finalize(row) for row in grouped.values()]
        key_totals.append(aggregate(finished, key['label']))
        output.extend(row for row in finished if not nonzero or any(row['tokens'].values()))
    if model_filter and not any(model_filter in (set(key['allowed_models']) | {row['model'] for row in key['rows']}) for key in keys):
        raise ValueError('没有匹配的模型 ID')
    return {'generated_at': datetime.now(timezone.utc).isoformat(), 'started_at': snapshot['started_at'],
            'timezone': snapshot['timezone'], 'period': period or {}, 'currency': 'USD',
            'hourly_coverage': snapshot.get('hourly_coverage'),
            'pricing': {name: price_metadata.get(name) for name in ('verified_at', 'location', 'tier', 'unit_tokens', 'sources', 'notes')},
            'rows': output, 'keys': key_totals, 'totals': aggregate(key_totals, '全部')}


def money(value):
    if value is None:
        return '未定价'
    if 0 < value < Decimal('0.000001'):
        return '<$0.000001'
    return f'${value:.6f}'


def print_table(headers, rows):
    def width(value):
        return sum(2 if unicodedata.east_asian_width(char) in ('W', 'F') else 1 for char in str(value))
    widths = [max(width(row[i]) for row in [headers, *rows]) for i in range(len(headers))]
    for row in [headers, *rows]:
        print(' | '.join(str(value) + ' ' * (widths[i] - width(value)) for i, value in enumerate(row)))


def print_report(report):
    print(f"范围：{report['period'] or '全部累计'}；时区：{report['timezone']}；单位：tokens / USD")
    print(f"价格：Global Standard，每百万 token；核对日期：{report['pricing']['verified_at']}")
    coverage = report.get('hourly_coverage')
    if coverage:
        print(f"小时统计启用时间：{coverage['started_at']}")
        if coverage['complete'] is not True:
            print('该小时历史不完整：以下仅为启用小时统计后已记录的部分，无法还原此前消耗。')
    rows = []
    for row in report['rows']:
        status = '未定价' if not row['pricing_complete'] else '小时历史不完整' if coverage and coverage['complete'] is not True else f"缺{row['requests_without_usage']}次用量" if not row['usage_complete'] else '已估算'
        costs = row['known_cost_usd'] if row['pricing_complete'] else dict.fromkeys((*PARTS, 'total'))
        rows.append([row['label'], row['model'], *(f'{row["tokens"][part]:,}' for part in PARTS),
                     *(money(costs[part]) for part in PARTS), money(row['estimated_cost_usd']), status])
    print_table(['Key', '模型', '输入', '缓存命中', '输出', '输入费', '缓存费', '输出费', '合计', '状态'], rows)
    print()
    print_table(['Key', '已知费用 USD', '估算合计 USD'],
                [[row['label'], money(row['known_cost_usd']['total']), money(row['estimated_cost_usd'])] for row in [*report['keys'], report['totals']]])
    if not report['totals']['pricing_complete']:
        print('未定价的模型或日期未按零元处理；已知费用只是已能计算的部分。')
    if report['totals']['requests_without_usage']:
        print(f"另有 {report['totals']['requests_without_usage']} 个上游请求未报告 token，费用未包含。")
    print('输入不含缓存；输出包含思考且不重复累计。估算不含税费、额外工具费用及账户专属抵扣。')
    print('价格文件不会自动更新；价格变化后请更新文件或使用 --prices 指定新价格表。')


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__)
    group = parser.add_mutually_exclusive_group()
    group.add_argument('--date', help='统计日 YYYY-MM-DD')
    group.add_argument('--month', help='统计月 YYYY-MM')
    group.add_argument('--hour', help='统计小时 YYYY-MM-DDTHH，使用数据库时区')
    parser.add_argument('--key', help='Key 显示名称或环境变量名')
    parser.add_argument('--model', help='完整模型 ID')
    parser.add_argument('--nonzero', action='store_true', help='仅展示有 token 的模型行')
    parser.add_argument('--json', action='store_true', help='输出 JSON；金额为精确十进制字符串')
    parser.add_argument('--prices', type=Path, default=DEFAULT_PRICES, help='替换价格文件')
    parser.add_argument('--container', default=os.environ.get('BRIDGE_CONTAINER', 'gcp-llm-bridge'))
    args = parser.parse_args(argv)
    period = {}
    try:
        if not re.fullmatch(r'[A-Za-z0-9][A-Za-z0-9_.-]*', args.container):
            raise ValueError('容器名称无效')
        if args.date is not None:
            iso_date(args.date)
            period['date'] = args.date
        if args.month is not None:
            if not re.fullmatch(r'\d{4}-(0[1-9]|1[0-2])', args.month):
                raise ValueError('月份须为 YYYY-MM')
            period['month'] = args.month
        if args.hour is not None:
            period['hour'] = iso_hour(args.hour)
        metadata, prices = load_prices(args.prices)
        report = build_report(query_usage(args.container, period), metadata, prices, period,
                              args.key, args.model, args.nonzero)
    except (ValueError, KeyError, TypeError, InvalidOperation, OSError, RuntimeError, subprocess.TimeoutExpired) as error:
        parser.exit(1, f'查询失败：{error}\n')
    if args.json:
        print(json.dumps(report, ensure_ascii=False, indent=2, default=lambda value: format(value, 'f') if isinstance(value, Decimal) else str(value)))
    else:
        print_report(report)
    return 0


if __name__ == '__main__':
    sys.exit(main())

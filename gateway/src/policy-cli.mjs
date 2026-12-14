import { parseArgs } from 'node:util';
import { pathToFileURL } from 'node:url';
import { loadConfig } from './config.mjs';
import { createPolicy } from './policy.mjs';

function charWidth(ch) {
  const cp = ch.codePointAt(0);
  if (
    (cp >= 0x1100 && cp <= 0x115f) ||
    cp === 0x2329 || cp === 0x232a ||
    (cp >= 0x2e80 && cp <= 0x303e) ||
    (cp >= 0x3040 && cp <= 0x3247) ||
    (cp >= 0x3250 && cp <= 0x4dbf) ||
    (cp >= 0x4e00 && cp <= 0xa4cf) ||
    (cp >= 0xa960 && cp <= 0xa97f) ||
    (cp >= 0xac00 && cp <= 0xd7ff) ||
    (cp >= 0xf900 && cp <= 0xfaff) ||
    (cp >= 0xfe10 && cp <= 0xfe19) ||
    (cp >= 0xfe30 && cp <= 0xfe6f) ||
    (cp >= 0xff01 && cp <= 0xff60) ||
    (cp >= 0xffe0 && cp <= 0xffe6) ||
    (cp >= 0x20000 && cp <= 0x3ffff)
  ) {
    return 2;
  }
  return 1;
}

export function displayWidth(value) {
  let w = 0;
  for (const ch of String(value)) w += charWidth(ch);
  return w;
}

export function formatTable(headers, rows) {
  const widths = headers.map((header, i) => Math.max(displayWidth(header), ...rows.map(r => displayWidth(r[i]))));
  return [headers, ...rows]
    .map(row => row.map((cell, i) => {
      const s = String(cell);
      return s + ' '.repeat(Math.max(0, widths[i] - displayWidth(s)));
    }).join(' | '))
    .join('\n');
}

export function runPolicyCLI(argv = process.argv.slice(2), { env = process.env, stdout = s => process.stdout.write(`${s}\n`), stderr = s => process.stderr.write(`${s}\n`) } = {}) {
  let options;
  try {
    options = parseArgs({
      args: argv,
      options: {
        client: { type: 'string' },
        json: { type: 'boolean', default: false },
      },
      strict: true,
    }).values;
  } catch {
    stderr('Usage: node src/policy-cli.mjs [--client CLIENT_ID] [--json]');
    return 1;
  }

  let config;
  try {
    config = loadConfig(env, { requireClientKeys: false });
  } catch (err) {
    stderr(`Configuration error: ${err.message}`);
    return 1;
  }

  const policy = createPolicy(config);
  const rows = policy.policyMatrix(options.client ?? null);
  if (options.client && rows.length === 0) {
    stderr(`No routes matched client "${options.client}".`);
    return 1;
  }

  if (options.json) {
    stdout(JSON.stringify({
      upstreams: config.upstreamOrder.map(slot => config.upstreams.get(slot)),
      routes: rows,
    }, null, 2));
    return 0;
  }

  const headers = ['Client', 'Label', 'Personal', 'SearchModel', 'Match', 'Upstream', 'Protocol', 'Visibility', 'Billing', 'Fallback'];
  const tableRows = rows.map(r => [
    r.client_id,
    r.label,
    r.allow_personal ? 'yes' : 'no',
    r.search_model ?? '-',
    r.match,
    r.upstream,
    r.protocol,
    r.visibility,
    r.pricing ? `${r.billing_mode}:${r.pricing}` : r.billing_mode,
    r.fallback ?? '-',
  ]);
  stdout(formatTable(headers, tableRows));
  return 0;
}

if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) {
  process.exitCode = runPolicyCLI();
}

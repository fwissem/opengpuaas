// axe-core over the portal's rendered pages (decision 43), tests only.
//
//   node test/a11y/run.mjs <dir> --browser <chromium executable> [--node-modules <dir>]
//
// Every .html file of <dir> is opened from the disk in a headless browser;
// its theme is the one the file carries (the render helper writes each page
// as -dark and -light, the root with or without pf-v6-theme-dark), and the
// browser's colour scheme is set to match. axe.min.js beside this script is
// injected, the violations are collected into <dir>/a11y-report.json and a
// summary by impact is printed. Exit 0 without a critical or serious
// violation, 1 with one, 2 when the tooling fails. Playwright comes from
// --node-modules, else NODE_PATH, else the usual resolution; it is never
// vendored.
import { readdir, writeFile } from 'node:fs/promises';
import { createRequire } from 'node:module';
import path from 'node:path';
import { fileURLToPath, pathToFileURL } from 'node:url';

const impacts = ['critical', 'serious', 'moderate', 'minor'];

function parseArgs(argv) {
  const opts = { dir: undefined, browser: undefined, modules: process.env.NODE_PATH };
  for (let i = 0; i < argv.length; i++) {
    if (argv[i] === '--browser') opts.browser = argv[++i];
    else if (argv[i] === '--node-modules') opts.modules = argv[++i];
    else opts.dir = argv[i];
  }
  if (!opts.dir || !opts.browser) {
    throw new Error('usage: node run.mjs <dir> --browser <path> [--node-modules <dir>]');
  }
  return opts;
}

function loadPlaywright(modules) {
  const require = createRequire(import.meta.url);
  try {
    return require(modules ? path.join(modules, 'playwright') : 'playwright');
  } catch (err) {
    throw new Error(`playwright is not installed (${modules || 'no --node-modules, no NODE_PATH'}): ${err.message}`);
  }
}

async function check(browser, file, theme, axePath) {
  const page = await browser.newPage({ colorScheme: theme });
  try {
    await page.goto(pathToFileURL(file).href, { waitUntil: 'load' });
    await page.addScriptTag({ path: axePath });
    const result = await page.evaluate(() => window.axe.run(document, { resultTypes: ['violations'] }));
    return result.violations.map((v) => ({
      id: v.id,
      impact: v.impact,
      help: v.help,
      helpUrl: v.helpUrl,
      nodes: v.nodes.map((n) => ({ target: n.target, html: n.html })),
    }));
  } finally {
    await page.close();
  }
}

function summarize(pages) {
  const byImpact = Object.fromEntries(impacts.map((i) => [i, 0]));
  const rules = {};
  for (const p of pages) {
    for (const v of p.violations) {
      byImpact[v.impact] = (byImpact[v.impact] || 0) + 1;
      const r = (rules[v.id] ||= { impact: v.impact, help: v.help, pages: 0, nodes: 0 });
      r.pages++;
      r.nodes += v.nodes.length;
    }
  }
  const lines = [];
  for (const impact of impacts) {
    lines.push(`${impact}: ${byImpact[impact]}`);
    for (const [id, r] of Object.entries(rules).filter(([, r]) => r.impact === impact).sort((a, b) => b[1].pages - a[1].pages)) {
      lines.push(`  ${id}: ${r.pages} pages, ${r.nodes} nodes (${r.help})`);
    }
  }
  return { byImpact, text: lines.join('\n') };
}

async function main() {
  const opts = parseArgs(process.argv.slice(2));
  const { chromium } = loadPlaywright(opts.modules);
  const axePath = path.join(path.dirname(fileURLToPath(import.meta.url)), 'axe.min.js');
  const files = (await readdir(opts.dir)).filter((f) => f.endsWith('.html')).sort();
  if (files.length === 0) throw new Error(`no .html file in ${opts.dir}`);
  const browser = await chromium.launch({ executablePath: opts.browser, headless: true, args: ['--disable-gpu'] });
  const pages = [];
  try {
    for (const f of files) {
      const theme = f.endsWith('-light.html') ? 'light' : 'dark';
      pages.push({ page: f, theme, violations: await check(browser, path.join(opts.dir, f), theme, axePath) });
    }
  } finally {
    await browser.close();
  }
  const { byImpact, text } = summarize(pages);
  const report = path.join(opts.dir, 'a11y-report.json');
  await writeFile(report, JSON.stringify({ browser: opts.browser, pages: files.length, summary: byImpact, results: pages }, null, 1));
  console.log(`${files.length} pages checked, report ${report}\n${text}`);
  return byImpact.critical + byImpact.serious > 0 ? 1 : 0;
}

main().then(
  (code) => process.exit(code),
  (err) => {
    console.error(`a11y: ${err.message}`);
    process.exit(2);
  },
);

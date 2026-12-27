// The scripted browser suite of the portal's user and admin journeys
// (docs/test-workflows.md), tests only.
//
//   node test/workflows/run.mjs --base https://<portal host> --browser <chromium executable> \
//        --out <dir> [--node-modules <dir>] [--journey ID[,ID]] [--fixtures <json file>] \
//        [--host-rules "MAP *.apps.example.com 10.0.0.1"] [--axe-fail critical,serious]
//
// Environment (never printed, never written to the report):
//   WF_USER_TEAM   the team user's name       WF_USER_ADMIN  the administrator's name
//   WF_PASSWORD    the shared password        WF_IDP         identity provider to pick (default htpasswd)
//
// Writes <out>/workflows-report.json (per journey: persona, status, failing
// step, check failures, every axe finding) and a screenshot per journey end
// and per failure. Exit 0 when every journey passes, 1 when one fails, 2 when
// the tooling fails (Playwright, the browser, a login, an unknown journey).
// Playwright comes from --node-modules, else NODE_PATH, else the usual
// resolution; it is never vendored. The portal's certificate is not checked
// (the lab router's is self-signed): this runner is for test clusters only.
import { mkdir, readdir, readFile, writeFile } from 'node:fs/promises';
import { createRequire } from 'node:module';
import path from 'node:path';
import { fileURLToPath, pathToFileURL } from 'node:url';
import { Checker, JourneyFailure, Skipped } from './lib/checks.mjs';
import { login, ToolingError } from './lib/login.mjs';

const here = path.dirname(fileURLToPath(import.meta.url));
const PERSONAS = { team: 'WF_USER_TEAM', admin: 'WF_USER_ADMIN' };
const JOURNEY_TIMEOUT_MS = 15 * 60_000;

function parseArgs(argv) {
  const opts = { modules: process.env.NODE_PATH, journeys: [], axeFail: ['critical', 'serious'] };
  for (let i = 0; i < argv.length; i++) {
    const next = () => argv[++i];
    switch (argv[i]) {
      case '--base': opts.base = next().replace(/\/+$/, ''); break;
      case '--browser': opts.browser = next(); break;
      case '--node-modules': opts.modules = next(); break;
      case '--journey': opts.journeys = next().split(',').filter(Boolean); break;
      case '--out': opts.out = next(); break;
      case '--fixtures': opts.fixtures = next(); break;
      case '--host-rules': opts.hostRules = next(); break;
      case '--axe-fail': opts.axeFail = next().split(',').filter(Boolean); break;
      default: throw new ToolingError(`unknown argument ${argv[i]}`);
    }
  }
  if (!opts.base || !opts.browser || !opts.out) {
    throw new ToolingError('usage: node run.mjs --base <https://host> --browser <path> --out <dir> [--node-modules <dir>] [--journey ID[,ID]] [--fixtures <json>]');
  }
  return opts;
}

function loadPlaywright(modules) {
  const require = createRequire(import.meta.url);
  try {
    return require(modules ? path.join(modules, 'playwright') : 'playwright');
  } catch (err) {
    throw new ToolingError(`playwright is not installed (${modules || 'no --node-modules, no NODE_PATH'}): ${err.message}`);
  }
}

async function loadJourneys(only) {
  const dir = path.join(here, 'journeys');
  const all = [];
  for (const f of (await readdir(dir)).filter((n) => n.endsWith('.mjs')).sort()) {
    all.push(...(await import(pathToFileURL(path.join(dir, f)).href)).journeys);
  }
  const unknown = only.filter((id) => !all.some((j) => j.id === id));
  if (unknown.length) throw new ToolingError(`unknown journey ${unknown.join(', ')}; known: ${all.map((j) => j.id).join(', ')}`);
  return only.length ? all.filter((j) => only.includes(j.id)) : all;
}

// The secrets the report and the console must not carry.
const secrets = () => [...Object.values(PERSONAS).map((k) => process.env[k]), process.env.WF_PASSWORD].filter((s) => s && s.length >= 3);
// Longest first (a name inside another), each also as it reads inside JSON.
const redact = (text) =>
  secrets()
    .sort((a, b) => b.length - a.length)
    .flatMap((s) => [s, JSON.stringify(s).slice(1, -1)])
    .reduce((t, s) => (s ? t.split(s).join('***') : t), text);

async function runJourney(j, { contexts, opts, fixtures, axeSource }) {
  const started = Date.now();
  const result = { id: j.id, persona: j.persona, status: 'pass', failingStep: null, error: null, failures: [], axe: [], notes: [], screenshots: [] };
  if (j.skip) return { ...result, status: 'skipped', error: j.skip, durationMs: 0 };
  const missing = (j.needs ?? []).filter((k) => !fixtures[k]);
  if (missing.length) {
    return { ...result, status: 'fail', error: `missing fixture ${missing.join(', ')}`, durationMs: 0 };
  }
  // An isolated journey ends or breaks its session: it gets a context of its own.
  const context = await contexts.get(j.persona, j.isolated);
  const page = await context.newPage();
  page.setDefaultTimeout(20_000);
  const w = new Checker({ page, base: opts.base, axeSource, axeFail: opts.axeFail, journeyId: j.id, outDir: opts.out, fixtures, relogin: () => contexts.signIn(context, j.persona) });
  try {
    await Promise.race([
      j.run(w),
      new Promise((_, reject) => setTimeout(() => reject(new Error(`the journey took longer than ${JOURNEY_TIMEOUT_MS / 60_000} minutes`)), JOURNEY_TIMEOUT_MS).unref()),
    ]);
  } catch (err) {
    if (err instanceof Skipped) {
      result.status = 'skipped';
      result.error = err.message;
    } else if (!(err instanceof JourneyFailure)) {
      w.record('error', String(err.message).split('\n')[0].slice(0, 300));
      result.error = String(err.message).split('\n')[0].slice(0, 300);
    }
  }
  await w.finish();
  await page.close().catch(() => {});
  Object.assign(result, { failures: w.failures, axe: w.axeResults, notes: w.notes, screenshots: w.screenshots, durationMs: Date.now() - started });
  if (w.failures.length) Object.assign(result, { status: 'fail', failingStep: w.failures[0].step });
  if (j.isolated) await context.close().catch(() => {});
  return result;
}

async function main() {
  const opts = parseArgs(process.argv.slice(2));
  await mkdir(opts.out, { recursive: true });
  const report = { browser: path.basename(opts.browser), base: opts.base, startedAt: new Date().toISOString(), journeys: [], error: null };
  const write = () => writeFile(path.join(opts.out, 'workflows-report.json'), redact(JSON.stringify(report, null, 1)));
  let browser;
  try {
    const journeys = await loadJourneys(opts.journeys);
    const fixtures = opts.fixtures ? JSON.parse(await readFile(opts.fixtures, 'utf8')) : {};
    const axeSource = await readFile(path.join(here, '..', 'a11y', 'axe.min.js'), 'utf8');
    for (const k of new Set(journeys.map((j) => PERSONAS[j.persona]))) {
      if (!process.env[k]) throw new ToolingError(`${k} is not set`);
    }
    if (!process.env.WF_PASSWORD) throw new ToolingError('WF_PASSWORD is not set');
    const { chromium } = loadPlaywright(opts.modules);
    const args = ['--disable-gpu', ...(opts.hostRules ? [`--host-resolver-rules=${opts.hostRules}`] : [])];
    browser = await chromium.launch({ executablePath: opts.browser, headless: true, args }).catch((err) => {
      throw new ToolingError(`the browser did not start: ${String(err.message).split('\n')[0]}`);
    });
    // One context per persona, signed in on first use.
    const cache = new Map();
    const newContext = () => browser.newContext({ ignoreHTTPSErrors: true, colorScheme: 'dark', acceptDownloads: true, viewport: { width: 1280, height: 900 } });
    const contexts = {
      signIn: (context, persona) => login({ context, base: opts.base, user: process.env[PERSONAS[persona]], password: process.env.WF_PASSWORD, idp: process.env.WF_IDP || 'htpasswd' }),
      async get(persona, isolated) {
        if (isolated) {
          const context = await newContext();
          await this.signIn(context, persona);
          return context;
        }
        if (!cache.has(persona)) {
          const context = await newContext();
          await this.signIn(context, persona);
          cache.set(persona, context);
        }
        return cache.get(persona);
      },
    };
    for (const j of journeys) {
      const r = await runJourney(j, { contexts, opts, fixtures, axeSource });
      report.journeys.push(r);
      console.log(redact(`${r.status.toUpperCase()} ${r.id} (${r.persona})${r.failingStep ? `, first failure at "${r.failingStep}"` : ''}`));
      for (const f of r.failures.slice(0, 8)) console.log(redact(`  [${f.check}${f.finding ? ' ' + f.finding : ''}] ${f.step}: ${f.message}`));
    }
  } catch (err) {
    if (!(err instanceof ToolingError)) throw err;
    report.error = err.message;
    console.error(redact(`workflows: ${err.message}`));
    await write();
    return 2;
  } finally {
    await browser?.close();
  }
  await write();
  const failed = report.journeys.filter((j) => j.status === 'fail').length;
  console.log(`${report.journeys.length} journeys, ${failed} failed, ${report.journeys.filter((j) => j.status === 'skipped').length} skipped, report ${path.join(opts.out, 'workflows-report.json')}`);
  return failed ? 1 : 0;
}

main().then(
  (code) => process.exit(code),
  (err) => {
    console.error(redact(`workflows: ${err instanceof ToolingError ? err.message : err.stack}`));
    process.exit(2);
  },
);

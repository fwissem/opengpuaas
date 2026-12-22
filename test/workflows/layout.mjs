// Measures the portal's rendered pages in a browser, tests only. It judges
// nothing: internal/portal/layout_test.go holds the measurements to
// internal/portal/testdata/layout.json.
//
//   node test/workflows/layout.mjs <dir> --browser <chromium executable> --node-modules <dir>
//
// <dir> holds each page twice, NAME-light.html and NAME-dark.html, as
// writePages (render_test.go) leaves them. Written to <dir>/layout-report.json:
//
//   screens  the height of each page at 1366 x 768, in screens
//   faults   one stable line per fault: text outside its table cell, a word
//            broken in two, a page that scrolls sideways (at each width of
//            WIDTHS), text under the contrast axe-core asks for (both
//            themes), a menu icon without its name
//
// Exit 0 when every page is measured, 2 when the tooling fails.
import { readdir, writeFile } from 'node:fs/promises';
import { createRequire } from 'node:module';
import path from 'node:path';
import { fileURLToPath, pathToFileURL } from 'node:url';

const SCREEN = { width: 1366, height: 768 };
// Laptop and desktop windows, and 1366 at a browser zoom of 150 %.
const WIDTHS = [SCREEN.width, 1280, 1440, 910];
// The menu folded by its button, and as the rail a narrow window gets.
const MENU_WIDTHS = [SCREEN.width, 1093, 910];
const MENU_PAGE = 'root-admin-home-light.html';
const WORKERS = 4;
// The zone whose label is the longest a reader can have ("GMT+5:30").
const CONTEXT = { locale: 'en-GB', timezoneId: 'Asia/Kolkata', viewport: SCREEN };

// layoutFaults runs in the page.
function layoutFaults() {
  const faults = new Set();
  const root = document.documentElement;
  if (root.scrollWidth > root.clientWidth + 1) faults.add('scrolls sideways');
  const rects = (node, from, to) => {
    const range = document.createRange();
    if (from === undefined) range.selectNodeContents(node);
    else {
      range.setStart(node, from);
      range.setEnd(node, to);
    }
    return [...range.getClientRects()].filter((r) => r.width > 1 && r.height > 4);
  };
  for (const cell of document.querySelectorAll('main td, main th')) {
    // A row's open menu is meant to stand over the rows below.
    if (!cell.checkVisibility() || cell.querySelector('.kebab-menu')) continue;
    const box = cell.getBoundingClientRect();
    if (rects(cell).some((r) => r.right > box.right + 3 || r.left < box.left - 3)) {
      const table = cell.closest('table');
      faults.add(`text outside its cell: ${table.id || table.className}, column ${cell.cellIndex + 1}`);
    }
  }
  const walk = document.createTreeWalker(document.querySelector('main') ?? document.body, NodeFilter.SHOW_TEXT);
  while (walk.nextNode()) {
    const node = walk.currentNode;
    if (!node.parentElement.closest('td, th, button, .btn, .label') || !node.parentElement.checkVisibility()) continue;
    // A long name may break; a word of a sentence or a state may not.
    for (const token of node.nodeValue.matchAll(/\S+/g)) {
      if (token[0].length > 24) continue;
      for (const word of token[0].matchAll(/[A-Za-z]{4,}/g)) {
        const at = token.index + word.index;
        if (new Set(rects(node, at, at + word[0].length).map((r) => Math.round(r.top))).size > 1) faults.add(`a broken word: ${word[0]}`);
      }
    }
  }
  return [...faults];
}

// nameShown runs in the page: the name of the menu entry can be read beside
// its icon.
function nameShown(link) {
  const name = link.querySelector('.nav-label')?.textContent.trim();
  const at = link.getBoundingClientRect();
  return Boolean(name) && [...document.querySelectorAll('body *')].some((e) => {
    if (e.textContent.trim() !== name || !e.checkVisibility({ opacityProperty: true, visibilityProperty: true })) return false;
    const r = e.getBoundingClientRect();
    return r.width > 10 && r.height > 8 && getComputedStyle(e).clipPath === 'none' && Math.abs(r.top + r.height / 2 - at.top - at.height / 2) < 20;
  });
}

async function menuFaults(context, file) {
  const faults = [];
  const page = await context.newPage();
  for (const width of MENU_WIDTHS) {
    await page.setViewportSize({ width, height: SCREEN.height });
    await page.goto(file);
    const fold = await page.evaluate(() => document.querySelector('.nav-toggle').getAttribute('aria-expanded') === 'true');
    if (fold) await page.locator('.nav-toggle').click();
    const links = page.locator('#sidebar nav a');
    const count = await links.count();
    if (count < 10) throw new Error(`the administrator's menu has ${count} entries`);
    let hover = 0;
    let focus = 0;
    for (let i = 0; i < count; i++) {
      await links.nth(i).hover();
      hover += await links.nth(i).evaluate(nameShown);
    }
    await page.mouse.move(width - 5, 5);
    await page.locator('.nav-toggle').focus();
    for (let i = 0; i < count; i++) {
      await page.keyboard.press('Tab');
      if (await links.nth(i).evaluate((e) => e === document.activeElement)) focus += await links.nth(i).evaluate(nameShown);
    }
    if (hover < count) faults.push(`menu at ${width}: no name on hover`);
    if (focus < count) faults.push(`menu at ${width}: no name on keyboard focus`);
  }
  await page.close();
  return faults;
}

async function measure(page, dir, name, report) {
  const say = (where, fault) => report.faults.push(`${name}, ${where}: ${fault}`);
  await page.goto(pathToFileURL(path.join(dir, `${name}-light.html`)).href);
  for (const width of WIDTHS) {
    await page.setViewportSize({ width, height: SCREEN.height });
    if (width === SCREEN.width) {
      report.screens[name] = Math.round((await page.evaluate(() => document.documentElement.scrollHeight)) / SCREEN.height * 10) / 10;
    }
    for (const fault of await page.evaluate(layoutFaults)) say(width, fault);
  }
  // The long pages repeat the parts of the others: their contrast is known.
  if (name.startsWith('long-')) return;
  await page.setViewportSize(SCREEN);
  for (const theme of ['light', 'dark']) {
    if (theme === 'dark') await page.goto(pathToFileURL(path.join(dir, `${name}-dark.html`)).href);
    await page.addScriptTag({ path: path.join(path.dirname(fileURLToPath(import.meta.url)), '../a11y/axe.min.js') });
    const { violations } = await page.evaluate(() => window.axe.run(document, { runOnly: ['color-contrast'], resultTypes: ['violations'] }));
    for (const v of violations) for (const n of v.nodes) say(theme, `contrast: ${n.target.join(' ')}`);
  }
}

async function main() {
  const [dir, ...rest] = process.argv.slice(2);
  const opts = Object.fromEntries(rest.flatMap((a, i) => (a.startsWith('--') ? [[a.slice(2), rest[i + 1]]] : [])));
  if (!dir || !opts.browser || !opts['node-modules']) throw new Error('usage: node layout.mjs <dir> --browser <path> --node-modules <dir>');
  const { chromium } = createRequire(import.meta.url)(path.join(opts['node-modules'], 'playwright'));
  const names = (await readdir(dir)).filter((f) => f.endsWith('-light.html')).map((f) => f.slice(0, -'-light.html'.length)).sort();
  if (names.length === 0) throw new Error(`no page in ${dir}`);
  const report = { screens: {}, faults: [] };
  const browser = await chromium.launch({ executablePath: opts.browser, headless: true, args: ['--disable-gpu'] });
  try {
    report.faults.push(...await menuFaults(await browser.newContext(CONTEXT), pathToFileURL(path.join(dir, MENU_PAGE)).href));
    const queue = [...names];
    await Promise.all(Array.from({ length: WORKERS }, async () => {
      const page = await (await browser.newContext(CONTEXT)).newPage();
      for (let name = queue.shift(); name; name = queue.shift()) await measure(page, dir, name, report);
    }));
  } finally {
    await browser.close();
  }
  report.faults = [...new Set(report.faults)].sort();
  await writeFile(path.join(dir, 'layout-report.json'), JSON.stringify(report, null, 1));
}

main().catch((err) => {
  console.error(`layout: ${err.message}`);
  process.exit(2);
});

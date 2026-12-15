// Self-check of the toast read (no cluster): a local page adds the result
// alert, moves it into #toasts and removes it 50 ms later, as portal.js does
// after 8 s on a slow page. The old read (see on the live box) must miss it;
// the new one (seeToast, which reads the page's log) must find it.
//
//   node test/workflows/selfcheck-toast.mjs <folder with node_modules/playwright> <msedge.exe>
import assert from 'node:assert/strict';
import { createRequire } from 'node:module';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { Checker } from './lib/checks.mjs';
import { toastBox } from './lib/portal.mjs';

const [modules, browserPath] = process.argv.slice(2);
const { chromium } = createRequire(import.meta.url)(path.join(modules, 'playwright'));
const base = 'http://selfcheck.test/';
const html = `<!doctype html><main></main><div id="toasts"></div><script>
const a = document.createElement('div');
a.className = 'pf-v6-c-alert'; a.setAttribute('data-toast', ''); a.textContent = 'Reservation renewed.';
document.body.append(a);
setTimeout(() => { a.removeAttribute('data-toast'); document.getElementById('toasts').append(a); }, 10);
setTimeout(() => a.remove(), 50);
</script>`;

const out = fs.mkdtempSync(path.join(os.tmpdir(), 'selfcheck-toast-'));
const browser = await chromium.launch({ executablePath: browserPath, headless: true });
const open = async () => {
  const page = await (await browser.newContext()).newPage();
  await page.route(`${base}**`, (r) => r.fulfill({ contentType: 'text/html', body: html }));
  const w = new Checker({ page, base, axeFail: [], journeyId: 'selfcheck', outDir: out, fixtures: {} });
  await page.goto(base);
  await page.waitForTimeout(400); // the click returned late: the alert is gone
  return w;
};
const outcome = async (read) => {
  try {
    await read();
    return 'found';
  } catch (e) {
    return `missed (${e.message.slice(0, 60)})`;
  }
};

try {
  const w1 = await open();
  const old = await outcome(() => w1.see(toastBox(w1), 'Reservation renewed.', 'old read', 1000));
  const w2 = await open();
  const now = await outcome(() => w2.seeToast(toastBox(w2), 'Reservation renewed.', 'new read', 1000));
  // A message of an earlier action must not satisfy the check of a later one:
  // the same text was logged before this act, so the read must miss it.
  const w3 = await open();
  await w3.act('a later action', async () => {}, { effect: false, scan: false });
  const stale = await outcome(() => w3.seeToast(toastBox(w3), 'Reservation renewed.', 'stale read', 1000));
  console.log(`old read: ${old}\nnew read: ${now}\nstale read after a new act: ${stale}`);
  assert.match(stale, /^missed/, 'a message logged before the act must not satisfy a later check');
  assert.match(old, /^missed/, 'the page must make the old read miss, else the check proves nothing');
  assert.equal(now, 'found');
  console.log('selfcheck-toast: PASS');
} finally {
  await browser.close();
  fs.rmSync(out, { recursive: true, force: true });
}

// The shared checks of docs/test-workflows.md section 3, applied through one
// wrapper (Checker) on every page a journey opens and every action it takes:
//
//   dead-action   a click with no visible effect (URL, main text, focus,
//                 a message, an aria state or a download must change)
//   console       console error, uncaught exception, browser dialog
//   http          an unexpected 4xx/5xx answer of the portal origin
//   axe           axe-core violations of the failing impacts (all impacts
//                 are kept in the report), both themes, every page reached
//   confirmation  a destructive POST that was not confirmed, or a first
//                 click on a destructive action that wrote
//   assert        a hard assertion of the journey itself
//
// A failure never stops the journey (the page stays usable for the next
// check) except `must`, which throws JourneyFailure. Nothing here prints or
// stores a user name or a password.
import path from 'node:path';

export class JourneyFailure extends Error {}
// Skipped ends a journey that cannot run honestly on this cluster (not a failure).
export class Skipped extends Error {}

// POST routes that free or delete something and that internal/portal/
// confirm_rule_test.go holds to a confirmation page: the form of that page
// always carries confirm=yes. The routes that confirm only when a change
// reduces something (renew, team and pool saves, namespace moves) cannot be
// told from the path; their journeys assert the confirmation page itself.
const DESTRUCTIVE_POSTS = [/\/release$/, /\/delete$/, /\/reclaim$/];

const MESSAGES = '[role=status],[role=alert],[data-toast],.field-error';

// describe names an element for the focus check. It must be self-contained
// (it runs in the page); snapshot carries the same line.
const describe = (e) => `${e.tagName}#${e.id}[${e.getAttribute('name') ?? ''}]${(e.innerText || e.value || '').slice(0, 40)}`;

// snapshot runs in the page in the page: what a person can see change after a click.
function snapshot([messages]) {
  const all = (s) => [...document.querySelectorAll(s)];
  const describe = (e) => `${e.tagName}#${e.id}[${e.getAttribute('name') ?? ''}]${(e.innerText || e.value || '').slice(0, 40)}`;
  const a = document.activeElement;
  return {
    url: location.pathname + location.search + location.hash,
    main: (document.querySelector('main') ?? document.body).innerText,
    focus: a && a !== document.body ? describe(a) : '',
    messages: all(messages).map((e) => e.innerText).join('|'),
    states: all('[aria-expanded],[aria-current],[aria-pressed],details')
      .map((e) => [e.getAttribute('aria-expanded'), e.getAttribute('aria-current'), e.getAttribute('aria-pressed'), e.open].join(','))
      .join(';') + '|' + all('input[type=checkbox],input[type=radio]').map((e) => e.checked).join(','),
  };
}

const matches = (want, got) => (want instanceof RegExp ? want.test(got) : got === want);

// TOAST_LOG runs in every document before the page's own script. The portal
// removes a result alert 8 s after it shows; a slow page can miss that window
// between a click and the first read. The log keeps the text of each alert
// element once and is kept in sessionStorage (same tab), so it survives the
// portal's live reload, which makes a new document. act() and goto() empty it
// before they start, so a message of an earlier action cannot satisfy the check
// of a later one.
export const TOAST_LOG = () => {
  const KEY = '__toasts';
  let log = [];
  try {
    log = JSON.parse(sessionStorage.getItem(KEY) || '[]');
  } catch { /* storage off: the log lives in this document only */ }
  window.__toasts = log;
  const save = () => {
    try {
      sessionStorage.setItem(KEY, JSON.stringify(log));
    } catch { /* storage off */ }
  };
  const logged = new WeakSet();
  const grab = () => {
    for (const e of document.querySelectorAll('#toasts .pf-v6-c-alert, [data-toast]')) {
      const t = (e.textContent || '').replace(/\s+/g, ' ').trim();
      if (t && !logged.has(e)) {
        logged.add(e);
        log.push(t);
        save();
      }
    }
  };
  new MutationObserver(grab).observe(document, { childList: true, subtree: true, characterData: true });
  document.addEventListener('DOMContentLoaded', grab);
};

export class Checker {
  constructor({ page, base, axeSource, axeFail, journeyId, outDir, fixtures, relogin }) {
    this.page = page;
    this.relogin = relogin;
    this.base = base;
    this.origin = new URL(base).origin;
    this.axeSource = axeSource;
    this.axeFail = new Set(axeFail);
    this.journeyId = journeyId;
    this.outDir = outDir;
    this.fx = fixtures;
    this.step = '(start)';
    this.failures = [];
    this.axeResults = [];
    this.notes = [];
    this.screenshots = [];
    this.allowed = new Set();
    this.lastStatus = undefined;
    this.downloads = 0;
    this.writes = 0;
    this.consoleExpected = null;
    this.scanned = new Set();
    this.frames = new Set();
    this.shotJobs = [];
    this.attach(page);
    page.context().on('page', (p) => this.attach(p));
  }

  attach(page) {
    page.addInitScript(TOAST_LOG).catch((e) => this.note(`the toast log is not installed: ${String(e.message).slice(0, 120)}`));
    page.on('console', (m) => {
      // A failed resource is reported once, by the status check.
      if (m.type() !== 'error' || /^Failed to load resource/.test(m.text()) || !this.onPortal(page)) return;
      // The one error an act causes on purpose (act's console option), once.
      if (this.consoleExpected?.test(m.text())) {
        this.consoleExpected = null;
        return;
      }
      this.record('console', m.text().slice(0, 300));
    });
    page.on('pageerror', (e) => this.onPortal(page) && this.record('console', `uncaught exception: ${String(e.message).slice(0, 300)}`));
    page.on('dialog', (d) => {
      this.record('console', `browser dialog (${d.type()}): the portal confirms on a page, never in a dialog`);
      d.dismiss().catch(() => {});
    });
    page.on('download', () => this.downloads++);
    page.on('requestfailed', (r) => {
      if (r.url().startsWith(this.origin) && !/ERR_ABORTED/.test(r.failure()?.errorText ?? '')) {
        this.record('http', `${r.method()} ${new URL(r.url()).pathname} failed: ${r.failure()?.errorText}`);
      }
    });
    page.on('response', (r) => this.onResponse(page, r));
  }

  onPortal(page) {
    try {
      return new URL(page.url()).origin === this.origin;
    } catch {
      return false;
    }
  }

  onResponse(page, r) {
    const u = new URL(r.url());
    if (u.origin !== this.origin) return;
    const req = r.request();
    const status = r.status();
    if (req.isNavigationRequest() && req.frame() === page.mainFrame()) this.lastStatus = status;
    if (req.method() !== 'GET' && status >= 300 && status < 400) this.writes++;
    if (status >= 400 && !this.allowed.has(status)) {
      this.record('http', `${req.method()} ${u.pathname} answered ${status}, not expected here`);
    }
    if (req.method() === 'POST' && status >= 300 && status < 400 &&
        DESTRUCTIVE_POSTS.some((re) => re.test(u.pathname)) && !(req.postData() ?? '').includes('confirm=yes')) {
      this.record('confirmation', `POST ${u.pathname} wrote without confirm=yes: no confirmation page came first`);
    }
  }

  record(check, message, finding) {
    this.failures.push({ check, step: this.step, message, ...(finding ? { finding } : {}) });
    if (this.shotJobs.length < 5) this.shotJobs.push(this.shoot(`fail-${this.failures.length}`));
  }

  note(message) {
    if (!this.notes.includes(message)) this.notes.push(message);
  }

  async shoot(name) {
    const file = path.join(this.outDir, `${this.journeyId}-${name}.png`);
    try {
      await this.page.screenshot({ path: file, fullPage: true });
      this.screenshots.push(path.basename(file));
    } catch {
      // The page may be gone; the failure is recorded anyway.
    }
  }

  async finish() {
    await Promise.all(this.shotJobs);
    await this.shoot('end');
  }

  // ---- assertions -------------------------------------------------------

  skip(reason) {
    throw new Skipped(reason);
  }

  // onPage runs fn with every step of this checker on another tab of the
  // same context (two tabs of one person).
  async onPage(page, fn) {
    const previous = this.page;
    this.page = page;
    try {
      return await fn();
    } finally {
      this.page = previous;
    }
  }

  must(cond, message) {
    if (!cond) {
      this.record('assert', message);
      throw new JourneyFailure(message);
    }
  }

  // check is a soft assertion; finding tags it with the ID of a known defect
  // (docs of the exploratory pass: F1..F22, or an N-ID), which the report carries.
  check(cond, message, finding) {
    if (!cond) this.record('assert', message, finding);
    return Boolean(cond);
  }

  // see waits for locator's text to match want (a string it contains, or a
  // RegExp), then asserts; what names the expectation in the failure.
  async see(locator, want, what, timeout = 10_000) {
    const deadline = Date.now() + timeout;
    let text = '';
    for (;;) {
      text = await locator.first().innerText({ timeout: 1000 }).catch(() => '');
      if (want instanceof RegExp ? want.test(text) : text.includes(want)) return text;
      if (Date.now() > deadline) break;
      await this.page.waitForTimeout(250);
    }
    this.must(false, `${what}: expected ${want} on the page, saw "${text.slice(0, 160).replace(/\s+/g, ' ')}"`);
  }

  // seeToast is see for the message after a write: it reads the live box and
  // the log of every message this document showed, so a message that came and
  // went before the first read is still found.
  async seeToast(box, want, what, timeout = 10_000) {
    const deadline = Date.now() + timeout;
    let seen = [];
    for (;;) {
      const live = await box.first().innerText({ timeout: 1000 }).catch(() => '');
      const logged = await this.page.evaluate(() => window.__toasts ?? []).catch(() => []);
      seen = [live, ...logged];
      const hit = seen.find((t) => (want instanceof RegExp ? want.test(t) : t.includes(want)));
      if (hit !== undefined) return hit;
      if (Date.now() > deadline) break;
      await this.page.waitForTimeout(250);
    }
    this.must(false, `${what}: expected ${want} on the page, saw "${seen.join(' | ').slice(0, 160).replace(/\s+/g, ' ')}"`);
  }

  // clearToasts empties the toast log (memory and sessionStorage) of this tab.
  async clearToasts() {
    await this.page.evaluate(() => {
      if (window.__toasts) window.__toasts.length = 0;
      try { sessionStorage.removeItem('__toasts'); } catch { /* storage off */ }
    }).catch(() => {});
  }

  async until(label, fn, { timeout = 120_000, every = 2000 } = {}) {
    this.step = label;
    const deadline = Date.now() + timeout;
    for (;;) {
      if (await fn()) return;
      if (Date.now() > deadline) this.must(false, `${label}: not reached within ${Math.round(timeout / 1000)} s`);
      await this.page.waitForTimeout(every);
    }
  }

  // ---- navigation and actions ------------------------------------------

  async settle() {
    await this.page.waitForLoadState('load').catch(() => {});
    await this.page.waitForLoadState('networkidle', { timeout: 2000 }).catch(() => {});
  }

  // goto opens path (relative to the portal). expect lists the statuses the
  // journey wants to see besides 2xx and 3xx (a bad path names its 404).
  async goto(p, { label = `open ${p}`, expect = [], scan = true } = {}) {
    this.step = label;
    this.allowed = new Set(expect);
    this.lastStatus = undefined;
    this.consoleExpected = null;
    await this.clearToasts();
    await this.page.goto(new URL(p, this.base).href, { waitUntil: 'load' });
    await this.settle();
    if (p === '/namespaces' && expect.length === 0) await this.namespacesReady();
    await this.frame();
    if (scan) await this.scan(label);
  }

  // namespacesReady reloads My reservations until the namespaces of the fixtures
  // (and the reservation, when it exists) show: the portal caches a user's
  // access reviews for a short while after a role is bound.
  async namespacesReady() {
    const { namespace, noTeamNamespace, reservation, fresh } = this.fx;
    const ids = [namespace, noTeamNamespace, namespace && reservation && !fresh ? `${namespace}/${reservation}` : ''].filter(Boolean);
    if (ids.length === 0) return;
    const here = async () => {
      for (const id of ids) if (!(await this.page.locator(`[id="${id}"]`).count())) return false;
      return true;
    };
    const deadline = Date.now() + 120_000;
    while (!(await here())) {
      if (Date.now() > deadline) return; // the journey reports what is missing
      await this.page.waitForTimeout(3000);
      await this.page.reload({ waitUntil: 'load' });
      await this.settle();
    }
  }

  async reload(label = 'reload') {
    this.step = label;
    this.allowed = new Set();
    this.consoleExpected = null;
    await this.page.reload({ waitUntil: 'load' });
    await this.settle();
  }

  async look() {
    for (let i = 0; ; i++) {
      try {
        return await this.page.evaluate(snapshot, [MESSAGES]);
      } catch (err) {
        // A navigation destroyed the context: look again once it has loaded.
        if (i > 5) throw err;
        await this.settle();
      }
    }
  }

  // act runs fn (a click, a submit, a key press) and fails with "dead action"
  // when nothing a person can see changes. effect:false is for browser
  // history moves, which are not clicks. expect lists statuses wanted here;
  // console is the one console error this act causes on purpose (a RegExp):
  // let through once, by its exact text, until the next goto, reload or act
  // starts. The browser may log it well after the click (it comes with the
  // answer of the server), so the act's own end does not close it.
  async act(label, fn, { expect = [], effect = true, scan = true, own = '', console = null } = {}) {
    this.step = label;
    this.allowed = new Set(expect);
    this.lastStatus = undefined;
    this.consoleExpected = console;
    const before = await this.look();
    const downloads = this.downloads;
    await this.clearToasts();
    await fn();
    await this.settle();
    let after = await this.look();
    // Focus on the control that was just clicked is the click itself, not its effect.
    const same = () => JSON.stringify(before) === JSON.stringify({ ...after, focus: after.focus === own ? before.focus : after.focus }) && downloads === this.downloads;
    for (let i = 0; effect && same() && i < 12; i++) {
      await this.page.waitForTimeout(250);
      after = await this.look();
    }
    if (effect && same()) this.record('dead-action', `dead action: "${label}" changed nothing a person can see`);
    this.lastStatus ??= await this.page.evaluate(() => performance.getEntriesByType('navigation')[0]?.responseStatus).catch(() => undefined);
    await this.frame();
    if (scan && after.url.split('#')[0] !== before.url.split('#')[0]) await this.scan(label);
    return after;
  }

  async click(locator, label, opts) {
    const own = await locator.evaluate(describe).catch(() => '');
    return this.act(label, () => locator.click(), { ...opts, own });
  }

  // destructive opens a destructive action's confirmation page and checks it
  // (rule of 5 Dec 2026): the first click wrote nothing; the page names the
  // object in its heading, says what happens (says), has the verb's button
  // and a Cancel link. It returns the two ways out; only confirm writes.
  // expect lists refusals the caller checks itself: on one of them it
  // returns null instead of a confirmation page.
  async destructive(label, open, { heading, says, button, cancel = 'Cancel', expect = [] }) {
    const writes = this.writes;
    await this.act(`${label}: open the confirmation page`, open, { expect });
    if (expect.includes(this.lastStatus)) return null;
    this.check(this.writes === writes, `${label}: the first click wrote before any confirmation`);
    const h1 = await this.page.getByRole('heading', { level: 1 }).first().innerText();
    this.must(matches(heading, h1), `${label}: the confirmation page is headed "${h1}", not ${heading}`);
    const text = await this.page.locator('main').innerText();
    this.must(says.test(text), `${label}: the confirmation page does not say what happens (${says})`);
    const yes = this.page.getByRole('button', { name: button, exact: true });
    const no = this.page.getByRole('link', { name: cancel, exact: true });
    this.must(await yes.isVisible(), `${label}: no "${button}" button on the confirmation page`);
    this.must(await no.isVisible(), `${label}: no "${cancel}" link on the confirmation page`);
    await this.scan(`${label}: confirmation page`, true);
    return {
      confirm: (opts) => this.act(`${label}: confirm`, () => yes.click(), opts),
      cancel: (opts) => this.act(`${label}: cancel`, () => no.click(), opts),
    };
  }

  // ---- page frame (notes only) -----------------------------------------

  async frame() {
    if (!this.onPortal(this.page)) return;
    const f = await this.page
      .evaluate(() => ({
        h1: document.querySelectorAll('h1').length,
        title: document.title,
        current: document.querySelectorAll('nav[aria-label="Main"] [aria-current="page"]').length,
        path: location.pathname,
      }))
      .catch(() => null);
    if (!f) return;
    // Failing since the first lab runs: 60 journeys and about 200 pages never tripped these.
    const seen = (m) => {
      if (!this.frames.has(m)) {
        this.frames.add(m);
        this.record('frame', m);
      }
    };
    if (f.h1 !== 1) seen(`${f.path}: ${f.h1} h1 headings, expected 1`);
    if (!f.title.endsWith(' - OpenGPUaaS')) seen(`${f.path}: title "${f.title}" does not end with " - OpenGPUaaS"`);
    if (f.current > 1) seen(`${f.path}: ${f.current} menu entries with aria-current="page"`);
  }

  // setTheme sets the theme as a person does, with the theme button when the
  // page has one (the choice is also stored), else by the root class.
  async setTheme(dark) {
    const isDark = () => this.page.evaluate(() => document.documentElement.classList.contains('pf-v6-theme-dark'));
    if ((await isDark()) === dark) return;
    const button = this.page.locator('#theme-switch');
    if (await button.isVisible().catch(() => false)) await button.click();
    if ((await isDark()) !== dark) await this.page.evaluate((d) => document.documentElement.classList.toggle('pf-v6-theme-dark', d), dark);
  }

  // ---- axe --------------------------------------------------------------

  // scan runs axe-core over the page in both themes. A page is scanned once
  // per journey unless force is set (a state change the journey names).
  async scan(label, force = false) {
    if (!this.onPortal(this.page)) return;
    const key = await this.page.evaluate(() => location.pathname + location.search + '|' + document.title).catch(() => null);
    if (key === null || (!force && this.scanned.has(key))) return;
    this.scanned.add(key);
    await this.page.bringToFront().catch(() => {}); // a background tab does not finish its colour transitions
    const url = key.split('|')[0];
    const seen = new Set();
    const wasDark = await this.page.evaluate(() => document.documentElement.classList.contains('pf-v6-theme-dark')).catch(() => true);
    try {
      if (!(await this.page.evaluate(() => Boolean(window.axe)))) await this.page.evaluate(this.axeSource);
      for (const theme of ['dark', 'light']) {
        await this.page.emulateMedia({ colorScheme: theme });
        await this.setTheme(theme === 'dark');
        await this.page.waitForTimeout(700); // colour transitions of the theme change must end before axe measures
        const violations = await this.page.evaluate(() => window.axe.run(document, { resultTypes: ['violations'] }).then((r) => r.violations));
        for (const v of violations) {
          for (const n of v.nodes) {
            const target = n.target.join(' ');
            const why = (n.any[0]?.message ?? '').slice(0, 160);
            this.axeResults.push({ step: label, url, theme, rule: v.id, impact: v.impact, help: v.help, target, why });
            const id = `${v.id}|${target}`;
            if (this.axeFail.has(v.impact) && !seen.has(id)) {
              seen.add(id);
              this.record('axe', `${url} (${theme}): ${v.id}, ${v.impact}: ${v.help}; ${target}; ${why}`);
            }
          }
        }
      }
    } catch (err) {
      this.record('axe', `axe-core could not run on ${url}: ${String(err.message).slice(0, 200)}`);
    } finally {
      await this.page.emulateMedia({ colorScheme: wasDark ? 'dark' : 'light' }).catch(() => {});
      await this.setTheme(wasDark).catch(() => {});
    }
  }

}

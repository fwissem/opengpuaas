// Team user journeys, second part (docs/test-workflows.md section 2.1): U3 and
// U16 (a full pool), U7 (use it in a pod), U8 and U29 (help), U10 (bound of
// Add days), U11 (extend an expired reservation), U15 (release with pods),
// U17 and U18 (Lifetime), U19, U22, U23 and U24 (past reservations and
// billing), U25 (limit table), U26 (no team yet), U27 (theme), U28 (sign out)
// and check 8 (no reload while typing), U20 (idle warning) and U21 (usage window).
import { localNotices } from '../lib/notice-checks.mjs';
import { chooseNamespace, datesOf, openAssign, openHistory, openReserveForm, pickRow, reservedAlert, row, rowsOf, setName, sliceRow, toast } from '../lib/portal.mjs';

const h1 = (w) => w.page.getByRole('heading', { level: 1 });
const READY = /^Ready$/;
const myDates = (w) => datesOf(row(w, w.fx.namespace, w.fx.reservation));

export const journeys = [
  {
    // U3 and U16: every slice of the pool is held by another team.
    id: 'U-full-pool',
    persona: 'team',
    needs: ['namespace', 'otherNamespace', 'poolSlice', 'reservation'],
    emptyPools: true,
    async run(w) {
      const { page, fx } = w;
      await w.goto('/inventory', { label: 'open the inventory' });
      // The pool by its identity: the page never shows its DeviceClass (decision 92).
      const pool = page.locator('section.card', { has: page.locator(`[id="pool-${fx.poolSlice}"]`) });
      await w.see(pool.locator('.pool-free'), /Full/, 'the chip of the full pool');
      w.check(!(await page.locator('main').innerText()).includes(fx.otherNamespace), "the inventory names another team's namespace");
      await openReserveForm(w, { namespace: fx.namespace, pool: fx.poolSlice });
      // F9 wording R9: a full size's row says who waits.
      await pickRow(w, fx.poolSlice, sliceRow(w, ' - full - '), 'Size of a full pool');
      await setName(w, fx.reservation);
      await w.click(page.getByRole('button', { name: 'Reserve', exact: true }), 'Reserve on a full pool');
      const alert = await reservedAlert(w, fx.reservation);
      w.check(/waits in line/.test(alert), 'the alert does not say the request waits in line');
      w.check((alert.match(/waits in line/gi) ?? []).length <= 1, 'the alert says the same thing twice', 'F12');
      await w.click(page.getByRole('link', { name: 'See it on My reservations' }), 'See it on My reservations');
      const mine = row(w, fx.namespace, fx.reservation);
      // The place is in the status word (F15 a): "Waiting, place N".
      await w.see(mine.locator('.status .label'), /Waiting, place \d+/, 'the status and place of the waiting reservation');
    },
  },

  {
    // U7: the snippet that uses the reservation, and the link to more examples.
    id: 'U-use-in-pod',
    persona: 'team',
    needs: ['namespace', 'reservation'],
    async run(w) {
      const { page, fx } = w;
      await w.goto('/namespaces', { label: 'open My reservations' });
      const mine = row(w, fx.namespace, fx.reservation);
      await w.click(mine.locator('summary', { hasText: 'Use it in a pod' }), 'open Use it in a pod');
      const snippet = mine.locator('pre.snippet');
      await w.see(snippet, /resourceClaimName: \S+/, 'the claim name in the snippet');
      await w.see(snippet, /claims:/, 'the claims section of the snippet');
      const copy = mine.getByRole('button', { name: 'Copy' });
      w.check(await copy.isVisible(), 'no Copy button with script on');
      // Copying leaves no mark on the page: the click is exempt from the dead-action check.
      await w.act('Copy the snippet', () => copy.click(), { effect: false, scan: false });
      await w.click(mine.getByRole('link', { name: 'More examples' }), 'More examples');
      w.must(new URL(page.url()).pathname === '/help' && new URL(page.url()).hash === '#examples-that-use-your-reservation', 'More examples did not lead to /help#examples-that-use-your-reservation');
    },
  },

  {
    // U8 and U29: the examples of the guide, and no administrator guide for a user.
    id: 'U-help',
    persona: 'team',
    needs: [],
    async run(w) {
      const { page } = w;
      await w.goto('/help', { label: 'open Help' });
      w.check(((await h1(w).innerText()) ?? '').trim().length > 0, 'the guide has no heading');
      w.check((await page.getByRole('link', { name: 'Administrator guide' }).count()) === 0, 'a user sees the link "Administrator guide"');
      await w.click(page.locator('nav[aria-label="Guide topics"] a[href="/help/getting-started"]'), 'open the first guide topic');
      w.must(new URL(page.url()).pathname === '/help/getting-started', 'the first topic did not open');
      await w.click(page.locator('a[rel="next"]'), 'read the next topic');
      w.must(new URL(page.url()).pathname === '/help/reserve-a-gpu', 'the next topic did not open');
      await w.click(page.locator('a[rel="prev"]'), 'return to the previous topic');
      w.check(new URL(page.url()).pathname === '/help/getting-started', 'the previous topic did not open');
      await w.goto('/help#examples-that-use-your-reservation', { label: 'open the examples of the guide' });
      const text = await page.locator('main').innerText();
      for (const word of [/notebook/i, /vLLM/, /Triton/, /8888/]) w.check(word.test(text), `the examples lack ${word}`);
      if (w.fx.localNoticeCase) await localNotices(w);
    },
  },

  {
    id: 'U-help-search',
    persona: 'team',
    needs: [],
    async run(w) {
      const { page } = w;
      await w.goto('/help', { label: 'open the guide search' });
      const field = page.locator('main input[name="q"]');
      const query = 'cluster administrator gives your namespace a team';
      await field.fill(query);
      await w.click(page.locator('main form').filter({ has: page.locator('input[name="q"]') }).getByRole('button'), 'search the user guide');
      const result = new URL(page.url());
      w.must(result.pathname === '/help' && result.searchParams.get('q') === query, 'guide search did not preserve the query in the URL');
      const row = page.getByRole('listitem').filter({ hasText: 'its team label' });
      const topic = row.locator('a[href^="/help/getting-started"]');
      w.must((await topic.count()) === 1, 'expected a matching line with a link to Getting started');
      w.check((await page.locator('a[href^="/admin/guide"]').count()) === 0, 'guide search links to an administrator topic');
      await w.click(topic, 'open the matching guide topic');
      w.must(new URL(page.url()).pathname === '/help/getting-started', 'the result opened a different topic');
      await w.see(page.locator('main'), /cluster administrator gives your namespace a team/, 'the matching guide text');
    },
  },

  {
    // U10: Add days with more days than the field allows.
    id: 'U-add-days-bound',
    persona: 'team',
    needs: ['namespace', 'reservation'],
    async run(w) {
      const { page, fx } = w;
      await w.goto('/namespaces', { label: 'open My reservations' });
      const mine = row(w, fx.namespace, fx.reservation);
      const field = mine.getByLabel('Days to add');
      const max = Number(await field.getAttribute('max'));
      w.must(max > 0, 'the field Days to add has no max');
      const before = await myDates(w).innerText();
      // The browser blocks the value; with its checks off, the portal must too.
      await mine.locator('form.add-days').evaluate((f, v) => {
        f.noValidate = true;
        f.elements.namedItem('days').value = String(v);
      }, max + 1000);
      await w.act('Add days beyond the bound', () => mine.getByRole('button', { name: 'Add days' }).click(), { expect: [400, 403, 409, 422] });
      w.check([400, 403, 409, 422].includes(w.lastStatus), `${max + 1000} days answered ${w.lastStatus}: not refused`);
      await w.see(page.locator('main'), /\S/, 'a message page');
      await w.goto('/namespaces', { label: 'open My reservations again' });
      w.check((await myDates(w).innerText()) === before, 'the reservation changed although the days were refused');
    },
  },

  {
    // U11: extend a reservation whose time is over.
    id: 'U-extend-expired',
    persona: 'team',
    needs: ['namespace', 'reservation'],
    async run(w) {
      const { page, fx } = w;
      await w.goto('/namespaces', { label: 'open My reservations' });
      const mine = row(w, fx.namespace, fx.reservation);
      await w.see(mine, /Your reservation has ended\./, 'the alert of an expired reservation');
      await mine.getByLabel('Days to add').fill('1');
      await w.click(mine.getByRole('button', { name: 'Add days' }), 'Add days to an expired reservation');
      await toast(w, 'Days added.');
      await w.until('the reservation is Ready again', async () => {
        const gone = !/has ended/.test(await mine.innerText().catch(() => 'has ended'));
        if (gone && READY.test(await mine.locator('.status .label').first().innerText().catch(() => ''))) return true;
        await w.reload('reload My reservations');
        return false;
      }, { timeout: 90_000, every: 3000 });
      w.must(new URL(page.url()).pathname === '/namespaces', 'not on My reservations');
    },
  },

  {
    // U15: release a reservation a pod uses.
    id: 'U-release-with-pods',
    persona: 'team',
    needs: ['namespace', 'reservation', 'pod'],
    async run(w) {
      const { page, fx } = w;
      await w.goto('/namespaces', { label: 'open My reservations' });
      const mine = row(w, fx.namespace, fx.reservation);
      await openHistory(w, mine);
      await w.see(mine, /Pods using it\s+[1-9]/, 'the pod that uses the reservation');
      const ask = await w.destructive('Release', () => mine.getByRole('link', { name: /^Release/ }).click(), {
        heading: `Release ${fx.namespace}/${fx.reservation}?`,
        says: /Pods use this GPU\. They keep it until they stop\./,
        button: 'Release',
      });
      await w.see(page.locator('main'), 'Pods using it', 'the list of pods');
      await w.see(page.locator('ul.pod-list'), fx.pod, 'the pod on the confirmation page');
      await ask.confirm();
      await toast(w, 'Reservation released.');
      // The warning in view says it ("... they are stopped on <date>" or "... being stopped now").
      await w.until('the row shows when the pods are stopped', async () => {
        if (/stopped on|being stopped now/.test(await mine.innerText().catch(() => ''))) return true;
        await w.reload('reload My reservations');
        return false;
      }, { timeout: 120_000, every: 3000 });
    },
  },

  {
    // U17 and U18: ask for Lifetime on a Timed reservation, and with a new one.
    id: 'U-lifetime-request',
    persona: 'team',
    needs: ['namespace', 'poolSlice', 'reservation', 'newReservation'],
    async run(w) {
      const { page, fx } = w;
      await w.goto('/namespaces', { label: 'open My reservations' });
      const mine = row(w, fx.namespace, fx.reservation);
      // Request Lifetime and the state of a request sit in the History fold (F15 a).
      await openHistory(w, mine);
      await w.click(mine.getByRole('button', { name: 'Request Lifetime' }), 'Request Lifetime');
      await toast(w, 'Lifetime requested. It keeps its end date until an administrator approves.');
      // The page loaded again with History closed: open it first, or the count reads hidden elements as none (review M1).
      await openHistory(w, mine);
      w.check((await mine.getByRole('button', { name: 'Request Lifetime', includeHidden: true }).count()) === 0, 'the button Request Lifetime stays after the request');
      await w.see(mine, /Lifetime approval pending/, 'the note about the Lifetime request');

      await openReserveForm(w, { namespace: fx.namespace, pool: fx.poolSlice });
      await pickRow(w, fx.poolSlice, sliceRow(w), 'Size');
      await setName(w, fx.newReservation);
      const note = await page.locator('#lifetime-note').innerText();
      w.check(note.length < 160 || note.includes('\n'), 'the Lifetime hint is one run-on string for several pools', 'F14');
      await w.click(page.getByLabel('Request Lifetime', { exact: true }), 'tick Request Lifetime');
      await w.click(page.getByRole('button', { name: 'Reserve', exact: true }), 'Reserve with Request Lifetime');
      await reservedAlert(w, fx.newReservation);
      await w.click(page.getByRole('link', { name: 'See it on My reservations' }), 'See it on My reservations');
      await openHistory(w, row(w, fx.namespace, fx.newReservation));
      await w.see(row(w, fx.namespace, fx.newReservation), /Lifetime approval pending/, 'the Lifetime request of the new reservation');
    },
  },

  {
    // U19: a reservation with less than three days left.
    id: 'U-ending-soon',
    persona: 'team',
    needs: ['namespace', 'reservation'],
    async run(w) {
      await w.goto('/namespaces', { label: 'open My reservations' });
      const mine = row(w, w.fx.namespace, w.fx.reservation);
      await w.see(mine, /in \d+ (min|h)|Ends in/, 'the time left');
      // More than a quarter of the span is left: the time left on the dates line is not amber.
      w.check((await datesOf(mine).locator('.ends-soon').count()) === 0, 'the time left is amber with most of the span left');
    },
  },

  {
    // Decision 37: under a quarter of the span left, the chip turns amber (no separate warning banner).
    id: 'U-ending-amber',
    persona: 'team',
    needs: ['namespace', 'reservation'],
    async run(w) {
      await w.goto('/namespaces', { label: 'open My reservations' });
      const mine = row(w, w.fx.namespace, w.fx.reservation);
      await w.see(mine, /in \d+ (sec|min|s\b)/, 'the time left');
      // The fixture's span is six minutes: the chip turns amber for the last one and a half. Wait for it.
      await w.until('the time left turns amber', async () => {
        if ((await datesOf(mine).locator('.ends-soon').count()) > 0) return true;
        w.must(!/Your reservation has ended/.test(await mine.innerText()), 'the reservation ended and the time left never turned amber');
        await w.reload('reload My reservations');
        return false;
      }, { timeout: 8 * 60_000, every: 10_000 });
      // Then the end itself, so that the run goes through expiry (the spec of the test then checks the deletion and the reuse).
      await w.until('the row says its time is over', async () => {
        if (/Your reservation has ended\./.test(await mine.innerText().catch(() => ''))) return true;
        await w.reload('reload My reservations');
        return false;
      }, { timeout: 4 * 60_000, every: 10_000 });
    },
  },

  {
    id: 'U-past-reservations',
    persona: 'team',
    needs: ['namespace'],
    async run(w) {
      const { page, fx } = w;
      await w.goto('/namespaces', { label: 'open My reservations' });
      const card = page.locator(`section[id="${fx.namespace}"]`);
      await w.click(card.locator('summary', { hasText: 'Past reservations' }), 'open Past reservations');
      const panel = card.locator('details', { has: page.locator('summary', { hasText: 'Past reservations' }) });
      await w.see(panel, /None ended this month or last month\.|From/, 'the past reservations');
    },
  },

  {
    // U23 and U24: the billing report and its exports.
    id: 'U-billing',
    persona: 'team',
    needs: ['namespace'],
    async run(w) {
      const { page } = w;
      await w.goto('/billing', { label: 'open Billing' });
      const groups = await page.getByLabel('Group by', { exact: true }).locator('option').evaluateAll((o) => o.map((e) => e.value));
      w.must(groups.length > 0, 'Group by offers nothing');
      await page.getByLabel('Group by', { exact: true }).selectOption(groups[groups.length - 1]);
      await w.click(page.getByRole('button', { name: 'Show report' }), 'Show report');
      const q = new URL(page.url()).searchParams;
      w.check(q.has('month') && q.get('group') === groups[groups.length - 1], 'the report URL lacks the month or the group');
      await w.see(page.getByRole('heading', { level: 2 }).first(), /Usage and cost/, 'the report heading');
      await w.act('Export CSV', () => page.getByRole('link', { name: 'Export CSV' }).click(), { scan: false });
      await w.act('Export JSON', () => page.getByRole('link', { name: 'Export JSON' }).click(), { scan: false });
    },
  },

  {
    // U25: the limit table of the team, at its limit.
    id: 'U-limit-table',
    persona: 'team',
    needs: ['namespace', 'team'],
    async run(w) {
      const { page, fx } = w;
      await w.goto('/namespaces', { label: 'open My reservations' });
      // F9 wording M11, M14: the team in a chip of the card, the table under "Team limit".
      const card = page.locator(`section[id="${fx.namespace}"]`);
      await w.see(card.locator('.card-title'), `Team ${fx.team}`, 'the team chip');
      await w.see(card.getByRole('heading', { name: 'Team limit' }), 'Team limit', 'the limit heading');
      const table = page.locator(`table[id="quota-${fx.namespace}"]`);
      const heads = await table.locator('thead th').allInnerTexts();
      for (const col of ['Pool', 'Team used', 'Limit', 'Left', 'Lifetime used', 'Lifetime limit']) {
        w.check(heads.includes(col), `the limit table has no column "${col}"`);
      }
      // The controller fills the team's figures a moment after the limit is set.
      await w.until('the limit table says the limit is reached', async () => {
        if ((await table.innerText()).includes('Limit reached. Release a reservation to reserve more.')) return true;
        await w.reload('reload My reservations');
        return false;
      }, { timeout: 90_000, every: 3000 });
    },
  },

  {
    // U26: a namespace without a team.
    id: 'U-no-team',
    persona: 'team',
    needs: ['noTeamNamespace'],
    async run(w) {
      const { page, fx } = w;
      await w.goto('/namespaces', { label: 'open My reservations' });
      const card = page.locator(`section[id="${fx.noTeamNamespace}"]`);
      await w.see(card, 'No team yet', 'the chip of a namespace without a team');
      await w.see(card, 'This namespace has no team yet. Ask a cluster administrator to add it to one.', 'the explanation');
      w.check((await card.locator('table').count()) === 0, 'a namespace without a team shows a limit table');
      w.check((await card.getByRole('link', { name: 'Reserve a GPU' }).count()) === 0, 'a namespace without a team offers Reserve a GPU');
    },
  },

  {
    // U27: the theme survives a reload.
    id: 'U-theme',
    persona: 'team',
    needs: [],
    async run(w) {
      const { page } = w;
      const dark = () => page.locator('html').evaluate((h) => h.classList.contains('pf-v6-theme-dark'));
      await w.goto('/inventory', { label: 'open the inventory' });
      await w.click(page.getByRole('button', { name: 'Switch to light theme' }), 'Switch to light theme');
      w.must(!(await dark()), 'the page is still dark after Switch to light theme');
      await w.reload('reload in the light theme');
      w.check(!(await dark()), 'the light theme did not survive a reload');
      await w.click(page.getByRole('button', { name: 'Switch to dark theme' }), 'Switch to dark theme');
      w.must(await dark(), 'the page is not dark after Switch to dark theme');
      await w.reload('reload in the dark theme');
      w.check(await dark(), 'the dark theme did not survive a reload');
    },
  },

  {
    // U28: the sign-out page asks first.
    id: 'U-sign-out',
    persona: 'team',
    isolated: true,
    needs: [],
    async run(w) {
      const { page } = w;
      await w.goto('/inventory', { label: 'open the inventory' });
      // The page that follows the sign-out refreshes to the proxy after a second: hold it.
      await page.route('**/oauth/sign_out', (r) => r.abort('aborted'));
      const signOut = page.getByRole('link', { name: 'Sign out', exact: true }).or(page.getByRole('button', { name: 'Sign out', exact: true }));
      const opts = { button: 'Sign out of the portal', cancel: 'Stay signed in' };
      // F5: the top bar leads to the page that asks, it does not sign out.
      await w.act('click Sign out in the top bar', () => signOut.click(), { scan: false });
      if (!/^Sign out$/.test((await h1(w).innerText()).trim())) {
        w.check(false, `Sign out in the top bar signed out at once (page "${(await h1(w).innerText()).trim()}"): no confirmation page`, 'F5');
        return;
      }
      // The page that asks: what the sign-out does, the button, the way back.
      w.check(await page.getByRole('button', { name: opts.button }).isVisible(), 'no button "Sign out of the portal" on the sign-out page');
      await w.click(page.getByRole('link', { name: opts.cancel }), 'Stay signed in');
      w.must(new URL(page.url()).pathname === '/inventory', 'Stay signed in did not lead to the inventory');
      await w.click(signOut, 'click Sign out in the top bar again');
      await w.click(page.getByRole('button', { name: opts.button }), 'Sign out of the portal', { scan: false });
      await w.see(h1(w), 'Signed out', 'the heading after the sign-out');
      await page.unroute('**/oauth/sign_out');
      await w.act('Continue', () => page.getByRole('link', { name: 'Continue' }).click(), { scan: false });
      await w.until('the login of the cluster', async () => (await page.locator('input[name="password"], a[href*="idp="]').count()) > 0, { timeout: 30_000, every: 500 });
    },
  },

  {
    // Check 8: a page that reloads by itself must not reload while a field holds input.
    id: 'U-no-reload-while-typing',
    persona: 'team',
    needs: ['namespace', 'reservation'],
    async run(w) {
      const { page, fx } = w;
      const form = () => row(w, fx.namespace, fx.reservation).locator('form.add-days');
      await w.goto('/namespaces', { label: 'open My reservations' });
      const field = form().getByLabel('Days to add');
      await page.evaluate(() => { window.__workflowMarker = 1; });
      await field.fill('2');
      // A reload falls due only when a figure moves: the same user adds a day in a second tab.
      const tab2 = await page.context().newPage();
      await w.onPage(tab2, async () => {
        await w.goto('/namespaces', { label: 'open My reservations in tab 2', scan: false });
        await form().getByLabel('Days to add').fill('1');
        await w.click(form().getByRole('button', { name: 'Add days' }), 'tab 2: Add days', { scan: false });
        await toast(w, 'Days added.');
      });
      await tab2.close();
      // The bar proves that a reload was due and held back; a page that reloaded has lost the marker.
      const kept = () => page.evaluate(() => window.__workflowMarker === 1).catch(() => false);
      const bar = page.locator('.live-bar');
      await w.until('the page notices the new figures', async () => (await bar.count()) > 0 || !(await kept()), { timeout: 60_000, every: 500 });
      w.must(await kept(), 'the page reloaded while a field held input');
      await w.see(bar, 'New figures: reload', 'the bar that announces new figures');
      w.check((await field.inputValue()) === '2', 'the field lost its input');
    },
  },

  {
    // F3, F9 PR 3 (Q4 answer A): no button shows sizes any more; the one list holds the rows of
    // every GPU type at once, the whole-card one and the sliced one, with no click.
    id: 'U-show-sizes',
    persona: 'team',
    needs: ['namespace', 'poolSlice', 'poolWhole'],
    async run(w) {
      const { page, fx } = w;
      await openAssign(w, fx.namespace);
      await chooseNamespace(w, fx.namespace);
      w.check((await page.getByRole('button', { name: /^Show / }).count()) === 0, 'a Show sizes button is left', 'F3');
      w.check((await rowsOf(w, fx.poolWhole, true).count()) > 0, 'the whole-card GPU type offers no row');
      w.check((await rowsOf(w, fx.poolSlice, true).count()) > 0, 'the sliced GPU type offers no row');
      if (fx.onePool) {
        // One real card, cut: no whole card to offer, and a row for every size it is cut in.
        for (const size of fx.sizeTexts.split(',')) await pickRow(w, fx.poolSlice, sliceRow(w, '', size), `a ${size} slice`);
        return;
      }
      await pickRow(w, fx.poolWhole, /- 1 whole card -/, 'a whole card');
      await pickRow(w, fx.poolSlice, sliceRow(w), 'a slice');
    },
  },

  {
    // F15 d: a GPU type with no card online is one greyed row, last, never offered (then refused).
    id: 'U-offline-pool',
    persona: 'team',
    needs: ['namespace', 'poolSecond'],
    async run(w) {
      const { page, fx } = w;
      // F9 wording R11: the row reads "<pool> - offline".
      const offline = page.locator('select#size option[disabled]', { hasText: / - offline$/ });
      await w.until('Reserve a GPU shows the GPU type offline', async () => {
        await openAssign(w, fx.namespace);
        await chooseNamespace(w, fx.namespace);
        return (await offline.count()) === 1;
      }, { timeout: 120_000, every: 5000 });
      w.check((await rowsOf(w, fx.poolSecond).count()) === 0, 'the offline GPU type offers a size');
      w.check((await offline.getAttribute('value')) === '', 'the offline row carries a value a form could send');
      // Greyed rows come last: no row that can be chosen follows it.
      const after = await page.locator('select#size option').evaluateAll((os) => {
        const i = os.findIndex((o) => / - offline$/.test(o.textContent));
        return os.slice(i + 1).filter((o) => !o.disabled).length;
      });
      w.check(after === 0, `${after} rows that can be chosen follow the offline row`);
    },
  },

  {
    // U20: the fixture made the reservation idle (simulated source at 0 %, threshold 1 minute, release after 6 minutes; on a real card a pod without a load)
    // and waited for the controller to schedule the release; its warning is on the page.
    id: 'U-idle-warning',
    persona: 'team',
    needs: ['namespace', 'reservation', 'releaseAt'],
    async run(w) {
      const { fx } = w;
      await w.goto('/namespaces', { label: 'open My reservations' });
      const mine = row(w, fx.namespace, fx.reservation);
      const banner = mine.locator('.alert-warning', { hasText: 'if its GPU stays unused' });
      // F9 wording M5: the time left in a chip "In <d>" after the sentence.
      await w.see(
        banner,
        /No GPU use since [\s\S]+ Your reservation will be released after [\s\S]+ if its GPU stays unused\. Work that starts close to that time, or later, may be stopped\.\s*In \S/,
        'the idle warning',
        30_000,
      );
      // The date the user reads is the one the controller scheduled (the last time of the banner; the first is when the idleness began).
      const stamps = await banner.first().locator('time[datetime]').evaluateAll((els) => els.map((e) => e.getAttribute('datetime')));
      w.check(stamps.at(-1) === fx.releaseAt, `the warning names ${stamps.at(-1)}, the controller scheduled ${fx.releaseAt}`);
      w.check(Date.parse(fx.releaseAt) > Date.now(), `the release date ${fx.releaseAt} had passed when the page was read: the journey was too slow for the warning lead`);
      await w.see(mine.locator('.status .label'), READY, 'the reservation is still there, not released yet');
    },
  },

  {
    // U21: the usage window links. The fixture gave the reservation real 24-hour slots and seeded hourly figures for 14 days;
    // on a real card nothing is seeded (noHourly), and the 14 days say that they have no measurement.
    id: 'U-usage-range',
    persona: 'team',
    needs: ['namespace', 'reservation'],
    async run(w) {
      const { page, fx } = w;
      await w.goto('/namespaces', { label: 'open My reservations' });
      const mine = row(w, fx.namespace, fx.reservation);
      const nav = mine.locator('nav.range');
      const link = (name) => nav.getByRole('link', { name });
      // The charts sit in the History fold (F15 a): open it on the first page; a window link loads the page
      // with the fold already open (review M2), which show() proves by reading the charts without opening it.
      await openHistory(w, mine);
      const show = async (range, name, words) => {
        w.must(new URL(page.url()).searchParams.get('range') === range || (range === '24h' && !new URL(page.url()).searchParams.has('range')), `the address does not carry range=${range}: ${page.url()}`);
        w.check((await link(name).getAttribute('aria-current')) === 'page', `${name} is not marked as the current window`);
        await w.see(mine.locator('figcaption').first(), words, `the charts of ${name}`);
      };
      await w.see(nav, /Last 24 hours[\s\S]*Last 14 days/, 'the usage window links', 30_000);
      await show('24h', 'Last 24 hours', /last 24 hours \(UTC\)/);
      await w.click(link('Last 14 days'), 'Last 14 days');
      w.check(await mine.locator('details.history').evaluate((d) => d.open), 'the window link loaded the page with History closed');
      if (fx.noHourly) {
        w.must(new URL(page.url()).searchParams.get('range') === '14d', `the address does not carry range=14d: ${page.url()}`);
        await w.see(mine.locator('.usage-charts'), 'No measurement in the last 14 days.', 'the 14 days without an hourly figure');
        await w.goto('/namespaces?range=24h', { label: 'open the last 24 hours again' });
        await openHistory(w, mine);
        await show('24h', 'Last 24 hours', /last 24 hours \(UTC\)/);
        return;
      }
      await show('14d', 'Last 14 days', /last 14 days \(UTC\)/);
      w.check((await link('Last 24 hours').getAttribute('aria-current')) === null, 'Last 24 hours is still marked as current on the 14-day window');
      await w.click(link('Last 24 hours'), 'Last 24 hours');
      await show('24h', 'Last 24 hours', /last 24 hours \(UTC\)/);
    },
  },
];

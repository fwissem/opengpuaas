// Team user journeys (docs/test-workflows.md section 2.1): U1-U2 (inventory),
// U4-U5 (reserve a slice, and one that has a price), U6 (a whole card), U9 (add days), U12-U14
// (release). The user is the persona "team": it edits one namespace that has
// a team and the level default.
import { datesOf, openHistory, openReserveForm, pickRow, plainText, reservedAlert, row, setName, sliceRow, toast, zones } from '../lib/portal.mjs';

const READY = /^Ready$/;

export const journeys = [
  {
    id: 'U-inventory',
    persona: 'team',
    needs: ['namespace', 'poolSlice'],
    async run(w) {
      const { page, fx } = w;
      await w.goto('/', { label: 'open the portal root' });
      w.must(new URL(page.url()).pathname === '/inventory', 'the root does not land on /inventory');
      await w.see(page.getByRole('heading', { level: 1 }), 'Free GPUs','the page heading');
      await w.see(page.locator('nav[aria-label="Main"] [aria-current="page"]'), 'Free GPUs','the current menu entry');
      const tiles = await page.locator('.tiles dt').allInnerTexts();
      for (const label of ['Cards', 'Free slices', 'In use', "My team's limit"]) {
        w.check(tiles.includes(label), `no tile "${label}" on the inventory (tiles: ${tiles.join(', ')})`);
      }
      const pool = page.locator('details.pool-figures').first();
      w.must((await pool.count()) === 1, 'the inventory shows no card of the pool');
      await w.click(pool.locator('summary'), 'open Driver and CUDA versions');
      // F15 c: a user never reads a DeviceClass, not even in the folds.
      w.check(!(await page.locator('main').textContent()).includes(fx.poolSlice), 'the inventory names the raw pool (its DeviceClass)');
      w.check(!/ on node /.test(await page.locator('main').innerText()), 'a user sees a node name on the inventory (admin only)');
      await w.click(page.getByRole('link', { name: 'Refresh', exact: true }), 'click Refresh');
      w.must(new URL(page.url()).searchParams.get('refresh') === '1', 'Refresh does not go to /inventory?refresh=1');
      await w.see(page.getByRole('heading', { level: 1 }), 'Free GPUs','the heading after Refresh');
      await zones(w);
      // F7: the limit tile names every team of the user (each namespace card says its team in a chip, F9 wording M11).
      const tile = (await page.locator('.tiles .tile', { hasText: "My team's limit" }).first().innerText()).replace(/\s+/g, ' ');
      await w.goto('/namespaces', { label: 'open My reservations for the teams', scan: false });
      const teams = (await page.locator('.card-title .label').allInnerTexts()).map((t) => t.match(/^Team (.+)$/)?.[1]).filter(Boolean);
      const missing = teams.filter((t) => !tile.includes(t));
      w.check(teams.length < 2 || missing.length === 0, `the tile "My team's limit" (${tile}) does not name the teams ${missing.join(', ')}`, 'F7');
    },
  },

  {
    id: 'U-reserve-slice',
    persona: 'team',
    needs: ['namespace', 'poolSlice', 'reservation'],
    async run(w) {
      const { page, fx } = w;
      await openReserveForm(w, { namespace: fx.namespace, pool: fx.poolSlice });
      // One row of the one list: "<GPU> - 20 GB slice - N of M free" (F9 PR 3), with the size of the fixtures.
      await pickRow(w, fx.poolSlice, sliceRow(w, ' - \\d+ of \\d+ free'), 'Size');
      await setName(w, fx.reservation);
      await w.click(page.getByRole('button', { name: 'Reserve', exact: true }), 'Reserve');
      const url = new URL(page.url());
      w.must(url.pathname === '/assign' && url.searchParams.get('reserved') === fx.reservation, `Reserve did not return to /assign?reserved=NAME (at ${url.pathname}${url.search})`);
      const alert = await reservedAlert(w, fx.reservation);
      // F9 wording R3: the alert names the reservation; its size is on My reservations.
      w.check(alert.includes(fx.reservation) && /See it on My reservations/.test(alert), 'the alert does not name the reservation or link to it');
      w.check(!/Waiting/.test(await page.locator('#reserved .label').allInnerTexts().then((t) => t.join(' '))), 'the alert says Waiting on a pool with free slices', 'F2');
      w.check(!(await plainText(page.locator('#reserved'))).includes(fx.poolSlice), 'the alert names the raw pool', 'F1');
      await w.click(page.getByRole('link', { name: 'See it on My reservations' }), 'See it on My reservations');
      const mine = row(w, fx.namespace, fx.reservation);
      await mine.waitFor();
      await w.until('the reservation is Ready', async () => {
        if (READY.test(await mine.locator('.status .label').first().innerText().catch(() => ''))) return true;
        await w.reload('reload My reservations');
        return false;
      }, { timeout: 180_000, every: 3000 });
      await zones(w);
      await w.scan('My reservations with a reservation');
    },
  },

  {
    // The cost before confirming and the box Use with OpenShift AI (decision 127).
    id: 'U-reserve-cost',
    persona: 'team',
    needs: ['namespace', 'poolSlice', 'reservation'],
    async run(w) {
      const { page, fx } = w;
      await openReserveForm(w, { namespace: fx.namespace, pool: fx.poolSlice });
      await pickRow(w, fx.poolSlice, sliceRow(w, ' - \\d+ of \\d+ free'), 'Size');
      await setName(w, fx.reservation);
      const box = page.getByLabel('Use with OpenShift AI');
      w.must(!(await box.isChecked()), 'the box Use with OpenShift AI is checked before the user chose it');
      await box.check();
      const reserve = page.getByRole('button', { name: 'Reserve', exact: true });
      await w.click(reserve, 'Reserve on a pool with a price');
      const asked = page.getByRole('heading', { level: 1, name: 'Reserve this GPU?' });
      await asked.waitFor();
      w.check(/About \d+\.\d\d EUR for /.test(await page.locator('main').innerText()), 'the page does not say what the reservation costs');
      await w.scan('The cost of a reservation');
      await w.click(page.getByRole('link', { name: 'Cancel' }), 'Cancel the reservation');
      w.must((await page.getByLabel('Name (optional)').inputValue()) === fx.reservation && (await box.isChecked()), 'Cancel lost what the user chose');
      await w.click(reserve, 'Reserve again');
      await asked.waitFor();
      await w.click(reserve, 'confirm the cost');
      await reservedAlert(w, fx.reservation);
      await w.click(page.getByRole('link', { name: 'See it on My reservations' }), 'See it on My reservations');
      const mine = row(w, fx.namespace, fx.reservation);
      await openHistory(w, mine);
      await w.see(mine.locator('dl.facts').first(), /The hardware profile is being prepared/, 'where the reservation stands with OpenShift AI');
    },
  },

  {
    id: 'U-reserve-whole-card',
    persona: 'team',
    needs: ['namespace', 'poolWhole', 'reservation'],
    async run(w) {
      const { page, fx } = w;
      await openReserveForm(w, { namespace: fx.namespace, pool: fx.poolWhole });
      // The pool offers its card as a size of 80 GB, or (whole-card mode) as card counts: either is the row "1 whole card".
      await pickRow(w, fx.poolWhole, /- 1 whole card -/, 'a whole card');
      await setName(w, fx.reservation);
      await w.click(page.getByRole('button', { name: 'Reserve', exact: true }), 'Reserve');
      const alert = await reservedAlert(w, fx.reservation);
      // F13: never announced by its memory (F9 wording R3: the size is on My reservations).
      w.check(!/\d\s*GB/.test(alert), 'the alert announces the whole card by its memory', 'F13');
      w.check(!/Waiting/.test(await page.locator('#reserved .label').allInnerTexts().then((t) => t.join(' '))), 'the alert says Waiting on a pool with free cards', 'F2');
      await w.click(page.getByRole('link', { name: 'See it on My reservations' }), 'See it on My reservations');
      await w.see(row(w, fx.namespace, fx.reservation).locator('.card-line'), /1 whole card/, 'line 2 of the reservation');
      // F10: a whole card that was held bills card-hours.
      await w.goto('/billing', { label: 'open Billing' });
      const cells = await page.locator('table tfoot tr').first().locator('td').allInnerTexts().catch(() => []);
      if (cells.length >= 2) {
        const [gbHours, cardHours] = cells.map((c) => c.trim());
        w.check(!(Number(gbHours) > 0 && /^0(\.0+)?$/.test(cardHours)), `the report shows ${gbHours} GB-hours and ${cardHours} card-hours: a zero where the pool bills none (it should say "none")`, 'F10');
      } else w.note('Billing shows no total yet: F10 not checked');
    },
  },

  {
    id: 'U-add-days',
    persona: 'team',
    needs: ['namespace', 'reservation'],
    async run(w) {
      const { page, fx } = w;
      await w.goto('/namespaces', { label: 'open My reservations' });
      const mine = row(w, fx.namespace, fx.reservation);
      await mine.waitFor();
      const field = mine.getByLabel('Days to add');
      w.check((await field.getAttribute('max')) !== null, 'the field Days to add has no max: the bound is not shown to the browser');
      const dates = datesOf(mine);
      const before = await dates.innerText();
      await field.fill('1');
      await w.click(mine.getByRole('button', { name: 'Add days' }), 'Add days');
      await toast(w, 'Days added.');
      await w.until('the dates line shows the new end date', async () => (await dates.innerText()) !== before, { timeout: 60_000, every: 2000 });
      w.must(new URL(page.url()).pathname === '/namespaces', 'Add days did not return to My reservations');
    },
  },

  {
    id: 'U-release',
    persona: 'team',
    needs: ['namespace', 'reservation'],
    async run(w) {
      const { page, fx } = w;
      await w.goto('/namespaces', { label: 'open My reservations' });
      const mine = row(w, fx.namespace, fx.reservation);
      await mine.waitFor();
      const release = () => mine.getByRole('link', { name: /^Release/ }).click();
      const opts = {
        heading: `Release ${fx.namespace}/${fx.reservation}?`,
        says: /cannot be undone/,
        button: 'Release',
      };
      // Cancel leaves the reservation as it was.
      let ask = await w.destructive('Release', release, opts);
      for (const dt of ['Reservation', 'Namespace', 'Pool and slice']) {
        w.check((await page.locator('dl.facts dt').allInnerTexts()).includes(dt), `the confirmation page has no fact "${dt}"`);
      }
      await ask.cancel();
      w.must(new URL(page.url()).pathname === '/namespaces', 'Cancel did not return to My reservations');
      await mine.waitFor();
      w.check(READY.test(await mine.locator('.status .label').first().innerText()), 'the reservation changed after Cancel');
      // The button writes.
      ask = await w.destructive('Release', release, opts);
      await ask.confirm();
      await toast(w, 'Reservation released.');
      await w.until('the reservation is gone from My reservations', async () => {
        if ((await mine.count()) === 0) return true;
        await w.reload('reload My reservations');
        return false;
      }, { timeout: 180_000, every: 3000 });
    },
  },
];

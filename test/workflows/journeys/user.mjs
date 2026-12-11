// Team user journeys (docs/test-workflows.md section 2.1): U1-U2 (inventory),
// U4-U5 (reserve a slice), U6 (a whole card), U9 (add days), U12-U14
// (release). The user is the persona "team": it edits one namespace that has
// a team and the level default.
import { openReserveForm, pickOption, reservedAlert, row, setName, toast } from '../lib/portal.mjs';

const READY = /Ready to use/;

export const journeys = [
  {
    id: 'U-inventory',
    persona: 'team',
    needs: ['namespace', 'poolSlice'],
    async run(w) {
      const { page, fx } = w;
      await w.goto('/', { label: 'open the portal root' });
      w.must(new URL(page.url()).pathname === '/inventory', 'the root does not land on /inventory');
      await w.see(page.getByRole('heading', { level: 1 }), 'Inventory', 'the page heading');
      await w.see(page.locator('nav[aria-label="Main"] [aria-current="page"]'), 'Inventory', 'the current menu entry');
      const tiles = await page.locator('.tiles dt').allInnerTexts();
      for (const label of ['Cards', 'Free slices', 'In use', 'My team quota']) {
        w.check(tiles.includes(label), `no tile "${label}" on the inventory (tiles: ${tiles.join(', ')})`);
      }
      const pool = page.locator('details.pool-figures', { hasText: fx.poolSlice }).first();
      w.must((await pool.count()) === 1, 'the inventory shows no card of the GPU type');
      await w.click(pool.locator('summary'), 'open Driver and raw names');
      await w.see(pool, fx.poolSlice, 'the raw name under Driver and raw names');
      w.check(!/ on node /.test(await page.locator('main').innerText()), 'a user sees a node name on the inventory (admin only)');
      await w.click(page.getByRole('link', { name: 'Refresh', exact: true }), 'click Refresh');
      w.must(new URL(page.url()).searchParams.get('refresh') === '1', 'Refresh does not go to /inventory?refresh=1');
      await w.see(page.getByRole('heading', { level: 1 }), 'Inventory', 'the heading after Refresh');
    },
  },

  {
    id: 'U-reserve-slice',
    persona: 'team',
    needs: ['namespace', 'poolSlice', 'reservation'],
    async run(w) {
      const { page, fx } = w;
      await openReserveForm(w, { namespace: fx.namespace, pool: fx.poolSlice });
      await pickOption(w, page.getByLabel('Size', { exact: true }), /^20\s*GB/, 'Size');
      await setName(w, fx.reservation);
      await w.click(page.getByRole('button', { name: 'Assign GPU' }), 'Assign GPU');
      const url = new URL(page.url());
      w.must(url.pathname === '/assign' && url.searchParams.get('reserved') === fx.reservation, `Assign GPU did not return to /assign?reserved=NAME (at ${url.pathname}${url.search})`);
      const alert = await reservedAlert(w, fx.reservation);
      w.check(/20\s*GB/.test(alert) && alert.includes(fx.namespace), 'the alert does not name the size and the namespace');
      await w.click(page.getByRole('link', { name: 'See it on My namespaces' }), 'See it on My namespaces');
      const mine = row(w, fx.namespace, fx.reservation);
      await mine.waitFor();
      await w.until('the reservation is Ready to use', async () => {
        if (READY.test(await mine.locator('.status .label').first().innerText().catch(() => ''))) return true;
        await w.reload('reload My namespaces');
        return false;
      }, { timeout: 180_000, every: 3000 });
      await w.scan('My namespaces with a reservation');
    },
  },

  {
    id: 'U-reserve-whole-card',
    persona: 'team',
    needs: ['namespace', 'poolWhole', 'reservation'],
    async run(w) {
      const { page, fx } = w;
      await openReserveForm(w, { namespace: fx.namespace, pool: fx.poolWhole });
      await w.see(page.locator('main'), /on one node/, 'the whole-card text');
      await pickOption(w, page.getByLabel('Cards', { exact: true }), /^1 card/, 'Cards');
      await setName(w, fx.reservation);
      await w.click(page.getByRole('button', { name: 'Assign GPU' }), 'Assign GPU');
      const alert = await reservedAlert(w, fx.reservation);
      w.check(/1 whole card/.test(alert), 'the alert does not say "1 whole card"');
      await w.click(page.getByRole('link', { name: 'See it on My namespaces' }), 'See it on My namespaces');
      await w.see(row(w, fx.namespace, fx.reservation), /1 card/, 'the facts of the reservation');
    },
  },

  {
    id: 'U-add-days',
    persona: 'team',
    needs: ['namespace', 'reservation'],
    async run(w) {
      const { page, fx } = w;
      await w.goto('/namespaces', { label: 'open My namespaces' });
      const mine = row(w, fx.namespace, fx.reservation);
      await mine.waitFor();
      const field = mine.getByLabel('Days to add');
      w.check((await field.getAttribute('max')) !== null, 'the field Days to add has no max: the bound is not shown to the browser');
      const timeline = mine.locator('ol.timeline');
      const before = await timeline.innerText();
      await field.fill('1');
      await w.click(mine.getByRole('button', { name: 'Add days' }), 'Add days');
      await toast(w, 'Reservation extended.');
      await w.until('the timeline shows the new end date', async () => (await timeline.innerText()) !== before, { timeout: 60_000, every: 2000 });
      w.must(new URL(page.url()).pathname === '/namespaces', 'Add days did not return to My namespaces');
    },
  },

  {
    id: 'U-release',
    persona: 'team',
    needs: ['namespace', 'reservation'],
    async run(w) {
      const { page, fx } = w;
      await w.goto('/namespaces', { label: 'open My namespaces' });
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
      w.must(new URL(page.url()).pathname === '/namespaces', 'Cancel did not return to My namespaces');
      await mine.waitFor();
      w.check(READY.test(await mine.locator('.status .label').first().innerText()), 'the reservation changed after Cancel');
      // The button writes.
      ask = await w.destructive('Release', release, opts);
      await ask.confirm();
      await toast(w, 'Reservation released.');
      await w.until('the reservation is gone from My namespaces', async () => {
        if ((await mine.count()) === 0) return true;
        await w.reload('reload My namespaces');
        return false;
      }, { timeout: 180_000, every: 3000 });
    },
  },
];

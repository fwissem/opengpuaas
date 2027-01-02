// Administrator journeys, second part (docs/test-workflows.md section 2.3):
// A4-A8 (reservation actions), A9 (past), A12-A16 (pools), A17-A18 (usage),
// A19-A21 (settings), A22 (guide), A24 (inventory), A25-A28 (Observe). A23 is in T-approve.
// Nothing here confirms a MIG switch.
import { row, toast, toastBox } from '../lib/portal.mjs';

const h1 = (w) => w.page.getByRole('heading', { level: 1 });
const anyToast = (w) => w.seeToast(toastBox(w), /\S/, 'a message after the write');
const poolCard = (w, pool) => w.page.locator(`section[id="pool-${pool}"]`);

// openActions opens the row menu of a reservation on Reservations.
async function openActions(w, ns, name) {
  await w.goto(`/admin?namespace=${encodeURIComponent(ns)}`, { label: 'open Reservations of the namespace' });
  const mine = row(w, ns, name);
  await mine.waitFor();
  await w.click(mine.getByLabel('Actions'), 'open the row menu Actions');
  return mine;
}

export const journeys = [
  {
    // A4 renew longer, A5 renew shorter (asks first).
    id: 'A-renew',
    persona: 'admin',
    needs: ['namespace', 'reservation'],
    async run(w) {
      const { fx } = w;
      let mine = await openActions(w, fx.namespace, fx.reservation);
      await mine.getByLabel(/New total duration/).fill('48h');
      await w.click(mine.getByRole('button', { name: 'Renew' }), 'Renew to 48h');
      await toast(w, 'Reservation renewed.');
      mine = await openActions(w, fx.namespace, fx.reservation);
      await mine.getByLabel(/New total duration/).fill('2h');
      const ask = await w.destructive('Shorten', () => mine.getByRole('button', { name: 'Renew' }).click(), {
        heading: `Shorten reservation ${fx.namespace}/${fx.reservation}?`,
        says: /undone/,
        button: 'Shorten',
      });
      await ask.cancel();
      mine = await openActions(w, fx.namespace, fx.reservation);
      await mine.getByLabel(/New total duration/).fill('2h');
      const again = await w.destructive('Shorten', () => mine.getByRole('button', { name: 'Renew' }).click(), {
        heading: `Shorten reservation ${fx.namespace}/${fx.reservation}?`,
        says: /undone/,
        button: 'Shorten',
      });
      await again.confirm();
      await anyToast(w);
      // F22: a plain number of days is a duration, as on the user form.
      mine = await openActions(w, fx.namespace, fx.reservation);
      await mine.getByLabel(/New total duration/).fill('1');
      await w.act('Renew to "1"', () => mine.getByRole('button', { name: 'Renew' }).click(), { expect: [400, 422] });
      w.check([400, 422].includes(w.lastStatus), `a bare "1" answered ${w.lastStatus}: it is still refused`);
      const shown = w.page.locator('form input[name="duration"]');
      w.check((await shown.count()) === 1 && (await shown.inputValue()) === '1', 'the refused Renew does not show the form again with the typed value (a dead end)', 'F22');
      w.check(/unit/i.test(await w.page.locator('main').innerText()), 'the refused Renew gives no hint about the unit', 'F22');
    },
  },

  {
    // A6: delete a reservation.
    id: 'A-delete',
    persona: 'admin',
    needs: ['namespace', 'reservation'],
    async run(w) {
      const { fx } = w;
      const opts = { heading: `Delete ${fx.namespace}/${fx.reservation}?`, says: /cannot be undone/, button: 'Delete' };
      let mine = await openActions(w, fx.namespace, fx.reservation);
      const ask = await w.destructive('Delete', () => mine.getByRole('link', { name: /^Delete/ }).click(), opts);
      await ask.cancel();
      mine = await openActions(w, fx.namespace, fx.reservation);
      const again = await w.destructive('Delete', () => mine.getByRole('link', { name: /^Delete/ }).click(), opts);
      await again.confirm();
      await anyToast(w);
      await w.until('the reservation is gone', async () => {
        await w.goto(`/admin?namespace=${encodeURIComponent(fx.namespace)}`, { label: 'reload Reservations', scan: false });
        return (await row(w, fx.namespace, fx.reservation).count()) === 0;
      }, { timeout: 120_000, every: 3000 });
    },
  },

  {
    // A7: reclaim now, on a reservation a pod of the test uses.
    id: 'A-reclaim',
    persona: 'admin',
    needs: ['namespace', 'reservation', 'pod'],
    async run(w) {
      const { page, fx } = w;
      const opts = { heading: `Reclaim now ${fx.namespace}/${fx.reservation}?`, says: /cannot be undone/, button: 'Reclaim now' };
      let mine = await openActions(w, fx.namespace, fx.reservation);
      const ask = await w.destructive('Reclaim now', () => mine.getByRole('link', { name: /^Reclaim now/ }).click(), opts);
      await w.see(page.locator('.alert-danger'), /pods listed are stopped now/, 'the red alert');
      await w.see(page.locator('ul.pod-list'), fx.pod, 'the pod on the page');
      await ask.cancel();
      mine = await openActions(w, fx.namespace, fx.reservation);
      const again = await w.destructive('Reclaim now', () => mine.getByRole('link', { name: /^Reclaim now/ }).click(), opts);
      await page.getByLabel('Reason').fill('workflow suite');
      await again.confirm();
      await toast(w, 'Reservation reclaimed: its pods are being stopped.');
      // F6: the reason stays readable once the reservation is gone.
      let rows = '';
      await w.until('the reservation is on Past reservations', async () => {
        await w.goto(`/admin/past?namespace=${encodeURIComponent(fx.namespace)}`, { label: 'open Past reservations', scan: false });
        rows = await page.locator('main table').innerText().catch(() => '');
        return rows.includes(fx.reservation);
      }, { timeout: 240_000, every: 10_000 });
      // The admin page says where the reason was (the reclaim event, which expires); the user page says whom to ask.
      w.check(/Reclaimed\s+by an administrator\. The reclaim event recorded the reason\. Events expire\./.test(rows), 'Past reservations must identify the reclaim event and warn that events expire', 'F6');
    },
  },

  {
    // A8: make a Timed reservation Lifetime directly.
    id: 'A-make-lifetime',
    persona: 'admin',
    needs: ['namespace', 'reservation'],
    async run(w) {
      const { page, fx } = w;
      let mine = await openActions(w, fx.namespace, fx.reservation);
      await w.click(mine.getByRole('link', { name: /^Make Lifetime/ }), 'Make Lifetime…');
      await w.see(page.getByRole('heading', { level: 2, name: `Make ${fx.namespace}/${fx.reservation} Lifetime?` }), 'Lifetime?', 'the heading of the page that asks');
      await w.click(page.getByRole('link', { name: 'Keep it Timed' }), 'Keep it Timed');
      mine = await openActions(w, fx.namespace, fx.reservation);
      await w.click(mine.getByRole('link', { name: /^Make Lifetime/ }), 'Make Lifetime…');
      const make = page.getByRole('button', { name: 'Make Lifetime', exact: true });
      w.must(await make.isEnabled(), 'Make Lifetime is disabled: the team has no lifetime limit');
      await w.click(make, 'Make Lifetime');
      await toast(w, 'Made Lifetime.');
    },
  },

  {
    id: 'A-past',
    persona: 'admin',
    needs: ['namespace', 'poolSlice'],
    async run(w) {
      const { page, fx } = w;
      await w.goto('/admin/past', { label: 'open Past reservations' });
      await w.see(h1(w), 'Past reservations', 'the page heading');
      await page.getByLabel('Namespace', { exact: true }).fill(fx.namespace);
      await page.getByLabel('Pool', { exact: true }).selectOption(fx.poolSlice);
      await w.click(page.getByRole('button', { name: 'Filter' }), 'Filter');
      const q = new URL(page.url()).searchParams;
      w.check(q.get('namespace') === fx.namespace && q.get('pool') === fx.poolSlice && q.has('month'), 'the filters are not in the URL');
      await w.see(page.locator('main'), /No reservation matches the filters\.|Ended/, 'the table or its empty line');
    },
  },

  {
    // A12 saves, A13 asks before a change that switches something off.
    id: 'A-pool-settings',
    persona: 'admin',
    needs: ['poolSlice'],
    async run(w) {
      const { page, fx } = w;
      await w.goto('/admin/pools', { label: 'open Pools and cards' });
      const card = poolCard(w, fx.poolSlice);
      const name = `Workflow ${Date.now() % 100000}`;
      await card.getByLabel('Display name').fill(name);
      await w.click(card.getByRole('button', { name: /^Save / }).first(), 'Save the pool');
      await toast(w, 'Pool saved.');
      await w.see(poolCard(w, fx.poolSlice).locator('h3').first(), name, 'the new name of the pool');
      await poolCard(w, fx.poolSlice).getByLabel('Pool enabled').uncheck();
      const ask = await w.destructive('Disable the pool', () => poolCard(w, fx.poolSlice).getByRole('button', { name: /^Save / }).first().click(), {
        heading: /^Change pool/,
        says: /pool/i,
        button: 'Save',
      });
      await ask.cancel();
      await w.goto('/admin/pools', { label: 'open Pools and cards again' });
      w.check(await poolCard(w, fx.poolSlice).getByLabel('Pool enabled').isChecked(), 'the pool is disabled although Cancel was pressed');
    },
  },

  {
    // A14: add a price entry and remove it.
    id: 'A-price',
    persona: 'admin',
    needs: ['poolSlice'],
    async run(w) {
      const { page, fx } = w;
      await w.goto('/admin/pools', { label: 'open Pools and cards' });
      const open = () => poolCard(w, fx.poolSlice).locator('summary', { hasText: 'price entries of' });
      await w.click(open(), 'open the price entries');
      const card = poolCard(w, fx.poolSlice);
      // A week after the day offered, which is tomorrow in UTC: a price of tomorrow would be
      // in force, and not removable, when midnight passes during the wait below.
      const from = card.locator('input[name="priceFrom"]');
      const day = new Date(Date.parse(await from.inputValue()) + 7 * 24 * 3600 * 1000).toISOString().slice(0, 10);
      await from.fill(day);
      await card.getByLabel(/^Cost per GB-hour/).fill('0.55');
      await w.click(card.getByRole('button', { name: 'Add price entry' }), 'Add price entry');
      await toast(w, 'Price entry added.');
      // The controller writes the entry into the pool's status. A removal that meets
      // that write is refused ("Changed since you looked"), so wait until the row of
      // this day shows the amount with a unit: the unit comes from the status.
      const added = poolCard(w, fx.poolSlice).locator('tr').filter({ has: page.locator(`[id="price-${fx.poolSlice}-${day}T00:00:00Z"]`) });
      const remove = added.getByRole('button', { name: /Remove/ });
      await w.until('the new entry shows its amount with a unit', async () => {
        const rows = await added.count();
        w.must(rows <= 1, `${rows} rows for the new entry`);
        if (rows === 1 && /^0\.55 \S/.test((await added.locator('td').first().innerText()).trim()) && (await remove.count()) === 1) return true;
        await w.reload('reload Pools and cards');
        return false;
      });
      const ask = await w.destructive('Remove the entry', () => remove.click(), {
        heading: /^Remove the price from /,
        says: /Price from then on:/,
        button: 'Remove the price',
      });
      await ask.confirm();
      await toast(w, 'Entry removed.');
      const editors = await page.locator(`section[id="pool-${fx.poolSlice}"] input[name="priceFrom"]`).count();
      w.check(editors === 1, `${editors} price editors of the pool after the removal, want 1`);
      w.check((await added.count()) === 0, 'the removed entry is still listed');
    },
  },

  {
    // A15 and A16: put a card in maintenance and clear it, each through its confirmation.
    id: 'A-maintenance',
    persona: 'admin',
    needs: ['poolSecond'],
    async run(w) {
      const { page, fx } = w;
      await w.goto('/admin/pools', { label: 'open Pools and cards' });
      const open = () => poolCard(w, fx.poolSecond).locator('summary', { hasText: 'maintenance of' });
      await w.click(open(), 'open the maintenance of the pool');
      const card = poolCard(w, fx.poolSecond);
      const target = card.getByLabel('Card or node');
      const options = await target.locator('option').allInnerTexts();
      const i = options.findIndex((o) => /^Card/.test(o.trim()));
      w.must(i >= 0, `the maintenance form offers no card: ${JSON.stringify(options)}`);
      await target.selectOption({ index: i });
      const when = new Date(Date.now() + 2 * 3600_000).toISOString().slice(0, 16);
      await card.getByLabel(/^In maintenance from/).fill(when);
      const put = await w.destructive('Put in maintenance', () => card.getByRole('button', { name: 'Put in maintenance' }).click(), { heading: /^Put Card .* in maintenance\?$/, says: /In maintenance from/, button: 'Put in maintenance' });
      await put.confirm();
      await toast(w, 'Card put in maintenance.');
      await w.goto('/inventory', { label: 'open the inventory' });
      await w.see(page.locator('main'), /Maintenance from/, 'the maintenance label on the card');

      await w.goto('/admin/pools', { label: 'open Pools and cards' });
      const clear = () => poolCard(w, fx.poolSecond).getByRole('button', { name: /^Clear the maintenance/ });
      if (!(await clear().isVisible())) await w.click(open(), 'open the maintenance of the pool');
      const ask = await w.destructive('Clear the maintenance', () => clear().click(), { heading: /^Clear the maintenance of/, says: /\S/, button: 'Clear' });
      await ask.cancel();
      if (!(await clear().isVisible())) await w.click(open(), 'open the maintenance of the pool');
      const again = await w.destructive('Clear the maintenance', () => clear().click(), { heading: /^Clear the maintenance of/, says: /\S/, button: 'Clear' });
      await again.confirm();
      await toast(w, 'Maintenance cleared.');
    },
  },

  {
    // A17 and A18.
    id: 'A-usage',
    persona: 'admin',
    needs: [],
    async run(w) {
      const { page } = w;
      await w.goto('/admin/billing', { label: 'open the old address /admin/billing' });
      w.must(new URL(page.url()).pathname === '/admin/usage', `/admin/billing led to ${new URL(page.url()).pathname}, not /admin/usage`);
      await w.see(h1(w), 'Usage and billing', 'the page heading');
      for (const title of ['GB-hours this month', 'Reservations started and ended']) {
        w.check((await page.getByRole('heading', { name: title }).count()) === 1, `no card "${title}"`);
      }
      await w.see(page.getByRole('heading', { name: /Usage and cost/ }), 'all teams', 'the report heading');
      w.check(/UTC/.test(await page.locator('main').innerText()), 'the charts do not say UTC');
      await w.click(page.getByRole('button', { name: 'Show report' }), 'Show report');
      await w.act('Export CSV', () => page.getByRole('link', { name: 'Export CSV' }).click(), { scan: false });
      await w.act('Export JSON', () => page.getByRole('link', { name: 'Export JSON' }).click(), { scan: false });
    },
  },

  {
    // A25 to A28: the fleet, the pools over time, a problem with what to do, its card, the filter and the file.
    // fx.problem is the text of a problem the card at the address fx.card has: another card may have the same one.
    // fx.nodeOutside, when given, is a node outside OpenGPUaaS; fx.refusedTeam a team that holds nothing and has a refused request.
    id: 'A-observe',
    persona: 'admin',
    needs: ['problem', 'card'],
    async run(w) {
      const { page, fx } = w;
      const tab = (name) => page.getByRole('navigation', { name: 'Observe' }).getByRole('link', { name, exact: true });
      await w.goto('/admin/fragmentation', { label: 'open the old address /admin/fragmentation' });
      w.must(new URL(page.url()).pathname === '/admin/observe/cards', `/admin/fragmentation led to ${new URL(page.url()).pathname}, not /admin/observe/cards`);
      await w.see(h1(w), 'Cards', 'the page heading');

      await w.click(page.locator('nav[aria-label="Main"]').getByRole('link', { name: 'Observe', exact: true }), 'open Observe from the menu');
      await w.see(h1(w), 'Fleet overview', 'the page heading');
      if (fx.nodeOutside) await w.see(page.locator('#outside'), fx.nodeOutside, 'the node outside OpenGPUaaS');

      await w.click(tab('Over time'), 'open Over time');
      await w.see(h1(w), 'Over time', 'the page heading');
      await w.see(page.locator('#pool-0'), 'Hours recorded', 'the figures of the first pool');
      await w.see(page.locator('#pool-0').getByRole('heading', { name: 'Demand', exact: true }), 'Demand', 'its demand');
      await w.act('Download CSV of the days', () => page.getByRole('link', { name: 'Download CSV of the idle share and demand by the day' }).click(), { scan: false });
      await w.goto('/admin/overview', { label: 'open the old address /admin/overview' });
      w.must(new URL(page.url()).pathname === '/admin/observe/time', `/admin/overview led to ${new URL(page.url()).pathname}, not /admin/observe/time`);

      await w.click(tab('Problems'), 'open the Problems');
      await w.see(h1(w), 'Problems', 'the page heading');
      const problem = () => page.locator('#problems tbody tr', { hasText: fx.problem, has: page.locator(`a[href="${fx.card}"]`) });
      await w.see(problem(), fx.problem, 'the problem of the card');
      const fix = await problem().locator('td[data-label="What to do"]').innerText();
      w.check(fix.trim().length > 20, `the problem says nothing to do: "${fix}"`);
      const node = (await problem().locator('td[data-label="Where"]').innerText()).match(/node (\S+)/)?.[1];
      w.must(node, 'the problem names no node');

      if (fx.refusedTeam) {
        await page.getByLabel('Team', { exact: true }).selectOption(fx.refusedTeam);
        await w.click(page.getByRole('button', { name: 'Filter', exact: true }), 'Filter on a team that holds nothing');
        await w.see(page.locator('#problems tbody tr'), `team ${fx.refusedTeam}`, 'the refused request of the team');
        await w.click(page.getByRole('link', { name: 'Clear the filters' }), 'Clear the filters');
      }

      await page.getByLabel('Node', { exact: true }).selectOption(node);
      await w.click(page.getByRole('button', { name: 'Filter', exact: true }), 'Filter on the node');
      w.check(new URL(page.url()).searchParams.get('node') === node, 'the filter is not in the URL');
      await w.see(problem(), fx.problem, 'the problem after the filter');
      const link = page.locator('#problems').getByRole('link', { name: 'Download CSV' });
      w.check(new URL(await link.getAttribute('href'), w.base).searchParams.get('node') === node, 'the file has not the filter of the page');
      await w.act('Download CSV', () => link.click(), { scan: false });

      await w.click(problem().locator(`a[href="${fx.card}"]`), 'open the card of the problem');
      await w.see(h1(w), /^Card \d+, /, 'the heading of the card');
      await w.see(page.locator('main'), /last error: \d+/, 'the error of the card');
    },
  },

  {
    // A19, A20 and A21: Settings, and the MIG card. A MIG switch is opened and left, never confirmed.
    id: 'A-settings',
    persona: 'admin',
    needs: [],
    async run(w) {
      const { page } = w;
      await w.goto('/admin/settings', { label: 'open Settings' });
      for (const title of ['Keys in force', 'Service levels', 'New pools', 'Idle reservations', 'New reservations', 'MIG mode', 'Billing', 'Preview other keys']) {
        w.check((await page.getByRole('heading', { name: title, exact: true }).count()) === 1, `Settings has no card "${title}"`);
      }
      const card = page.locator('section.card', { has: page.getByRole('heading', { name: 'MIG mode', exact: true }) });
      const sw = card.getByRole('link', { name: /^Switch to / });
      if (!(await sw.count())) {
        // A20: the portal administrator has no right to the switch.
        w.check(/Read-only/.test(await card.innerText()), 'the MIG card is not read only');
        await w.goto('/admin/settings/mig?mode=Dynamic', { label: 'open the MIG switch by its address', expect: [403] });
        w.check(w.lastStatus === 403, `the MIG switch without the right answered ${w.lastStatus}, not 403`);
        return;
      }
      // A21: with the right, the page that asks.
      const target = (await sw.innerText()).match(/Switch to (\w+)/)[1];
      await w.click(sw, 'Switch to ' + target);
      await w.see(h1(w), `Switch the MIG mode to ${target}?`, 'the heading of the MIG page');
      if (target === 'Dynamic') {
        const ack = page.getByLabel('I understand Dynamic MIG is a Technology Preview, not for production');
        w.check(!(await ack.isChecked()), 'the acknowledgment of the Technology Preview is ticked beforehand');
      }
      const keep = page.getByRole('link', { name: /^Keep / });
      w.must(await keep.isVisible(), 'no link Keep… on the MIG page');
      await w.click(keep, 'Keep the mode');
      w.must(new URL(page.url()).pathname === '/admin/settings', 'Keep did not return to Settings');
    },
  },

  {
    // A22.
    id: 'A-guide',
    persona: 'admin',
    needs: [],
    async run(w) {
      const { page } = w;
      await w.goto('/help', { label: 'open Help' });
      await w.click(page.getByRole('link', { name: 'Administrator guide' }), 'open the administrator guide');
      w.must(new URL(page.url()).pathname === '/admin/guide', 'the link did not open /admin/guide');
      w.check(((await h1(w).innerText()) ?? '').trim().length > 0, 'the administrator guide has no heading');
      const field = page.locator('main input[name="q"]');
      const query = 'which GPUs who gets';
      await field.fill(query);
      await w.click(page.locator('main form[role="search"]').getByRole('button', { name: 'Search', exact: true }), 'search the administrator guide');
      const result = new URL(page.url());
      w.must(result.pathname === '/admin/guide' && result.searchParams.get('q') === query, 'administrator search lost the query');
      const row = page.getByRole('listitem').filter({ hasText: 'who gets which GPUs' });
      const topic = row.locator('a[href="/admin/guide/operations"]');
      w.must((await topic.count()) === 1, 'administrator search did not return the matching topic');
      await w.click(topic, 'open the matching administrator topic');
      w.must(new URL(page.url()).pathname === '/admin/guide/operations', 'the search opened the wrong topic');
      await w.goto('/admin/guide', { label: 'return to the administrator guide' });
      await w.click(page.locator('nav[aria-label="Guide topics"] a[href="/admin/guide/pools-and-sizes"]'), 'open the first guide topic');
      w.must(new URL(page.url()).pathname === '/admin/guide/pools-and-sizes', 'the first topic did not open');
      await w.click(page.locator('a[rel="next"]'), 'read the next topic');
      w.must(new URL(page.url()).pathname === '/admin/guide/teams', 'the next topic did not open');
      await w.click(page.locator('a[rel="prev"]'), 'return to the previous topic');
      w.check(new URL(page.url()).pathname === '/admin/guide/pools-and-sizes', 'the previous topic did not open');
      await w.goto('/admin/guide#how-deleting-and-expiry-work', { label: 'open an anchor of the guide' });
      w.check((await page.locator('[id="how-deleting-and-expiry-work"]').count()) === 1, 'the anchor how-deleting-and-expiry-work is missing');
    },
  },

  {
    // A24: the inventory of an administrator names nodes.
    id: 'A-inventory',
    persona: 'admin',
    needs: [],
    async run(w) {
      await w.goto('/inventory', { label: 'open the inventory' });
      await w.see(w.page.locator('main'), / on node /, 'a node name on a card line');
    },
  },
];

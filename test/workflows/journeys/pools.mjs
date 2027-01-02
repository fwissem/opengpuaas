// Administrator journeys of the managed pools (docs/test-workflows.md section
// 2.5). They run in CI only: internal/portal/journeys_pools_test.go says why.
import { FORM_ACTION_BLOCKED, toast } from '../lib/portal.mjs';

const h1 = (w) => w.page.getByRole('heading', { level: 1 });
const main = (w) => w.page.locator('main');
const state = (w) => w.page.locator('#state');
const settings = (w) => w.page.locator(`section[id="pool-${w.fx.poolManaged}"]`);
// listed is the state of the pool in the list.
const listed = (w) => w.page.locator('#pool-list tbody tr').filter({ hasText: w.fx.poolTitle }).locator('td').first();
const openPool = (w, opts) => w.goto(`/admin/pools/${encodeURIComponent(w.fx.poolManaged)}`, { label: 'open the page of the pool', ...opts });

// askToCreate fills the form for the model of the fixtures and opens the page
// that asks.
async function askToCreate(w) {
  await w.goto('/admin/pools', { label: 'open Pools and cards' });
  await w.click(w.page.getByRole('link', { name: 'Create a pool', exact: true }), 'Create a pool');
  await w.see(h1(w), 'Create a pool', 'the page heading');
  await w.page.getByRole('radio', { name: w.fx.newModel }).check();
  return w.destructive('Create', () => w.page.getByRole('button', { name: 'Check' }).click(), {
    heading: `Create pool ${w.fx.newModel}?`, says: /Undo: delete the pool/, button: 'Create pool',
  });
}

// askNodes ticks only the node of the fixtures and opens the page that asks.
async function askNodes(w) {
  await openPool(w);
  await w.click(w.page.locator('summary', { hasText: 'Change the nodes' }), 'open Change the nodes');
  await w.page.getByRole('radio', { name: 'Only these' }).check();
  for (const box of await w.page.locator('#nodes input[name="node"]:not([disabled])').all()) {
    await box.setChecked((await box.getAttribute('value')) === w.fx.poolNode);
  }
  return w.destructive('Change the nodes', () => w.page.locator('#nodes').getByRole('button', { name: 'Check' }).click(), {
    heading: /^Change the nodes of pool .*\?$/, says: /the old nodes stay in force/, button: 'Change the nodes',
  });
}

const askDelete = (w, opts) => w.destructive('Delete the pool', () => w.page.getByRole('button', { name: 'Delete the pool' }).click(), {
  heading: /^Delete pool .*\?$/, says: /cannot be undone/, button: 'Delete the pool', ...opts,
});

// askToOpen switches the pool on in its form and opens the page that asks.
async function askToOpen(w) {
  await w.goto('/admin/pools', { label: 'open Pools and cards' });
  await settings(w).getByLabel('Pool enabled').check();
  return w.destructive('Open the pool', () => settings(w).getByRole('button', { name: `Save ${w.fx.poolTitle}`, exact: true }).click(), {
    heading: `Open pool ${w.fx.poolTitle}?`, says: /Teams with access: .*It opens at once\./s, button: 'Open the pool',
  });
}

export const journeys = [
  {
    // Cancel first. The operator does not run in CI: the pool stays checked.
    id: 'P-create',
    persona: 'admin',
    needs: ['newModel'],
    async run(w) {
      await (await askToCreate(w)).cancel();
      const ask = await askToCreate(w);
      await w.see(w.page.locator('#yaml'), 'kind: GPUPoolClass', 'the file for Git');
      await ask.confirm();
      await toast(w, 'Pool created. It is being prepared.');
      await w.see(state(w), 'Being checked', 'the state of the new pool');
    },
  },
  {
    // The second click finds the pool as wanted: no error page.
    id: 'P-double-click',
    persona: 'admin',
    needs: ['newModel'],
    async run(w) {
      await askToCreate(w);
      await w.act('double click on Create pool', () => w.page.getByRole('button', { name: 'Create pool', exact: true }).dblclick());
      await w.see(state(w), 'Being checked', 'the page of the pool');
    },
  },
  {
    // The session ends while the page asks: the page says so, and nothing is made.
    id: 'P-session-ended',
    persona: 'admin',
    isolated: true,
    needs: ['newModel'],
    async run(w) {
      await askToCreate(w);
      await w.page.context().clearCookies();
      await w.act('Create pool without a session', () => w.page.getByRole('button', { name: 'Create pool', exact: true }).click(), { scan: false, console: FORM_ACTION_BLOCKED });
      await w.see(w.page.locator('#session-ended'), 'Your session has ended', 'the ended session');
    },
  },
  {
    id: 'P-nodes',
    persona: 'admin',
    needs: ['poolManaged', 'poolNode'],
    async run(w) {
      await (await askNodes(w)).confirm();
      await toast(w, 'Nodes changed. The operator looks at them now.');
      await w.see(state(w), /Wanted: .*In force: /s, 'the nodes wanted and in force');
    },
  },
  {
    // Tab 2 confirms what tab 1 changed meanwhile: it is asked again.
    id: 'P-two-tabs',
    persona: 'admin',
    needs: ['poolManaged', 'poolNode'],
    async run(w) {
      const tab2 = await w.page.context().newPage();
      await w.onPage(tab2, async () => {
        await openPool(w, { scan: false });
        await askDelete(w);
      });
      await (await askNodes(w)).confirm();
      await toast(w, 'Nodes changed. The operator looks at them now.');
      await w.onPage(tab2, async () => {
        await w.act('tab 2: delete the pool as it was', () => w.page.getByRole('button', { name: 'Delete the pool', exact: true }).click());
        await w.see(main(w), 'This changed since you looked. Nothing was written. Read it again.', 'the page that asks again');
        await w.scan('tab 2: asked again', true);
      });
      await tab2.close();
    },
  },
  {
    // A reservation holds the pool: nothing to confirm, the page names it.
    id: 'P-delete-blocked',
    persona: 'admin',
    needs: ['poolManaged', 'namespace', 'reservation'],
    async run(w) {
      await openPool(w);
      w.must((await askDelete(w, { expect: [409] })) === null, 'a pool that a reservation holds can be deleted');
      await w.see(main(w), 'cannot be deleted yet. Nothing was changed.', 'the refusal');
      const held = w.page.locator('#held');
      await w.see(held, `${w.fx.namespace}/${w.fx.reservation}`, 'what still holds the pool');
      await w.scan('the refusal', true);
      await w.click(held.getByRole('link', { name: `Open the reservations of ${w.fx.namespace}` }), 'open its reservations');
      await w.see(h1(w), 'Reservations', 'the page heading');
    },
  },
  {
    // The pool stays, being deleted, until the operator lets it go.
    id: 'P-delete',
    persona: 'admin',
    needs: ['poolManaged'],
    async run(w) {
      await openPool(w);
      await (await askDelete(w)).cancel();
      await (await askDelete(w)).confirm();
      await toast(w, 'Deletion asked. This page shows how far it is.');
      await w.see(state(w), 'Deletion asked', 'the state of the pool');
    },
  },
  {
    // The page says who can reserve and at what price before the pool opens.
    id: 'P-open',
    persona: 'admin',
    needs: ['poolManaged', 'poolTitle'],
    async run(w) {
      await (await askToOpen(w)).cancel();
      await w.see(listed(w), 'Ready and closed', 'the state after Cancel');
      const ask = await askToOpen(w);
      await w.see(main(w), `Users will see: ${w.fx.poolTitle},`, 'what users will see');
      await w.see(main(w), /Price now: 1 /, 'the price');
      await ask.confirm();
      await toast(w, 'Pool saved.');
      await w.see(listed(w), 'Open', 'the state in the list');
    },
  },
  {
    // At once for the first price only.
    id: 'P-first-price',
    persona: 'admin',
    needs: ['poolManaged'],
    async run(w) {
      await w.goto('/admin/pools', { label: 'open Pools and cards' });
      await w.click(settings(w).locator('summary', { hasText: 'price entries of' }), 'open the price entries');
      const now = settings(w).getByRole('radio', { name: 'From now' });
      w.must(!(await now.isChecked()), 'a start is chosen beforehand');
      await now.check();
      await settings(w).getByLabel(/^Cost per GB-hour/).fill('0.55');
      await w.click(settings(w).getByRole('button', { name: 'Add price entry' }), 'Add price entry');
      await toast(w, 'Price entry added.');
      // The harness plays the controller: it applies the price before it answers the save.
      const price = settings(w).locator('tbody tr').filter({ has: w.page.locator(`th[id^="price-${w.fx.poolManaged}-"]`) });
      await w.see(price.locator('td').nth(0), /^\s*0\.55 cost units\s*$/, 'the amount in the open list');
      await w.see(price.locator('td').nth(1), /^\s*Applied, in force\s*$/, 'the state in the open list');
      w.check((await price.count()) === 1, 'more than one price after the first');
      w.check((await now.count()) === 0, 'a second price is offered at once');
      w.check((await settings(w).getByRole('button', { name: /Remove/ }).count()) === 0, 'the first price can be removed after its start');
    },
  },
];

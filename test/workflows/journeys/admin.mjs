// Administrator journeys (docs/test-workflows.md section 2.3), read only:
// A1 (Home), A2-A3 (Reservations), A10 (Teams and namespaces), A11 (Pools and
// cards). The persona "admin" holds the binding opengpuaas-admin.
import { localSettings } from '../lib/notice-checks.mjs';
import { row } from '../lib/portal.mjs';

const current = (w) => w.page.locator('nav[aria-label="Main"] [aria-current="page"]');
const h1 = (w) => w.page.getByRole('heading', { level: 1 });

export const journeys = [
  {
    id: 'A-home',
    persona: 'admin',
    needs: [],
    async run(w) {
      const { page } = w;
      await w.goto('/admin/home', { label: 'open Administration home' });
      await w.see(h1(w), 'Administration', 'the page heading');
      await w.see(current(w), 'Home', 'the current menu entry');
      w.check((await page.getByRole('heading', { name: 'Needs your action' }).count()) === 1, 'no card "Needs your action"');
      w.check((await page.getByRole('link', { name: 'Lifetime requests (Approvals)' }).count()) === 1, 'no link "Lifetime requests (Approvals)"');
      const group = page.locator('nav[aria-label="Main"] section', { has: page.getByRole('heading', { name: 'Administration', level: 2 }) });
      for (const entry of ['Home', 'Reservations', 'Teams and namespaces', 'Pools and cards', 'Observe', 'Usage and billing', 'Settings']) {
        w.check((await group.getByRole('link', { name: entry, exact: true }).count()) === 1, `the menu group Administration has no entry "${entry}"`);
      }
      await w.click(group.getByRole('link', { name: 'Reservations', exact: true }), 'open Reservations from the menu');
      await w.see(current(w), 'Reservations', 'the current menu entry on Reservations');
      if (w.fx.localNoticeCase) await localSettings(w);
    },
  },

  {
    id: 'A-reservations',
    persona: 'admin',
    needs: ['namespace', 'reservation'],
    async run(w) {
      const { page, fx } = w;
      await w.goto('/admin', { label: 'open Reservations' });
      await w.see(h1(w), 'Reservations', 'the page heading');
      await page.getByLabel('Namespace', { exact: true }).selectOption(fx.namespace);
      const phases = await page.getByLabel('Phase', { exact: true }).locator('option').allInnerTexts();
      const reserved = phases.find((p) => /^Reserved|^Ready/.test(p.trim()));
      if (reserved) await page.getByLabel('Phase', { exact: true }).selectOption({ label: reserved });
      await w.click(page.getByRole('button', { name: 'Filter' }), 'Filter');
      w.must(new URL(page.url()).searchParams.get('namespace') === fx.namespace, 'Filter did not put the namespace in the URL');
      await w.see(page.locator('main'), /Showing 1 of/, 'the count line');
      const mine = row(w, fx.namespace, fx.reservation);
      w.must((await mine.count()) === 1, 'the filtered table does not list the reservation');
      const words = (await page.locator('section.card', { has: page.getByRole('heading', { name: 'History' }) }).locator('tbody td:nth-child(3)').allInnerTexts()).filter((r) => /^[A-Z][a-z]+(?:[A-Z][a-z]+)+$/.test(r.trim()));
      w.check(words.length === 0, `History shows controller words: ${[...new Set(words)].join(', ')}`, 'F20');
      await w.click(mine.getByRole('link', { name: `${fx.namespace}/${fx.reservation}` }), 'open the reservation detail');
      const detail = page.locator(`[id="detail-${fx.namespace}/${fx.reservation}"]`);
      for (const dt of ['Device and card', 'Pods', 'Duration']) {
        w.check((await detail.locator('dt').allInnerTexts()).includes(dt), `the detail row has no "${dt}"`);
      }
      await w.click(mine.getByLabel('Actions'), 'open the row menu Actions');
      w.check(await mine.getByRole('link', { name: /^Delete/ }).isVisible(), 'the row menu has no Delete…');
      w.check(await mine.getByLabel(/New total duration/).isVisible(), 'the row menu has no field "New total duration"');
      w.check(await mine.getByRole('button', { name: 'Renew' }).isVisible(), 'the row menu has no Renew button');
      await w.scan('Reservations with the row menu open', true);
    },
  },

  {
    id: 'A-pools-and-cards',
    persona: 'admin',
    needs: ['poolSlice'],
    async run(w) {
      const { page, fx } = w;
      await w.goto('/admin/pools', { label: 'open Pools and cards' });
      await w.see(h1(w), 'Pools and cards', 'the page heading');
      await w.see(current(w), 'Pools and cards', 'the current menu entry');
      const list = page.locator('#pool-list');
      w.must((await list.locator('tbody tr').count()) >= 1, 'the table of pools is empty');
      await w.click(list.locator(`a[href="#pool-${fx.poolSlice}"]`), 'open the pool from the table');
      w.must(new URL(page.url()).hash === `#pool-${fx.poolSlice}`, 'the pool link did not move to the pool section');
      const section = page.locator(`[id="pool-${fx.poolSlice}"]`);
      w.check((await section.locator('.pool-card').count()) >= 1, 'the pool section lists no card');
      w.check(!((await section.locator('ol.pool-cards').count()) > 0 && (await section.locator('tbody.card-row').count()) > 0), 'the pool section shows its cards twice (list and table)', 'F9');
      await w.see(section, /Demand/, 'the demand line');
      const how = section.getByRole('link', { name: 'How this works' });
      w.check((await how.getAttribute('href'))?.includes('/admin/guide#demand-figures'), 'the link "How this works" does not lead to the guide');
      await w.click(how, 'open How this works');
      w.must(new URL(page.url()).pathname === '/admin/guide', 'How this works did not open the administrator guide');
    },
  },

  {
    id: 'A-teams-namespaces',
    persona: 'admin',
    needs: ['namespace', 'team'],
    async run(w) {
      const { page, fx } = w;
      await w.goto('/admin/teams-namespaces', { label: 'open Teams and namespaces' });
      await w.see(h1(w), 'Teams and namespaces', 'the page heading');
      await w.see(current(w), 'Teams and namespaces', 'the current menu entry');
      const heads = await page.locator('#teams thead th').allInnerTexts();
      for (const col of ['Team or namespace', 'Team and status', 'Level', 'Reservations held', 'Pools for the team', 'Quota used of limit', 'Change']) {
        w.check(heads.includes(col), `the table has no column "${col}"`);
      }
      const ns = page.locator(`[id="ns-${fx.namespace}"]`);
      w.must((await ns.count()) === 1, 'the namespace is not in the table');
      w.check((await ns.innerText()).includes(fx.team), 'the row of the namespace does not show its team');
      const blind = await page.locator('fieldset[disabled]').evaluateAll((fs) => fs.filter((f) => ![f, ...f.querySelectorAll('input,select,button')].some((e) => e.getAttribute('aria-describedby'))).length);
      w.check(blind === 0, `${blind} disabled forms give no reason (aria-describedby)`, 'F18');
      await w.click(page.locator(`a[href="/admin/teams/${fx.team}"]`).first(), 'open the team');
      w.must(new URL(page.url()).pathname === `/admin/teams/${fx.team}`, 'the team link did not open the team page');
      await w.see(h1(w), `Team ${fx.team}`, 'the heading of the team page');
    },
  },
];

// Bad paths, second part (docs/test-workflows.md section 2.4): B1, B2, B5,
// B6, B8, B10-B12, B15-B19 and B23 (B20-B22 are in team.mjs). Each names the
// statuses it expects; the test that starts the journey reads the cluster
// afterwards. B-rate-limit records what it sees: the limit may not be reached.
import { FORM_ACTION_BLOCKED, chooseNamespace, openAssign, openReserveForm, pickRow, plainText, row, rowsOf, sliceRow } from '../lib/portal.mjs';
import { assign, sendAssign, tamper } from './bad.mjs';

const h1 = (w) => w.page.getByRole('heading', { level: 1 });
const formUrl = (fx, ns = fx.namespace) => `/assign?namespace=${encodeURIComponent(ns)}&pool=${encodeURIComponent(fx.poolSlice)}`;
const addDays = (w) => row(w, w.fx.namespace, w.fx.reservation).locator('form.add-days');

export const journeys = [
  {
    // B1: over the team's quota.
    id: 'B-over-quota',
    persona: 'team',
    needs: ['namespace', 'poolSlice', 'poolSecond', 'reservation'],
    async run(w) {
      const { page, fx } = w;
      // At its limit every row of the GPU type is greyed, and a line under the list says why (F9 PR 3).
      if (fx.onePool) {
        // No other pool: nothing can be chosen, so the page has the greyed rows and no form.
        const greyed = page.locator('ul.size-rows li');
        await w.until('Reserve a GPU lists the greyed sizes', async () => {
          await w.goto(formUrl(fx), { label: 'open Reserve a GPU at the limit', scan: false });
          return (await greyed.count()) > 0;
        });
        await w.scan('Reserve a GPU at the limit');
        const rows = await greyed.allInnerTexts();
        w.check(rows.every((t) => / slice - .*limit/i.test(t)), `a greyed row does not say the limit: ${JSON.stringify(rows)}`);
        w.check((await page.locator('select#size').count()) === 0, 'the page offers a list although nothing can be chosen');
      } else {
        await openReserveForm(w, { namespace: fx.namespace, pool: fx.poolSlice, refusal: true });
        w.check((await rowsOf(w, fx.poolSlice, true).count()) === 0, 'a row of the GPU type at its limit can be chosen');
      }
      const said = await page.locator('main').innerText();
      // F9 wording R32: "Your team: <used> of <limit> used in <pool>. ..."
      w.check(/Your team: .* used in /.test(said), 'at the limit no line under the list says what the team uses of its limit');
      w.check((await page.locator('.alert-success').count()) === 0, 'a refusal in the success style', 'F1');
      // A request the form never offers, sent anyway: another GPU type's row, this one's pool.
      const pick = `${fx.poolSlice}/${fx.sliceSize || '20Gi'}`;
      if (fx.onePool) {
        await w.goto('/namespaces', { label: 'open My reservations for a form' });
        await sendAssign(w, 'Assign GPU over the quota', { pick, days: '1', duration: '24h' }, [403, 409, 422]);
      } else {
        await openReserveForm(w, { namespace: fx.namespace, pool: fx.poolSecond });
        await tamper(w, { pick });
        await assign(w, 'Assign GPU over the quota', [403, 409, 422]);
      }
      w.check([403, 409, 422].includes(w.lastStatus), `a request over the quota answered ${w.lastStatus}: not refused`);
      w.check(/(Your team|This namespace): .* used in .*(would go over|No size fits)/.test(await page.locator('.alert-danger').first().innerText().catch(() => '')), 'the refusal is not an error alert that says the team uses its limit');
      w.check((await page.locator('.alert-success').filter({ hasText: /Failed|Refused|refused/ }).count()) === 0, 'a failed request is shown in the success style', 'F1');
      w.check(!(await plainText(page.locator('main'))).includes(fx.poolSlice), 'the message names the raw pool', 'F1');
      await w.goto('/namespaces', { label: 'open My reservations' });
      w.check((await page.locator(`section[id="${fx.namespace}"] .status .label`).filter({ hasText: /Failed|Refused/ }).count()) === 0, 'a Failed or Refused reservation stays on My reservations', 'F1');
    },
  },

  {
    // B2: a GPU type the team may not use cannot be chosen.
    id: 'B-no-access',
    persona: 'team',
    needs: ['namespace', 'poolSecond'],
    async run(w) {
      const { page, fx } = w;
      await openAssign(w, fx.namespace);
      await chooseNamespace(w, fx.namespace);
      // The one list (F9 PR 3): the GPU type offers no row; it is one greyed row that says why.
      w.check((await rowsOf(w, fx.poolSecond).count()) === 0, 'a GPU type the team may not use offers a size');
      const greyed = await page.locator('select#size option[value=""][disabled], ul.size-rows li').allInnerTexts();
      w.check(greyed.some((t) => /switched off for your team/i.test(t)), `no greyed row says the GPU type is switched off for the team (${JSON.stringify(greyed)})`);
    },
  },

  {
    // B5 and B6: a namespace without a team, one without a level.
    id: 'B-no-team-no-level',
    persona: 'team',
    needs: ['namespace', 'poolSlice', 'noTeamNamespace', 'noLevelNamespace'],
    async run(w) {
      const { page, fx } = w;
      await openReserveForm(w, { namespace: fx.namespace, pool: fx.poolSlice });
      await tamper(w, { namespace: fx.noTeamNamespace });
      await assign(w, 'Assign GPU for a namespace without a team', [403, 422]);
      w.check([403, 422].includes(w.lastStatus), `a namespace without a team answered ${w.lastStatus}`);
      await w.see(h1(w), 'Namespace without a team', 'the heading of the refusal');
      await w.goto(formUrl(fx), { label: 'open the request form again', scan: false });
      await tamper(w, { namespace: fx.noLevelNamespace });
      await assign(w, 'Assign GPU for a namespace without a level', [403]);
      w.check(w.lastStatus === 403, `a namespace without a level answered ${w.lastStatus}, not 403`);
      await w.see(h1(w), 'No access level yet', 'the heading of the refusal');
    },
  },

  {
    // B8: a form that no longer matches the reservation.
    id: 'B-stale-forms',
    persona: 'team',
    needs: ['namespace', 'reservation'],
    async run(w) {
      const { page, fx } = w;
      for (const field of ['uid', 'generation']) {
        await w.goto('/namespaces', { label: `open My reservations (tamper ${field})`, scan: false });
        await addDays(w).evaluate((f, name) => { f.elements.namedItem(name).value = name === 'uid' ? '00000000-0000-4000-8000-000000000000' : '999999'; }, field);
        await w.act(`Add days with a wrong ${field}`, () => addDays(w).getByRole('button', { name: 'Add days' }).click(), { expect: [404, 409] });
        w.check([404, 409].includes(w.lastStatus), `a wrong ${field} answered ${w.lastStatus}, not 409`);
        await w.see(page.locator('main'), /Changed since you looked|changed since you looked|Already released/, `the refusal of a wrong ${field}`);
      }
      await w.scan('the refusal of a stale form', true);
      // F17: a release link without its uid is a stale link, said plainly.
      await w.goto(`/namespaces/${fx.namespace}/assignments/${fx.reservation}/release`, { label: 'open a release link without uid', expect: [404, 409] });
      w.check(/^Release /.test(await page.getByRole('heading', { level: 1 }).innerText()), 'a release link without uid does not open the confirmation of the current version', 'F17');
    },
  },

  {
    // B10: a double click on Release.
    id: 'B-release-twice',
    persona: 'team',
    needs: ['namespace', 'reservation'],
    async run(w) {
      const { page, fx } = w;
      await w.goto('/namespaces', { label: 'open My reservations' });
      const mine = row(w, fx.namespace, fx.reservation);
      await w.destructive('Release', () => mine.getByRole('link', { name: /^Release/ }).click(), {
        heading: `Release ${fx.namespace}/${fx.reservation}?`,
        says: /cannot be undone/,
        button: 'Release',
      });
      await w.act('double click on Release', () => page.getByRole('button', { name: 'Release', exact: true }).dblclick(), { expect: [404] });
      w.note(`double click on Release: the last page answered ${w.lastStatus}`);
      // A 5xx answer fails the step by itself (the status check of every response).
    },
  },

  {
    // B12 then B11: two tabs of one person.
    id: 'B-two-tabs',
    persona: 'team',
    needs: ['namespace', 'reservation'],
    async run(w) {
      const { page, fx } = w;
      const tab2 = await page.context().newPage();
      await w.goto('/namespaces', { label: 'open My reservations in tab 1' });
      await w.onPage(tab2, () => w.goto('/namespaces', { label: 'open My reservations in tab 2', scan: false }));
      // B12: both tabs add a day; the second form is stale.
      await addDays(w).getByLabel('Days to add').fill('1');
      await w.click(addDays(w).getByRole('button', { name: 'Add days' }), 'tab 1: Add days');
      await w.onPage(tab2, async () => {
        await addDays(w).getByLabel('Days to add').fill('1');
        await w.act('tab 2: Add days with the stale form', () => addDays(w).getByRole('button', { name: 'Add days' }).click(), { expect: [409] });
        w.note(`tab 2 with a stale form answered ${w.lastStatus}`);
        w.check((w.lastStatus ?? 0) < 500, `the stale tab answered ${w.lastStatus}`);
        await w.goto('/namespaces', { label: 'open My reservations in tab 2 again', scan: false });
      });
      // B11: tab 1 releases, tab 2 adds days to what is gone.
      await w.goto('/namespaces', { label: 'open My reservations in tab 1 again', scan: false });
      const mine = row(w, fx.namespace, fx.reservation);
      const ask = await w.destructive('Release', () => mine.getByRole('link', { name: /^Release/ }).click(), {
        heading: `Release ${fx.namespace}/${fx.reservation}?`,
        says: /cannot be undone/,
        button: 'Release',
      });
      await ask.confirm();
      await w.onPage(tab2, async () => {
        await w.act('tab 2: Add days to a released reservation', () => addDays(w).getByRole('button', { name: 'Add days' }).click(), { expect: [404, 409] });
        w.check([404, 409].includes(w.lastStatus), `Add days to a released reservation answered ${w.lastStatus}`);
        await w.see(w.page.locator('main'), /Already released|Changed since you looked/, 'the refusal in tab 2');
      });
      await tab2.close();
    },
  },

  {
    // B15: no session; the next click must lead to the login.
    id: 'B-session-expiry',
    persona: 'team',
    isolated: true,
    needs: [],
    async run(w) {
      const { page } = w;
      await w.goto('/inventory', { label: 'open the inventory' });
      await page.context().clearCookies();
      await w.act('click Reserve a GPU without a session', () => page.getByRole('link', { name: 'Reserve a GPU' }).click(), { scan: false });
      await w.until('the login of the cluster', async () => (await page.locator('input[name="password"], a[href*="idp="]').count()) > 0, { timeout: 30_000, every: 500 });
      const text = await page.locator('body').innerText();
      w.check(!/Something went wrong|panic|goroutine|stack/i.test(text), 'the page after the lost session shows an error, not the login');
      await w.relogin();
      await w.goto('/inventory', { label: 'open the inventory after the login' });
      await w.see(h1(w), 'Free GPUs','the page after the new login');
      // A form sent without a session: the proxy's redirect to the login
      // leaves the origin, which form-action 'self' blocks. The page says the
      // session ended; its link (a GET) leads to the login. Chromium logs the
      // block as a console error: the one this act lets through.
      await w.goto('/sign-out', { label: 'open the sign-out page' });
      await page.context().clearCookies();
      await w.act('submit Sign out without a session', () => page.getByRole('button', { name: 'Sign out of the portal' }).click(), { scan: false, console: FORM_ACTION_BLOCKED });
      await w.see(page.locator('[role="alert"]'), /Your session has ended/, 'the ended session after a form');
      w.check(new URL(page.url()).pathname === '/sign-out', `the form without a session left the page for ${page.url()}`);
      await w.act('click Sign in again', () => page.getByRole('link', { name: 'Sign in again' }).click(), { scan: false });
      await w.until('the login of the cluster after the form', async () => (await page.locator('input[name="password"], a[href*="idp="]').count()) > 0, { timeout: 30_000, every: 500 });
      await w.relogin();
      await w.goto('/inventory', { label: 'open the inventory after the second login' });
      await w.see(h1(w), 'Free GPUs','the page after the second login');
    },
  },

  {
    // B16: a form without its token.
    id: 'B-csrf',
    persona: 'team',
    needs: ['namespace', 'poolSlice'],
    async run(w) {
      const { page, fx } = w;
      await openReserveForm(w, { namespace: fx.namespace, pool: fx.poolSlice });
      await pickRow(w, fx.poolSlice, sliceRow(w), 'Size');
      await page.locator('form[method="post"][action="/assign"] input[name="csrf_token"]').evaluate((e) => e.remove());
      await assign(w, 'Assign GPU without the token', [403]);
      w.check(w.lastStatus === 403, `a request without the token answered ${w.lastStatus}, not 403`);
      await w.see(page.locator('main'), 'Reload the page', 'the refusal text');
    },
  },

  {
    // B17.
    id: 'B-not-found',
    persona: 'team',
    needs: [],
    async run(w) {
      const { page } = w;
      for (const path of ['/nope', '/static/%2e%2e/etc/passwd']) {
        await w.goto(path, { label: `open ${path}`, expect: [400, 404] });
        w.check([400, 404].includes(w.lastStatus), `${path} answered ${w.lastStatus}`);
      }
      await w.goto('/nope', { label: 'open /nope', expect: [404] });
      await w.see(h1(w), 'Not found', 'the heading of a missing page');
      await w.click(page.getByRole('link', { name: 'Back to Free GPUs' }), 'Back to Free GPUs');
      w.must(new URL(page.url()).pathname === '/inventory', 'the link did not lead to the inventory');
    },
  },

  {
    // B18: many changes in a row; the limit may not be reached, which is recorded.
    id: 'B-rate-limit',
    persona: 'team',
    needs: ['namespace', 'reservation'],
    async run(w) {
      const { page, fx } = w;
      await w.goto('/namespaces', { label: 'open My reservations' });
      const form = addDays(w);
      const csrf = await form.locator('input[name="csrf_token"]').inputValue();
      const path = `/namespaces/${fx.namespace}/assignments/${fx.reservation}/extend`;
      const seen = {};
      let limited = '';
      for (let i = 0; i < 45; i++) {
        // A stale uid: the portal answers each with a refusal, and writes nothing.
        const r = await page.context().request.post(new URL(path, w.base).href, {
          form: { csrf_token: csrf, uid: 'stale', generation: '0', days: '1' },
          headers: { Origin: w.origin, Referer: `${w.origin}/namespaces` },
          maxRedirects: 0,
        });
        seen[r.status()] = (seen[r.status()] ?? 0) + 1;
        if (r.status() === 429) {
          limited = await r.text();
          break;
        }
      }
      w.note(`45 stale changes in a row: statuses ${JSON.stringify(seen)}`);
      w.check(!Object.keys(seen).some((s) => Number(s) >= 500), `a change answered 5xx: ${JSON.stringify(seen)}`);
      w.check(!seen[429], 'the rate limit counts refused requests: it answered 429 to stale posts that wrote nothing', 'F8');
      if (limited) w.check(/Too many changes/.test(limited), 'the 429 page does not say "Too many changes"');
    },
  },

  {
    // T4 and B19: an administrator's address, from a user.
    id: 'B-admin-routes',
    persona: 'team',
    needs: ['namespace', 'reservation'],
    async run(w) {
      const { page, fx } = w;
      for (const path of ['/admin', '/admin/approvals', '/admin/teams-namespaces', '/admin/observe', '/admin/observe/problems', '/admin/observe/problems.csv']) {
        await w.goto(path, { label: `open ${path} as a user`, expect: [404] });
        w.check(w.lastStatus === 404, `${path} answered ${w.lastStatus} to a user, not 404`);
        await w.see(h1(w), 'Not found', `the heading of ${path}`);
        w.check((await page.getByRole('link', { name: 'Back to Free GPUs' }).count()) === 1, `no link "Back to Free GPUs" on ${path}`);
        w.check((await page.getByRole('heading', { name: 'Administration' }).count()) === 0, `${path} shows the administration menu to a user`);
      }
      const csrf = await page.locator('input[name="csrf_token"]').first().inputValue().catch(() => '');
      const r = await page.context().request.post(new URL(`/admin/approvals/${fx.namespace}/${fx.reservation}/approve`, w.base).href, {
        form: { csrf_token: csrf, uid: 'x', resourceVersion: '1' },
        headers: { Origin: w.origin, Referer: `${w.origin}/inventory` },
        maxRedirects: 0,
      });
      w.check(r.status() === 404, `a POST to an administrator's route answered ${r.status()} to a user, not 404`);
    },
  },

  {
    // B23: Reclaim now without its reason.
    id: 'B-reclaim-no-reason',
    persona: 'admin',
    needs: ['namespace', 'reservation', 'pod'],
    async run(w) {
      const { page, fx } = w;
      await w.goto(`/admin?namespace=${encodeURIComponent(fx.namespace)}`, { label: 'open Reservations of the namespace' });
      const mine = row(w, fx.namespace, fx.reservation);
      await w.click(mine.getByLabel('Actions'), 'open the row menu Actions');
      await w.click(mine.getByRole('link', { name: /^Reclaim now/ }), 'Reclaim now…');
      const reason = page.getByLabel('Reason');
      w.check((await reason.getAttribute('required')) !== null, 'the reason is not required in the browser');
      await page.locator('form.confirm-actions').evaluate((f) => { f.noValidate = true; });
      await w.act('Reclaim now without a reason', () => page.getByRole('button', { name: 'Reclaim now', exact: true }).click(), { expect: [422] });
      w.check(w.lastStatus === 422, `Reclaim now without a reason answered ${w.lastStatus}, not 422`);
      await w.see(page.locator('main'), /Give the reason/, 'the message about the reason');
    },
  },
];

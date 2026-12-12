// "Team admin" journeys T1-T12, run as the administrator (GAP-1 of
// docs/test-workflows.md: a team has no role of its own), and the bad paths
// B20-B22 that need the same pages. Lifetime requests are alice's, made by
// the test; teams and namespaces are the test's own.
import { toast } from '../lib/portal.mjs';

const h1 = (w) => w.page.getByRole('heading', { level: 1 });
const request = (w) => w.page.locator(`[id="req-${w.fx.namespace}-${w.fx.reservation}"]`);
const poolBlock = (w) => w.page.locator(`.assignment[id="pool-${w.fx.poolSlice}"]`);
const saveButton = (block) => block.getByRole('button', { name: /^Save / });

// sendFresh sends a form of the team page with send(expect), which fills it
// in and sends it as the current page offers it. After every save the
// controller publishes the team's status (at most every 2 s, later when the
// cluster is busy), so the page a save returned can carry a version that is
// already old: the portal then answers 409 "Changed since you looked" and
// changes nothing. That page must say so and lead back to the team; the
// journey follows it and sends once more, where a second 409 fails.
async function sendFresh(w, label, send) {
  await send([409]);
  if (w.lastStatus !== 409) return;
  await w.see(h1(w), 'Changed since you looked', `${label}: the refusal of an old form`);
  w.check(/Nothing was done/.test(await w.page.locator('main').innerText()), `${label}: the refusal of an old form does not say that nothing was done`);
  await w.click(w.page.getByRole('link', { name: `Back to team ${w.fx.team}`, exact: true }), `${label}: Back to team`);
  await send([]);
}

export const journeys = [
  {
    // T1 and A23: the bell, the queue, Approve.
    id: 'T-approve-lifetime',
    persona: 'admin',
    needs: ['namespace', 'reservation'],
    async run(w) {
      const { page } = w;
      const bell = page.locator('#approvals-bell');
      await w.goto('/admin/pools', { label: 'open Pools and cards' });
      await w.until('the bell shows a waiting request', async () => {
        if (await bell.count()) return true;
        await w.reload('reload Pools and cards');
        return false;
      }, { timeout: 60_000, every: 5000 });
      await w.see(bell, /Lifetime requests? waiting/, 'the name of the bell');
      const count = Number(await bell.locator('.pf-v6-c-badge').innerText());
      await w.click(bell, 'click the bell');
      w.must(new URL(page.url()).pathname === '/admin/approvals', 'the bell did not lead to Approvals');
      await w.click(request(w).getByRole('button', { name: 'Approve' }), 'Approve');
      await toast(w, 'Lifetime approved.');
      w.check((await request(w).count()) === 0, 'the request is still in the queue after Approve');
      await w.until('the bell shows one request less', async () => {
        await w.goto('/admin/home', { label: 'open Administration home', scan: false });
        return !(await bell.count()) || Number(await bell.locator('.pf-v6-c-badge').innerText()) === count - 1;
      }, { timeout: 60_000, every: 5000 });
    },
  },

  {
    // T2: no limit, no Approve; the way to set one.
    id: 'T-approve-needs-limit',
    persona: 'admin',
    needs: ['namespace', 'reservation', 'team'],
    async run(w) {
      const { page, fx } = w;
      await w.goto('/admin/approvals', { label: 'open Approvals' });
      const approve = request(w).getByRole('button', { name: 'Approve' });
      w.check(await approve.isDisabled(), 'Approve is enabled although the team has no lifetime limit');
      w.check(Boolean(await approve.getAttribute('aria-describedby')), 'the disabled Approve has no reason linked by aria-describedby');
      await w.click(request(w).getByRole('link', { name: 'Set a lifetime limit' }), 'Set a lifetime limit');
      w.must(new URL(page.url()).pathname === `/admin/teams/${fx.team}`, 'the link did not open the team page');
      const blocks = page.locator('.assignment');
      let block;
      for (let i = 0; i < (await blocks.count()); i++) {
        if ((await blocks.nth(i).locator('input[name="lifetimeLimit"]').inputValue()) !== '') block = blocks.nth(i);
      }
      w.must(block, 'no pool has the lifetime limit filled in from the request');
      await w.click(saveButton(block).first(), 'Save the lifetime limit');
      w.must(new URL(page.url()).pathname === '/admin/approvals', 'Save did not lead back to Approvals');
    },
  },

  {
    // T3: refuse with a reason.
    id: 'T-refuse-lifetime',
    persona: 'admin',
    needs: ['namespace', 'reservation'],
    async run(w) {
      await w.goto('/admin/approvals', { label: 'open Approvals' });
      const reason = request(w).getByLabel('Reason, the requester reads it; the refusal is final');
      w.check((await reason.getAttribute('required')) !== null, 'the reason is not required');
      await reason.fill('no capacity');
      await w.click(request(w).getByRole('button', { name: 'Refuse' }), 'Refuse');
      await toast(w, 'Lifetime refused.');
      w.check((await request(w).count()) === 0, 'the request is still in the queue after Refuse');
    },
  },

  {
    // B20: no decision on one's own request.
    id: 'B-own-request',
    persona: 'admin',
    needs: ['namespace', 'reservation'],
    async run(w) {
      await w.goto('/admin/approvals', { label: 'open Approvals' });
      const refuse = request(w).getByRole('button', { name: 'Refuse' });
      w.must((await request(w).count()) === 1, 'the request of the administrator is not in the queue');
      w.check(await refuse.isDisabled(), 'Refuse is enabled on the administrator\'s own request');
      w.check(Boolean(await refuse.getAttribute('aria-describedby')), 'the disabled Refuse has no reason linked by aria-describedby');
    },
  },

  {
    // B21: a decision on a request that changed.
    id: 'B-approve-stale',
    persona: 'admin',
    needs: ['namespace', 'reservation'],
    async run(w) {
      await w.goto('/admin/approvals', { label: 'open Approvals' });
      // A wrong uid: the request is not the one the page showed.
      const wrong = '00000000-0000-4000-8000-000000000000';
      for (const [verb, fill] of [['Approve', false], ['Refuse', true]]) {
        await w.goto('/admin/approvals', { label: `open Approvals (${verb} with a wrong uid)`, scan: false });
        const form = request(w).locator(`form[action$="/${verb.toLowerCase()}"]`);
        await form.evaluate((f, v) => { f.elements.namedItem('uid').value = v; }, wrong);
        if (fill) await form.getByLabel('Reason, the requester reads it; the refusal is final').fill('workflow suite');
        await w.act(`${verb} with a wrong uid`, () => form.getByRole('button', { name: verb }).click(), { expect: [404, 409] });
        w.check(w.lastStatus === 409, `${verb} with a wrong uid answered ${w.lastStatus}, not 409`, 'N1');
        const title = await h1(w).innerText();
        w.check(/Changed since you looked/.test(title), `${verb} with a wrong uid answers "${title}", not "Changed since you looked"`, 'N1');
      }
    },
  },

  {
    // T5, T6 and T9: the quota of a team on a pool.
    id: 'T-team-quota',
    persona: 'admin',
    needs: ['namespace', 'reservation', 'team', 'poolSlice'],
    async run(w) {
      const { page, fx } = w;
      await w.goto('/admin/teams-namespaces', { label: 'open Teams and namespaces' });
      await w.click(page.locator(`a[href="/admin/teams/${fx.team}"]`).first(), 'open the team');
      const quota = () => poolBlock(w).getByLabel('Quota override (GB of GPU memory)');
      const now = Number(await quota().inputValue());
      w.must(now > 0, 'the team has no quota override to raise');
      await sendFresh(w, 'Save a higher quota', async (expect) => {
        await quota().fill(String(now + 60));
        await w.click(saveButton(poolBlock(w)).first(), 'Save a higher quota', { expect });
      });
      await toast(w, 'Team saved.');

      // Below what the team holds: the page that asks first.
      const opts = { heading: /^Change pool .* for team/, says: /undone/, button: 'Save' };
      await sendFresh(w, 'Lower the quota, then cancel', async (expect) => {
        await quota().fill('5');
        const ask = await w.destructive('Lower the quota', () => saveButton(poolBlock(w)).first().click(), { ...opts, expect });
        if (ask) await ask.cancel();
      });
      await sendFresh(w, 'Lower the quota', async (expect) => {
        await quota().fill('5');
        const again = await w.destructive('Lower the quota', () => saveButton(poolBlock(w)).first().click(), { ...opts, expect });
        if (again) await again.confirm({ expect });
      });
      await toast(w, 'Team saved.');

      // Back to the pool's defaults: through the page that asks when the values go down.
      await sendFresh(w, 'Use the pool defaults', async (expect) => {
        await w.click(poolBlock(w).getByRole('button', { name: 'Use the pool defaults' }), 'Use the pool defaults', { expect });
        if (w.lastStatus !== 409 && /^Use the pool defaults of/.test(await h1(w).innerText())) {
          await w.click(page.getByRole('button', { name: 'Use the pool defaults', exact: true }), 'confirm the pool defaults', { expect });
        }
      });
      await toast(w, 'Team saved.');
    },
  },

  {
    // T7 and T8: switch the team, and every pool of it, off and on.
    id: 'T-team-switches',
    persona: 'admin',
    needs: ['namespace', 'team'],
    async run(w) {
      const { page, fx } = w;
      await w.goto(`/admin/teams/${fx.team}`, { label: 'open the team' });
      const teamCard = page.locator('section#team');
      const enabled = () => teamCard.getByLabel(`GPU for team ${fx.team}`);
      const saveTeam = () => teamCard.getByRole('button', { name: 'Save', exact: true });
      const off = { heading: `Switch team ${fx.team} off?`, says: /\S/, button: 'Switch off' };
      await sendFresh(w, 'Switch the team off, then cancel', async (expect) => {
        await enabled().uncheck();
        const ask = await w.destructive('Switch the team off', () => saveTeam().click(), { ...off, expect });
        if (ask) await ask.cancel();
      });
      await sendFresh(w, 'Switch the team off', async (expect) => {
        await enabled().uncheck();
        const again = await w.destructive('Switch the team off', () => saveTeam().click(), { ...off, expect });
        if (again) await again.confirm({ expect });
      });
      await w.see(page.locator('section#team'), 'GPU off', 'the chip of a team that is off');
      await sendFresh(w, 'Switch the team on', async (expect) => {
        await enabled().check();
        await w.click(saveTeam(), 'Save the team switched on', { expect });
      });
      await w.see(page.locator('section#team'), 'GPU on', 'the chip of a team that is on');

      const all = { heading: `Switch every pool off for team ${fx.team}?`, says: /\S/, button: 'Switch every pool off' };
      const everyPoolOff = () => page.getByRole('button', { name: 'Switch every pool off', exact: true }).click();
      await sendFresh(w, 'Switch every pool off, then cancel', async (expect) => {
        const askAll = await w.destructive('Switch every pool off', everyPoolOff, { ...all, expect });
        if (askAll) await askAll.cancel();
      });
      await sendFresh(w, 'Switch every pool off', async (expect) => {
        const againAll = await w.destructive('Switch every pool off', everyPoolOff, { ...all, expect });
        if (againAll) await againAll.confirm({ expect });
      });
      await toast(w, 'Team saved.');
      await sendFresh(w, 'Switch the pools back', (expect) =>
        w.click(page.getByRole('button', { name: 'Switch the pools back' }), 'Switch the pools back', { expect }));
      await toast(w, 'Team saved.');
    },
  },

  {
    // T10, T11 and T12: the team and level of a namespace.
    id: 'T-namespace-labels',
    persona: 'admin',
    needs: ['namespace', 'otherTeam', 'reservation'],
    async run(w) {
      const { page, fx } = w;
      const nsRow = () => page.locator(`[id="ns-${fx.namespace}"]`);
      const level = () => nsRow().getByLabel(/^Level of /);
      const save = () => nsRow().getByRole('button', { name: 'Save' });
      await w.goto('/admin/teams-namespaces', { label: 'open Teams and namespaces' });
      // The right to patch namespaces is cached for a while after it is bound.
      await w.until('the namespace form is writable', async () => {
        if (await nsRow().locator('fieldset').isEnabled()) return true;
        await w.reload('reload Teams and namespaces');
        return false;
      }, { timeout: 120_000, every: 5000 });
      const levels = await level().locator('option').evaluateAll((o) => o.map((e) => e.value).filter(Boolean));
      if (levels.length > 1) {
        await level().selectOption(levels[levels.length - 1]);
        await w.click(save(), 'Save a higher level');
        await toast(w, 'Namespace updated.');
        w.check((await nsRow().innerText()).includes(levels[levels.length - 1]), 'the row does not show the new level');
        // T12: lowering asks first.
        await level().selectOption(levels[0]);
        const opts = { heading: `Lower the level of namespace ${fx.namespace}?`, says: /\S/, button: 'Lower the level' };
        const ask = await w.destructive('Lower the level', () => save().click(), opts);
        await ask.cancel();
        await level().selectOption(levels[0]);
        const again = await w.destructive('Lower the level', () => save().click(), opts);
        await again.confirm();
        await toast(w, 'Namespace updated.');
      } else {
        w.note(`only one service level is configured (${levels}): the steps T10 and T12 need two and did not run`);
      }
      // T11: another team, on a namespace that holds a reservation.
      await nsRow().getByLabel(`Team of ${fx.namespace}`).fill(fx.otherTeam);
      await w.click(save(), 'Save another team');
      await w.see(page.getByRole('heading', { level: 2, name: /^Move namespace .* to team/ }), /^Move namespace/, 'the heading of the move page');
      const tick = page.getByLabel('I have read this and want to move the reservations');
      await w.click(page.getByRole('link', { name: 'Cancel' }), 'Cancel the move');
      await nsRow().getByLabel(`Team of ${fx.namespace}`).fill(fx.otherTeam);
      await w.click(save(), 'Save another team');
      await tick.check();
      await w.click(page.getByRole('button', { name: 'Save' }), 'Save the move');
      await toast(w, 'Namespace updated.');
    },
  },

  {
    // B22: values a quota field must refuse.
    id: 'B-team-quota-invalid',
    persona: 'admin',
    needs: ['team', 'poolSlice'],
    async run(w) {
      const { page, fx } = w;
      for (const value of ['abc', '-5', '99999999999']) {
        await w.goto(`/admin/teams/${fx.team}`, { label: `open the team (value ${value})`, scan: false });
        await poolBlock(w).getByLabel('Quota override (GB of GPU memory)').fill(value);
        await w.act(`Save the quota "${value}"`, () => saveButton(poolBlock(w)).first().click(), { expect: [400, 422] });
        w.check([400, 422].includes(w.lastStatus), `the quota "${value}" answered ${w.lastStatus}: not refused`);
        await w.see(page.locator('.field-error, .alert-danger').first(), /GB|whole|1048576/i, `the message for "${value}"`);
      }
      await w.scan('the refusal of a quota', true);
    },
  },
];

// Bad paths (docs/test-workflows.md section 2.4): B4 (another team's
// namespace), B3 (tampered values), B9 (double click), B13-B14 (Back and
// Reload). Each names the status codes it expects; any other 4xx or 5xx
// fails the journey. The test that starts the journey reads the cluster
// afterwards: a refused request must have created or changed nothing.
import { datesOf, openReserveForm, pickRow, row, setName, sliceRow, toast, toastBox } from '../lib/portal.mjs';

const REFUSED = [400, 403, 422];
const postForm = (w) => w.page.locator('form[method="post"][action="/assign"]');

// tamper changes the fields of the request form the way a person with the
// browser's developer tools does: client-side checks off, a value no list
// offers, a number field that holds text. "duration" names whichever of Days
// or Duration the GPU type uses.
export async function tamper(w, changes) {
  await postForm(w).evaluate((form, ch) => {
    form.noValidate = true;
    for (const [key, value] of Object.entries(ch)) {
      const name = key === '__duration' ? (form.elements.namedItem('days') ? 'days' : 'duration') : key;
      const el = form.elements.namedItem(name);
      if (el.tagName === 'SELECT') {
        for (const o of el.options) o.disabled = false;
        el.add(new Option(value, value));
      }
      if (el.type === 'number') el.type = 'text';
      el.value = value;
      if (el.tagName === 'SELECT') el.selectedIndex = el.options.length - 1;
    }
  }, changes);
}

export const assign = (w, label, expect) =>
  w.act(label, () => postForm(w).getByRole('button', { name: 'Reserve', exact: true }).click(), { expect });

// sendAssign sends a request for a GPU from My reservations, whose forms carry
// the token: for when Reserve a GPU shows no form to tamper with.
export async function sendAssign(w, label, fields, expect) {
  const token = await row(w, w.fx.namespace, w.fx.reservation).locator('form.add-days input[name="csrf_token"]').inputValue();
  await w.act(label, () => w.page.evaluate((all) => {
    const form = document.createElement('form');
    form.method = 'post';
    form.action = '/assign';
    for (const [name, value] of Object.entries(all)) {
      const field = document.createElement('input');
      Object.assign(field, { type: 'hidden', name, value });
      form.append(field);
    }
    document.body.append(form);
    form.submit();
  }, { csrf_token: token, namespace: w.fx.namespace, ...fields }), { expect });
}

export const journeys = [
  {
    id: 'B-other-team-namespace',
    persona: 'team',
    needs: ['namespace', 'otherNamespace', 'poolSlice'],
    async run(w) {
      const { page, fx } = w;
      await openReserveForm(w, { namespace: fx.namespace, pool: fx.poolSlice });
      await pickRow(w, fx.poolSlice, sliceRow(w), 'Size');
      await tamper(w, { namespace: fx.otherNamespace });
      await assign(w, 'Assign GPU for a namespace of another team', [403]);
      w.check(w.lastStatus === 403, `the request for another team's namespace answered ${w.lastStatus}, not 403`);
      await w.see(page.getByRole('heading', { level: 1 }), 'Not allowed', 'the refusal heading');
      await w.see(page.locator('main'), `You are not allowed to do this in namespace ${fx.otherNamespace}.`, 'the refusal text');

      await w.goto('/namespaces', { label: 'open My reservations' });
      w.check(!(await page.locator('main').innerText()).includes(fx.otherNamespace), "My reservations lists another team's namespace");

      // A release link for a namespace of another team: refused or not found.
      await w.goto(`/namespaces/${fx.otherNamespace}/assignments/nothing/release?uid=none`, { label: "open a release link of another team's namespace", expect: [403, 404] });
      w.check([403, 404].includes(w.lastStatus), `the release link of another team's namespace answered ${w.lastStatus}, not 403 or 404`);
      await w.see(page.getByRole('heading', { level: 1 }), /Not allowed|Not found|Already released/, 'the refusal heading');
    },
  },

  {
    id: 'B-invalid-values',
    persona: 'team',
    needs: ['namespace', 'poolSlice'],
    async run(w) {
      const { page, fx } = w;
      await openReserveForm(w, { namespace: fx.namespace, pool: fx.poolSlice });
      const form = `/assign?namespace=${encodeURIComponent(fx.namespace)}&pool=${encodeURIComponent(fx.poolSlice)}`;
      const cases = [
        // A row of the one list is "<pool>/<size>" (F9 PR 3): forge its size, then its pool.
        { label: 'a size the pool does not offer', change: { pick: `${fx.poolSlice}/13Gi` }, says: /offers/ },
        ...['0', '-1', '99999', 'abc'].map((v) => ({ label: `the duration "${v}"`, change: { __duration: v }, says: /\S/ })),
        { label: 'a name that is not a DNS label', change: { name: 'Bad_Name' }, says: /lowercase letters, digits or hyphens/ },
        { label: 'a GPU type that is not in the list', change: { pick: 'nope.example.com/20Gi' }, says: /\S/ },
      ];
      for (const c of cases) {
        await w.goto(form, { label: `open the request form (${c.label})`, scan: false });
        await tamper(w, c.change);
        await assign(w, `Assign GPU with ${c.label}`, REFUSED);
        w.check(REFUSED.includes(w.lastStatus), `${c.label}: the portal answered ${w.lastStatus}, not one of ${REFUSED}: the value was accepted`);
        const msg = await page.locator('.alert-danger, .field-error').first().innerText().catch(() => '');
        w.check(c.says.test(msg), `${c.label}: the error message is "${msg.slice(0, 120)}"`);
        if (c.change.__duration === '99999') w.check(/from 1 to \d+|at most|no more than/i.test(msg), `99999 days: the message names no upper bound ("${msg.slice(0, 100)}")`, 'F11');
        if (c.change.__duration === 'abc') w.check(!/24h/.test(msg), 'the days hint mentions 24h', 'F11');
      }
      await w.scan('the refusal page', true);
    },
  },

  {
    id: 'B-double-click',
    persona: 'team',
    needs: ['namespace', 'poolSlice', 'reservation'],
    async run(w) {
      const { page, fx } = w;
      await openReserveForm(w, { namespace: fx.namespace, pool: fx.poolSlice });
      await pickRow(w, fx.poolSlice, sliceRow(w), 'Size');
      await setName(w, fx.reservation);
      // The second submit of the same name may be answered 409 ("You already
      // have a reservation named"); a 5xx never.
      await w.act('double click on Reserve', () => page.getByRole('button', { name: 'Reserve', exact: true }).dblclick(), { expect: [409] });
      w.note(`double click on Reserve: the last page answered ${w.lastStatus}`);
      await page.waitForTimeout(2000); // the second submit may still be on its way
      await w.goto('/namespaces', { label: 'open My reservations' });
      w.check((await row(w, fx.namespace, fx.reservation).count()) === 1, 'My reservations does not list exactly one reservation of that name after the double click');
    },
  },

  {
    id: 'B-back-reload',
    persona: 'team',
    needs: ['namespace', 'reservation'],
    async run(w) {
      const { page, fx } = w;
      await w.goto('/namespaces', { label: 'open My reservations' });
      const mine = row(w, fx.namespace, fx.reservation);
      await mine.waitFor();
      const dates = datesOf(mine);
      const before = await dates.innerText();
      await mine.getByLabel('Days to add').fill('1');
      await w.click(mine.getByRole('button', { name: 'Add days' }), 'Add days');
      await toast(w, 'Days added.');
      await w.until('the dates line shows the new end date', async () => (await dates.innerText()) !== before, { timeout: 60_000 });
      const extended = await dates.innerText();

      await w.act('Back', () => page.goBack(), { effect: false });
      w.check(new URL(page.url()).pathname === '/namespaces', `Back did not return to My reservations (at ${new URL(page.url()).pathname})`);
      await w.act('Reload', () => page.reload(), { effect: false });
      w.check((await toastBox(w).count()) === 0, 'the message "Days added." shows again after a reload');
      w.check((await datesOf(mine).innerText()) === extended, 'the reservation changed again after Back and Reload');

      // The page after a reservation, opened again: read only.
      await w.goto(`/assign?namespace=${encodeURIComponent(fx.namespace)}&reserved=${encodeURIComponent(fx.reservation)}`, { label: 'open /assign with reserved=NAME again' });
      await w.see(page.locator('main'), `Reservation ${fx.reservation} requested.`, 'the alert of a reservation made earlier');
    },
  },
];

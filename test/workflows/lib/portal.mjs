// Steps several journeys share, written with the visible labels of the pages
// (internal/portal/ui/templates).

// row is a reservation's block on My reservations (its id is "namespace/name").
export const row = (w, ns, name) => w.page.locator(`[id="${ns}/${name}"]`);

// datesOf is line 3 of a reservation's card on My reservations: from when to
// when it holds its GPU (F15 a).
export const datesOf = (mine) => mine.locator('.card-when');

// openHistory opens a reservation's History fold on My reservations (F15 a): its
// timeline, usage, facts, Lifetime state and Request Lifetime sit there.
export async function openHistory(w, mine) {
  const fold = mine.locator('details.history');
  // The fold's own summary only: History holds nested folds (Use it in a pod, Technical details).
  if (!(await fold.evaluate((d) => d.open))) await w.click(fold.locator(':scope > summary'), 'open History');
}

// openAssign opens Reserve a GPU once it offers the namespace: the cluster
// caches access reviews for a while after a role binding.
export async function openAssign(w, namespace) {
  const offered = w.page.locator(`input[name="namespace"][value="${namespace}"], select[name="namespace"] option[value="${namespace}"]`);
  await w.until('Reserve a GPU offers the namespace', async () => {
    await w.goto('/assign', { label: 'open Reserve a GPU', scan: false });
    return (await offered.count()) > 0;
  });
  await w.scan('Reserve a GPU');
}

// rowsOf are the rows of a pool in the one list of Reserve a GPU (F9 PR 3):
// the options whose value is "<pool>/<size>" or "<pool>/cards:<n>" (the raw
// name is in the value only; the words are the readable ones). open: only
// those that can be chosen.
export const rowsOf = (w, pool, open = false) => w.page.locator(`select#size option[value^="${pool}/"]${open ? ':not([disabled])' : ''}`);

// openReserveForm opens Reserve a GPU on the namespace (a choice only when
// alice may deploy to several) and selects the first row of the pool that
// can be chosen: one form, one list of every size, no step to choose the GPU
// type first. With refusal the pool's rows are greyed (over the limit) and
// none is selected. The cluster caches access reviews for a while after a
// role binding, so it reloads until the namespace is offered.
export async function openReserveForm(w, { namespace, pool, refusal = false }) {
  await openAssign(w, namespace);
  await chooseNamespace(w, namespace);
  w.must((await rowsOf(w, pool).count()) > 0, 'Reserve a GPU does not list the GPU type');
  if (refusal) return;
  const open = rowsOf(w, pool, true);
  w.must((await open.count()) > 0, 'the GPU type is listed but every row is disabled for this user');
  await w.page.locator('select#size').selectOption(await open.first().getAttribute('value'));
}

// pickRow chooses the row of pool in the one list whose words match re.
export async function pickRow(w, pool, re, what) {
  const rows = rowsOf(w, pool);
  const words = await rows.allInnerTexts();
  const i = words.findIndex((o) => re.test(o.trim()));
  w.must(i >= 0, `${what}: no row of the GPU type matches ${re} among ${JSON.stringify(words)}`);
  await w.page.locator('select#size').selectOption(await rows.nth(i).getAttribute('value'));
}

// sliceRow matches the row of a slice by its size as the page says it, with
// tail after the word "slice". The size is the fixtures' (a real card has other
// sizes than the simulated ones), 20 GB without one. Nothing that only ends in
// the size matches: "9.5 GB" is not found in "39.5 GB".
export const sliceRow = (w, tail = '', text = w.fx.sliceText || '20 GB') =>
  new RegExp(`(?<![\\d.])${text.replaceAll('.', '\\.').replaceAll(' ', '\\s*')} slice${tail}`);

// chooseNamespace picks the namespace when alice may deploy to several: the
// list of sizes follows the namespace, so the page loads again.
export async function chooseNamespace(w, namespace) {
  const { page } = w;
  if (!(await page.locator('select[name="namespace"]').count())) return;
  await page.getByLabel('Namespace', { exact: true }).selectOption(namespace);
  await w.click(page.getByRole('button', { name: 'Use this namespace' }), 'use the namespace');
}

// setName fills "Name (optional)", which sits under "More options".
export async function setName(w, name) {
  const field = w.page.getByLabel('Name (optional)');
  if (!(await field.isVisible())) await w.click(w.page.getByText('More options', { exact: true }), 'open More options');
  await field.fill(name);
}

// reservedAlert reads the alert "Reservation NAME requested." that follows
// the request.
export async function reservedAlert(w, name) {
  const alert = w.page.locator('#reserved');
  await w.see(alert, `Reservation ${name} requested.`, 'the alert after Reserve', 20_000);
  return alert.innerText();
}

// plainText is the text of a locator without its raw-name disclosures (details,
// code, pre): what a user reads.
export const plainText = (locator) =>
  locator.first().evaluate((el) => {
    const c = el.cloneNode(true);
    c.querySelectorAll('details, code, pre').forEach((e) => e.remove());
    return c.textContent.replace(/\s+/g, ' ');
  });

// zones checks that every time on the page names its zone (finding F4).
export async function zones(w, scope = w.page.locator('main')) {
  // Visible times only: a hidden <time> (closed disclosure, toast template) has no inner text and is not read.
  const times = await scope.locator('time:visible').allInnerTexts();
  const bare = times.filter((t) => !/(UTC|GMT([+-]\d+(:\d\d)?)?|[A-Z]{3,5}|[+-]\d\d:?\d\d)\s*$/.test(t.trim()));
  w.check(bare.length === 0, `times without a zone: ${bare.slice(0, 3).join('; ')}`, 'F4');
}

// toast waits for the message the portal shows after a write.
// The page's script moves the result alert into the toast group.
export const toastBox = (w) => w.page.locator('#toasts .pf-v6-c-alert, [data-toast]');
// It reads the page's log of messages too: the alert is gone 8 s after it shows.
export const toast = (w, text) => w.seeToast(toastBox(w), text, `the message "${text}"`);

// FORM_ACTION_BLOCKED is Chromium's console error for a form submission that form-action 'self' blocks (two wordings across versions).
export const FORM_ACTION_BLOCKED = /^(Sending form data to '[^']*' violates the following Content Security Policy directive: "form-action 'self'"\. The request has been blocked\.|Refused to send form data to '[^']*' because it violates the following Content Security Policy directive: "form-action 'self'"\.)\s*$/;

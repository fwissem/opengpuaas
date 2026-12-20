// Steps several journeys share, written with the visible labels of the pages
// (internal/portal/ui/templates).

// row is a reservation's block on My namespaces (its id is "namespace/name").
export const row = (w, ns, name) => w.page.locator(`[id="${ns}/${name}"]`);

// datesOf is line 3 of a reservation's card on My namespaces: from when to
// when it holds its GPU (F15 a).
export const datesOf = (mine) => mine.locator('.card-when');

// openHistory opens a reservation's History fold on My namespaces (F15 a): its
// timeline, usage, facts, Lifetime state and Request Lifetime sit there.
export async function openHistory(w, mine) {
  const fold = mine.locator('details.history');
  // The fold's own summary only: History holds nested folds (Use it in a pod, Raw names).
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

// openReserveForm walks Reserve a GPU to step "2. Request": the namespace
// (a choice only when alice may deploy to several), the GPU type radio (the
// raw name is the radio's value; its label is the readable title) and the
// button Show sizes. The cluster caches access reviews for a while after a
// role binding, so it reloads until the namespace is offered.
export async function openReserveForm(w, { namespace, pool, refusal = false }) {
  const { page } = w;
  await openAssign(w, namespace);
  await chooseNamespace(w, namespace);
  const radio = page.locator(`input[name="pool"][value="${pool}"]`);
  w.must((await radio.count()) === 1, 'Reserve a GPU does not list the GPU type');
  w.must(await radio.isEnabled(), 'the GPU type is listed but disabled for this user');
  if (!(await radio.isVisible())) await w.click(page.getByText('Change GPU type', { exact: true }), 'open Change GPU type');
  await radio.check();
  // Two buttons: the sizes of the chosen GPU type, or of every type of the namespace.
  const show = page.getByRole('button', { name: /^Show sizes( for this GPU type)?$/ });
  await w.click(show.first(), 'Show sizes');
  if (!refusal) await page.getByRole('heading', { name: '2. Request' }).waitFor();
}

// chooseNamespace picks the namespace when alice may deploy to several: the GPU
// types of a namespace show once the first form is sent.
export async function chooseNamespace(w, namespace) {
  const { page } = w;
  if (!(await page.locator('select[name="namespace"]').count())) return;
  await page.getByLabel('Namespace', { exact: true }).selectOption(namespace);
  await w.click(page.getByRole('button', { name: /^Show (GPU types|sizes)/ }).first(), 'show the GPU types of the namespace');
}

// pickOption chooses the option of a select whose text matches re.
export async function pickOption(w, select, re, what) {
  const options = await select.locator('option').allInnerTexts();
  const i = options.findIndex((o) => re.test(o.trim()));
  w.must(i >= 0, `${what}: no option matches ${re} among ${JSON.stringify(options)}`);
  await select.selectOption({ index: i });
}

// setName fills "Name (optional)", which sits under "More options".
export async function setName(w, name) {
  const field = w.page.getByLabel('Name (optional)');
  if (!(await field.isVisible())) await w.click(w.page.getByText('More options', { exact: true }), 'open More options');
  await field.fill(name);
}

// reservedAlert reads the alert "Reservation requested: NAME, ..." that
// follows the request.
export async function reservedAlert(w, name) {
  const alert = w.page.locator('#reserved');
  await w.see(alert, `Reservation requested: ${name}`, 'the alert after Assign GPU', 20_000);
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

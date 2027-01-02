// OpenShift OAuth login as a person does it: the portal URL, the oauth-proxy,
// the identity provider choice when the OAuth server shows a list, the login
// form, and back to the portal. One browser context per persona holds the
// session. The password goes only into the login form of the OAuth server's
// page; it is never printed, logged or stored (errors do not carry it).

export class ToolingError extends Error {}

const proxyPath = (u, origin) => u.origin === origin && u.pathname.startsWith('/oauth');

async function providerLink(page, idp) {
  const links = page.locator('a[href*="idp="]');
  for (let i = 0; i < (await links.count()); i++) {
    const href = await links.nth(i).getAttribute('href');
    if (new URL(href, page.url()).searchParams.get('idp') === idp) return links.nth(i);
  }
  return null;
}

// The first connection of a run is sometimes dropped for a while: on the lab
// three tries 2 s apart (about 25 s) all closed, while the next journey, a
// fresh browser, connected. Keep trying on connection-level errors for a
// bounded time; any other error is raised at once.
const connectionErrors = /net::ERR_(CONNECTION_CLOSED|CONNECTION_RESET|CONNECTION_REFUSED|CONNECTION_ABORTED|SOCKET_NOT_CONNECTED|EMPTY_RESPONSE)/;

export async function firstGoto(page, url, { budgetMs = 90_000, delayMs = 5000 } = {}) {
  const until = Date.now() + budgetMs;
  for (;;) {
    try {
      return await page.goto(url, { waitUntil: 'load' });
    } catch (err) {
      if (Date.now() + delayMs >= until || !connectionErrors.test(String(err && err.message))) throw err;
      await new Promise((r) => setTimeout(r, delayMs));
    }
  }
}

// login signs `user` in on `context` and checks the portal's own answer to
// /api/v1/me names that user.
export async function login({ context, base, user, password, idp }) {
  const origin = new URL(base).origin;
  const page = await context.newPage();
  try {
    await firstGoto(page, `${base}/`);
    let submitted = false;
    for (let step = 0; step < 8; step++) {
      await page.waitForLoadState('load');
      let here = new URL(page.url());
      if (proxyPath(here, origin)) {
        // The proxy's callback is on its way to the portal.
        await page.waitForURL((u) => !proxyPath(u, origin), { timeout: 20_000 }).catch(() => {});
        here = new URL(page.url());
      }
      if (here.origin === origin && !proxyPath(here, origin)) break;
      if (await page.locator('input[name="password"]').count()) {
        if (submitted) throw new ToolingError('login: the OAuth server showed the login form again: the user or the password is refused');
        submitted = true;
        await page.locator('input[name="username"]').fill(user);
        await page.locator('input[name="password"]').fill(password);
        const before = page.url();
        await page.locator('button[type="submit"], input[type="submit"]').first().click();
        await page.waitForURL((u) => u.href !== before, { timeout: 30_000 }).catch(() => {});
        continue;
      }
      if (await page.locator('input[name="approve"], input[name="deny"]').count()) {
        throw new ToolingError('login: the OAuth server asks for a grant: the portal OAuthClient must have grantMethod auto');
      }
      const link = await providerLink(page, idp);
      if (!link) throw new ToolingError(`login: unexpected page ${here.host}${here.pathname}: neither a login form nor the identity provider "${idp}"`);
      await link.click();
    }
    if (new URL(page.url()).origin !== origin) throw new ToolingError('login: no portal session after the OAuth flow');
    const me = await context.request.get(`${base}/api/v1/me`);
    if (!me.ok()) throw new ToolingError(`login: GET /api/v1/me answered ${me.status()}`);
    if ((await me.json()).user !== user) throw new ToolingError('login: the portal names another user than the persona');
  } finally {
    await page.close();
  }
}

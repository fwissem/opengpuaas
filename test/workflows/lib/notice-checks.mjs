// Extra assertions for the dedicated loopback fixtures, never lab actions.
function local(w) {
  const base = new URL(w.base);
  w.must(base.protocol === 'https:' && ['127.0.0.1', '[::1]'].includes(base.hostname)
    && new URL(w.page.url()).origin === base.origin, 'expected a local journey server');
}

export async function localNotices(w) {
  local(w);
  await w.goto('/namespaces', { label: 'open the local reservation notices' });
  const strip = w.page.locator('#notices');
  w.must(await strip.isVisible(), 'missing notices strip');
  const text = await strip.innerText();
  w.must(text.includes('team-b/visible-notice') && text.includes('Expiry warning'), 'missing expiry notice');
  w.must(!text.includes('unmarked-request'), 'unmarked request in strip');
  w.must(!(await w.page.locator('main').innerText()).includes('foreign-notice'), 'foreign notice disclosed');
}

export async function localSettings(w) {
  local(w);
  const state = w.fx.localNoticeCase;
  const configured = state !== 'unset';
  const page = w.page;
  await w.goto('/admin/settings', { label: 'check webhook state and last test' });
  const card = page.locator('#notifications');
  const text = await card.innerText();
  const result = {unset: 'No test result', delivered: 'Test delivered', failed: 'Test failed'}[state];
  w.must(text.includes(configured ? 'Webhook set' : 'Webhook not set'), 'wrong webhook state');
  w.must(text.includes('Last recorded test: ' + result), 'wrong latest test');
  w.must(text.includes(configured ? '36 hours' : '24 hours'), 'wrong lead time');
  w.must(!/private-notice-ref|notice-canary|https?:[/][/]/i.test(await card.innerHTML()), 'private target in card');
  w.must(await card.locator('[name=expiryNoticeHours]').count() === 0, 'lead time editable');
  w.must(await card.getByRole('checkbox').count() === 4, 'expected four event types');
  const expiry = card.locator('input[value="expiry_soon"]');
  for (const cancel of [true, false]) {
    w.must(await expiry.isChecked() === configured, 'wrong initial or cancelled selection');
    await expiry.setChecked(!configured);
    await w.click(card.getByRole('button', {name:'Review changes'}), 'review the selection');
    const main = page.locator('main');
    const effect = await main.innerText();
    w.must(effect.includes(configured ? 'Turn off' : 'Turn on') && effect.includes('expiry_soon'), 'missing confirmation effect');
    w.must(!/private-notice-ref|notice-canary/.test(await main.innerHTML()), 'private target in confirmation');
    local(w);
    if (cancel) {
      await w.click(main.getByRole('link', {name:'Cancel', exact:true}), 'cancel without saving');
    } else {
      const button = main.getByRole('button', {name:'Confirm changes', exact:true});
      const action = await button.evaluate(b => b.form.action);
      w.must(action === new URL('/admin/settings/notifications', w.base).href, 'unexpected form target');
      await w.click(button, 'save confirmed selection');
      w.must(new URL(page.url()).hash === '#notifications', 'missing return to notifications');
    }
  }
}

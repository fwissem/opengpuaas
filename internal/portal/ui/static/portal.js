// Improves the pages; nothing depends on it. Every action is a form the
// server checks, and a result is already on the page as an alert.
// No inline script, no framework; one network request, the same-origin
// version poll of the pages of figures (decision 45); the reader's choices
// stay in the browser's local storage.
// Loaded in <head>, not deferred: the two statements below run before the
// first paint; everything else waits for DOMContentLoaded.
(function () {
  'use strict';

  var THEME = 'opengpuaas-theme', FOLD = 'opengpuaas-menu', root = document.documentElement;
  // The reader's stored theme and menu fold (decision 37), before the first
  // paint; dark and the full menu are the server's default.
  try {
    if (localStorage.getItem(THEME) === 'light') root.classList.remove('pf-v6-theme-dark');
    if (localStorage.getItem(FOLD) === 'collapsed') root.classList.add('menu-collapsed');
  } catch (e) { /* storage off: the defaults stay */ }

  var SHOW_MS = 8000;

  // The light/dark switch: a button whose aria-pressed says light is on,
  // hidden in the markup (without script it could do nothing). The choice
  // stays in this browser only.
  function theme() {
    var button = document.getElementById('theme-switch');
    if (!button) return;
    var set = function (light) {
      root.classList.toggle('pf-v6-theme-dark', !light);
      button.setAttribute('aria-pressed', String(light));
      // The label names what pressing does (decision 42).
      button.textContent = light ? 'Switch to dark theme' : 'Switch to light theme';
    };
    set(!root.classList.contains('pf-v6-theme-dark'));
    button.hidden = false;
    button.addEventListener('click', function () {
      var light = root.classList.contains('pf-v6-theme-dark');
      set(light);
      try { localStorage.setItem(THEME, light ? 'light' : 'dark'); } catch (e) { /* not remembered */ }
    });
  }

  // Moves the result alert of a finished action into the toast group.
  function toasts() {
    var group = document.getElementById('toasts');
    if (!group) return;
    document.querySelectorAll('[data-toast]').forEach(function (alert) {
      var item = document.createElement('li');
      item.className = 'pf-v6-c-alert-group__item';
      alert.classList.remove('pf-m-inline');
      alert.removeAttribute('data-toast');
      var close = document.createElement('div');
      close.className = 'pf-v6-c-alert__action';
      close.innerHTML = '<button class="pf-v6-c-button pf-m-plain" type="button" aria-label="Close"><span class="pf-v6-c-button__icon"><svg viewBox="0 0 16 16" width="16" height="16" fill="currentColor" aria-hidden="true" focusable="false"><path d="M3.7 2.3 8 6.6l4.3-4.3 1.4 1.4L9.4 8l4.3 4.3-1.4 1.4L8 9.4l-4.3 4.3-1.4-1.4L6.6 8 2.3 3.7z"/></svg></span></button>';
      alert.appendChild(close);
      var timer;
      var dismiss = function () { clearTimeout(timer); item.remove(); };
      close.querySelector('button').addEventListener('click', dismiss);
      item.appendChild(alert);
      group.appendChild(item);
      timer = setTimeout(dismiss, SHOW_MS);
    });
  }

  // A form sent after the login session ended: the oauth-proxy answers it,
  // not the portal, with a redirect to the OpenShift login on another origin,
  // and the browser drops the submission under form-action 'self' without a
  // word. Every form posts to the portal, so a form-action violation means
  // exactly that. The page says so, with a fixed link to the home page: a
  // GET, so the login never leads back to the form's POST. It does not say
  // nothing was done: a session that ends between a write and the page after
  // it (the write's 303) is blocked the same way. A second blocked form
  // brings the message back into view. Without a session every request goes
  // to the login, so the message uses nothing the page has not loaded: its
  // icon is inline SVG, not the status icon font of .alert.
  function sessionEnded(e) {
    if (e.effectiveDirective !== 'form-action' || e.disposition === 'report') return;
    var box = document.getElementById('session-ended');
    if (box) {
      box.querySelector('a').focus({ preventScroll: true });
      window.scrollTo(0, 0);
      return;
    }
    box = document.createElement('div');
    box.id = 'session-ended';
    box.className = 'pf-v6-c-alert pf-m-inline pf-m-danger';
    box.setAttribute('role', 'alert');
    box.innerHTML = '<div class="pf-v6-c-alert__icon"><svg viewBox="0 0 16 16" width="16" height="16" fill="currentColor" fill-rule="evenodd" aria-hidden="true" focusable="false"><path d="M8 1a7 7 0 1 0 0 14A7 7 0 0 0 8 1Zm-.75 3h1.5v5.25h-1.5V4ZM8 10.75a1 1 0 1 1 0 2 1 1 0 0 1 0-2Z"/></svg></div>';
    var title = document.createElement('p');
    title.className = 'pf-v6-c-alert__title';
    var reader = document.createElement('span');
    reader.className = 'pf-v6-screen-reader';
    reader.textContent = 'Danger alert: ';
    title.appendChild(reader);
    title.appendChild(document.createTextNode('Your session has ended. '));
    var link = document.createElement('a');
    link.href = '/';
    link.textContent = 'Sign in again';
    title.appendChild(link);
    title.appendChild(document.createTextNode(', then check whether your action was done before you repeat it.'));
    box.appendChild(title);
    var body = document.querySelector('.pf-v6-c-page__main-body') || document.body;
    body.insertBefore(box, body.firstChild);
    link.focus({ preventScroll: true });
    window.scrollTo(0, 0);
  }

  // Shows each Copy button (hidden in the markup) where the clipboard API
  // exists, and copies the text of the element its data-copy names.
  function copyButtons() {
    if (!navigator.clipboard) return;
    document.querySelectorAll('button[data-copy]').forEach(function (button) {
      var source = document.getElementById(button.getAttribute('data-copy'));
      if (!source) return;
      var label = button.textContent;
      var timer;
      button.hidden = false;
      button.addEventListener('click', function () {
        navigator.clipboard.writeText(source.textContent).then(function () {
          button.textContent = 'Copied';
          clearTimeout(timer);
          timer = setTimeout(function () { button.textContent = label; }, 1500);
        }, function () {});
      });
    });
  }

  var MONTHS = ['Jan', 'Feb', 'Mar', 'Apr', 'May', 'Jun', 'Jul', 'Aug', 'Sep', 'Oct', 'Nov', 'Dec'];

  // Writes each <time datetime> (rendered in UTC) in the browser's time
  // zone with the zone's short name (as the locale writes it, "3 Dec 19:02
  // CET" or "GMT+1"); the UTC text stays in its title.
  function localTimes() {
    var pad = function (n) { return (n < 10 ? '0' : '') + n; };
    var names;
    try {
      names = new Intl.DateTimeFormat(undefined, { timeZoneName: 'short' });
    } catch (e) { /* no Intl: the title still names UTC */ }
    var zone = function (d) {
      var part = names && names.formatToParts(d).filter(function (p) { return p.type === 'timeZoneName'; })[0];
      return part ? ' ' + part.value : '';
    };
    document.querySelectorAll('time[datetime]').forEach(function (el) {
      var d = new Date(el.getAttribute('datetime'));
      if (isNaN(d.getTime())) return;
      el.textContent = d.getDate() + ' ' + MONTHS[d.getMonth()] + ' ' + pad(d.getHours()) + ':' + pad(d.getMinutes()) + zone(d);
    });
  }

  // The detail panels: a click on the name (or anywhere on the row but its
  // controls) opens or closes the row's panel, the next row, in place.
  // Without script the name links to the panel, which CSS shows while it is
  // the target; the script adds aria-expanded and aria-controls.
  function panels() {
    // The panels open before a live reload (decision 45) open again; the
    // key is read and cleared on every page, so it never outlives its reload.
    var target = '', reopen = [];
    try {
      reopen = (sessionStorage.getItem(PANELS) || '').split('\n');
      sessionStorage.removeItem(PANELS);
    } catch (e) { /* storage off: the panels start closed */ }
    var toggles = document.querySelectorAll('a.toggle');
    if (!toggles.length) return;
    try {
      target = decodeURIComponent(location.hash.slice(1));
    } catch (e) {
      // A malformed hash opens no panel; the toggles still work.
    }
    document.documentElement.classList.add('js-panels');
    toggles.forEach(function (link) {
      var panel = link.closest('tr').nextElementSibling;
      if (!panel || !panel.classList.contains('detail')) return;
      link.setAttribute('aria-controls', panel.id);
      var set = function (open) {
        panel.classList.toggle('is-open', open);
        link.setAttribute('aria-expanded', open ? 'true' : 'false');
      };
      var flip = function () { set(!panel.classList.contains('is-open')); };
      set(target === panel.id || reopen.indexOf(panel.id) >= 0);
      link.addEventListener('click', function (e) { e.preventDefault(); flip(); });
      link.closest('tr').addEventListener('click', function (e) {
        if (!e.target.closest('a, button, input, label, select, details')) flip();
      });
    });
  }

  // The row menus (details.kebab): one open at a time (opening one closes
  // the others, decision 42), closed by a click elsewhere or by Escape,
  // which gives the focus back to its toggle.
  function menus() {
    var all = document.querySelectorAll('details.kebab');
    if (!all.length) return;
    all.forEach(function (d) {
      d.addEventListener('toggle', function () {
        if (!d.open) return;
        all.forEach(function (o) { if (o !== d && o.open) o.open = false; });
      });
    });
    document.addEventListener('click', function (e) {
      all.forEach(function (d) { if (d.open && !d.contains(e.target)) d.open = false; });
    });
    document.addEventListener('keydown', function (e) {
      if (e.key !== 'Escape') return;
      all.forEach(function (d) {
        if (!d.open) return;
        d.open = false;
        d.querySelector('summary').focus();
      });
    });
  }

  // The side menu under 1,200px: without script the Menu link opens it as
  // the target (#sidebar). With it, the class js-menu turns that CSS off and
  // the link toggles the menu and says its state; a page opened at #sidebar
  // starts open. Escape, a click outside or Close the menu closes it, drops
  // the #sidebar from the URL (so a reload does not reopen it) and gives the
  // focus back to the link.
  function menu() {
    var sidebar = document.getElementById('sidebar');
    var toggle = document.querySelector('.nav-toggle');
    if (!sidebar || !toggle) return;
    // Two modes, read on each use: from 1,200px the toggle folds the menu to
    // a rail of icons (remembered in this browser), and aria-expanded says
    // whether the menu is shown in full; under 1,200px the menu is the rail,
    // the toggle opens it over the page, and aria-expanded says whether it
    // is open.
    var wide = window.matchMedia('(min-width: 1200px)');
    var state = function () {
      var open = wide.matches ? !root.classList.contains('menu-collapsed') : sidebar.classList.contains('pf-m-expanded');
      toggle.setAttribute('aria-expanded', open ? 'true' : 'false');
    };
    var set = function (open) {
      sidebar.classList.toggle('pf-m-expanded', open);
      state();
      if (!open && location.hash === '#sidebar') history.replaceState(null, '', location.pathname + location.search);
    };
    var close = function () {
      if (!sidebar.classList.contains('pf-m-expanded')) return;
      set(false);
      toggle.focus();
    };
    var fold = function (collapsed) {
      root.classList.toggle('menu-collapsed', collapsed);
      state();
      try { localStorage.setItem(FOLD, collapsed ? 'collapsed' : 'open'); } catch (e) { /* not remembered */ }
    };
    document.documentElement.classList.add('js-menu');
    set(location.hash === '#sidebar');
    // Crossing 1,200px closes the overlay and says the new mode's state.
    wide.addEventListener('change', function () { sidebar.classList.remove('pf-m-expanded'); state(); });
    toggle.addEventListener('click', function (e) {
      e.preventDefault();
      if (wide.matches) fold(!root.classList.contains('menu-collapsed'));
      else set(!sidebar.classList.contains('pf-m-expanded'));
    });
    sidebar.querySelector('.nav-close').addEventListener('click', function (e) { e.preventDefault(); close(); });
    document.addEventListener('keydown', function (e) { if (e.key === 'Escape') close(); });
    document.addEventListener('click', function (e) { if (!sidebar.contains(e.target) && !toggle.contains(e.target)) close(); });
  }

  // The pages of figures update by themselves (decision 45). Every 10 s the
  // script asks /api/v1/version for the version of what this reader may see
  // (the server computes it from its caches) and, when it moved, reloads
  // the page, keeping the scroll position and the open panels. Never while
  // a form field has the focus, a row menu is open or a form holds unsaved
  // input: then a quiet "New figures: reload" bar, once. Nothing while the
  // tab is hidden; the poll stops after a refusal or an error of the server
  // and after 30 minutes without interaction (the page then stays as it is
  // until the reader comes back and reloads). My reservations, while a
  // reservation is in flight or waits, has a Pause updates button (WCAG 2.2.1,
  // decision 72) and a polite status region that says after a reload that the
  // page was updated. Without script, every page keeps working as before and
  // that page offers a plain Refresh link.
  var POLL_MS = 10000, IDLE_MS = 30 * 60 * 1000, SCROLL = 'opengpuaas-scroll', PANELS = 'opengpuaas-panels', UPDATED = 'opengpuaas-updated';

  // Says in the status region that the reload just made changed the figures.
  function announce(text) {
    var region = document.getElementById('live-status');
    if (region) setTimeout(function () { region.textContent = text; }, 300);
  }

  function announceUpdate() {
    try {
      if (sessionStorage.getItem(UPDATED) === null) return;
      sessionStorage.removeItem(UPDATED);
      announce('The reservations on this page were updated.');
    } catch (e) { /* storage off: no announcement */ }
  }

  // Writes the count of the Lifetime requests waiting on the bell and the
  // Approvals entry's badge in place; both exist only on a page rendered
  // with a count above zero (a page rendered at zero reloads instead).
  function bell(n) {
    var el = document.getElementById('approvals-bell');
    if (!el) return;
    el.hidden = n === 0;
    el.querySelector('.pf-v6-c-badge').textContent = n;
    el.querySelector('.pf-v6-screen-reader').textContent = ' Lifetime request' + (n === 1 ? '' : 's') + ' waiting';
    var badge = document.querySelector('.pf-v6-c-nav a[href="/admin/approvals"] .pf-v6-c-badge');
    if (!badge) return;
    badge.hidden = n === 0;
    if (badge.firstChild && badge.firstChild.nodeType === 3) badge.firstChild.nodeValue = n;
  }

  function live() {
    // The baseline is the page's own version, rendered on the body: a
    // change between the render and the first poll reloads the page.
    var version = document.body.dataset.live, bar = null, last = Date.now(), timer, paused = false;
    if (!version) return;
    var pause = document.querySelector('[data-live-pause]'), text = document.getElementById('live-text');
    if (text) text.textContent = 'This page updates itself when a reservation changes.';
    if (pause) {
      pause.hidden = false;
      pause.addEventListener('click', function () {
        paused = !paused;
        pause.textContent = paused ? 'Resume updates' : 'Pause updates';
        announce(paused ? 'Updates paused. Use Refresh to check now.' : 'Updates resumed.');
        if (!paused) tick();
      });
    }
    var touch = function () { last = Date.now(); };
    ['pointerdown', 'keydown', 'scroll'].forEach(function (t) { document.addEventListener(t, touch, { passive: true }); });
    // A field with the focus, an open row menu, or a form whose values are
    // no longer the ones the page came with.
    var busy = function () {
      var a = document.activeElement;
      if (a && (a.matches('input, textarea, select') || a.closest('details[open]'))) return true;
      return Array.prototype.some.call(document.forms, function (f) {
        return Array.prototype.some.call(f.elements, function (el) {
          if (el.type === 'checkbox' || el.type === 'radio') return el.checked !== el.defaultChecked;
          if (el.tagName === 'SELECT') {
            var d = Array.prototype.findIndex.call(el.options, function (o) { return o.defaultSelected; });
            return el.selectedIndex !== (d < 0 ? 0 : d);
          }
          return 'defaultValue' in el && el.value !== el.defaultValue;
        });
      });
    };
    var reload = function () {
      try {
        sessionStorage.setItem(SCROLL, String(window.scrollY));
        sessionStorage.setItem(UPDATED, '1');
        sessionStorage.setItem(PANELS, Array.prototype.map.call(document.querySelectorAll('tr.detail.is-open'), function (p) { return p.id; }).join('\n'));
      } catch (e) { /* storage off: the page reloads at its top */ }
      location.reload();
    };
    var showBar = function () {
      if (bar) return;
      bar = document.createElement('div');
      bar.className = 'live-bar';
      bar.setAttribute('role', 'status');
      bar.appendChild(document.createTextNode('New figures: '));
      var link = document.createElement('a');
      link.href = location.href;
      link.textContent = 'reload';
      link.addEventListener('click', function (e) { e.preventDefault(); reload(); });
      bar.appendChild(link);
      var body = document.querySelector('.pf-v6-c-page__main-body');
      body.insertBefore(bar, body.firstChild);
    };
    // The poll ended (idle, a refused request): the note stops promising
    // updates, Pause goes, and the Refresh link stays the way to check.
    var stop = function () {
      clearInterval(timer);
      if (text) text.textContent = 'Automatic updates stopped. Use Refresh.';
      if (pause) pause.hidden = true;
      announce('Automatic updates stopped. Use Refresh.');
    };
    var tick = function () {
      if (document.visibilityState !== 'visible') return;
      if (paused) return;
      if (Date.now() - last > IDLE_MS) { stop(); return; }
      fetch('/api/v1/version', { headers: { Accept: 'application/json' }, credentials: 'same-origin', cache: 'no-store' }).then(function (res) {
        if (!res.ok) { stop(); return null; }
        return res.json();
      }).then(function (data) {
        if (!data) return;
        if (typeof data.approvals === 'number') bell(data.approvals);
        if (data.v === version) return;
        if (busy()) showBar(); else reload();
      }).catch(function () { /* a network blip: the next tick asks again */ });
    };
    document.addEventListener('visibilitychange', function () { if (document.visibilityState === 'visible') { touch(); tick(); } });
    tick();
    timer = setInterval(tick, POLL_MS);
  }

  // The scroll position stored before a live reload.
  function restoreScroll() {
    try {
      var y = sessionStorage.getItem(SCROLL);
      if (y === null) return;
      sessionStorage.removeItem(SCROLL);
      window.scrollTo(0, Number(y));
    } catch (e) { /* storage off: the browser's own position */ }
  }

  document.addEventListener('securitypolicyviolation', sessionEnded);
  document.addEventListener('DOMContentLoaded', theme);
  document.addEventListener('DOMContentLoaded', toasts);
  document.addEventListener('DOMContentLoaded', menu);
  document.addEventListener('DOMContentLoaded', copyButtons);
  document.addEventListener('DOMContentLoaded', localTimes);
  document.addEventListener('DOMContentLoaded', panels);
  document.addEventListener('DOMContentLoaded', menus);
  document.addEventListener('DOMContentLoaded', restoreScroll);
  document.addEventListener('DOMContentLoaded', announceUpdate);
  document.addEventListener('DOMContentLoaded', live);
})();

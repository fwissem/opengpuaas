// Improves the pages; nothing depends on it. Every action is a form the
// server checks, and a result is already on the page as an alert.
// No inline script, no framework, no network request; the reader's choices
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
  // zone, short form "3 Dec 19:02"; the UTC text stays in its title.
  function localTimes() {
    var pad = function (n) { return (n < 10 ? '0' : '') + n; };
    document.querySelectorAll('time[datetime]').forEach(function (el) {
      var d = new Date(el.getAttribute('datetime'));
      if (isNaN(d.getTime())) return;
      el.textContent = d.getDate() + ' ' + MONTHS[d.getMonth()] + ' ' + pad(d.getHours()) + ':' + pad(d.getMinutes());
    });
  }

  // The detail panels: a click on the name (or anywhere on the row but its
  // controls) opens or closes the row's panel, the next row, in place.
  // Without script the name links to the panel, which CSS shows while it is
  // the target; the script adds aria-expanded and aria-controls.
  function panels() {
    var toggles = document.querySelectorAll('a.toggle');
    if (!toggles.length) return;
    var target = '';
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
      set(target === panel.id);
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

  document.addEventListener('DOMContentLoaded', theme);
  document.addEventListener('DOMContentLoaded', toasts);
  document.addEventListener('DOMContentLoaded', menu);
  document.addEventListener('DOMContentLoaded', copyButtons);
  document.addEventListener('DOMContentLoaded', localTimes);
  document.addEventListener('DOMContentLoaded', panels);
  document.addEventListener('DOMContentLoaded', menus);
})();

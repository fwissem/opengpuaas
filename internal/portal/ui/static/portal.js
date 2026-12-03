// Improves the pages; nothing depends on it. Every action is a form the
// server checks, and a result is already on the page as an alert.
// No inline script, no framework, no network request.
(function () {
  'use strict';

  var SHOW_MS = 8000;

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
  // controls) opens or closes the row's panel in place. Without script the
  // name links to the panel, which CSS shows while it is the target.
  function panels() {
    var toggles = document.querySelectorAll('a.toggle[aria-controls]');
    if (!toggles.length) return;
    document.documentElement.classList.add('js-panels');
    var target = decodeURIComponent(location.hash.slice(1));
    toggles.forEach(function (link) {
      var panel = document.getElementById(link.getAttribute('aria-controls'));
      if (!panel) return;
      var set = function (open) {
        panel.classList.toggle('is-open', open);
        link.setAttribute('aria-expanded', open ? 'true' : 'false');
      };
      var flip = function () { set(!panel.classList.contains('is-open')); };
      if (target === panel.id) set(true);
      link.addEventListener('click', function (e) { e.preventDefault(); flip(); });
      link.closest('tr').addEventListener('click', function (e) {
        if (!e.target.closest('a, button, input, label, select, details')) flip();
      });
    });
  }

  // The row menus (details.kebab): one open at a time, closed by a click
  // elsewhere or by Escape, which gives the focus back to its toggle.
  function menus() {
    var all = document.querySelectorAll('details.kebab');
    if (!all.length) return;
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

  document.addEventListener('DOMContentLoaded', toasts);
  document.addEventListener('DOMContentLoaded', copyButtons);
  document.addEventListener('DOMContentLoaded', localTimes);
  document.addEventListener('DOMContentLoaded', panels);
  document.addEventListener('DOMContentLoaded', menus);
})();

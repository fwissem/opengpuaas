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

  document.addEventListener('DOMContentLoaded', toasts);
  document.addEventListener('DOMContentLoaded', copyButtons);
})();

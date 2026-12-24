// The pages work without this file. It adds three conveniences: switching
// between the light and the dark theme, copying text with a click, and
// showing the search filters on a small screen.
(function () {
  'use strict';
  var root = document.documentElement;

  function isDark() {
    if (root.classList.contains('dark-theme')) return true;
    if (root.classList.contains('light-theme')) return false;
    return window.matchMedia && window.matchMedia('(prefers-color-scheme: dark)').matches;
  }

  document.querySelectorAll('[data-theme-toggle]').forEach(function (button) {
    button.addEventListener('click', function () {
      var next = isDark() ? 'light' : 'dark';
      root.classList.remove('dark-theme', 'light-theme');
      root.classList.add(next + '-theme');
      try {
        localStorage.setItem('pubpkg-theme', next);
      } catch (e) {
        // The choice then lasts for this page only.
      }
    });
  });

  document.querySelectorAll('[data-copy]').forEach(function (button) {
    button.addEventListener('click', function () {
      var text = button.getAttribute('data-copy');
      if (!navigator.clipboard) return;
      navigator.clipboard.writeText(text).then(function () {
        button.classList.add('-copied');
        setTimeout(function () {
          button.classList.remove('-copied');
        }, 2500);
      });
    });
  });

  document.querySelectorAll('[data-filters-toggle]').forEach(function (button) {
    button.addEventListener('click', function () {
      var form = document.querySelector('.search-form-container');
      if (form) form.classList.toggle('-active-on-mobile');
    });
  });
})();

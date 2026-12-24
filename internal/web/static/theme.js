// Runs before the page is drawn, so that the reader's choice of theme does
// not flash. The rest is in pubpkg.js.
(function () {
  var root = document.documentElement;
  root.classList.add('js');
  try {
    var theme = localStorage.getItem('pubpkg-theme');
    if (theme === 'dark' || theme === 'light') {
      root.classList.add(theme + '-theme');
    }
  } catch (e) {
    // No storage: the system's preference applies.
  }
})();

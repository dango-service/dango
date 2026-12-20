(() => {
  if (window.dangoHostInstalled || !document.body) return;
  window.dangoHostInstalled = true;
  const mount = () => {
    const compact = matchMedia('(max-width: 1100px)').matches;
    const target = (compact && document.querySelector('.mobile-settings-home > div')) || document.getElementById('tab-settings');
    const existing = document.getElementById('dango-app-options');
    if (target && existing && existing.parentElement !== target) target.append(existing);
    if (target && !existing) {
      const link = document.createElement('a');
      link.id = 'dango-app-options';
      link.href = 'dango-app://options';
      link.className = 'mobile-menu-row';
      link.style.cssText = 'display:flex;align-items:center;justify-content:space-between;padding:18px 2px;color:inherit;text-decoration:none';
      const copy = document.createElement('span');
      const title = document.createElement('strong'); title.textContent = 'App options';
      const description = document.createElement('small'); description.textContent = 'Reload or change server';
      description.style.cssText = 'display:block;margin-top:5px;opacity:.7';
      copy.append(title, description);
      const arrow = document.createElement('span'); arrow.textContent = '›'; arrow.setAttribute('aria-hidden', 'true');
      link.append(copy, arrow); target.append(link);
    }
    const footer = document.querySelector('.auth-footer');
    if (footer && !document.getElementById('dango-login-app-options')) {
      const link = document.createElement('a');
      link.id = 'dango-login-app-options'; link.href = 'dango-app://options'; link.textContent = 'App options';
      link.style.cssText = 'color:inherit;text-decoration:underline;padding:12px;display:inline-block';
      footer.after(link);
    }
    // Older servers wait for integrations before ending the splash, even after the library is usable.
    if (window.currentUser && window.DangoMobile && document.getElementById('mobile-nav')
        && (document.querySelector('#tab-library .media-card')
          || document.querySelector('#library-empty-state[style*="block"]'))) window.DangoBoot?.done('app');
  };
  let scheduled = false;
  new MutationObserver(() => {
    if (scheduled) return;
    scheduled = true;
    requestAnimationFrame(() => { scheduled = false; mount(); });
  }).observe(document.body, { childList: true, subtree: true });
  window.addEventListener('resize', mount);
  mount();
})();

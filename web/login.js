(() => {
  const form = document.getElementById('form-login');
  if (!form || form.dataset.dangoLogin === 'ready') return;
  const button = document.getElementById('btn-submit');
  const label = button?.querySelector('span');
  if (!label || !document.getElementById('username') || !document.getElementById('password')
      || !document.getElementById('login-alert') || !document.getElementById('login-alert-text')) return;
  form.dataset.dangoLogin = 'ready';
  const originalLabel = 'Sign In to Dango';
  let submitting = false;
  const showError = message => {
    document.getElementById('login-alert-text').textContent = message;
    document.getElementById('login-alert').style.display = 'flex';
  };
  const setBusy = (busy, message = originalLabel) => {
    button.disabled = busy;
    button.setAttribute('aria-busy', String(busy));
    form.setAttribute('aria-busy', String(busy));
    label.removeAttribute('data-i18n');
    label.textContent = message;
  };
  // Capture also replaces the older inline handler when hosted by the Android app.
  form.addEventListener('submit', async event => {
    event.preventDefault();
    event.stopImmediatePropagation();
    if (submitting) return;
    const username = document.getElementById('username').value.trim();
    const password = document.getElementById('password').value;
    if (!username || !password) {
      showError('Enter your username and password.');
      return;
    }
    submitting = true;
    document.getElementById('login-alert').style.display = 'none';
    setBusy(true, 'Signing in…');
    const controller = new AbortController();
    const timeout = setTimeout(() => controller.abort(), 12000);
    try {
      const base = new URL('.', window.location.href);
      const response = await fetch(new URL('api/v1/auth/login', base), {
        method: 'POST', credentials: 'same-origin', cache: 'no-store',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ username, password }), signal: controller.signal
      });
      const data = await response.json().catch(() => ({}));
      if (!response.ok) throw new Error(data.error || `Sign-in failed (HTTP ${response.status}).`);
      setBusy(true, 'Opening Dango…');
      const session = await fetch(new URL('api/v1/auth/me', base), {
        credentials: 'same-origin', cache: 'no-store', signal: controller.signal
      });
      if (!session.ok) throw new Error('Dango could not confirm your session. Please try again.');
      window.location.replace(base.href);
    } catch (error) {
      showError(error.name === 'AbortError'
        ? 'The server took too long to respond. Check your connection and try again.'
        : error.message || 'Could not connect to Dango. Please try again.');
      submitting = false;
      setBusy(false);
    } finally {
      clearTimeout(timeout);
    }
  }, true);
})();

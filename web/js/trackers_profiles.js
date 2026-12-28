// Single-Click OAuth Flow for Trackers (AniList, MAL, Simkl, Trakt)
let activeOAuthTracker = null;
let activeOAuthVerifiers = new Map();
let activeOAuthCredentials = new Map();
async function startOAuthFlow(tracker) {
  activeOAuthTracker = tracker;
  const btn = document.getElementById(`btn-${tracker}-connect`);
  const origHtml = btn ? btn.innerHTML : "";
  const isAdmin = (window.currentUser?.role === "admin");
  const clientID = (document.getElementById(`${tracker}-client-id`)?.value || "").trim();
  const clientSecret = (document.getElementById(`${tracker}-client-secret`)?.value || "").trim();
  const redirectURI = getOAuthRedirectURI(tracker);

  if (tracker === "trakt" && !requireTraktHTTPSRedirect(redirectURI)) return;

  if (isAdmin && !clientID) {
    showToast(`Please enter your ${tracker.toUpperCase()} Client ID first.`, "error");
    return;
  }

  if (btn) {
    btn.disabled = true;
    btn.innerHTML = `<span class="spinner-sm"></span> <span>Opening authorization...</span>`;
  }

  try {
    const payload = { tracker, redirect_uri: redirectURI };
    if (clientID) {
      payload.client_id = clientID;
      if (clientSecret) payload.client_secret = clientSecret;
    }
    const res = await fetch("/api/v1/integrations/oauth-url", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(payload)
    });
    const data = await parseResponse(res);
    if (!res.ok) {
      throw new Error(data.error || "Failed to generate authorization URL");
    }

    currentOAuthStates[tracker] = data.state;
    rememberOAuthRedirect(data.state, redirectURI);
    if (data.code_verifier) {
      activeOAuthVerifiers.set(data.state, data.code_verifier);
    }

    // Open OAuth Popup window
    const width = 600, height = 720;
    const left = window.screenLeft + (window.outerWidth - width) / 2;
    const top = window.screenTop + (window.outerHeight - height) / 2;
    const popup = window.open(data.auth_url, `${tracker}_oauth`, `width=${width},height=${height},left=${left},top=${top},status=yes,scrollbars=yes`);
    if (popup) oauthPopupWindows.set(data.state, popup);

    showToast(`Authorize dango in the ${tracker.toUpperCase()} popup window.`, "info");
  } catch (err) {
    showToast(`OAuth initialization error: ${err.message}`, "error");
  } finally {
    if (btn) {
      btn.disabled = false;
      btn.innerHTML = origHtml;
    }
  }
}

async function generateOAuthURL(tracker) {
  const clientID = (document.getElementById(`${tracker}-client-id`)?.value || "").trim();
  const clientSecret = (document.getElementById(`${tracker}-client-secret`)?.value || "").trim();
  const btn = document.getElementById(`btn-${tracker}-gen-url`);
  const link = document.getElementById(`link-${tracker}-auth`);
  const redirectURI = getOAuthRedirectURI(tracker);

  if (tracker === "trakt" && !requireTraktHTTPSRedirect(redirectURI)) return;

  if (btn) {
    btn.disabled = true;
    btn.textContent = "Generating...";
  }

  try {
    const res = await fetch("/api/v1/integrations/oauth-url", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ tracker, client_id: clientID, client_secret: clientSecret, redirect_uri: redirectURI })
    });
    const data = await parseResponse(res);
    if (!res.ok) {
      throw new Error(data.error || "Failed to generate authorization URL");
    }
    currentOAuthStates[tracker] = data.state;
    rememberOAuthRedirect(data.state, redirectURI);
    if (data.code_verifier) activeOAuthVerifiers.set(data.state, data.code_verifier);
    if (link) {
      link.href = data.auth_url;
      link.style.display = "inline-flex";
    }
    const popup = window.open(data.auth_url, "_blank");
    if (popup) oauthPopupWindows.set(data.state, popup);
    showToast("Auth link opened in new tab! Authorize and paste the code.", "info");
  } catch (err) {
    showToast(err.message, "error");
  } finally {
    if (btn) {
      btn.disabled = false;
      btn.textContent = "Generate Authorization Link";
    }
  }
}

async function exchangeOAuthCode(tracker, codeOverride, stateOverride, profileOverride) {
  const codeInput = document.getElementById(`${tracker}-code-input`);
  const rawCode = (codeOverride || (codeInput ? codeInput.value : "")).trim();
  const state = stateOverride || currentOAuthStates[tracker];
  let profile = profileOverride || "";
  let clientID = (document.getElementById(`${tracker}-client-id`)?.value || "").trim();
  let clientSecret = (document.getElementById(`${tracker}-client-secret`)?.value || "").trim();
  const profileCredentials = activeOAuthCredentials.get(state);
  if (profile && cachedProfileConnections) {
    const prof = cachedProfileConnections.find(p => p.username === profile);
    if (prof && prof[tracker] && prof[tracker].client_id) {
      clientID = prof[tracker].client_id;
    }
  }
  if (profileCredentials) {
    clientID = profileCredentials.clientID;
    clientSecret = profileCredentials.clientSecret;
  }
  const redirectURI = oauthRedirectURIs.get(state) || getOAuthRedirectURI(tracker);
  const codeVerifier = activeOAuthVerifiers.get(state) || "";
  const btn = document.getElementById(`btn-${tracker}-exchange`);

  let code = rawCode;
  if (code.includes("code=")) {
    try {
      const u = new URL(code.startsWith("http") ? code : `http://localhost/${code}`);
      code = u.searchParams.get("code") || code;
    } catch (e) {}
  }

  if (!code) {
    showToast("Please paste the authorization code or redirected URL first.", "error");
    return;
  }

  if (btn) {
    btn.disabled = true;
    btn.textContent = "Connecting...";
  }

  try {
    const payload = {
      tracker,
      code,
      state,
      redirect_uri: redirectURI,
      code_verifier: codeVerifier
    };
    if (profile) payload.profile = profile;
    if (clientID) payload.client_id = clientID;
    if (clientSecret) payload.client_secret = clientSecret;
    const res = await fetch("/api/v1/integrations/oauth-exchange", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(payload)
    });
    const data = await parseResponse(res);
    if (!res.ok) {
      throw new Error(data.error || "Exchange failed");
    }
    showToast(`Connected to ${tracker.toUpperCase()}${data.username ? ' as @' + data.username : ''}!`, "success");
    if (codeInput) codeInput.value = "";
    loadSettings();
    loadDashboardData();
    loadPlexProfileConnections(true);
  } catch (err) {
    showToast(err.message, "error");
  } finally {
    if (state) {
      oauthRedirectURIs.delete(state);
      activeOAuthVerifiers.delete(state);
      activeOAuthCredentials.delete(state);
    }
    if (btn) {
      btn.disabled = false;
      btn.textContent = "Exchange Code";
    }
  }
}

async function connectDirectToken(tracker) {
  const tokenInput = document.getElementById(`${tracker}-token`) || document.getElementById(`${tracker}-token-input`);
  const token = (tokenInput ? tokenInput.value : "").trim();
  const clientID = (document.getElementById(`${tracker}-client-id`)?.value || "").trim();
  const clientSecret = (document.getElementById(`${tracker}-client-secret`)?.value || "").trim();
  const btn = document.getElementById(`btn-${tracker}-token`);
  const origHtml = btn ? btn.innerHTML : "";

  if (!token) {
    showToast(`Please enter your ${tracker.toUpperCase()} access token.`, "error");
    return;
  }

  if (btn) {
    btn.disabled = true;
    btn.innerHTML = `<span class="spinner-sm"></span> <span>Connecting...</span>`;
  }

  try {
    const res = await fetch("/api/v1/integrations/oauth-direct-token", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ tracker, token, client_id: clientID, client_secret: clientSecret })
    });
    const data = await parseResponse(res);
    if (!res.ok) {
      throw new Error(data.error || "Token connection failed");
    }
    showToast(`Connected to ${tracker.toUpperCase()}${data.username ? ' as @' + data.username : ''}!`, "success");
    if (tokenInput) tokenInput.value = "";
    loadSettings();
    loadDashboardData();
  } catch (err) {
    showToast(`${tracker.toUpperCase()} connection error: ${err.message}`, "error");
  } finally {
    if (btn) {
      btn.disabled = false;
      btn.innerHTML = origHtml;
    }
  }
}

async function disconnectTracker(tracker) {
  const ok = await showConfirmModal({
    title: `Disconnect ${tracker.toUpperCase()}`,
    message: `Are you sure you want to disconnect ${tracker.toUpperCase()}?`,
    confirmText: "Disconnect",
    isDanger: true
  });
  if (!ok) return;
  try {
    await fetch("/api/v1/integrations/disconnect", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ tracker })
    });
    showToast(`Disconnected ${tracker.toUpperCase()}.`, "info");
    loadSettings();
    loadDashboardData();
  } catch (err) {
    showToast(err.message, "error");
  }
}

async function toggleDryRun(enabled) {
  try {
    const res = await fetch("/api/v1/sync/dry-run", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ enabled })
    });
    const data = await parseResponse(res);
    if (!res.ok) throw new Error(data.error || "Could not update dry-run mode");
    showToast(`Simulation (dry-run) ${enabled ? "enabled" : "disabled"}.`, "info");
  } catch (err) {
    loadSettings();
    showToast("Error updating dry-run: " + err.message, "error");
  }
}

// Security Check: fetch the current account and enforce temporary password changes.
async function checkAuthAndEnforceSecurity() {
  try {
    const res = await fetch("/api/v1/auth/me");
    if (res.status === 401 && window.location.protocol !== "file:") { window.location.href = "/login.html"; return; }
    if (res.ok) {
      const data = await res.json();
      if (data.current_user) {
        window.currentUser = data.current_user;
        let userTheme = data.theme || "";
        if (!userTheme) {
          const userKey = userPrefStorageKey("dango_theme", data.current_user);
          if (userKey) {
            try { userTheme = localStorage.getItem(userKey) || ""; } catch (e) {}
          }
        }
        applyTheme(userTheme || "dango-sakura", false, false);
        let userLang = data.language || "";
        if (!userLang) {
          const langKey = userPrefStorageKey("dango_lang", data.current_user);
          if (langKey) {
            try { userLang = localStorage.getItem(langKey) || ""; } catch (e) {}
          }
        }
        if (userLang && userLang !== currentLang) {
          setLanguage(userLang, false, false);
        } else if (!userLang && currentLang !== "en") {
          setLanguage("en", false, false);
        }
        applyRoleRestrictions(data.current_user.role);
        window.DangoMobile?.refresh();
        const profileTag = document.getElementById("topbar-profile-tag");
        if (profileTag && data.current_user.username) {
          profileTag.textContent = `@${data.current_user.username}`;
        }
        if (data.current_user.must_change_password) {
          const forceModal = document.getElementById("modal-force-change-password");
          if (forceModal) {
            forceModal.style.display = "flex";
            forceModal.classList.add("open");
          }
        }
      }
    }
  } catch (err) {
    console.error("Auth security check failed:", err);
  }
}

// Mandatory First Login Password Change Handler
async function submitForcePasswordChange(e) {
  if (e) e.preventDefault();
  const alertBox = document.getElementById("force-pwd-alert");
  const newPass = document.getElementById("force-new-pass").value;
  const confirmPass = document.getElementById("force-confirm-pass").value;
  const btn = document.getElementById("btn-force-pwd-submit");

  if (alertBox) alertBox.style.display = "none";

  if (!newPass || newPass.length < 8) {
    if (alertBox) {
      alertBox.textContent = "New password must be at least 8 characters long.";
      alertBox.style.display = "block";
    }
    return;
  }

  if (newPass !== confirmPass) {
    if (alertBox) {
      alertBox.textContent = "New password and confirmation do not match.";
      alertBox.style.display = "block";
    }
    return;
  }

  if (btn) {
    btn.disabled = true;
    btn.textContent = "Updating password...";
  }

  try {
    const res = await fetch("/api/v1/user/password", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({
        new_password: newPass
      })
    });

    const data = await parseResponse(res);
    if (!res.ok) {
      if (alertBox) {
        alertBox.textContent = data.error || "Failed to update password.";
        alertBox.style.display = "block";
      }
      return;
    }

    const modal = document.getElementById("modal-force-change-password");
    if (modal) {
      modal.style.display = "none";
      modal.classList.remove("open");
    }
    document.getElementById("force-new-pass").value = "";
    document.getElementById("force-confirm-pass").value = "";
    showToast("Password updated successfully.", "success");
    if (window.currentUser) {
      window.currentUser.must_change_password = false;
    }
    window.location.reload();
  } catch (err) {
    if (alertBox) {
      alertBox.textContent = "Error updating password: " + err.message;
      alertBox.style.display = "block";
    }
  } finally {
    if (btn) {
      btn.disabled = false;
      btn.textContent = "Save Password & Continue";
    }
  }
}

// 12. Plex Profiles & Trackers Connection Management
let cachedProfileConnections = [];

async function loadPlexProfileConnections(forceRefresh = false) {
  const tbody = document.getElementById("profiles-conn-tbody");
  if (!tbody) return;

  if (forceRefresh || !cachedProfileConnections || cachedProfileConnections.length === 0) {
    tbody.innerHTML = `<tr><td colspan="6" style="text-align: center; color: var(--text-muted); padding: 2rem;">
      <span class="spinner-sm"></span> Loading profiles…
    </td></tr>`;
  }

  try {
    const res = await fetch("/api/v1/integrations/profiles");
    if (!res.ok) {
      throw new Error(`Failed to load profiles (${res.status})`);
    }
    const profiles = await res.json();
    cachedProfileConnections = profiles || [];

    if (!Array.isArray(profiles) || profiles.length === 0) {
      tbody.innerHTML = `<tr><td colspan="6" style="text-align: center; color: var(--text-muted); padding: 2rem;">
        No Dango profiles found.
      </td></tr>`;
      return;
    }

    const myUsername = (window.currentUser && window.currentUser.username) ? window.currentUser.username : "admin";
    tbody.innerHTML = profiles.map(p => {
      const isOwner = !!p.is_owner;
      const profileName = escapeHtml(p.username || "");
      const profileTitle = escapeHtml(p.title || p.username || "");
      const isMyOwnProfile = p.id === window.currentUser?.id;

      // Plex token link status
      let plexTokenCell = "";
      if (p.has_plex_auth) {
        plexTokenCell = `
          <span class="badge badge-success" style="display: inline-flex; align-items: center; gap: 0.35rem; font-size: 0.725rem;">
            <svg viewBox="0 0 24 24" width="10" height="10" stroke="currentColor" stroke-width="2.5" fill="none"><use href="assets/icons.svg#icon-a1f4e8b7"></use></svg>
            <span>Linked</span>
          </span>`;
      } else {
        plexTokenCell = `<span class="badge" style="background: rgba(255,255,255,0.06); font-size: 0.725rem; color: var(--text-muted);">Not Linked</span>`;
      }

      // AniList status
      let anilistCell = "";
      if (p.anilist && p.anilist.connected) {
        anilistCell = `
          <div style="display: flex; align-items: center; justify-content: space-between; gap: 0.5rem;">
            <span class="badge badge-success" style="display: inline-flex; align-items: center; gap: 0.35rem;">
              <svg viewBox="0 0 24 24" width="12" height="12" stroke="currentColor" stroke-width="2.5" fill="none"><use href="assets/icons.svg#icon-a1f4e8b7"></use></svg>
              <span>@${escapeHtml(p.anilist.username || "Connected")}</span>
            </span>
            ${isMyOwnProfile || window.currentUser?.role === "admin" ? `<button type="button" class="btn btn-outline-danger btn-xs" onclick="disconnectProfileTracker('${profileName}', 'anilist')" title="Disconnect AniList for this profile">Disconnect</button>` : ""}
          </div>`;
      } else if (isMyOwnProfile) {
        anilistCell = `
          <div style="display: flex; align-items: center; justify-content: space-between; gap: 0.5rem;">
            <span class="badge" style="background: rgba(255,255,255,0.06); color: var(--text-muted);">Not Connected</span>
            <button type="button" class="btn btn-primary btn-xs" data-profile="${profileName}" data-title="${profileTitle}" onclick="openProfileConnectModal(this.dataset.profile, this.dataset.title, 'anilist')">Connect</button>
          </div>`;
      } else {
        anilistCell = `<span class="badge" style="background: rgba(255,255,255,0.06); color: var(--text-muted); font-size: 0.75rem;">Not Connected</span>`;
      }

      // MAL status
      let malCell = "";
      if (p.mal && p.mal.connected) {
        malCell = `
          <div style="display: flex; align-items: center; justify-content: space-between; gap: 0.5rem;">
            <span class="badge" style="background: rgba(46, 81, 162, 0.25); color: #7aa2f7; border: 1px solid rgba(46, 81, 162, 0.45); display: inline-flex; align-items: center; gap: 0.35rem;">
              <svg viewBox="0 0 24 24" width="12" height="12" stroke="currentColor" stroke-width="2.5" fill="none"><use href="assets/icons.svg#icon-a1f4e8b7"></use></svg>
              <span>@${escapeHtml(p.mal.username || "Connected")}</span>
            </span>
            ${isMyOwnProfile || window.currentUser?.role === "admin" ? `<button type="button" class="btn btn-outline-danger btn-xs" onclick="disconnectProfileTracker('${profileName}', 'mal')" title="Disconnect MyAnimeList for this profile">Disconnect</button>` : ""}
          </div>`;
      } else if (isMyOwnProfile) {
        malCell = `
          <div style="display: flex; align-items: center; justify-content: space-between; gap: 0.5rem;">
            <span class="badge" style="background: rgba(255,255,255,0.06); color: var(--text-muted);">Not Connected</span>
            <button type="button" class="btn btn-primary btn-xs" data-profile="${profileName}" data-title="${profileTitle}" onclick="openProfileConnectModal(this.dataset.profile, this.dataset.title, 'mal')">Connect</button>
          </div>`;
      } else {
        malCell = `<span class="badge" style="background: rgba(255,255,255,0.06); color: var(--text-muted); font-size: 0.75rem;">Not Connected</span>`;
      }

      // Custom credentials info
      const hasCustomAni = !!(p.anilist && p.anilist.client_id);
      const hasCustomMAL = !!(p.mal && p.mal.client_id);
      let credsBadge = `<span style="font-size: 0.75rem; color: var(--text-muted);">Server Default</span>`;
      if (hasCustomAni || hasCustomMAL) {
        const customItems = [];
        if (hasCustomAni) customItems.push("AniList");
        if (hasCustomMAL) customItems.push("MAL");
        credsBadge = `<span class="badge" style="background: rgba(255, 170, 0, 0.15); color: #ffb86c; font-size: 0.7rem;">Custom (${customItems.join(", ")})</span>`;
      }

      return `
        <tr>
          <td>
            <div style="display: flex; flex-direction: column;">
              <span style="font-weight: 600; color: #fff; font-size: 0.9rem;">${profileTitle}</span>
              ${profileTitle !== profileName ? `<span style="font-size: 0.75rem; color: var(--text-muted); font-family: var(--font-mono);">@${profileName}</span>` : ""}
            </div>
          </td>
          <td>
            ${isOwner ? '<span class="badge badge-primary" style="font-size: 0.7rem;">Admin / Owner</span>' : '<span class="badge" style="background: rgba(255,255,255,0.06); font-size: 0.7rem; color: var(--text-secondary);">Managed Profile</span>'}
          </td>
          <td>${plexTokenCell}</td>
          <td style="min-width: 220px;">${anilistCell}</td>
          <td style="min-width: 220px;">${malCell}</td>
          <td style="text-align: right;">${credsBadge}</td>
        </tr>
      `;
    }).join("");
  } catch (err) {
    console.error("Error loading profile connections:", err);
    tbody.innerHTML = `<tr><td colspan="6" style="text-align: center; color: #f7768e; padding: 2rem;">
      Error loading profiles: ${escapeHtml(err.message)}
    </td></tr>`;
  }
}

async function startDirectProfileOAuth(profile, tracker) {
  if (window.profileOAuthMode === "isolated") {
    openProfileConnectModal(profile, profile, tracker);
    return;
  }
  try {
    showToast(`Opening ${tracker.toUpperCase()} authorization popup for @${profile}...`, "info");
    const redirectURI = getOAuthRedirectURI(tracker);
    if (tracker.toLowerCase() === "trakt" && !requireTraktHTTPSRedirect(redirectURI)) return;
    const res = await fetch("/api/v1/integrations/oauth-url", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ tracker: tracker.toLowerCase(), profile: profile, redirect_uri: redirectURI })
    });
    const data = await parseResponse(res);
    if (!res.ok) {
      throw new Error(data.error || "Failed to generate authorization URL");
    }

    currentOAuthStates[tracker + ":" + profile] = data.state;
    currentOAuthStates[tracker] = data.state;
    rememberOAuthRedirect(data.state, redirectURI);
    if (data.code_verifier) activeOAuthVerifiers.set(data.state, data.code_verifier);

    // Open popup
    const width = 600, height = 720;
    const left = window.screenLeft + (window.outerWidth - width) / 2;
    const top = window.screenTop + (window.outerHeight - height) / 2;
    const popup = window.open(data.auth_url, `${tracker}_oauth_${profile}`, `width=${width},height=${height},left=${left},top=${top},status=yes,scrollbars=yes`);
    if (popup) oauthPopupWindows.set(data.state, popup);
  } catch (err) {
    showToast(`OAuth error: ${err.message}`, "error");
  }
}

function openProfileConnectModal(profile, title, tracker) {
  const modal = document.getElementById("modal-profile-connect-tracker");
  if (!modal) return;

  const targetInput = document.getElementById("profile-connect-target");
  const trackerInput = document.getElementById("profile-connect-tracker");
  const modalTitle = document.getElementById("profile-connect-modal-title");
  const badge = document.getElementById("profile-connect-target-badge");
  const redirInput = document.getElementById("profile-connect-redirect-url");
  const cidInput = document.getElementById("profile-connect-client-id");
  const csecInput = document.getElementById("profile-connect-client-secret");
  const credsGroup = document.getElementById("profile-connect-creds-group");
  const redirGroup = document.getElementById("profile-connect-redirect-group");
  const tokenInput = document.getElementById("profile-connect-direct-token-input");

  if (targetInput) targetInput.value = profile;
  if (trackerInput) trackerInput.value = tracker;
  if (tokenInput) tokenInput.value = "";
  if (badge) badge.textContent = `${title || profile} (@${profile})`;
  if (modalTitle) modalTitle.textContent = `Connect ${tracker.toUpperCase()} for ${title || profile}`;

  if (credsGroup) credsGroup.style.display = (window.profileOAuthMode === "isolated") ? "block" : "none";
  if (redirGroup) redirGroup.style.display = (window.profileOAuthMode === "isolated") ? "block" : "none";

  const appRedirectURL = getOAuthRedirectURI(tracker);
  if (redirInput) redirInput.value = appRedirectURL;

  // Pre-fill existing custom credentials if known
  if (cidInput) cidInput.value = "";
  if (csecInput) csecInput.value = "";
  if (cachedProfileConnections) {
    const prof = cachedProfileConnections.find(p => p.username === profile);
    if (prof && prof[tracker] && prof[tracker].client_id) {
      if (cidInput) cidInput.value = prof[tracker].client_id;
    }
  }

  modal.style.display = "flex";
  modal.classList.add("open");
}

function closeProfileConnectModal() {
  const modal = document.getElementById("modal-profile-connect-tracker");
  if (modal) {
    modal.style.display = "none";
    modal.classList.remove("open");
  }
}

async function submitProfileDirectToken() {
  const targetInput = document.getElementById("profile-connect-target");
  const trackerInput = document.getElementById("profile-connect-tracker");
  const tokenInput = document.getElementById("profile-connect-direct-token-input");
  const btn = document.getElementById("btn-profile-direct-token-submit");
  const profile = (targetInput?.value || "").trim();
  const tracker = (trackerInput?.value || "").trim().toLowerCase();
  const token = (tokenInput?.value || "").trim();
  const clientID = (document.getElementById("profile-connect-client-id")?.value || "").trim();
  const clientSecret = (document.getElementById("profile-connect-client-secret")?.value || "").trim();

  if (!token) {
    showToast("Please enter your Personal Access Token first.", "warning");
    return;
  }

  const origHtml = btn ? btn.innerHTML : "";
  if (btn) {
    btn.disabled = true;
    btn.innerHTML = `<span class="spinner-sm"></span> <span>Saving token...</span>`;
  }

  try {
    const body = { tracker, token, client_id: clientID, client_secret: clientSecret };
    if (profile) body.profile = profile;
    const res = await fetch("/api/v1/integrations/oauth-direct-token", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(body)
    });
    const data = await parseResponse(res);
    if (!res.ok) {
      throw new Error(data.error || "Failed to save personal token");
    }

    showToast(`Connected ${tracker.toUpperCase()}${data.username ? ` as @${data.username}` : ""}!`, "success");
    closeProfileConnectModal();
    loadPlexProfileConnections(true);
    loadSettings();
    loadDashboardData();
  } catch (err) {
    showToast("Error saving token: " + err.message, "error");
  } finally {
    if (btn) {
      btn.disabled = false;
      btn.innerHTML = origHtml;
    }
  }
}

function copyProfileRedirectURL(btn) {
  const input = document.getElementById("profile-connect-redirect-url");
  if (!input || !input.value) return;
  copyToClipboard(input.value, btn).then(
    () => showToast("Callback URL copied to clipboard", "info"),
    () => showToast("Failed to copy URL. Please select and copy it manually.", "error")
  );
}

async function startProfileOAuthFlow() {
  const targetProfile = (document.getElementById("profile-connect-target")?.value || "").trim();
  const tracker = (document.getElementById("profile-connect-tracker")?.value || "").trim().toLowerCase();
  const clientID = (document.getElementById("profile-connect-client-id")?.value || "").trim();
  const clientSecret = (document.getElementById("profile-connect-client-secret")?.value || "").trim();
  const btn = document.getElementById("btn-profile-oauth-submit");

  if (!targetProfile || !tracker) {
    showToast("Missing target profile or tracker", "error");
    return;
  }

  const origHtml = btn ? btn.innerHTML : "";
  if (btn) {
    btn.disabled = true;
    btn.innerHTML = `<span class="spinner-sm"></span> <span>Opening authorization...</span>`;
  }

  try {
    const redirectURI = getOAuthRedirectURI(tracker);
    if (tracker.toLowerCase() === "trakt" && !requireTraktHTTPSRedirect(redirectURI)) return;
    const payload = {
      tracker: tracker,
      profile: targetProfile,
      redirect_uri: redirectURI
    };
    if (clientID) {
      payload.client_id = clientID;
      if (clientSecret) payload.client_secret = clientSecret;
    }

    const res = await fetch("/api/v1/integrations/oauth-url", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(payload)
    });
    const data = await parseResponse(res);
    if (!res.ok) {
      throw new Error(data.error || "Failed to generate authorization URL");
    }

    currentOAuthStates[tracker + ":" + targetProfile] = data.state;
    currentOAuthStates[tracker] = data.state;
    rememberOAuthRedirect(data.state, redirectURI);
    if (data.code_verifier) activeOAuthVerifiers.set(data.state, data.code_verifier);
    if (clientID) activeOAuthCredentials.set(data.state, { clientID, clientSecret });

    // Open popup
    const width = 600, height = 720;
    const left = window.screenLeft + (window.outerWidth - width) / 2;
    const top = window.screenTop + (window.outerHeight - height) / 2;
    const popup = window.open(data.auth_url, `${tracker}_oauth_${targetProfile}`, `width=${width},height=${height},left=${left},top=${top},status=yes,scrollbars=yes`);
    if (popup) oauthPopupWindows.set(data.state, popup);

    closeProfileConnectModal();
    showToast(`Authorize dango in the ${tracker.toUpperCase()} popup window for @${targetProfile}.`, "info");
  } catch (err) {
    showToast(`OAuth initialization error: ${err.message}`, "error");
  } finally {
    if (btn) {
      btn.disabled = false;
      btn.innerHTML = origHtml;
    }
  }
}

async function disconnectProfileTracker(profile, tracker) {
  const ok = await showConfirmModal({
    title: `Disconnect ${tracker.toUpperCase()}`,
    message: `Are you sure you want to disconnect ${tracker.toUpperCase()} for profile @${profile}?`,
    confirmText: "Disconnect",
    isDanger: true
  });
  if (!ok) return;
  try {
    const res = await fetch("/api/v1/integrations/disconnect", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ tracker, profile })
    });
    const data = await parseResponse(res);
    if (!res.ok) {
      throw new Error(data.error || "Failed to disconnect");
    }
    showToast(`Disconnected ${tracker.toUpperCase()} for @${profile}.`, "info");
    loadPlexProfileConnections(true);
    loadSettings();
    loadDashboardData();
  } catch (err) {
    showToast("Error disconnecting tracker: " + err.message, "error");
  }
}

/* =========================================================================
   MEDIA LIBRARIES MODULE (ANIME / SHOWS / READING)
   ========================================================================= */

window.currentLibraryType = "anime";

// Shared, dependency-free translation loader for the dashboard and auth pages.
// Catalogs are plain JSON so contributors can translate without editing code.
(function (global) {
  "use strict";
  const baseLanguage = "en";
  const catalogs = new Map();
  const pending = new Map();
  let manifest = [];
  let language = baseLanguage;
  let selection = 0;
  const script = typeof document !== "undefined" ? document.currentScript : null;
  const catalogRoot = script?.src ? new URL("locales/", script.src).href : "/locales/";

  function savedLanguage() {
    try { return global.localStorage?.getItem("dango_lang") || baseLanguage; }
    catch { return baseLanguage; }
  }

  function chooseLanguage(requested) {
    const normalized = String(requested || "").toLowerCase();
    const exact = manifest.find(item => item.code.toLowerCase() === normalized);
    if (exact) return exact.code;
    const parent = manifest.find(item => item.code.toLowerCase() === normalized.split("-")[0]);
    return parent?.code || baseLanguage;
  }

  async function readJSON(file) {
    const response = await global.fetch(catalogRoot + file, { credentials: "same-origin" });
    if (!response.ok) throw new Error("Could not load translation catalog: " + file);
    return response.json();
  }

  async function loadCatalog(code) {
    if (catalogs.has(code)) return catalogs.get(code);
    if (pending.has(code)) return pending.get(code);
    const task = (async () => {
      const catalog = await readJSON(code + ".json");
      if (!catalog || Array.isArray(catalog) || typeof catalog !== "object" || Object.values(catalog).some(value => typeof value !== "string")) {
        throw new Error("Translation catalogs must contain string values: " + code);
      }
      catalogs.set(code, catalog);
      return catalog;
    })();
    pending.set(code, task);
    try { return await task; }
    finally { pending.delete(code); }
  }

  function translate(key, fallback = "", params = {}) {
    const selected = catalogs.get(language);
    const english = catalogs.get(baseLanguage);
    const localText = selected && Object.prototype.hasOwnProperty.call(selected, key) ? selected[key] : "";
    const baseText = english && Object.prototype.hasOwnProperty.call(english, key) ? english[key] : "";
    const message = localText || baseText || fallback || key;
    return String(message).replace(/\{([A-Za-z][\w]*)\}/g, (placeholder, name) =>
      Object.prototype.hasOwnProperty.call(params, name) ? String(params[name]) : placeholder);
  }

  function apply(root = global.document) {
    if (!root?.querySelectorAll) return;
    root.querySelectorAll("[data-i18n]").forEach(element => {
      const key = element.getAttribute("data-i18n");
      element.textContent = translate(key, element.textContent);
    });
    for (const attribute of ["placeholder", "title", "aria-label"]) {
      root.querySelectorAll("[data-i18n-" + attribute + "]").forEach(element => {
        const key = element.getAttribute("data-i18n-" + attribute);
        element.setAttribute(attribute, translate(key, element.getAttribute(attribute) || ""));
      });
    }
    if (root.documentElement) root.documentElement.lang = language;
    root.querySelectorAll("[data-language-select]").forEach(select => {
      if (!select.dataset.languagesReady) {
        select.replaceChildren(...manifest.map(locale => {
          const option = root.createElement("option");
          option.value = locale.code;
          option.textContent = locale.name;
          return option;
        }));
        select.dataset.languagesReady = "true";
        select.addEventListener("change", () => {
          if (typeof global.setLanguage === "function") global.setLanguage(select.value, true);
          else setLanguage(select.value).catch(reportError);
        });
      }
      select.value = language;
    });
  }

  function reportError(error) {
    global.console?.warn("Dango translations:", error);
  }

  async function setLanguage(requested) {
    const request = ++selection;
    let next = chooseLanguage(requested);
    await loadCatalog(baseLanguage);
    if (next !== baseLanguage) {
      try { await loadCatalog(next); }
      catch (error) { reportError(error); next = baseLanguage; }
    }
    // A slower earlier request must not undo a newer language selection.
    if (request !== selection) return language;
    language = next;
    try { global.localStorage?.setItem("dango_lang", next); } catch {}
    apply();
    return language;
  }

  async function init(requested = savedLanguage()) {
    if (!manifest.length) {
      const values = await readJSON("manifest.json");
      if (!Array.isArray(values) || !values.some(item => item.code === baseLanguage) || values.some(item =>
        !item || !/^[a-z]{2,3}(?:-[A-Za-z0-9]{2,8})*$/.test(item.code) || typeof item.name !== "string")) {
        throw new Error("Invalid translation language manifest");
      }
      manifest = values;
    }
    return setLanguage(requested);
  }

  global.DangoI18n = Object.freeze({ init, setLanguage, t: translate, apply,
    get language() { return language; },
    get languages() { return manifest.map(item => ({ ...item })); }
  });
})(typeof window !== "undefined" ? window : globalThis);

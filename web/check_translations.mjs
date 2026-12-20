// Validate catalogs with: node web/check_translations.mjs
// A partial new locale may use --allow-missing while its English fallback is reviewed.
import { readFile } from 'node:fs/promises';
import { fileURLToPath } from 'node:url';
import path from 'node:path';

export const placeholders = text => [...new Set(String(text).match(/\{[A-Za-z][\w]*\}/g) || [])].sort();

export function validateCatalogs(manifest, catalogs, { allowMissing = false } = {}) {
  const errors = [];
  const warnings = [];
  if (!Array.isArray(manifest) || !manifest.some(item => item?.code === 'en')) return { errors: ['The manifest must include English (en).'], warnings };
  const codes = new Set();
  const english = catalogs.en;
  if (!english || typeof english !== 'object' || Array.isArray(english)) return { errors: ['English must be a JSON object.'], warnings };
  for (const [key, value] of Object.entries(english)) {
    if (!/^[a-z][a-z0-9_]*$/.test(key) || typeof value !== 'string' || !value.trim()) errors.push(`en: invalid key or empty message ${key}`);
  }
  for (const locale of manifest) {
    if (!locale || !/^[a-z]{2,3}(?:-[A-Za-z0-9]{2,8})*$/.test(locale.code) || typeof locale.name !== 'string' || !locale.name.trim() || codes.has(locale.code)) {
      errors.push('Each language must have a unique valid code and native name.');
      continue;
    }
    codes.add(locale.code);
    const catalog = catalogs[locale.code];
    if (!catalog || Array.isArray(catalog) || typeof catalog !== 'object') {
      errors.push(`${locale.code}: catalog must be a JSON object`);
      continue;
    }
    for (const [key, value] of Object.entries(catalog)) {
      if (!Object.hasOwn(english, key)) errors.push(`${locale.code}: unknown key ${key}`);
      else if (typeof value !== 'string' || !value.trim()) errors.push(`${locale.code}: empty or non-string message ${key}`);
      else if (JSON.stringify(placeholders(value)) !== JSON.stringify(placeholders(english[key]))) errors.push(`${locale.code}: placeholders do not match English for ${key}`);
    }
    const missing = Object.keys(english).filter(key => !Object.hasOwn(catalog, key));
    if (missing.length) (allowMissing ? warnings : errors).push(`${locale.code}: ${missing.length} missing keys: ${missing.join(', ')}`);
  }
  return { errors, warnings };
}

export async function checkTranslations({ allowMissing = false } = {}) {
  const root = new URL('./', import.meta.url);
  const manifest = JSON.parse(await readFile(new URL('locales/manifest.json', root), 'utf8'));
  const catalogs = {};
  for (const locale of manifest) {
    if (!/^[a-z]{2,3}(?:-[A-Za-z0-9]{2,8})*$/.test(locale.code)) throw new Error('Invalid locale path in manifest');
    catalogs[locale.code] = JSON.parse(await readFile(new URL(`locales/${locale.code}.json`, root), 'utf8'));
  }
  const result = validateCatalogs(manifest, catalogs, { allowMissing });
  for (const name of ['index.html', 'login.html', 'setup.html', 'app.js']) {
    const source = await readFile(new URL(name, root), 'utf8');
    const keys = [...source.matchAll(/data-i18n(?:-placeholder|-title|-aria-label)?=["']([a-z][a-z0-9_]*)["']|\bt\(\s*["']([a-z][a-z0-9_]*)["']\s*[,)]/g)].map(match => match[1] || match[2]);
    for (const key of new Set(keys)) if (!Object.hasOwn(catalogs.en, key)) result.errors.push(`${name}: unknown English key ${key}`);
  }
  return { ...result, languages: manifest.length, messages: Object.keys(catalogs.en).length };
}

if (process.argv[1] && path.resolve(process.argv[1]) === fileURLToPath(import.meta.url)) {
  try {
    const result = await checkTranslations({ allowMissing: process.argv.includes('--allow-missing') });
    for (const warning of result.warnings) console.warn(warning);
    for (const error of result.errors) console.error(error);
    if (result.errors.length) process.exitCode = 1;
    else console.log(`Translations: ${result.languages} languages, ${result.messages} base messages; keys and placeholders valid`);
  } catch (error) { console.error(error.message); process.exitCode = 1; }
}

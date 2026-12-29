import { readFile } from 'node:fs/promises';
import fs from 'node:fs';

export const APP_SOURCE_FILES = [
  'js/core.js',
  'js/timeline.js',
  'js/review_dlq.js',
  'js/overrides.js',
  'js/logs_settings.js',
  'js/routing.js',
  'js/connections.js',
  'js/trackers_profiles.js',
  'app.js',
];

export async function loadAppSource(folder = 'web') {
  if (folder !== 'web') {
    return readFile(new URL(`../${folder}/app.js`, import.meta.url), 'utf8');
  }
  const parts = await Promise.all(
    APP_SOURCE_FILES.map(file => readFile(new URL(`./${file}`, import.meta.url), 'utf8')),
  );
  return parts.join('');
}

export function loadAppSourceSync(folder = 'web') {
  if (folder !== 'web') {
    return fs.readFileSync(new URL(`../${folder}/app.js`, import.meta.url), 'utf8');
  }
  return APP_SOURCE_FILES.map(file =>
    fs.readFileSync(new URL(`./${file}`, import.meta.url), 'utf8'),
  ).join('');
}

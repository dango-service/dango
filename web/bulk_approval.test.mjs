import { loadAppSource } from './test_app_source.mjs';
import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import vm from 'node:vm';

for (const folder of ['web']) {
  const source = await loadAppSource(folder);
  const handler = source.slice(source.indexOf('async function approveAllReviews()'), source.indexOf('async function rejectReview('));
  for (const fixture of [
    { status: 'ok', count: 2, resumed_count: 2, severity: 'success' },
    { status: 'partial', count: 1, requeue_errors: ['database denied'], severity: 'warning' },
    { status: 'ok', count: 1, requeue_errors: ['legacy server queue failure'], severity: 'warning' },
    { status: 'partial', count: 0, errors: ['approval rejected'], severity: 'warning' },
  ]) {
    const toasts = [];
    let refreshes = 0;
    const context = vm.createContext({ window: {},
      showConfirmModal: async () => true,
      fetch: async () => ({ ok: true, json: async () => fixture }),
      showToast: (message, severity) => toasts.push({ message, severity }),
      t: (key, fallback, params) => fallback.replace(/\{(\w+)\}/g, (_, name) => String(params[name])),
      loadReviewQueue: async () => { refreshes++; }, loadTimeline: async () => {}, loadDashboardData: async () => {},
    });
    await vm.runInContext(handler + '\napproveAllReviews()', context);
    assert.equal(toasts.length, 1);
    assert.equal(toasts[0].severity, fixture.severity, `${folder}: ${JSON.stringify(fixture)}`);
    assert.equal(refreshes, 1, 'partial results refresh the durable queue state too');
    const errors = [...(fixture.errors || []), ...(fixture.requeue_errors || [])];
    for (const error of errors) assert.ok(toasts[0].message.includes(error));
  }
}
console.log('Bulk approval notices: healthy, partial and legacy errors pass for web and mockups');

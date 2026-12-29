// Run with: node web/playback_timeline.test.mjs
import { loadAppSource } from './test_app_source.mjs';
import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import vm from 'node:vm';

const source = await loadAppSource('web');
const helpers = source.slice(source.indexOf('function isReadingEvent('), source.indexOf('function getTrackerURL('));
const timeline = source.slice(source.indexOf('async function loadTimeline('), source.indexOf('async function loadOlderTimeline('));
const catalogs = Object.fromEntries(await Promise.all(['en', 'es', 'ca'].map(async language => [language, JSON.parse(await readFile(new URL(`./locales/${language}.json`, import.meta.url), 'utf8'))])));
const translate = catalog => (key, fallback = '', params = {}) => (catalog[key] ?? fallback ?? key).replace(/\{(\w+)\}/g, (match, name) => params[name] ?? match);
const english = vm.createContext({ t: translate(catalogs.en), cachedEvents: [] });
vm.runInContext(helpers, english);
const changes = event => JSON.parse(JSON.stringify(english.buildScrobbleDiffs(event, true)));

assert.deepEqual(changes({ media_type: 'manga', sync_before: { exists: true, progress: 1, score: 6, private: false, repeats: 1 }, sync_after: { exists: true, progress: 2, score: 8, private: true, repeats: 2 } }), [
  { prop: 'chapter', oldVal: '1', newVal: '2' },
  { prop: 'repeats', oldVal: '1', newVal: '2' },
  { prop: 'rating', oldVal: '6', newVal: '8' },
  { prop: 'private', oldVal: 'false', newVal: 'true' },
], 'the timeline must show every recorded changed field');

assert.deepEqual(changes({
  media_type: 'manga',
  undo_before: { exists: true, progress: 203 },
  sync_after: { exists: true, progress: 204, volumes: 23 },
}), [
  { prop: 'chapter', oldVal: '203', newVal: '204' },
  { prop: 'volume', oldVal: '0', newVal: '23' },
], 'the first recorded volume must be visible when the previous zero was omitted');

assert.deepEqual(changes({ media_type: 'anime', undo_before: { exists: false, progress: 0, started_at: null },
  sync_after: { exists: true, status: 'CURRENT', progress: 1, started_at: '2026-11-19' } }), [
  { prop: 'status', oldVal: 'Not on list', newVal: 'Watching' },
  { prop: 'episode', oldVal: '0', newVal: '1' },
  { prop: 'started_at', oldVal: 'null', newVal: '2026-11-19' },
], 'a first viewing must show the newly recorded start date');

assert.deepEqual(changes({ media_type: 'anime', undo_before: { status: 'COMPLETED', progress: 12, started_at: '2025-01-01', finished_at: '2025-01-12' },
  sync_after: { status: 'COMPLETED', progress: 12, started_at: '2026-11-01', finished_at: '2026-11-19' } }), [
  { prop: 'started_at', oldVal: '2025-01-01', newVal: '2026-11-01' },
  { prop: 'finished_at', oldVal: '2025-01-12', newVal: '2026-11-19' },
], 'replaced dates must show their actual previous values');

assert.deepEqual(changes({ media_type: 'anime', undo_before: { status: 'COMPLETED', progress: 12, started_at: '2025-01-01', finished_at: '2025-01-12', repeats: 2, rewatching: false },
  sync_after: { status: 'REPEATING', progress: 1, started_at: '2026-11-01', finished_at: null, repeats: 2, rewatching: true } }), [
  { prop: 'status', oldVal: 'Completed', newVal: 'Repeating' },
  { prop: 'episode', oldVal: '12', newVal: '1' },
  { prop: 'started_at', oldVal: '2025-01-01', newVal: '2026-11-01' },
  { prop: 'finished_at', oldVal: '2025-01-12', newVal: 'null' },
  { prop: 'rewatching', oldVal: 'false', newVal: 'true' },
], 'starting a rewatch clears the finish date without increasing the completed-repeat count');

const finish = {
  id: 'finish-anilist', tracker: 'anilist', media_type: 'anime', target_media_id: 'anilist:200',
  series_title: 'Rewatch anime', season: 1, episode: 12, status: 'completed', username: 'viewer', created_at: '2026-11-19T10:00:00Z',
  undo_before: { exists: true, status: 'REPEATING', progress: 11, started_at: '2026-11-01', finished_at: null, repeats: 2, rewatching: true },
  sync_after: { exists: true, status: 'COMPLETED', progress: 12, started_at: '2026-11-01', finished_at: '2026-11-19', repeats: 3, rewatching: false },
};
assert.deepEqual(changes(finish), [
  { prop: 'status', oldVal: 'Repeating', newVal: 'Completed' },
  { prop: 'episode', oldVal: '11', newVal: '12' },
  { prop: 'finished_at', oldVal: 'null', newVal: '2026-11-19' },
  { prop: 'repeats', oldVal: '2', newVal: '3' },
  { prop: 'rewatching', oldVal: 'true', newVal: 'false' },
], 'finishing a rewatch must show its status, date and completed-repeat counter');

assert.deepEqual(changes({ media_type: 'anime', undo_before: { status: 'CURRENT', progress: 0, started_at: null },
  sync_before: { status: 'CURRENT', progress: 1, started_at: '2026-10-01' },
  sync_after: { status: 'CURRENT', progress: 1, started_at: '2026-11-19' } }), [
  { prop: 'started_at', oldVal: '2026-10-01', newVal: '2026-11-19' },
], 'the actual sync baseline takes precedence over the older Undo snapshot');

assert.deepEqual(changes({ media_type: 'anime', sync_before: { exists: false }, sync_after: { exists: true, score: 0 } }), [],
  'creating an unrated entry must not show a rating change');

async function render(events, grouped, catalog, filter = 'all') {
  const cards = [];
  const sandbox = vm.createContext({
    document: {
      getElementById: id => id === 'timeline-stream' ? { replaceChildren: fragment => cards.push(...fragment.children) } : null,
      createElement: () => ({ innerHTML: '' }),
      createDocumentFragment: () => ({ children: [], appendChild(card) { this.children.push(card); } }),
    },
    window: { currentUser: { username: 'viewer' } }, cachedEvents: events,
    groupTimelineMultiTrackers: grouped, currentTimelineFilter: filter, timelineHasMore: false,
    getTrackerURL: () => 'https://example.com', escapeHtml: value => String(value ?? ''), formatAge: () => 'now', t: translate(catalog),
    Icons: { anilist: '', mal: '', simkl: '', check: '', clock: '', cross: '', trash: '', plex: '' },
  });
  await vm.runInContext(helpers + timeline + '\nloadTimeline(true)', sandbox);
  return cards;
}

const filterEvents = [
  { ...finish, id: 'filter-synced', series_title: 'Successful entry' },
  { ...finish, id: 'filter-failed', series_title: 'Failed entry', status: 'dead' },
  { ...finish, id: 'filter-review', series_title: 'Review entry', status: 'review' },
  ...['pending', 'superseded', 'deleted', 'undone', 'simulated'].map(status => ({ ...finish, id: `filter-${status}`, series_title: `${status} entry`, status })),
];
for (const grouped of [false, true]) {
  for (const [filter, expected] of [['all', 8], ['synced', 1], ['failed', 1], ['review', 1], ['others', 5]]) {
    const cards = await render(filterEvents, grouped, catalogs.en, filter);
    assert.equal(cards.length, expected, `${filter} must show only its own outcomes when grouped=${grouped}`);
  }
}

function rows(card) {
  return [...card.innerHTML.matchAll(/<div class="diff-row">([\s\S]*?)<\/div>/g)].map(([, row]) => {
    const value = field => row.match(new RegExp(`<span class="diff-${field}">([\\s\\S]*?)<\\/span>`))?.[1];
    return { prop: value('prop')?.replace(/:$/, ''), oldVal: value('old'), newVal: value('new') };
  });
}

const groupedEvents = [
  { ...finish, undo_before: { ...finish.undo_before, started_at: null }, sync_after: { ...finish.sync_after, started_at: '2026-11-01' } },
  { ...finish, id: 'finish-mal', tracker: 'myanimelist', target_media_id: 'mal:300',
    undo_before: { ...finish.undo_before, status: 'watching', started_at: '2025-01-01', finished_at: '2025-01-12' },
    sync_after: { ...finish.sync_after, status: 'completed' } },
];
const sharedDates = [
  { ...finish, id: 'one', tracker: 'anilist', sync_before: { exists: false }, sync_after: { exists: true, started_at: '2026-12-06' } },
  { ...finish, id: 'two', tracker: 'myanimelist', sync_before: { exists: false }, sync_after: { exists: true, started_at: '2026-12-06' } },
  { ...finish, id: 'three', tracker: 'simkl', sync_before: { exists: false }, sync_after: { exists: true, score: 0 } },
];
const sharedCards = await render(sharedDates, true, catalogs.en);
assert.equal(sharedCards.length, 1);
assert.deepEqual(rows(sharedCards[0]), [{ prop: `${catalogs.en.diff_started_at} (ANILIST, MYANIMELIST)`, oldVal: 'null', newVal: '2026-12-06' }],
  'identical dates must merge for the trackers that reported them without inventing a Simkl rating change');

const videoOccurrence = { ...finish, series_title: 'Distinct playback', episode: 1, season: 1, rating_group: 'api-video-v1:occ:first' };
const occurrenceCards = await render([
  videoOccurrence,
  { ...videoOccurrence, id: 'other-tracker', tracker: 'myanimelist' },
  { ...videoOccurrence, id: 'trakt-tracker', tracker: 'trakt', video_format: 'series' },
  { ...videoOccurrence, id: 'second-play', rating_group: 'api-video-v1:occ:second' },
], true, catalogs.en);
assert.equal(occurrenceCards.length, 2, 'distinct plays of the same episode stay separate while all trackers (including Trakt with inferred video_format) group');
for (const [language, catalog] of Object.entries(catalogs)) {
  for (const field of ['started_at', 'finished_at', 'repeats', 'rewatching']) assert.ok(catalog[`diff_${field}`], `${language} must translate ${field}`);
  for (const events of [groupedEvents, [...groupedEvents].reverse()]) {
    const cards = await render(events, true, catalog);
    assert.equal(cards.length, 1, 'tracker results of the same completion should form one card');
    const actual = rows(cards[0]);
    const row = prop => actual.find(value => value.prop === catalog[`diff_${prop}`]);
    assert.deepEqual(actual.find(value => value.prop === `${catalog.diff_started_at} (ANILIST)`), { prop: `${catalog.diff_started_at} (ANILIST)`, oldVal: 'null', newVal: '2026-11-01' }, 'each tracker must retain its own previous start date');
    assert.deepEqual(actual.find(value => value.prop === `${catalog.diff_started_at} (MYANIMELIST)`), { prop: `${catalog.diff_started_at} (MYANIMELIST)`, oldVal: '2025-01-01', newVal: '2026-11-01' });
    assert.deepEqual(actual.find(value => value.prop === `${catalog.diff_finished_at} (ANILIST)`), { prop: `${catalog.diff_finished_at} (ANILIST)`, oldVal: 'null', newVal: '2026-11-19' });
    assert.deepEqual(actual.find(value => value.prop === `${catalog.diff_finished_at} (MYANIMELIST)`), { prop: `${catalog.diff_finished_at} (MYANIMELIST)`, oldVal: '2025-01-12', newVal: '2026-11-19' });
    assert.deepEqual(row('repeats'), { prop: catalog.diff_repeats, oldVal: '2', newVal: '3' });
    assert.deepEqual(row('rewatching'), { prop: catalog.diff_rewatching, oldVal: 'true', newVal: 'false' });
    assert.deepEqual(actual.find(value => value.prop === `${catalog.diff_status} (ANILIST)`), { prop: `${catalog.diff_status} (ANILIST)`, oldVal: catalog.diff_repeating, newVal: catalog.status_completed });
    assert.deepEqual(actual.find(value => value.prop === `${catalog.diff_status} (MYANIMELIST)`), { prop: `${catalog.diff_status} (MYANIMELIST)`, oldVal: catalog.diff_watching, newVal: catalog.status_completed });
    assert.ok(cards[0].innerHTML.includes(`<span class="timeline-tag">${catalog.status_completed}</span>`), 'the card must say Completed when the series was completed');
  }
  const individual = await render([finish], false, catalog);
  assert.equal(individual.length, 1);
  assert.ok(individual[0].innerHTML.includes(`<span class="timeline-tag">${catalog.status_completed}</span>`), 'the individual completion must have a Completed badge too');
  assert.deepEqual(rows(individual[0]).find(row => row.prop === catalog.diff_finished_at), { prop: catalog.diff_finished_at, oldVal: 'null', newVal: '2026-11-19' });
}
console.log('Playback timeline: new and replaced dates, rewatch cycle, grouped known baselines, Completed badges and three languages passed');

const blocked={id:'blocked-reading',tracker:'myanimelist',media_type:'novel',target_media_id:'mal:162032',series_title:'Lord of the Mysteries',username:'reader',episode:170,status:'superseded',last_error:'MAL has progress=366 volumes=3 status="completed"; received chapter=170',created_at:'2026-12-03T10:00:00Z',sync_before:{exists:true,status:'completed',progress:366,volumes:3},sync_after:{exists:true,status:'completed',progress:366,volumes:3}};
const needsReview={...blocked,id:'anilist-review',tracker:'anilist',target_media_id:'unmapped',status:'review',last_error:'AniList has no novel entry',sync_before:undefined,sync_after:undefined};
for(const [language,catalog] of Object.entries(catalogs)){
  for(const grouped of [false,true]){
    const cards=await render([blocked,needsReview],grouped,catalog);
    assert.ok(cards.some(card=>card.innerHTML.includes(catalog.timeline_not_applied)&&card.innerHTML.includes('366')&&card.innerHTML.includes('170')),`${language}: a blocked MAL event must explain itself even alongside an AniList review`);
    assert.ok(cards.some(card=>card.innerHTML.includes(catalog.status_rereading)),`${language}: the explanation must show how to start a reread`);
    assert.ok(!cards.some(card=>card.innerHTML.includes('class="diff-new">170')), 'an unapplied chapter must not be presented as a completed change');
  }
}

const reading = {
  ...blocked, status: 'completed', last_error: '', reading_work_key: 'edition-one', reading_epoch: 'initial',
  sync_before: { exists: true, status: 'reading', progress: 169 },
  sync_after: { exists: true, status: 'reading', progress: 170 },
};
const review = { ...needsReview, reading_work_key: reading.reading_work_key, reading_epoch: 'initial' };
for (const catalog of Object.values(catalogs)) {
  const mixed = await render([reading, review], true, catalog);
  assert.equal(mixed.length, 2);
  assert.ok(mixed.some(card => card.innerHTML.includes(catalog.status_synced)) && mixed.some(card => card.innerHTML.includes(catalog.outcome_review)),
    'successful and review outcomes must remain separate cards');
  const skipped = { ...reading, id: 'excluded', tracker: 'anilist', status: 'superseded', last_error: 'Excluded by privacy policy' };
  const separated = await render([reading, skipped], true, catalog);
  assert.equal(separated.length, 2, 'successful and superseded outcomes must not be grouped');
  assert.ok(separated.some(card => card.innerHTML.includes(catalog.status_synced)));
  assert.ok(separated.some(card => card.innerHTML.includes(catalog.timeline_superseded)));
  const same = await render([reading, { ...reading, id: 'other-tracker', tracker: 'anilist' }], true, catalog);
  assert.equal(same.length, 1, 'matching successful tracker events should remain grouped');
  const nextChapter = await render([reading, { ...reading, id: 'next-chapter', episode: 171 }], true, catalog);
  assert.equal(nextChapter.length, 2, 'different chapters must remain separate');
  for (const grouped of [true, false]) {
    const [card] = await render([{ ...reading, status: 'superseded', sync_result: 'already_current' }], grouped, catalog);
    assert.ok(card.innerHTML.includes(catalog.timeline_already_current));
    assert.ok(card.innerHTML.includes(catalog.media_type_novel.toUpperCase()));
  }
  for (const distinct of [{ reading_work_key: 'edition-two' }, { reading_epoch: 'second-read' }]) {
    const cards = await render([reading, { ...reading, id: 'later', ...distinct }], true, catalog);
    assert.equal(cards.length, 2, 'distinct editions and rereads must retain separate activity cards');
  }
}

const sameRequestReading = await render([
  { ...reading, id: 'req-mal', tracker: 'myanimelist', series_title: 'I Shall Master This Family', reading_epoch: '169b3213', request_id: 'req-ch241' },
  { ...reading, id: 'req-ani', tracker: 'anilist', series_title: 'I Shall Master this Family!', reading_epoch: 'initial', request_id: 'req-ch241' },
  { ...reading, id: 'req-err', tracker: 'simkl', status: 'dead', request_id: 'req-ch241' },
], true, catalogs.en);
assert.equal(sameRequestReading.length, 2, 'same request_id must group synced trackers even when reading_epoch and title differ, while keeping failed outcomes separate');

const sameRequestVideo = await render([
  { ...finish, id: 'req-trakt', tracker: 'trakt', video_format: 'series', year: 2022, request_id: 'req-vid1' },
  { ...finish, id: 'req-simkl', tracker: 'simkl', video_format: '', year: 0, request_id: 'req-vid1' },
], true, catalogs.en);
assert.equal(sameRequestVideo.length, 1, 'same request_id must group video trackers even when video_format and year differ');

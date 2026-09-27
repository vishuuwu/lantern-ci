// Event feed: newest first, consecutive duplicates collapsed into one row
// with a count, a type marker and reason pill per row, relative time with the
// exact time in a tooltip, and long messages cut to a preview with a
// "Show details" toggle that reveals the full text.
import { h, replace, uid } from './dom.js';
import { parseTime, relative } from './format.js';

const PREVIEW = 160; // characters shown before "Show details"
const SLACK = 40; // messages up to PREVIEW+SLACK are shown whole

// preview cuts s to about PREVIEW characters at a sensible boundary (the
// end of an error-chain segment, or a space), or hard at PREVIEW when the
// text is one unbreakable run such as a container ID. Returns null when the
// whole message is short enough to show.
export function preview(s) {
  s = String(s ?? '');
  if (s.length <= PREVIEW + SLACK) return null;
  const head = s.slice(0, PREVIEW + 1);
  const floor = Math.floor(PREVIEW * 0.6);
  let cut = -1;
  for (const sep of [': ', '; ', ', ', ' ']) {
    const i = head.lastIndexOf(sep);
    if (i >= floor) { cut = sep === ' ' ? i : i + 1; break; }
  }
  if (cut < 0) cut = PREVIEW;
  return `${s.slice(0, cut).replace(/[\s:;,]+$/, '')}…`;
}

// sortNewest returns a copy sorted newest first. The API returns the
// newest `limit` events oldest first; the devserver newest first.
export function sortNewest(events) {
  return (events || [])
    .map((e, i) => ({ e, i, t: parseTime(e.time)?.getTime() ?? 0 }))
    .sort((a, b) => b.t - a.t || b.i - a.i)
    .map((x) => x.e);
}

// group collapses consecutive events (newest first) with the same repo,
// type, reason and message into one entry with a count and time range.
export function group(events) {
  const out = [];
  for (const e of sortNewest(events)) {
    const last = out[out.length - 1];
    if (last && last.repo === (e.repo || '') && last.type === e.type && last.reason === e.reason && last.message === (e.message || '')) {
      last.count += 1;
      last.oldest = e.time;
      continue;
    }
    out.push({ repo: e.repo || '', type: e.type, reason: e.reason || '', message: e.message || '', time: e.time, oldest: e.time, count: 1 });
  }
  return out;
}

export function isWarning(e) {
  return e.type === 'Warning';
}

function exact(t) {
  const d = parseTime(t);
  if (!d) return '';
  return d.toLocaleString([], { year: 'numeric', month: 'short', day: 'numeric', hour: '2-digit', minute: '2-digit', second: '2-digit', hour12: false });
}

function key(g) {
  return `${g.time}|${g.repo}|${g.reason}|${g.message}`;
}

// eventRows renders grouped events as a list. expanded is a Set of row
// keys kept by the caller so open details survive a refresh.
export function eventRows(groups, { showRepo = false, expanded = new Set() } = {}) {
  return h('ol.evlist', groups.map((g) => {
    const warn = isWarning(g);
    const k = key(g);
    const cut = preview(g.message);
    const title = g.count > 1 ? `${exact(g.oldest)} to ${exact(g.time)}` : exact(g.time);
    let toggle = null;
    let full = null;
    let msg;
    if (cut) {
      const id = uid('ev');
      const open = expanded.has(k);
      msg = h('p.ev-msg', { text: cut, hidden: open });
      full = h('pre.ev-full', { id, text: g.message, hidden: !open });
      toggle = h('button.btn.btn-text.btn-sm.ev-toggle', { type: 'button', 'aria-expanded': String(open), 'aria-controls': id, text: open ? 'Hide details' : 'Show details' });
      toggle.addEventListener('click', () => {
        const now = toggle.getAttribute('aria-expanded') !== 'true';
        toggle.setAttribute('aria-expanded', String(now));
        toggle.textContent = now ? 'Hide details' : 'Show details';
        full.hidden = !now;
        msg.hidden = now;
        if (now) expanded.add(k); else expanded.delete(k);
      });
    } else {
      msg = h('p.ev-msg', { text: g.message || '—' });
    }
    return h(`li.ev${warn ? '.ev-warn' : ''}`,
      h(`span.ev-mark${warn ? '.warn' : ''}`, { 'aria-hidden': 'true', text: warn ? '!' : '' }),
      h('div.ev-body',
        h('div.ev-meta',
          h('span.sr-only', { text: warn ? 'Warning:' : 'Normal:' }),
          h(`span.pill.ev-reason${warn ? '.st-warn' : '.st-hosted'}`, { text: g.reason || g.type || 'Event' }),
          g.count > 1 ? h('span.ev-count', { title: `${g.count} identical events in a row`, text: `×${g.count}` }) : null,
          showRepo && g.repo ? h('a.ev-repo', { href: `/repos/${encodeURIComponent(g.repo)}`, text: g.repo }) : null,
          h('time.ev-time', { datetime: g.time, title, dataset: { t: g.time }, text: relative(g.time) })),
        msg, full, toggle));
  }));
}

// retime refreshes the relative times in place (no re-render, no focus loss).
export function retime(el) {
  el.querySelectorAll('time.ev-time[data-t]').forEach((t) => { t.textContent = relative(t.dataset.t); });
}

// eventsSection is the repo page's Events card: All / Warnings only filter
// and "Show more", which re-fetches with a larger limit. load(limit) returns
// the events. State (filter, limit, open details) lives here, so the page's
// polling can call refresh() without collapsing anything.
export function eventsSection(load, { pageSize = 20, step = 30 } = {}) {
  let limit = pageSize;
  let filter = 'all';
  let events = null;
  let sig = '';
  let error = '';
  const expanded = new Set();

  const segBtns = [['all', 'All'], ['warn', 'Warnings only']].map(([v, label]) => h('button', {
    type: 'button', role: 'radio', 'aria-checked': String(v === filter), dataset: { v }, text: label,
  }));
  const seg = h('div.seg', { role: 'radiogroup', 'aria-label': 'Show events' }, segBtns);
  segBtns.forEach((b) => b.addEventListener('click', () => {
    filter = b.dataset.v;
    segBtns.forEach((x) => x.setAttribute('aria-checked', String(x === b)));
    draw();
  }));
  const count = h('span.help', { 'aria-live': 'polite' });
  const list = h('div.ev-slot');
  const more = h('button.btn.btn-secondary.btn-sm', { type: 'button', text: 'Show more' });
  const foot = h('div.row.ev-foot', more);
  more.addEventListener('click', async () => {
    limit += step;
    more.disabled = true;
    more.classList.add('busy');
    try { await refresh(); } finally { more.disabled = false; more.classList.remove('busy'); }
  });
  const el = h('section.card.stack.s16.ev-card', { 'aria-labelledby': 'events-h' },
    h('div.ev-head',
      h('div.stack.s8', h('h2.title-md', { id: 'events-h', text: 'Events' }), count),
      seg),
    list, foot);

  function draw() {
    if (error && !events) {
      replace(list, h('p.body-sm.err-text', { text: `Events did not load: ${error}` }));
      foot.hidden = true;
      return;
    }
    if (!events) return;
    const all = group(events);
    const shown = filter === 'warn' ? all.filter(isWarning) : all;
    const warnN = all.filter(isWarning).length;
    count.textContent = events.length
      ? `${events.length} latest · ${warnN} ${warnN === 1 ? 'warning' : 'warnings'}${all.length < events.length ? ' · repeats grouped' : ''}`
      : '';
    replace(list, shown.length
      ? eventRows(shown, { expanded })
      : h('p.body-sm.muted.ev-empty', { text: events.length ? 'No warnings in these events.' : 'No events yet.' }));
    foot.hidden = events.length < limit; // fewer than asked for: that is all of them
  }

  async function refresh() {
    try {
      const next = (await load(limit)) || [];
      error = '';
      const s = JSON.stringify(next);
      if (s === sig) { retime(list); return; }
      sig = s;
      events = next;
    } catch (ex) {
      if (ex && ex.status === 401) return;
      error = ex?.message || String(ex);
    }
    draw();
  }

  replace(list, h('p.body-sm.muted', { text: 'Loading events…' }));
  foot.hidden = true;
  return { el, refresh };
}

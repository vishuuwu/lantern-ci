import { h, replace, setWidth } from '../lib/dom.js';
import { api } from '../lib/api.js';
import { bytes, clock, daysUntil, expiry, gib, parseTime, plural, relative } from '../lib/format.js';
import { emptyState, errorState, jobCounts, loading, phaseInfo, phasePill, pill, tokenNeedsYou } from '../lib/ui.js';
import { eventRows, group } from '../lib/events.js';

export async function mount(root, ctx) {
  const page = h('div.page');
  replace(root, page);
  page.appendChild(loading('Loading overview'));
  let failed = false;
  const expanded = new Set(); // open event details, kept across polls

  async function load() {
    const [status, repos, events] = await Promise.all([
      api.status(), api.repositories(), api.events(10).catch(() => []),
    ]);
    failed = false;
    draw(status, repos || [], events || []);
  }

  function draw(status, repos, events) {
    const budget = status.budget || {};
    const host = status.host || {};
    const running = budget.runners ?? repos.reduce((n, r) => n + (r.status?.runningJobs || 0), 0);
    const waiting = repos.reduce((n, r) => n + (r.status?.pendingJobs || 0), 0);
    const denial = budget.lastDenial && isRecent(budget.lastDenialAt) ? budget.lastDenial : '';
    const reposRunning = Object.values(budget.perRepo || {}).filter((n) => n > 0).length
      || repos.filter((r) => (r.status?.runningJobs || 0) > 0).length;

    const needs = needsYou(status, repos);
    const warnings = status.warnings || [];
    const statePill = needs.length
      ? pill(`${plural(needs.length, 'thing')} need${needs.length === 1 ? 's' : ''} you`, 'st-attn', true)
      : warnings.length ? pill(plural(warnings.length, 'warning'), 'st-warn', true)
        : pill('All systems normal', 'st-ready', true);

    let headline;
    if (!repos.length) headline = 'No repositories yet';
    else if (!running && !waiting) headline = 'Idle, waiting for jobs';
    else {
      headline = `${plural(running, 'job')} running`;
      if (waiting) headline += `, ${waiting} waiting${denial ? ` for ${shortReason(denial)}` : ''}`;
    }

    const eyebrow = [
      host.numCPU ? `${host.numCPU} cores` : '',
      host.memTotal ? `${gib(host.memTotal, 0)} GiB` : '',
      status.runtime ? `runtime ${status.runtime}` : '',
      status.version ? `Lantern ${status.version}` : '',
    ].filter(Boolean).join(' · ');

    const memPct = budget.memoryBudget ? (budget.memoryReserved / budget.memoryBudget) * 100 : 0;
    const psi = budget.psi || {};
    const maxPsi = Math.max(psi.cpu || 0, psi.memory || 0, psi.io || 0);
    const diskTotal = host.dataDirBytes || 0;

    const metrics = h('div.grid5',
      h('div.fcard.f-teal',
        h('span.caption.soft', { text: 'Running now' }),
        h('span.big.num', { text: String(running) }),
        h('span.body-sm.soft', { text: reposRunning ? `across ${plural(reposRunning, 'repository', 'repositories')}` : `of ${budget.maxRunners || '—'} at most` })),
      h('div.fcard.f-sage',
        h('span.caption.soft', { text: 'Waiting' }),
        h('span.big.num', { text: String(waiting) }),
        h('span.body-sm.soft', { text: waiting ? (denial ? `for ${shortReason(denial)}` : 'for a runner') : 'nothing queued' })),
      h('div.fcard.f-ochre',
        h('span.caption.soft', { text: 'Memory reserved' }),
        h('span.big.num', gib(budget.memoryReserved), h('small', { text: ` / ${gib(budget.memoryBudget)} GiB` })),
        meter(memPct, 'Memory reserved'),
        h('span.body-sm.soft', { text: elasticCeilingText(budget) })),
      h('div.fcard.f-slate',
        h('span.caption.soft', { text: 'CI disk' }),
        h('span.big.num', { text: `${Math.round(budget.diskUsedPct || 0)}%` }),
        meter(budget.diskUsedPct || 0, 'CI disk used'),
        h('span.body-sm.soft', { text: diskTotal ? `of ${bytes(diskTotal, 0)} · ${bytes(budget.diskFreeBytes, 0)} free` : `${bytes(budget.diskFreeBytes, 0)} free` })),
      h('div.fcard.f-cream',
        h('span.caption', { text: 'Host pressure' }),
        h('span.big.num', { text: `${Math.round(maxPsi)}%` }),
        h('span.body-sm', { text: `IO ${Math.round(psi.io || 0)}% · CPU ${Math.round(psi.cpu || 0)}% · memory ${Math.round(psi.memory || 0)}%` }),
        h('span.body-sm.soft', { text: deviceIOText(budget) })));

    const table = repos.length
      ? h('div.card.table-card',
        h('div.card-head', h('h2.title-md', { text: 'Repositories' }), h('a.btn.btn-secondary.btn-sm', { href: '/repos', text: 'View all' })),
        h('div.table-wrap', repoTable(repos)))
      : emptyState('Add your first repository',
        'Paste a GitHub link and an access token. Lantern checks the token, reads your workflows and lets you pick the jobs to run here.',
        h('a.btn.btn-primary', { href: '/repos/new', text: 'Add repository' }));

    const groups = group(events).slice(0, 6);
    const side = h('div.stack.s16',
      h('div.card.stack',
        h('h2.title-md', { text: 'Needs you' }),
        needs.length ? needs : h('p.body-sm.muted', { text: 'Nothing needs you right now.' }),
        warnings.length ? h('div.stack.s8', warnings.map((w) => h('div.card-cream.body-sm', { text: w }))) : null,
        h('a.btn.btn-text.btn-sm', { href: '/runners', text: 'See all runners' })),
      h('section.card.stack.s16.ev-card', { 'aria-labelledby': 'activity-h' },
        h('h2.title-md', { id: 'activity-h', text: 'Recent activity' }),
        groups.length ? eventRows(groups, { showRepo: true, expanded }) : h('p.body-sm.muted.ev-empty', { text: 'No events yet.' })));

    replace(page,
      h('div.page-head',
        h('div.stack', h('span.eyebrow', { text: eyebrow }), h('h1.display-md', { text: headline })),
        statePill),
      metrics,
      h('div.split', table, side));
  }

  try {
    await load();
  } catch (err) {
    if (err.status === 401) return {};
    replace(page, errorState(err, () => ctx.rerender()));
    failed = true;
  }

  return {
    async refresh() {
      try {
        await load();
      } catch (err) {
        if (!failed && err.status !== 401) {
          failed = true;
          page.prepend(h('div.banner.err', { role: 'alert', text: `Could not refresh: ${err.message}` }));
        }
      }
    },
  };
}

function isRecent(t) {
  const d = parseTime(t);
  return d && Date.now() - d.getTime() < 10 * 60 * 1000;
}

function shortReason(r) {
  return /memory/i.test(r) ? 'memory' : /disk/i.test(r) ? 'disk' : r;
}

// elasticCeilingText: the floor is always resources.memoryBudget; the
// elastic ceiling (ADR-013) can grow above it on a host with free memory and
// reverts within one recompute once that memory is needed elsewhere.
function elasticCeilingText(budget) {
  const floor = budget.memoryFloor ?? budget.memoryBudget;
  const ceiling = budget.memoryCeiling ?? budget.memoryBudget;
  if (!ceiling || ceiling <= floor) return `elastic ceiling: floor ${gib(floor)} GiB`;
  return `elastic ceiling: ${gib(ceiling)} GiB (floor ${gib(floor)} GiB)`;
}

// deviceIOText (ADR-015): the resolved disk device's own busy% is the real
// admission gate; host-wide io pressure (shown above) also counts unrelated
// network-mount waits and is only the fallback when the device is unknown.
function deviceIOText(budget) {
  if (!budget.device) return 'disk device: unresolved (gating on host-wide io pressure)';
  return `disk ${budget.device}: ${Math.round(budget.deviceIOBusyPercent || 0)}% busy`;
}

function meter(p, label) {
  const i = setWidth(h('i'), p);
  return h('div.meter', { role: 'meter', 'aria-label': label, 'aria-valuemin': '0', 'aria-valuemax': '100', 'aria-valuenow': String(Math.round(p)) }, i);
}

export function repoTable(repos) {
  return h('table.t.stackable',
    h('thead', h('tr', ['Repository', 'Status', 'Jobs on Lantern', 'Running', 'Last job', 'Token'].map((t) => h('th', { scope: 'col', text: t })))),
    h('tbody', repos.map((r) => {
      const name = r.metadata?.name || '';
      const c = jobCounts(r);
      const tokenDays = daysUntil(r.status?.tokenExpiresAt);
      return h('tr',
        h('td.first', h('a', { href: `/repos/${encodeURIComponent(name)}`, text: name }), h('span.help', { text: r.spec?.github || '' })),
        h('td', { 'data-label': 'Status' }, phasePill(r)),
        h('td.num', { 'data-label': 'Jobs on Lantern', text: c.total ? `${c.on} of ${c.total}` : '—' }),
        h('td.num', { 'data-label': 'Running', text: String(r.status?.runningJobs || 0) }),
        h('td', { 'data-label': 'Last job', text: relative(r.status?.lastJobAt) }),
        h(`td${tokenDays !== null && tokenDays < 7 ? '.warn-text' : ''}`, { 'data-label': 'Token', text: r.status?.tokenExpiresAt ? expiry(r.status.tokenExpiresAt) : (r.spec?.credentialRef || '—') }));
    })));
}

// needsYou: brick cards only for things that need a human (token expiring in
// under 7 days, Blocked repos, open breakers).
function needsYou(status, repos) {
  const out = [];
  for (const r of repos) {
    const name = r.metadata?.name;
    const href = `/repos/${encodeURIComponent(name)}`;
    if (tokenNeedsYou(r)) {
      const n = daysUntil(r.status.tokenExpiresAt);
      out.push(brick(n < 0 ? `${name}'s token has expired` : `${name}'s token ${expiry(r.status.tokenExpiresAt)}`,
        'Create a new one on GitHub and paste it here.', 'Replace token', `${href}?tab=settings`));
    }
    if (phaseInfo(r).phase === 'Blocked') {
      const f = (r.status?.findings || []).find((x) => x.severity === 'error');
      out.push(brick(`${name} is blocked`, f ? f.message : 'A check failed. Open the checks to see the fix.', 'Open checks', `${href}?tab=checks`));
    }
  }
  for (const [name, b] of Object.entries(status.breakers || {})) {
    if (!b.open) continue;
    const retry = parseTime(b.retryAt);
    out.push(brick(`${name}: runners keep failing`,
      `${b.lastReason || 'Infrastructure failures'}. New runners are paused${retry ? ` until ${clock(retry)}` : ''}.`,
      'Open runs', `/repos/${encodeURIComponent(name)}`));
  }
  return out;
}

function brick(title, body, action, href) {
  return h('div.fcard.f-brick.compact',
    h('h3.title-sm', { text: title }),
    h('p.body-sm', { text: body }),
    h('a.btn.btn-on-color.btn-sm', { href, text: action }));
}

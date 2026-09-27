import { h, replace, setWidth } from '../lib/dom.js';
import { api } from '../lib/api.js';
import { bytes, duration, gib, parseTime, plural, relative, workflowFile } from '../lib/format.js';
import { errorState, loading, pill } from '../lib/ui.js';

const STATES = {
  starting: ['Starting', 'st-check'],
  idle: ['Waiting for a job', 'st-hosted'],
  busy: ['Running', 'st-check'],
  done: ['Finished', 'st-ready'],
  failed: ['Failed', 'st-attn'],
};

export async function mount(root, ctx) {
  const page = h('div.page', loading('Loading runners'));
  replace(root, page);

  async function load() {
    const [runners, status] = await Promise.all([api.runners(), api.status()]);
    draw(runners || [], status || {});
  }

  function draw(runners, status) {
    const b = status.budget || {};
    const busyN = runners.filter((r) => r.state === 'busy').length;
    const memPct = b.memoryBudget ? (b.memoryReserved / b.memoryBudget) * 100 : 0;
    const slotPct = b.maxRunners ? (runners.length / b.maxRunners) * 100 : 0;
    runners.sort((a, c) => (parseTime(c.createdAt) || 0) - (parseTime(a.createdAt) || 0));

    const table = runners.length
      ? h('div.card.tight', h('div.table-wrap', h('table.t.stackable',
        h('thead', h('tr', ['Runner', 'Repository', 'Job', 'State', 'Memory', 'Up for'].map((t) => h('th', { scope: 'col', text: t })))),
        h('tbody', runners.map((r) => {
          const [text, cls] = STATES[r.state] || [r.state || 'Unknown', 'st-hosted'];
          const created = parseTime(r.createdAt);
          return h('tr',
            h('td.first.mono', { text: r.id }),
            h('td', { 'data-label': 'Repository' }, h('a', { href: `/repos/${encodeURIComponent(r.repoName)}`, text: r.repoName })),
            h('td', { 'data-label': 'Job' }, r.jobName ? [h('b', { text: r.jobName }), h('span.help', { text: workflowFile(r.workflowRef) })] : h('span.muted', { text: '—' })),
            h('td', { 'data-label': 'State' }, pill(text, cls)),
            h('td.num', { 'data-label': 'Memory', text: r.ticketMem ? bytes(r.ticketMem) : '—' }),
            h('td.num', { 'data-label': 'Up for', title: created ? `Started ${relative(created)}` : null, text: created ? duration(Date.now() - created) : '—' }));
        })))))
      : h('div.card.state',
        h('h2.title-md', { text: 'No runners right now' }),
        h('p', { text: 'Lantern starts one container per job and removes it when the job ends. Runners appear here while jobs run.' }));

    replace(page,
      h('div.page-head',
        h('div.stack', h('span.eyebrow', { text: 'Live containers, all repositories' }),
          h('h1.display-md', { text: runners.length ? `${plural(runners.length, 'runner')}, ${busyN} running a job` : 'No runners right now' }))),
      h('div.grid3',
        h('div.fcard.f-teal',
          h('span.caption.soft', { text: 'Runners' }),
          h('span.big.num', String(runners.length), h('small', { text: b.maxRunners ? ` / ${b.maxRunners}` : '' })),
          meter(slotPct, 'Runner slots used')),
        h('div.fcard.f-ochre',
          h('span.caption.soft', { text: 'Memory reserved' }),
          h('span.big.num', gib(b.memoryReserved), h('small', { text: ` / ${gib(b.memoryBudget)} GiB` })),
          meter(memPct, 'Memory reserved')),
        h('div.fcard.f-cream',
          h('span.caption', { text: 'Last admission wait' }),
          h('span.title-md', { text: b.lastDenial || 'None' }),
          h('span.body-sm', { text: b.lastDenial ? relative(b.lastDenialAt) : 'Every job started straight away.' }))),
      table);
  }

  try {
    await load();
  } catch (err) {
    if (err.status === 401) return {};
    replace(page, errorState(err, () => ctx.rerender()));
    return {};
  }
  return { refresh: () => load().catch(() => {}) };
}

function meter(p, label) {
  return h('div.meter', { role: 'meter', 'aria-label': label, 'aria-valuemin': '0', 'aria-valuemax': '100', 'aria-valuenow': String(Math.round(p)) }, setWidth(h('i'), p));
}

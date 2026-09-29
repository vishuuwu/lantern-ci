// Repository page: header with status and actions, tabs runs / jobs / checks / settings.
import { h, replace, uid } from '../lib/dom.js';
import { api } from '../lib/api.js';
import { renderChecks } from '../lib/checks.js';
import { createJobSelector, newJobsCard, summaryParts } from '../lib/jobs.js';
import { between, bytes, clock, duration, expiry, parseTime, relative, workflowFile } from '../lib/format.js';
import { announce, banner, busy, confirmDialog, errorState, jobCounts, jobResultPill, loading, phasePill, pill, tokenNeedsYou } from '../lib/ui.js';
import { eventsSection, preview } from '../lib/events.js';

const TABS = [
  ['runs', 'Runs'],
  ['jobs', 'CI jobs'],
  ['checks', 'Checks'],
  ['settings', 'Settings'],
];

export async function mount(root, ctx) {
  const name = ctx.params.name;
  let tab = ctx.query.get('tab');
  if (!TABS.some(([k]) => k === tab)) tab = 'runs';
  let repo = null;
  let dirty = false; // unsaved edits on the jobs tab

  const page = h('div.page', loading('Loading repository'));
  replace(root, page);

  try {
    repo = await api.repository(name);
  } catch (err) {
    if (err.status === 401) return {};
    if (err.status === 404) {
      replace(page, h('div.card.state',
        h('h1.title-lg', { text: `No repository called ${name}` }),
        h('p', { text: 'It may have been deleted, or the link has a typo.' }),
        h('a.btn.btn-secondary.btn-sm', { href: '/repos', text: 'All repositories' })));
      return {};
    }
    replace(page, errorState(err, () => ctx.rerender()));
    return {};
  }
  ctx.setTitle(name);

  const headSlot = h('div');
  const msg = h('div');
  const panel = h('div', { role: 'tabpanel', id: 'repo-panel', tabindex: '0' });
  const tabBtns = TABS.map(([k, label]) => h('button.tab', {
    type: 'button', role: 'tab', id: `tab-${k}`, 'aria-controls': 'repo-panel',
    'aria-selected': String(k === tab), tabindex: k === tab ? '0' : '-1', dataset: { tab: k }, text: label,
  }));
  const tablist = h('div.tabs', { role: 'tablist', 'aria-label': 'Repository sections' }, tabBtns);
  tabBtns.forEach((b) => b.addEventListener('click', () => selectTab(b.dataset.tab)));
  tablist.addEventListener('keydown', (e) => {
    const i = TABS.findIndex(([k]) => k === tab);
    let n = -1;
    if (e.key === 'ArrowRight') n = (i + 1) % TABS.length;
    if (e.key === 'ArrowLeft') n = (i - 1 + TABS.length) % TABS.length;
    if (e.key === 'Home') n = 0;
    if (e.key === 'End') n = TABS.length - 1;
    if (n < 0) return;
    e.preventDefault();
    selectTab(TABS[n][0]);
    tabBtns[n].focus();
  });

  replace(page, headSlot, msg, tablist, panel);

  function flash(kind, text) {
    replace(msg, banner(kind, text));
    announce(text);
  }

  async function selectTab(k) {
    if (k === tab) return;
    if (dirty) {
      const ok = await confirmDialog({ title: 'Leave without saving?', body: 'Your job choices on this tab are not saved yet.', confirmText: 'Discard changes' });
      if (!ok) return;
      dirty = false;
    }
    tab = k;
    tabBtns.forEach((b) => {
      const on = b.dataset.tab === k;
      b.setAttribute('aria-selected', String(on));
      b.tabIndex = on ? 0 : -1;
    });
    const url = new URL(location.href);
    url.searchParams.set('tab', k);
    history.replaceState(null, '', url.pathname + url.search);
    replace(msg);
    drawPanel();
  }

  function drawHead() {
    const c = jobCounts(repo);
    const suspended = !!repo.spec?.suspend;
    const checkBtn = h('button.btn.btn-secondary.btn-sm', { type: 'button', text: 'Run checks' });
    const pauseBtn = h('button.btn.btn-secondary.btn-sm', { type: 'button', text: suspended ? 'Resume' : 'Pause' });
    const cacheBtn = h('button.btn.btn-secondary.btn-sm', { type: 'button', text: 'Clear cache' });
    checkBtn.addEventListener('click', () => busy(checkBtn, async () => {
      try {
        const r = await api.preflight(name);
        repo = (r && r.metadata) ? r : await api.repository(name);
        drawHead();
        if (!dirty) drawPanel();
        flash('ok', 'Checks ran again.');
      } catch (ex) { if (ex.status !== 401) flash('err', `Checks did not run: ${ex.message}`); }
    }));
    pauseBtn.addEventListener('click', () => busy(pauseBtn, async () => {
      try {
        if (suspended) await api.resume(name); else await api.suspend(name);
        repo = await api.repository(name);
        drawHead();
        flash('ok', suspended ? 'Resumed. Lantern accepts jobs again.' : 'Paused. Running jobs finish; new ones stay in GitHub\'s queue.');
      } catch (ex) { if (ex.status !== 401) flash('err', ex.message); }
    }));
    cacheBtn.addEventListener('click', async () => {
      const ok = await confirmDialog({
        title: `Clear the warm cache for ${name}?`,
        body: 'Docker layers and package caches for this repository are deleted. The next jobs start cold and take longer. Running jobs are not affected.',
        confirmText: 'Clear cache', danger: true,
      });
      if (!ok) return;
      await busy(cacheBtn, async () => {
        try {
          await api.purgeCache(name);
          flash('ok', 'Cache cleared.');
          if (tab === 'runs') drawPanel();
        } catch (ex) { if (ex.status !== 401) flash('err', ex.message); }
      });
    });
    const labels = repo.spec?.labels || [];
    replace(headSlot, h('div.page-head',
      h('div.stack',
        h('span.eyebrow', { text: repo.spec?.github || '' }),
        h('h1.display-md', { text: name }),
        h('div.row.tight',
          phasePill(repo),
          labels.length ? pill(labels.join(' · ')) : null,
          c.total ? pill(`${c.on} of ${c.total} jobs on Lantern`) : null,
          tokenNeedsYou(repo) ? pill(`Token ${expiry(repo.status.tokenExpiresAt)}`, 'st-attn') : null)),
      h('div.row', checkBtn, pauseBtn, cacheBtn)));
  }

  let panelSeq = 0;
  // The Events card is built once and kept across polls and tab switches,
  // so its filter, page size and open details survive a refresh.
  const events = eventsSection((limit) => api.repoEvents(name, limit));
  const runsTop = h('div');
  async function drawPanel() {
    const my = ++panelSeq;
    if (tab === 'runs') {
      if (panel.dataset.tab !== 'runs' || !runsTop.isConnected) {
        replace(runsTop, loading('Loading runs'));
        replace(panel, h('div.stack.s24', runsTop, events.el));
      }
      panel.dataset.tab = 'runs';
      events.refresh();
      try {
        const [runners, status] = await Promise.all([
          api.repoRunners(name, 50), api.status().catch(() => null),
        ]);
        if (my !== panelSeq) return;
        replace(runsTop, runsPanel(runners || [], status));
      } catch (ex) {
        if (my !== panelSeq || ex.status === 401) return;
        replace(runsTop, errorState(ex, drawPanel));
      }
      return;
    }
    panel.dataset.tab = tab;
    if (tab === 'jobs') replace(panel, jobsPanel());
    if (tab === 'checks') replace(panel, checksPanel());
    if (tab === 'settings') replace(panel, settingsPanel());
  }

  function runsPanel(runners, status) {
    const cacheBytes = status && status.cache ? status.cache[name] || 0 : null;
    const cacheOn = repo.spec?.cache?.enabled !== false;
    const table = runners.length
      ? h('div.card.table-card',
        h('div.card-head', h('h2.title-md', { text: 'Runs' }), h('span.help', { text: `Latest ${runners.length}` })),
        h('div.table-wrap', h('table.t.stackable',
          h('thead', h('tr', ['Job', 'Workflow', 'Runner', 'Waited', 'Took', 'Result'].map((t) => h('th', { scope: 'col', text: t })))),
          h('tbody', runners.map(runRow)))))
      : h('div.card.state',
        h('h2.title-md', { text: 'No runs yet' }),
        h('p', { text: repo.spec?.suspend ? 'This repository is paused. Resume it to accept jobs.' : 'Push a commit or re-run a workflow on GitHub to see the first job land here.' }));
    const warmMin = repo.spec?.warmPool?.min || 0;
    return h('div.split', table,
      h('div.stack',
        h('div.fcard.f-sage.mid',
          h('span.caption.soft', { text: 'Warm cache' }),
          h('span.big.num', { text: cacheOn ? (cacheBytes !== null ? bytes(cacheBytes, 0) : 'On') : 'Off' }),
          h('span.body-sm.soft', { text: cacheOn ? 'Repeat runs skip Docker layer rebuilds and package downloads.' : 'Every job starts cold.' })),
        warmMin > 0 ? h('div.fcard.f-teal.mid',
          h('span.caption.soft', { text: 'Warm pool' }),
          h('span.big.num', { text: `${repo.status?.warmPoolSize ?? 0} of ${warmMin} idle` }),
          h('span.body-sm.soft', { text: `${repo.status?.warmPoolHits ?? 0} job${repo.status?.warmPoolHits === 1 ? '' : 's'} started instantly from the pool.` })) : null));
  }

  function jobsPanel() {
    const jobs = repo.status?.jobs || [];
    if (!jobs.length) {
      return h('div.card.state',
        h('h2.title-md', { text: 'No job list yet' }),
        h('p', { text: 'Lantern lists jobs after it reads the workflows. Run the checks to read them now.' }));
    }
    const spec = repo.spec?.jobs || {};
    const sum = h('span.row');
    const nj = newJobsCard(spec.newJobs || 'auto', () => { dirty = true; });
    const sel = createJobSelector({
      jobs, run: spec.run, known: spec.known, newJobs: spec.newJobs,
      ignoreJobs: repo.spec?.ignoreJobs, newKeys: repo.status?.newJobs, defaultChoice: 'later',
      onChange: (c) => { dirty = true; replace(sum, summaryParts(c)); },
    });
    replace(sum, summaryParts(sel.counts()));
    const err = h('div');
    const save = h('button.btn.btn-on-color.btn-sm', { type: 'button', text: 'Save job choices' });
    save.addEventListener('click', () => busy(save, async () => {
      replace(err);
      try {
        const jobsSpec = sel.jobsSpec(nj.value());
        if (sel.ignoreChanged()) {
          const next = { apiVersion: repo.apiVersion, kind: repo.kind, metadata: { name }, spec: { ...repo.spec, jobs: jobsSpec, ignoreJobs: sel.mergeIgnore(repo.spec?.ignoreJobs) } };
          const res = await api.saveRepository(next);
          repo = (res && res.repository) || await api.repository(name);
        } else {
          const res = await api.patchJobs(name, jobsSpec);
          repo = (res && res.metadata) ? res : await api.repository(name);
        }
        dirty = false;
        drawHead();
        drawPanel();
        flash('ok', 'Job choices saved.');
      } catch (ex) {
        if (ex.status !== 401) replace(err, banner('err', `Not saved: ${ex.message}`));
      }
    }));
    const newCount = (repo.status?.newJobs || []).length;
    return h('div.stack.s24',
      newCount ? banner('info', `${newCount} new ${newCount === 1 ? 'job was' : 'jobs were'} added to the workflows since the last save. ${(spec.newJobs || 'auto') === 'manual' ? 'They wait until you tick them.' : 'They run on Lantern automatically; untick to leave them for other runners.'}`) : null,
      err,
      h('div.split',
        h('div', sel.el),
        h('div.stack.sticky-side',
          nj.el,
          h('div.card-cream.stack',
            h('h3.title-sm', { text: 'What an untick means' }),
            h('p.body-sm', { text: "Lantern won't pick that job up. It stays in GitHub's queue for another runner with the same label, which lets you move jobs over one by one." })))),
      h('div.sumbar', { role: 'region', 'aria-label': 'Selection summary' },
        h('span.row', { 'aria-live': 'polite' }, sum), h('span.grow'), save));
  }

  function checksPanel() {
    const st = repo.status || {};
    const c = renderChecks(st.conditions, st.findings, {});
    const again = h('button.btn.btn-secondary.btn-sm', { type: 'button', text: 'Run checks again' });
    again.addEventListener('click', () => busy(again, async () => {
      try {
        const r = await api.preflight(name);
        repo = (r && r.metadata) ? r : await api.repository(name);
        drawHead();
        drawPanel();
        flash('ok', 'Checks ran again.');
      } catch (ex) { if (ex.status !== 401) flash('err', ex.message); }
    }));
    const ok = c.blocking === 0;
    return h('div.split',
      h('div.card', c.el),
      h('div.stack',
        h(`div.fcard${ok ? '.f-teal' : '.f-brick'}`,
          h('h3.title-md', { text: ok ? 'Access is good' : 'Something needs fixing' }),
          h('p.body-sm.soft', { text: `${c.passed} of ${c.total} checks passed.${c.warnings ? ` ${c.warnings} ${c.warnings === 1 ? 'warning' : 'warnings'}.` : ''}` })),
        h('div.card-cream.stack',
          h('h3.title-sm', { text: 'Re-check after fixing on GitHub' }),
          h('p.body-sm', { text: `Last checked ${relative(st.lastPreflight)}. Lantern also re-runs the checks every 6 hours.` }),
          again)));
  }

  function settingsPanel() {
    const s = repo.spec || {};
    const err = h('div');
    const tokId = uid('tok');
    const tokIn = h('input.input', { id: tokId, type: 'password', autocomplete: 'off', spellcheck: 'false', placeholder: 'github_pat_…' });
    const saveTok = h('button.btn.btn-primary.btn-sm', { type: 'submit', text: 'Replace token' });
    const tokForm = h('form.card.stack', { novalidate: true },
      h('h2.title-md', { text: 'Access token' }),
      h('p.body-sm', `Signs in with `, h('code', { text: s.credentialRef || '—' }),
        repo.status?.tokenExpiresAt ? ` · ${expiry(repo.status.tokenExpiresAt)}` : ''),
      err,
      h('div.field', h('label.label', { for: tokId, text: 'New token' }), tokIn,
        h('span.help', 'Create it at ', h('a', { href: 'https://github.com/settings/personal-access-tokens/new', target: '_blank', rel: 'noopener noreferrer', text: 'github.com/settings/personal-access-tokens/new' }),
          ` with the same permissions. The checks run again right after. The token is never shown again.`)),
      h('div.row', saveTok));
    tokForm.addEventListener('submit', (e) => {
      e.preventDefault();
      const v = tokIn.value.trim();
      if (!v) { replace(err, banner('err', 'Paste the new token first.')); return; }
      busy(saveTok, async () => {
        replace(err);
        try {
          await api.replaceToken(name, v);
          tokIn.value = '';
          repo = await api.repository(name);
          drawHead();
          replace(err, banner('ok', 'Token replaced. The checks ran again.'));
        } catch (ex) {
          if (ex.status !== 401) replace(err, banner('err', ex.message));
        }
      });
    });

    const del = h('button.btn.btn-danger.btn-sm', { type: 'button', text: 'Delete repository' });
    del.addEventListener('click', async () => {
      const ok = await confirmDialog({
        title: `Delete ${name}?`,
        body: 'Lantern stops taking jobs for this repository, removes its runners from GitHub and deletes its cache. Running jobs are stopped. Your workflows on GitHub are not touched.',
        confirmText: 'Delete repository', danger: true, typed: name,
      });
      if (!ok) return;
      await busy(del, async () => {
        try {
          await api.deleteRepository(name);
          ctx.navigate('/repos', { replace: true });
        } catch (ex) { if (ex.status !== 401) flash('err', ex.message); }
      });
    });

    const cacheOn = s.cache?.enabled !== false;
    const kv = h('dl.kv',
      h('dt', { text: 'GitHub' }), h('dd', { text: s.github || '' }),
      h('dt', { text: 'Runner labels' }), h('dd', { text: (s.labels || []).join(', ') || 'self-hosted, lantern' }),
      h('dt', { text: 'Profile' }), h('dd', { text: s.profile || 'default' }),
      h('dt', { text: 'At most in parallel' }), h('dd', { text: s.maxConcurrentJobs ? String(s.maxConcurrentJobs) : 'Daemon default' }),
      h('dt', { text: 'Warm cache' }), h('dd', { text: cacheOn ? `On${s.cache?.maxBytes ? ` · up to ${s.cache.maxBytes}` : ''}` : 'Off' }),
      h('dt', { text: 'Warm pool' }), h('dd', { text: s.warmPool?.min ? `${s.warmPool.min} idle · ttl ${s.warmPool.ttl || '15m'}` : 'Off' }),
      h('dt', { text: 'Fork pull requests' }), h('dd', { text: s.forkPolicy || 'deny' }),
      h('dt', { text: 'Handled elsewhere' }), h('dd', { text: (s.ignoreJobs || []).join(', ') || 'None' }),
      h('dt', { text: 'Created' }), h('dd', { text: repo.metadata?.creationTimestamp ? clock(repo.metadata.creationTimestamp) : '—' }));

    return h('div.split',
      h('div.stack.s16',
        tokForm,
        h('div.card.stack',
          h('h2.title-md', { text: 'Configuration' }),
          kv,
          h('p.help', 'Change anything else with ', h('code', { text: `lanternctl edit repo ${name}` }), '.'))),
      h('div.card.stack',
        h('h2.title-md', { text: 'Delete repository' }),
        h('p.body-sm', { text: 'Removes it from Lantern. You can add it again later.' }),
        del));
  }

  drawHead();
  drawPanel();

  return {
    async refresh() {
      try {
        const r = await api.repository(name);
        repo = r;
        drawHead();
        if (tab === 'runs' || (tab === 'checks' && !document.activeElement?.closest('#repo-panel'))) drawPanel();
      } catch { /* keep the last good view */ }
    },
  };
}

function runRow(r) {
  const created = parseTime(r.createdAt);
  const started = parseTime(r.startedAt);
  const finished = parseTime(r.finishedAt);
  const waited = started ? between(created, started) : null;
  const took = started ? (finished ? between(started, finished) : Date.now() - started) : null;
  // GitHub's own verdict when it has arrived; otherwise what the runner did.
  let result = jobResultPill(r);
  if (!result) switch (r.state) {
    case 'busy': result = pill('Running', 'st-check'); break;
    case 'starting': result = pill('Starting', 'st-check'); break;
    case 'idle': result = pill('Waiting for a job', 'st-hosted'); break;
    case 'done': result = pill('Finished', 'st-ready'); break;
    case 'failed': result = pill(r.infra ? 'Runner failed' : 'Failed', 'st-attn'); break;
    default: result = pill(r.state || 'Unknown', 'st-hosted');
  }
  return h('tr',
    h('td.first', h('b', { text: r.jobName || (r.state === 'idle' || r.state === 'starting' ? 'No job yet' : '—') }),
      r.reason && r.state === 'failed' ? h('span.help.run-reason', { title: r.reason, text: preview(r.reason) || r.reason }) : null),
    h('td', { 'data-label': 'Workflow', text: workflowFile(r.workflowRef) || '—' }),
    h('td.mono', { 'data-label': 'Runner', text: r.id }),
    h('td.num', { 'data-label': 'Waited', text: waited === null ? '—' : duration(waited) }),
    h('td.num', { 'data-label': 'Took', text: took === null ? '—' : duration(took) }),
    h('td', { 'data-label': 'Result', title: r.state === 'done' && !r.jobResult ? "The runner finished its job. The job's own result is on GitHub." : null }, result));
}


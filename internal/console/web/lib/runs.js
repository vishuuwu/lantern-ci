// Runs tab: a flat PR/branch/scheduled -> commit -> workflow run -> job feed
// (docs/console/CONTRACT.md's GET .../runs). Every group and commit is shown
// at once -- a status dot carries the at-a-glance signal that collapsing
// used to, so there is nothing to expand and no state to track across polls.
// All of a commit's workflow runs share ONE job table: a run with a single
// job collapses into one row (its workflow name standing in for the job
// name), a run with several jobs gets a slim divider row above them instead
// of its own separate card+header.
import { h, replace } from './dom.js';
import { between, duration, parseTime, workflowFile } from './format.js';
import { jobResultPill, loading, pill } from './ui.js';
import { preview } from './events.js';

const KIND_LABEL = { pr: 'Pull request', branch: 'Branch', scheduled: 'Scheduled', manual: 'Manual' };

// Dot color buckets, worst-first: a failed/needs-action run always wins over
// a merely in-progress one, which wins over a clean pass. Each maps to a
// run-dot-* class (app.css) rather than an inline style (CSP).
const DOT_FAILURE = 'failure';
const DOT_RUNNING = 'running';
const DOT_SUCCESS = 'success';
const DOT_NEUTRAL = 'neutral';

function runDotColor(run) {
  if (run.conclusion === 'success') return DOT_SUCCESS;
  if (run.conclusion === 'cancelled' || run.conclusion === 'skipped') return DOT_NEUTRAL;
  if (run.conclusion) return DOT_FAILURE; // failure, timed_out, action_required, ...
  if (run.status === 'in_progress') return DOT_RUNNING;
  return DOT_NEUTRAL; // queued, resolving
}

function groupDotColor(g) {
  let running = false;
  let success = false;
  for (const c of g.commits) for (const r of c.runs) {
    const col = runDotColor(r);
    if (col === DOT_FAILURE) return DOT_FAILURE;
    if (col === DOT_RUNNING) running = true;
    else if (col === DOT_SUCCESS) success = true;
  }
  return running ? DOT_RUNNING : success ? DOT_SUCCESS : DOT_NEUTRAL;
}

function dot(kind) {
  return h('span.run-dot', { class: `run-dot-${kind}` });
}

// workflowLink is a run's clickable name, used both as a divider row (several
// jobs) and as a single row's Job cell (one job) -- the only place a run's
// own GitHub URL is surfaced, since individual jobs don't carry their own.
function workflowLink(run) {
  const label = [dot(runDotColor(run)), run.workflow || 'Unknown workflow'];
  return run.url
    ? h('a.run-wf-link.mono', { href: run.url, target: '_blank', rel: 'noopener noreferrer' }, label)
    : h('span.run-wf-link.mono', label);
}

function jobTiming(r) {
  const created = parseTime(r.createdAt);
  const started = parseTime(r.startedAt);
  const finished = parseTime(r.finishedAt);
  const waited = started ? between(created, started) : null;
  const took = started ? (finished ? between(started, finished) : Date.now() - started) : null;
  return { waited, took };
}

function jobResultNode(r) {
  const result = jobResultPill(r);
  if (result) return result;
  switch (r.state) {
    case 'busy': return pill('Running', 'st-check');
    case 'starting': return pill('Starting', 'st-check');
    case 'idle': return pill('Waiting for a job', 'st-hosted');
    case 'done': return pill('Finished', 'st-ready');
    case 'failed': return pill(r.infra ? 'Runner failed' : 'Failed', 'st-attn');
    default: return pill(r.state || 'Unknown', 'st-hosted');
  }
}

function timingCells(r) {
  const { waited, took } = jobTiming(r);
  return [
    h('td.num', { 'data-label': 'Waited', text: waited === null ? '—' : duration(waited) }),
    h('td.num', { 'data-label': 'Took', text: took === null ? '—' : duration(took) }),
    h('td', { 'data-label': 'Result', title: r.state === 'done' && !r.jobResult ? "The runner finished its job. The job's own result is on GitHub." : null }, jobResultNode(r)),
  ];
}

function jobReasonNode(r) {
  return r.reason && r.state === 'failed' ? h('span.help.run-reason', { title: r.reason, text: preview(r.reason) || r.reason }) : null;
}

// Standalone job row: used only for the "not yet linked to a run" fallback
// table, which has no run to group by, so it names each job's workflow file
// directly instead.
function jobRow(r) {
  return h('tr',
    h('td.first', h('b', { text: r.jobName || (r.state === 'idle' || r.state === 'starting' ? 'No job yet' : '—') }), jobReasonNode(r)),
    h('td', { 'data-label': 'Workflow', text: workflowFile(r.workflowRef) || '—' }),
    ...timingCells(r));
}

function jobsTable(jobs) {
  const head = ['Job', 'Workflow', 'Waited', 'Took', 'Result'];
  return h('div.table-wrap', h('table.t.stackable',
    h('thead', h('tr', head.map((t) => h('th', { scope: 'col', text: t })))),
    h('tbody', jobs.map(jobRow))));
}

// A run with one job collapses into a single row: the workflow name (linked)
// stands in for the job name, since repeating "verify" next to "verify.yml"
// said nothing a reader didn't already know.
function singleJobRow(run) {
  const job = run.jobs[0];
  return h('tr', h('td.first', workflowLink(run), jobReasonNode(job)), ...timingCells(job));
}

// A run with several jobs gets a divider row naming the workflow once, then
// one row per job underneath it.
function multiJobRows(run) {
  const divider = h('tr.run-divider', h('td.first', { colspan: 4 }, workflowLink(run)));
  const jobs = run.jobs.map((j) => h('tr.run-job-nested',
    h('td.first', h('b', { text: j.jobName || (j.state === 'idle' || j.state === 'starting' ? 'No job yet' : '—') }), jobReasonNode(j)),
    ...timingCells(j)));
  return [divider, ...jobs];
}

function runsTable(runs) {
  const head = ['Job', 'Waited', 'Took', 'Result'];
  const rows = runs.flatMap((r) => (r.jobs.length === 1 ? [singleJobRow(r)] : multiJobRows(r)));
  return h('div.table-wrap', h('table.t.stackable.run-jobs',
    h('thead', h('tr', head.map((t) => h('th', { scope: 'col', text: t })))),
    h('tbody', rows)));
}

function commitNode(c) {
  return h('div.run-commit',
    h('div.run-commit-head',
      h('code.run-commit-sha', c.url ? h('a', { href: c.url, target: '_blank', rel: 'noopener noreferrer', text: c.sha }) : c.sha),
      h('span.run-commit-msg', { text: c.message || '(no commit message)' })),
    runsTable(c.runs));
}

function groupNode(g) {
  const titleNode = g.url
    ? h('a.run-group-title', { href: g.url, target: '_blank', rel: 'noopener noreferrer', text: g.title })
    : h('span.run-group-title', { text: g.title });
  const kindPill = h('span.pill.run-group-kind', { class: g.kind === 'pr' ? 'run-group-kind-pr' : '', text: KIND_LABEL[g.kind] || g.kind });
  const header = h('div.run-group-head',
    dot(groupDotColor(g)),
    kindPill,
    titleNode,
    g.kind === 'pr' && g.branch ? h('span.help', { text: g.branch }) : null);
  const commits = g.commits.map(commitNode);
  const more = g.moreCommits ? h('p.help', { text: `${g.moreCommits} more commit${g.moreCommits === 1 ? '' : 's'}` }) : null;
  return h('div.run-group', header, h('div.run-commits.stack.s16', commits, more));
}

export function createRunsTree(load, { pageSize = 50, emptyHint = () => 'Push a commit or re-run a workflow on GitHub to see the first job land here.' } = {}) {
  const limit = pageSize;
  let tree = null;
  let error = '';

  const el = h('div.stack.s16');

  function render() {
    if (error && !tree) {
      replace(el, h('div.card.state', h('h2.title-md', { text: 'Runs did not load' }), h('p', { text: error })));
      return;
    }
    if (!tree) {
      replace(el, loading('Loading runs'));
      return;
    }
    const groups = tree.groups || [];
    const ungrouped = tree.ungrouped || [];
    if (!groups.length && !ungrouped.length) {
      replace(el, h('div.card.state',
        h('h2.title-md', { text: 'No runs yet' }),
        h('p', { text: emptyHint() })));
      return;
    }
    const parts = [];
    if (groups.length) parts.push(h('div.run-groups.stack.s24', groups.map(groupNode)));
    if (ungrouped.length) {
      parts.push(h('div.card.table-card',
        h('div.card-head', h('h2.title-md', { text: 'Not yet linked to a run' }),
          h('span.help', { text: 'Still loading commit and PR details, or no job has started yet.' })),
        jobsTable(ungrouped)));
    }
    replace(el, ...parts);
  }

  render();

  return {
    el,
    async refresh() {
      try {
        tree = await load(limit);
        error = '';
      } catch (ex) {
        if (ex && ex.status === 401) return;
        error = ex?.message || String(ex);
      }
      render();
    },
  };
}

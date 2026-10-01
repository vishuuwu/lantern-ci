// Runs tab: a flat PR/branch/scheduled -> commit -> workflow run -> job feed
// (docs/console/CONTRACT.md's GET .../runs). Every group and commit is shown
// at once -- a status dot carries the at-a-glance signal that collapsing
// used to, so there is nothing to expand and no state to track across polls.
import { h, replace } from './dom.js';
import { between, duration, parseTime, workflowFile } from './format.js';
import { jobResultPill, loading, pill } from './ui.js';
import { preview } from './events.js';

const KIND_LABEL = { pr: 'Pull request', branch: 'Branch', scheduled: 'Scheduled', manual: 'Manual' };

const CONCLUSIONS = {
  success: ['Passed', 'st-ready'],
  failure: ['Failed', 'st-attn'],
  cancelled: ['Cancelled', 'st-hosted'],
  skipped: ['Skipped', 'st-hosted'],
  timed_out: ['Timed out', 'st-attn'],
  action_required: ['Needs action', 'st-attn'],
};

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

function runStatusPill(run) {
  if (run.conclusion) {
    const [text, cls] = CONCLUSIONS[run.conclusion] || [run.conclusion, 'st-hosted'];
    return pill(text, cls);
  }
  if (run.status === 'in_progress') return pill('Running', 'st-check');
  if (run.status === 'queued') return pill('Queued', 'st-hosted');
  return pill('Resolving…', 'st-hosted');
}

function jobRow(r, { withWorkflow = false } = {}) {
  const created = parseTime(r.createdAt);
  const started = parseTime(r.startedAt);
  const finished = parseTime(r.finishedAt);
  const waited = started ? between(created, started) : null;
  const took = started ? (finished ? between(started, finished) : Date.now() - started) : null;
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
    withWorkflow ? h('td', { 'data-label': 'Workflow', text: workflowFile(r.workflowRef) || '—' }) : null,
    h('td.mono', { 'data-label': 'Runner', text: r.id }),
    h('td.num', { 'data-label': 'Waited', text: waited === null ? '—' : duration(waited) }),
    h('td.num', { 'data-label': 'Took', text: took === null ? '—' : duration(took) }),
    h('td', { 'data-label': 'Result', title: r.state === 'done' && !r.jobResult ? "The runner finished its job. The job's own result is on GitHub." : null }, result));
}

function jobsTable(jobs, { withWorkflow = false } = {}) {
  const head = ['Job', withWorkflow ? 'Workflow' : null, 'Runner', 'Waited', 'Took', 'Result'].filter(Boolean);
  return h('div.table-wrap', h('table.t.stackable',
    h('thead', h('tr', head.map((t) => h('th', { scope: 'col', text: t })))),
    h('tbody', jobs.map((j) => jobRow(j, { withWorkflow })))));
}

function workflowBlock(run) {
  return h('div.run-wf',
    h('div.run-wf-head.row.tight',
      dot(runDotColor(run)),
      h('b.mono', { text: run.workflow || 'Unknown workflow' }),
      runStatusPill(run),
      run.url ? h('a.help', { href: run.url, target: '_blank', rel: 'noopener noreferrer', text: 'View on GitHub' }) : null),
    jobsTable(run.jobs));
}

function commitNode(c) {
  return h('div.run-commit',
    h('div.run-commit-head',
      h('code.run-commit-sha', c.url ? h('a', { href: c.url, target: '_blank', rel: 'noopener noreferrer', text: c.sha }) : c.sha),
      h('span.run-commit-msg', { text: c.message || '(no commit message)' })),
    h('div.run-workflows.stack.s8', c.runs.map(workflowBlock)));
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
        jobsTable(ungrouped, { withWorkflow: true })));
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

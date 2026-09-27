// Renders preflight conditions and findings as the check list in design-v4
// (step 2 of the wizard and the Checks tab of a repository).
import { h, richText } from './dom.js';
import { pill } from './ui.js';
import { date, daysUntil, pick } from './format.js';

const TITLES = {
  CredentialValid: 'Token accepted',
  RepoAccessible: 'Repository reachable',
  PermissionsSufficient: 'Permissions',
  ActionsPolicyOK: 'Actions enabled, self-hosted runners allowed',
  WorkflowsCompatible: 'Workflows read',
  RunnerRegistered: 'Runners registered with GitHub',
  CanaryPassed: 'First job on Lantern',
  Healthy: 'Healthy',
};
const FAIL_TITLES = {
  CredentialValid: 'Token not accepted',
  RepoAccessible: 'Repository not reachable',
  WorkflowsCompatible: 'Workflows',
};
const ORDER = Object.keys(TITLES);
const PREVIEW_TYPES = new Set(['CredentialValid', 'RepoAccessible', 'PermissionsSufficient', 'ActionsPolicyOK', 'WorkflowsCompatible']);

// Findings that never block and only matter for an optional feature.
const OPTIONAL_CODES = new Set(['CutoverPermission']);

export function tokenSummary(token) {
  if (!token) return '';
  const kind = pick(token, 'kind', 'Kind');
  const exp = pick(token, 'expiresAt', 'ExpiresAt');
  const kinds = { 'fine-grained-pat': 'Fine-grained token', 'classic-pat': 'Classic token', app: 'GitHub App' };
  const parts = [kinds[kind] || (kind ? `${kind} token` : 'Token')];
  if (exp) {
    const n = daysUntil(exp);
    parts.push(`expires ${date(exp)}${n !== null && n >= 0 ? ` (${n} days)` : ''}`);
  } else if (kind && kind !== 'app') {
    parts.push('no expiry');
  }
  return parts.join(', ');
}

export function repoSummary(repo) {
  if (!repo) return '';
  const name = pick(repo, 'fullName', 'FullName');
  if (!name) return '';
  const vis = pick(repo, 'visibility', 'Visibility') || (pick(repo, 'private', 'Private') ? 'private' : 'public');
  const branch = pick(repo, 'defaultBranch', 'DefaultBranch');
  return [name, vis, branch ? `default branch ${branch}` : ''].filter(Boolean).join(' · ');
}

function condRow(c, extra, fix) {
  const st = c.status;
  const title = (st === 'False' && FAIL_TITLES[c.type]) || TITLES[c.type] || c.type;
  const [ico, glyph, p] = st === 'True'
    ? ['ok', '✓', pill('Passed', 'st-ready')]
    : st === 'False'
      ? ['bad', '✕', pill('Failed', 'st-attn')]
      : ['info', '…', pill('Not yet', 'st-hosted')];
  return h('div.chk',
    h(`span.ico.${ico}`, { 'aria-hidden': 'true', text: glyph }),
    h('div',
      h('h4', { text: title }),
      c.message && !sameText(c.message, title) ? h('p', richText(c.message)) : null,
      extra ? h('p', { text: extra }) : null,
      fix ? h('div.fix', h('b', { text: 'Fix: ' }), richText(fix)) : null),
    h('span', h('span.sr-only', { text: `${title}: ` }), p));
}

function findingRow(f) {
  const optional = OPTIONAL_CODES.has(f.code);
  const [ico, glyph, p] = f.severity === 'error'
    ? ['bad', '✕', pill('Blocking', 'st-attn')]
    : f.severity === 'warning'
      ? ['warn', '!', pill(optional ? 'Optional' : 'Warning', 'st-warn')]
      : ['info', 'i', pill('Note', 'st-hosted')];
  return h('div.chk',
    h(`span.ico.${ico}`, { 'aria-hidden': 'true', text: glyph }),
    h('div',
      h('h4', richText(f.message)),
      f.location ? h('p.loc', { text: f.location }) : null,
      f.fix ? h('div.fix', h('b', { text: 'Fix: ' }), richText(f.fix), optional ? ' Or continue without it.' : '') : null),
    p);
}

// renderChecks returns {el, passed, total, blocking, warnings}.
// opts.preview limits conditions to the onboarding ones; opts.token/opts.repo
// add the token and repository detail lines.
export function renderChecks(conditions = [], findings = [], opts = {}) {
  const conds = (conditions || [])
    .filter((c) => c.type !== 'Ready')
    .filter((c) => !opts.preview || PREVIEW_TYPES.has(c.type))
    .sort((a, b) => idx(a.type) - idx(b.type));
  const fs = findings || [];
  const used = new Set();
  const rows = [];
  for (const c of conds) {
    let extra = '';
    if (c.type === 'CredentialValid' && c.status === 'True') extra = tokenSummary(opts.token);
    if (c.type === 'RepoAccessible' && c.status === 'True') extra = repoSummary(opts.repo);
    // A failed condition usually has a finding that repeats its message
    // and adds the fix: show them as one row.
    const twin = c.status === 'False'
      ? fs.findIndex((f, i) => !used.has(i) && f.check === c.type && sameText(f.message, c.message))
      : -1;
    if (twin >= 0) used.add(twin);
    rows.push(condRow(c, extra && !String(c.message || '').includes(extra) ? extra : '', twin >= 0 ? fs[twin].fix : ''));
    fs.forEach((f, i) => {
      if (f.check === c.type && !used.has(i)) {
        rows.push(findingRow(f));
        used.add(i);
      }
    });
  }
  fs.forEach((f, i) => { if (!used.has(i)) rows.push(findingRow(f)); });
  const passed = conds.filter((c) => c.status === 'True').length;
  // A failed condition and its error findings count once.
  const failed = new Set(conds.filter((c) => c.status === 'False').map((c) => c.type));
  const blocking = failed.size + fs.filter((f) => f.severity === 'error' && !failed.has(f.check)).length;
  const warnings = fs.filter((f) => f.severity === 'warning').length;
  const el = rows.length
    ? h('div.checks', rows)
    : h('p.muted', { text: 'No checks have run yet.' });
  return { el, passed, total: conds.length, blocking, warnings };
}

function idx(t) {
  const i = ORDER.indexOf(t);
  return i < 0 ? ORDER.length : i;
}

function sameText(a, b) {
  const n = (x) => String(x || '').toLowerCase().replace(/[.\s]+$/, '').trim();
  return n(a) === n(b);
}

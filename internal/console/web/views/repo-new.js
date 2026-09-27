// Add-a-repository wizard: steps link → verify → jobs → review.
// State lives in memory only (module scope) so back/forward between steps
// keeps it; it is wiped after saving or cancelling. The token is kept only
// to send it with the final save and is never rendered back.
import { h, replace, richText, uid } from '../lib/dom.js';
import { api } from '../lib/api.js';
import { renderChecks, tokenSummary } from '../lib/checks.js';
import { createJobSelector, jobLabel, newJobsCard, summaryParts } from '../lib/jobs.js';
import { banner, busy, pill } from '../lib/ui.js';

const STEPS = [
  ['link', 'Link and token'],
  ['verify', 'Verify access'],
  ['jobs', 'Choose CI jobs'],
  ['review', 'Review'],
];

const NAME_RE = /^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$/;

let state = fresh();
function fresh() {
  return {
    url: '', parsed: null, name: '', nameEdited: false,
    auth: 'token', token: '', credentialRef: '',
    // labelsEdited: the user typed the labels. Otherwise they are only a
    // suggestion and every check lets Lantern infer them from the workflows
    // again (a first check that couldn't read them suggests defaults).
    preview: null, labels: [], labelsEdited: false,
    jobs: null, // saved selection: {spec, ignore, hostedTicked}
  };
}

// parseGitHub accepts https/http URLs (any path below the repo), ssh
// (git@github.com:o/r.git, ssh://git@github.com/o/r), "github.com/o/r" and "o/r".
export function parseGitHub(input) {
  let s = String(input || '').trim();
  if (!s) return null;
  s = s.replace(/^git\+/, '');
  let m = s.match(/^[\w.-]+@github\.com:([^/\s]+)\/([^/\s]+?)(?:\.git)?\/?$/i);
  if (!m) m = s.match(/^(?:(?:https?|ssh|git):\/\/)?(?:[\w.-]+@)?(?:www\.)?github\.com[:/]([^/\s?#]+)\/([^/\s?#]+?)(?:\.git)?(?:[/?#].*)?$/i);
  if (!m) m = s.match(/^([A-Za-z0-9](?:[A-Za-z0-9-]*[A-Za-z0-9])?)\/([A-Za-z0-9._-]+?)(?:\.git)?$/);
  if (!m) return null;
  const owner = m[1];
  const repo = m[2];
  if (!/^[A-Za-z0-9-]+$/.test(owner) || !/^[A-Za-z0-9._-]+$/.test(repo) || repo === '.' || repo === '..') return null;
  return { owner, repo, full: `${owner}/${repo}` };
}

export function suggestName(repo) {
  return String(repo || '').toLowerCase().replace(/[^a-z0-9-]+/g, '-').replace(/^-+|-+$/g, '').slice(0, 63).replace(/-+$/, '');
}

function stepper(active) {
  const ai = STEPS.findIndex(([k]) => k === active);
  return h('ol.stepper', { 'aria-label': 'Steps' }, STEPS.map(([k, label], i) => {
    const cls = i < ai ? '.done' : i === ai ? '.on' : '';
    return h(`li${cls}`, { 'aria-current': i === ai ? 'step' : null },
      h('b', { 'aria-hidden': 'true', text: i < ai ? '✓' : String(i + 1) }),
      i < ai ? h('span.sr-only', { text: 'Done: ' }) : null, label);
  }));
}

function head(title, active) {
  return h('div.stack.s16', h('h1.display-md', { text: title }), stepper(active));
}

function go(ctx, step) {
  ctx.navigate(step === 'link' ? '/repos/new' : `/repos/new?step=${step}`);
}

export async function mount(root, ctx) {
  let step = ctx.query.get('step') || 'link';
  if (!STEPS.some(([k]) => k === step)) step = 'link';
  if (step !== 'link' && !state.preview) {
    ctx.navigate('/repos/new', { replace: true });
    return {};
  }
  const page = h('div.page');
  replace(root, page);
  const titles = { link: 'Add a repository', verify: 'Verify access', jobs: 'Choose CI jobs', review: 'Review and save' };
  ctx.setTitle(titles[step]);
  if (step === 'link') await stepLink(page, ctx);
  if (step === 'verify') stepVerify(page, ctx);
  if (step === 'jobs') stepJobs(page, ctx);
  if (step === 'review') stepReview(page, ctx);
  return {};
}

async function runPreview(labels) {
  const body = { url: state.parsed.full, labels: labels || [] };
  if (state.auth === 'saved') body.credentialRef = state.credentialRef;
  else body.token = state.token;
  const res = await api.preview(body);
  state.preview = res;
  if (!labels || !labels.length) state.labels = res.suggestedLabels || [];
  if (!state.nameEdited && res.suggestedName) state.name = res.suggestedName;
  return res;
}

// ---------- step 1: link and token ----------

async function stepLink(page, ctx) {
  const err = h('div');
  const urlIn = h('input.input', { id: 'f-url', type: 'url', inputmode: 'url', autocomplete: 'off', spellcheck: 'false', value: state.url, placeholder: 'https://github.com/owner/repo', 'aria-describedby': 'f-url-parsed' });
  const parsedOut = h('span.parsed', { id: 'f-url-parsed' });
  const nameIn = h('input.input', { id: 'f-name', autocomplete: 'off', spellcheck: 'false', value: state.name, 'aria-describedby': 'f-name-help' });
  const nameErr = h('span.err-text', { hidden: true, text: 'Use lowercase letters, numbers and dashes (at most 63).' });
  const tokIn = h('input.input', { id: 'f-tok', type: 'password', autocomplete: 'off', spellcheck: 'false', placeholder: 'github_pat_…', 'aria-describedby': 'f-tok-help' });
  const tokHelp = h('span.help', { id: 'f-tok-help' }, state.token
    ? 'A token is already entered for this setup. Paste a new one only to replace it.'
    : 'Stored encrypted on this host. It is never shown again, not even to you.');
  const credSel = h('select.input', { id: 'f-cred' });
  const credHelp = h('span.help', { text: 'A token saved earlier with lanternctl creds set or for another repository.' });
  const guideSlot = h('div');

  let creds = [];
  try { creds = (await api.credentials()) || []; } catch (e) { if (e.status === 401) return; }
  replace(credSel, creds.length
    ? creds.map((c) => h('option', { value: c, text: c, selected: c === state.credentialRef }))
    : h('option', { value: '', text: 'No saved tokens yet' }));
  credSel.disabled = !creds.length;

  const tokField = h('div.field', h('label.label', { for: 'f-tok', text: 'Access token' }), tokIn, tokHelp);
  const credField = h('div.field', h('label.label', { for: 'f-cred', text: 'Saved token' }), credSel, credHelp);

  const segBtns = [
    ['token', 'Access token', false],
    ['app', 'GitHub App', true],
    ['saved', 'Saved token', false],
  ].map(([val, text, soon]) => h('button', {
    type: 'button', role: 'radio', 'aria-checked': String(state.auth === val), dataset: { val },
    disabled: soon, tabindex: state.auth === val ? '0' : '-1',
  }, text, soon ? h('span.soon', { text: 'coming soon' }) : null));
  const seg = h('div.seg', { role: 'radiogroup', 'aria-labelledby': 'f-auth-label' }, segBtns);

  function setAuth(val) {
    state.auth = val;
    segBtns.forEach((b) => {
      const on = b.dataset.val === val;
      b.setAttribute('aria-checked', String(on));
      b.tabIndex = on ? 0 : -1;
    });
    tokField.hidden = val !== 'token';
    credField.hidden = val !== 'saved';
    guideSlot.hidden = val !== 'token';
  }
  segBtns.forEach((b) => b.addEventListener('click', () => setAuth(b.dataset.val)));
  seg.addEventListener('keydown', (e) => {
    if (!['ArrowLeft', 'ArrowRight', 'ArrowUp', 'ArrowDown'].includes(e.key)) return;
    e.preventDefault();
    const enabled = segBtns.filter((b) => !b.disabled);
    let i = enabled.findIndex((b) => b.dataset.val === state.auth);
    i = (i + (e.key === 'ArrowLeft' || e.key === 'ArrowUp' ? -1 : 1) + enabled.length) % enabled.length;
    setAuth(enabled[i].dataset.val);
    enabled[i].focus();
  });

  function onUrl() {
    state.url = urlIn.value;
    const p = parseGitHub(urlIn.value);
    state.parsed = p;
    if (p) {
      urlIn.removeAttribute('aria-invalid');
      replace(parsedOut, pill(`${p.owner} / ${p.repo}`), 'Owner and name read from the link. Any GitHub URL for the repo works.');
      if (!state.nameEdited) {
        state.name = suggestName(p.repo);
        nameIn.value = state.name;
      }
    } else if (urlIn.value.trim()) {
      replace(parsedOut, h('span.err-text', { text: 'That doesn\'t look like a GitHub repository. Try https://github.com/owner/repo or owner/repo.' }));
    } else {
      replace(parsedOut, h('span.help', { text: 'Any GitHub link to the repository works, including git@github.com:owner/repo.git.' }));
    }
    replace(guideSlot, ghGuide(p));
  }
  urlIn.addEventListener('input', onUrl);
  nameIn.addEventListener('input', () => {
    state.name = nameIn.value.trim();
    state.nameEdited = true;
    const ok = !state.name || NAME_RE.test(state.name);
    nameErr.hidden = ok;
    if (ok) nameIn.removeAttribute('aria-invalid'); else nameIn.setAttribute('aria-invalid', 'true');
  });
  credSel.addEventListener('change', () => { state.credentialRef = credSel.value; });
  if (!state.credentialRef && creds.length) state.credentialRef = creds[0];

  const verifyBtn = h('button.btn.btn-primary', { type: 'submit', text: 'Verify access' });
  const progress = h('span.help', { role: 'status' });
  const form = h('form.stack.s24', { novalidate: true },
    err,
    h('div.field', h('label.label', { for: 'f-url', text: 'Repository link' }), urlIn, parsedOut),
    h('div.field', h('span.label', { id: 'f-auth-label', text: 'How Lantern signs in to GitHub' }), seg,
      h('span.help', { text: 'A GitHub App suits organisations with many repos. An access token is quickest for one repo.' })),
    tokField, credField,
    h('div.field', h('label.label', { for: 'f-name', text: 'Name in Lantern' }), nameIn,
      h('span.help', { id: 'f-name-help' }, 'Lowercase letters, numbers and dashes. Used in runner names like ', h('code', { text: `lnt-${state.name || 'billy'}-3fa2c1d0` }), '.'),
      nameErr),
    h('div.row', verifyBtn, h('a.btn.btn-text', { href: '/repos', text: 'Cancel', onclick: () => { state = fresh(); } }), progress));

  form.addEventListener('submit', async (e) => {
    e.preventDefault();
    replace(err);
    const problems = [];
    if (!state.parsed) { problems.push('Paste a GitHub repository link.'); urlIn.setAttribute('aria-invalid', 'true'); }
    const tokenValue = tokIn.value.trim();
    if (state.auth === 'token' && !tokenValue && !state.token) { problems.push('Paste the access token you created on GitHub.'); tokIn.setAttribute('aria-invalid', 'true'); }
    if (state.auth === 'saved' && !state.credentialRef) problems.push('Choose a saved token, or use an access token.');
    if (!NAME_RE.test(state.name || '')) { problems.push('Choose a name: lowercase letters, numbers and dashes.'); nameIn.setAttribute('aria-invalid', 'true'); }
    if (problems.length) {
      replace(err, banner('err', problems.join(' ')));
      return;
    }
    if (tokenValue) state.token = tokenValue;
    tokIn.removeAttribute('aria-invalid');
    await busy(verifyBtn, async () => {
      progress.textContent = 'Checking the token and reading workflows…';
      try {
        // A new link or token invalidates any earlier job choice.
        state.jobs = null;
        await runPreview(state.labelsEdited && state.preview && state.preview.github === state.parsed.full ? state.labels : []);
        tokIn.value = '';
        go(ctx, 'verify');
      } catch (ex) {
        progress.textContent = '';
        if (ex.status === 401) return;
        replace(err, banner('err', ex.message));
      }
    });
  });

  replace(page, head('Add a repository', 'link'),
    h('div.wz', form, guideSlot));
  setAuth(state.auth);
  onUrl();
  (state.parsed ? tokIn : urlIn).focus();
}

// ghGuide is the GitHub-styled token guide (scoped .gh CSS), prefilled with
// the parsed owner/repo; the token name is lantern-<repo>.
function ghGuide(p) {
  const owner = p ? p.owner : 'owner';
  const repo = p ? p.repo : 'repo';
  const tokName = `lantern-${suggestName(p ? p.repo : 'repo') || 'repo'}`;
  const perm = (name, desc, sel, set = true) => h('div.grow2',
    h('span', h('b', { text: name }), desc ? [h('br'), h('span.d', desc)] : null),
    h(`span.sel${set ? '.set' : ''}`, { text: sel }));
  return h('aside.gh', { 'aria-label': 'How to create a GitHub token' },
    h('div.gh-head', h('b', { text: 'Create a fine-grained token on GitHub' }), h('span.gh-time', { text: 'about 2 minutes' })),
    h('div.gh-body',
      h('div.crumbs', 'Settings / Developer settings / Personal access tokens / ', h('b', { text: 'Fine-grained tokens' })),
      h('ol',
        h('li', 'Open ',
          h('a', { href: 'https://github.com/settings/personal-access-tokens/new', target: '_blank', rel: 'noopener noreferrer', text: 'github.com/settings/personal-access-tokens/new' }),
          ', or click your avatar › ', h('b', { text: 'Settings' }), ' › ', h('b', { text: 'Developer settings' }), ' › ',
          h('b', { text: 'Fine-grained tokens' }), ' › ', h('span.gbtn.green', { text: 'Generate new token' })),
        h('li', h('b', { text: 'Token name' }), ' ', h('span.gfield', { text: tokName }), h('br'),
          h('b', { text: 'Expiration' }), ' ', h('span.gfield.fit', { text: '90 days' }), ' ', h('span.gsub', { text: 'Lantern warns 7 days before.' })),
        h('li', h('b', { text: 'Resource owner' }), ' ', h('span.gfield.fit', { text: owner }), ' — the account that owns the repo, not you.'),
        h('li', h('b', { text: 'Repository access' }),
          h('div.radio.first', h('i'), 'All repositories'),
          h('div.radio', h('i.on'), h('b', { text: 'Only select repositories' }), ' → ', h('span.gfield.fit', { text: `${owner}/${repo}` }))),
        h('li', h('b', { text: 'Permissions' }), ' › Repository permissions. Set exactly these:',
          h('div.gbox',
            perm('Actions', 'read workflow runs', 'Read-only'),
            perm('Administration', 'register runners for this repo', 'Read and write'),
            perm('Contents', ['read ', h('code', { text: '.github/workflows' })], 'Read-only'),
            perm('Metadata', null, 'Read-only · mandatory', false),
            perm('Variables', 'switch jobs from GitHub-hosted (optional)', 'Read and write'))),
        h('li', h('span.gbtn.green', { text: 'Generate token' }), ' then copy it (', h('span.gbtn.plain', { text: 'Copy' }), '). GitHub shows it only once.')),
      h('div.note', h('b', { text: 'Organisation repos:' }), ` if ${owner} requires approval for fine-grained tokens, an owner approves it under `,
        h('b', { text: 'Organization settings › Personal access tokens › Pending requests' }), '. Until then, Lantern reports "repository not found".')));
}

// ---------- step 2: verify ----------

function stepVerify(page, ctx) {
  const pv = state.preview;
  const err = h('div');
  const checks = renderChecks(pv.conditions, pv.findings, { preview: true, token: pv.token, repo: pv.repo });
  const cardSlot = h('div.card', checks.el);
  const summarySlot = h('div');
  const again = h('button.btn.btn-secondary.btn-sm', { type: 'button', text: 'Run checks again' });

  function drawSummary(c) {
    const ok = c.blocking === 0;
    const cont = h('button.btn.btn-on-color', { type: 'button', text: 'Continue to CI jobs', disabled: !ok, onclick: () => go(ctx, 'jobs') });
    const detail = ok
      ? `${c.passed} of ${c.total} checks passed.${c.warnings ? ` ${c.warnings === 1 ? "The warning doesn't" : "The warnings don't"} block anything.` : ''}`
      : `${c.blocking === 1 ? 'One check needs' : `${c.blocking} checks need`} fixing on GitHub before Lantern can run jobs here.`;
    replace(summarySlot, h(`div.fcard${ok ? '.f-teal' : '.f-brick'}`,
      h('h3.title-md', { text: ok ? 'Access is good' : 'Access needs fixing' }),
      h('p.body-sm.soft', { text: detail }),
      cont));
  }
  drawSummary(checks);

  again.addEventListener('click', () => busy(again, async () => {
    replace(err);
    try {
      await runPreview(state.labelsEdited ? state.labels : []);
      state.jobs = null;
      const c = renderChecks(state.preview.conditions, state.preview.findings, { preview: true, token: state.preview.token, repo: state.preview.repo });
      replace(cardSlot, c.el);
      drawSummary(c);
      replace(err, banner('ok', 'Checks ran again.'));
    } catch (ex) {
      if (ex.status !== 401) replace(err, banner('err', ex.message));
    }
  }));

  replace(page, head(`Verify access to ${pv.github || state.parsed.full}`, 'verify'),
    err,
    h('div.split', cardSlot,
      h('div.stack',
        summarySlot,
        h('div.card-cream.stack',
          h('h3.title-sm', { text: 'Re-check after fixing on GitHub' }),
          h('p.body-sm', { text: "Edits to the token apply immediately; you don't need a new one." }),
          h('div.row', again, h('a.btn.btn-text.btn-sm', { href: '/repos/new', text: 'Back to link and token' }))))));
}

// ---------- step 3: jobs ----------

function stepJobs(page, ctx) {
  const pv = state.preview;
  const saved = state.jobs;
  const sum = h('span.row');
  const sel = createJobSelector({
    jobs: pv.jobs || [],
    run: saved ? saved.spec.run : [],
    known: saved ? saved.spec.known : [],
    newJobs: saved ? saved.spec.newJobs : 'auto',
    ignoreJobs: saved ? saved.ignore : [],
    hostedTicked: saved ? saved.hostedTicked : [],
    defaultChoice: saved ? 'later' : 'elsewhere',
    onChange: (c) => replace(sum, summaryParts(c)),
  });
  const nj = newJobsCard(saved ? saved.spec.newJobs : 'auto');
  replace(sum, summaryParts(sel.counts()));

  const err = h('div');
  const labelsCard = h('div.card.stack');
  function drawLabels(editing) {
    const lbls = state.labels;
    if (!editing) {
      replace(labelsCard,
        h('h3.title-sm', { text: 'Runner labels' }),
        h('p.body-sm', 'Lantern registers these. Jobs whose ', h('code', { text: 'runs-on' }), ' matches get offered to it.'),
        h('div.row.tight', lbls.map((l) => pill(l)),
          h('button.btn.btn-text.btn-sm', { type: 'button', text: 'Edit', 'aria-label': 'Edit runner labels', onclick: () => drawLabels(true) })));
      return;
    }
    const id = uid('labels');
    const input = h('input.input', { id, value: lbls.join(', '), autocomplete: 'off', spellcheck: 'false', 'aria-describedby': `${id}-help` });
    const apply = h('button.btn.btn-primary.btn-sm', { type: 'submit', text: 'Apply' });
    const form = h('form.stack', { novalidate: true },
      h('h3.title-sm', { text: 'Runner labels' }),
      h('label.label', { for: id, text: 'Labels, separated by commas' }),
      input,
      h('span.help', { id: `${id}-help`, text: 'Lantern reads the workflows again to see which jobs these labels match. Leave empty to let Lantern infer them.' }),
      h('div.row', apply, h('button.btn.btn-text.btn-sm', { type: 'button', text: 'Cancel', onclick: () => drawLabels(false) })));
    form.addEventListener('submit', (e) => {
      e.preventDefault();
      const next = input.value.split(/[\s,]+/).map((s) => s.trim()).filter(Boolean);
      busy(apply, async () => {
        replace(err);
        try {
          await runPreview(next);
          state.labelsEdited = next.length > 0;
          if (next.length) state.labels = next;
          state.jobs = null;
          ctx.rerender();
        } catch (ex) {
          if (ex.status !== 401) replace(err, banner('err', ex.message));
        }
      });
    });
    replace(labelsCard, form);
    input.focus();
  }
  drawLabels(false);

  const cont = h('button.btn.btn-on-color.btn-sm', { type: 'button', text: 'Continue to review' });
  cont.addEventListener('click', () => {
    state.jobs = { spec: sel.jobsSpec(nj.value()), ignore: sel.mergeIgnore([]), hostedTicked: [...sel.hostedTicked()], hosted: sel.hosted() };
    go(ctx, 'review');
  });

  replace(page, head('Choose which CI jobs Lantern runs', 'jobs'),
    err,
    h('div.split',
      h('div', sel.el),
      h('div.stack.sticky-side',
        labelsCard,
        nj.el,
        h('div.card-cream.stack',
          h('h3.title-sm', { text: 'What an untick means' }),
          h('p.body-sm', { text: "Lantern won't pick that job up. It stays in GitHub's queue for another runner with the same label, which lets you move jobs over one by one." })))),
    h('div.sumbar', { role: 'region', 'aria-label': 'Selection summary' },
      h('span.row', { 'aria-live': 'polite' }, sum),
      h('span.grow'),
      h('a.btn.btn-text.on-dark.btn-sm', { href: '/repos/new?step=verify', text: 'Back' }),
      cont));
}

// ---------- step 4: review ----------

function buildRepository(suspend) {
  const pv = state.preview;
  const spec = {
    github: pv.github || state.parsed.full,
    credentialRef: state.auth === 'saved' ? state.credentialRef : `${state.name}-token`,
    labels: state.labels,
    jobs: state.jobs ? state.jobs.spec : { newJobs: 'auto' },
  };
  const ignore = state.jobs ? state.jobs.ignore : [];
  if (ignore.length) spec.ignoreJobs = ignore;
  if (suspend) spec.suspend = true;
  return { apiVersion: 'lantern.dev/v1alpha1', kind: 'Repository', metadata: { name: state.name }, spec };
}

// yaml renders the Repository record the way lanternctl prints it.
export function toYAML(repo) {
  const s = repo.spec;
  const out = [
    `apiVersion: ${repo.apiVersion}`,
    `kind: ${repo.kind}`,
    'metadata:',
    `  name: ${repo.metadata.name}`,
    'spec:',
    `  github: ${s.github}`,
    `  credentialRef: ${s.credentialRef}`,
    `  labels: [${(s.labels || []).map(q).join(', ')}]`,
  ];
  if (s.suspend) out.push('  suspend: true');
  out.push('  jobs:', `    newJobs: ${s.jobs.newJobs || 'auto'}${s.jobs.newJobs === 'manual' ? '' : '        # or: manual'}`);
  const list = (key, items, indent) => {
    if (!items || !items.length) return;
    out.push(`${indent}${key}:`);
    items.forEach((i) => out.push(`${indent}- ${q(i)}`));
  };
  list('run', s.jobs.run, '    ');
  list('known', s.jobs.known, '    ');
  list('ignoreJobs', s.ignoreJobs, '  ');
  return out.join('\n');
}

function q(v) {
  const s = String(v);
  return /^[A-Za-z0-9._\-/:]+$/.test(s) && !/^(true|false|null|yes|no|on|off|~)$/i.test(s) && !/:\s|:$/.test(s) ? s : JSON.stringify(s);
}

function stepReview(page, ctx) {
  const pv = state.preview;
  if (!state.jobs) {
    ctx.navigate('/repos/new?step=jobs', { replace: true });
    return;
  }
  const jobs = pv.jobs || [];
  const run = new Set(state.jobs.spec.run);
  const onLantern = jobs.filter((j) => run.has(j.key));
  const elsewhere = jobs.filter((j) => state.jobs.ignore.includes(j.key));
  const hosted = state.jobs.hosted || [];
  const signIn = state.auth === 'saved'
    ? `Saved token ${state.credentialRef}`
    : tokenSummary(pv.token) || 'Access token';
  const list = (js) => (js.length ? js.map(jobLabel).join(', ') : 'None');
  const nonDefault = state.labels.filter((l) => l !== 'self-hosted' && l !== 'lantern');

  const err = h('div');
  const startBtn = h('button.btn.btn-on-color', { type: 'button', text: 'Save and start' });
  const laterBtn = h('button.btn.btn-text.on-dark', { type: 'button', text: 'Save, start later' });

  async function save(btn, suspend) {
    replace(err);
    await busy(btn, async () => {
      try {
        const repo = buildRepository(suspend);
        const res = await api.saveRepository(repo, state.auth === 'token' ? state.token : undefined);
        const name = (res && res.repository && res.repository.metadata && res.repository.metadata.name) || repo.metadata.name;
        state = fresh();
        ctx.navigate(`/repos/${encodeURIComponent(name)}`, { replace: true });
      } catch (ex) {
        if (ex.status !== 401) replace(err, banner('err', `Not saved: ${ex.message}`));
      }
    });
  }
  startBtn.addEventListener('click', () => save(startBtn, false));
  laterBtn.addEventListener('click', () => save(laterBtn, true));

  const kv = h('dl.kv',
    h('dt', { text: 'Repository' }), h('dd', `${pv.github} · saved as `, h('code', { text: state.name })),
    h('dt', { text: 'Signs in with' }), h('dd', { text: signIn }),
    h('dt', { text: 'Runner labels' }), h('dd', { text: state.labels.join(', ') }),
    h('dt', { text: 'Jobs on Lantern' }), h('dd', { text: list(onLantern) }),
    hosted.length ? [h('dt', { text: 'Moving from GitHub' }), h('dd', { text: `${list(hosted)} (after you commit the runs-on change)` })] : null,
    h('dt', { text: 'Handled elsewhere' }), h('dd', { text: list(elsewhere) }),
    h('dt', { text: 'Size per job' }), h('dd', { text: 'Default profile' }),
    h('dt', { text: 'New jobs later' }), h('dd', { text: state.jobs.spec.newJobs === 'manual' ? 'Wait until I tick them' : 'Run on Lantern automatically' }),
    h('dt', { text: 'At most in parallel' }), h('dd', { text: 'Daemon default' }),
    h('dt', { text: 'Warm cache' }), h('dd', { text: 'On · Docker layers and package caches kept between jobs' }));

  const yaml = h('pre.yaml', { text: toYAML(buildRepository(false)) });

  replace(page, head('Review and save', 'review'),
    err,
    h('div.split',
      h('div.stack.s16',
        h('div.card', kv),
        h('details.card',
          h('summary.title-sm', 'Saved as a Repository record (same as ', h('code', { text: `lanternctl get repo ${state.name} -o yaml` }), ')'),
          yaml),
        h('div.row', h('a.btn.btn-secondary.btn-sm', { href: '/repos/new?step=jobs', text: 'Back to CI jobs' }))),
      h('div.stack',
        h('div.fcard.f-teal',
          h('h3.title-md', { text: 'Ready to start' }),
          h('p.body-sm.soft', { text: 'After saving, Lantern registers its runners with GitHub and waits for the first job. Push a commit or re-run a workflow to see it land here.' }),
          startBtn, laterBtn),
        nonDefault.length ? h('div.card-cream.stack',
          h('h3.title-sm', 'Old runners still on ', h('code', { text: nonDefault.join(', ') }), '?'),
          h('p.body-sm', { text: 'They keep taking jobs alongside Lantern until you switch them off. Nothing breaks either way.' })) : null,
        hosted.length ? h('div.card-cream.stack',
          h('h3.title-sm', { text: 'Commit the runs-on change' }),
          hosted.map((j) => h('div.stack.s8', h('span.body-sm', richText(`\`${j.workflow}\` › ${j.name || j.jobID}`)), j.snippet ? h('pre.yaml.snippet', { text: j.snippet }) : null))) : null)));
}

// Shared UI pieces: pills, states, dialogs, button busy state.
import { h, uid } from './dom.js';
import { daysUntil, parseTime } from './format.js';

export function pill(text, cls = '', dot = false) {
  return h(`span.pill${cls ? `.${cls}` : ''}`, dot ? h('span.dot', { 'aria-hidden': 'true' }) : null, text);
}

// Phase → pill, per design-v4 (Ready, Checking, Needs attention, Degraded, Paused).
const PHASES = {
  Ready: ['Ready', 'st-ready'],
  Pending: ['Checking', 'st-check'],
  Blocked: ['Needs attention', 'st-attn'],
  Degraded: ['Degraded', 'st-warn'],
  Suspended: ['Paused', 'st-paused'],
  Deleting: ['Deleting', 'st-paused'],
};

export function phaseInfo(repo) {
  const phase = repo?.status?.phase || (repo?.spec?.suspend ? 'Suspended' : 'Pending');
  const [text, cls] = PHASES[phase] || [phase || 'Unknown', 'st-hosted'];
  return { phase, text, cls };
}

export function phasePill(repo) {
  const { text, cls } = phaseInfo(repo);
  return pill(text, cls, true);
}

// GitHub's job conclusion (RunnerRecord.jobResult, lower case) → pill.
const JOB_RESULTS = {
  succeeded: ['Passed', 'st-ready'],
  failed: ['Failed', 'st-attn'],
  canceled: ['Cancelled', 'st-hosted'],
  cancelled: ['Cancelled', 'st-hosted'],
  skipped: ['Skipped', 'st-hosted'],
};

// jobResultPill returns the pill for a runner's job result, or null when
// the result is not known (yet) so callers fall back to the runner state.
export function jobResultPill(runner) {
  const res = JOB_RESULTS[runner?.jobResult];
  return res ? pill(res[0], res[1]) : null;
}

// jobCounts: how many compatible jobs Lantern takes, out of all jobs.
export function jobCounts(repo) {
  const jobs = repo?.status?.jobs || [];
  const spec = repo?.spec?.jobs || {};
  const run = new Set(spec.run || []);
  const known = new Set(spec.known || []);
  const legacy = run.size === 0 && known.size === 0;
  const auto = (spec.newJobs || 'auto') !== 'manual';
  let on = 0;
  for (const j of jobs) {
    if (j.class !== 'lantern') continue;
    if (legacy || run.has(j.key) || (!known.has(j.key) && auto)) on += 1;
  }
  return { on, total: jobs.length };
}

export function tokenNeedsYou(repo) {
  const n = daysUntil(repo?.status?.tokenExpiresAt);
  return n !== null && n < 7;
}

export function lanternArt(small = false) {
  return h(`div.hero-art${small ? '.small' : ''}`, { 'aria-hidden': 'true' },
    h('div.clay.hill1'), h('div.clay.hill2'), h('div.clay.pebble'), h('div.clay.pebble2'),
    h('div.lantern', h('div.ring'), h('div.cap'), h('div.body'), h('div.window')));
}

export function loading(label = 'Loading') {
  return h('div.stack.s16', { 'aria-busy': 'true', role: 'status' },
    h('span.sr-only', { text: label }),
    h('div.skeleton.line'), h('div.skeleton'), h('div.skeleton.tall'));
}

export function errorState(err, retry) {
  return h('div.card.state', { role: 'alert' },
    h('h2.title-md', { text: 'Something went wrong' }),
    h('p', { text: err?.message || String(err) }),
    retry ? h('button.btn.btn-secondary.btn-sm', { type: 'button', onclick: retry, text: 'Try again' }) : null);
}

export function banner(kind, text, ...extra) {
  return h(`div.banner.${kind}`, { role: kind === 'err' ? 'alert' : 'status' }, h('span', { text }), ...extra);
}

export function emptyState(title, body, action) {
  return h('div.card.empty',
    lanternArt(true),
    h('div.stack', h('h2.title-lg', { text: title }), h('p.muted', { text: body }), action || null));
}

// busy runs fn while the button shows a spinner and is disabled.
export async function busy(btn, fn) {
  if (!btn) return fn();
  const prev = btn.disabled;
  btn.disabled = true;
  btn.classList.add('busy');
  btn.setAttribute('aria-busy', 'true');
  try {
    return await fn();
  } finally {
    btn.disabled = prev;
    btn.classList.remove('busy');
    btn.removeAttribute('aria-busy');
  }
}

export function announce(msg) {
  const el = document.getElementById('toast');
  if (!el) return;
  el.textContent = '';
  setTimeout(() => { el.textContent = msg; }, 30);
}

// confirmDialog shows an in-page modal. With `typed`, the confirm button stays
// disabled until the user types that exact text. Resolves true/false.
export function confirmDialog({ title, body, confirmText = 'Confirm', danger = false, typed = '' }) {
  return new Promise((resolve) => {
    const titleId = uid('dlg');
    let input = null;
    const ok = h(`button.btn.btn-sm${danger ? '.btn-danger' : '.btn-primary'}`, { type: 'submit', value: 'ok', text: confirmText });
    const cancel = h('button.btn.btn-secondary.btn-sm', { type: 'button', text: 'Cancel' });
    const parts = [h('h2.title-md', { id: titleId, text: title })];
    if (body) parts.push(typeof body === 'string' ? h('p.body-sm', { text: body }) : body);
    if (typed) {
      const inputId = uid('typed');
      input = h('input.input', { id: inputId, autocomplete: 'off', spellcheck: 'false' });
      parts.push(h('div.field', h('label.label', { for: inputId }, 'Type ', h('code', { text: typed }), ' to confirm'), input));
      ok.disabled = true;
      input.addEventListener('input', () => { ok.disabled = input.value.trim() !== typed; });
    }
    const form = h('form', { method: 'dialog' }, ...parts, h('div.row', cancel, ok));
    const dlg = h('dialog.dlg', { 'aria-labelledby': titleId }, form);
    let result = false;
    form.addEventListener('submit', (e) => {
      e.preventDefault();
      if (typed && input.value.trim() !== typed) return;
      result = true;
      dlg.close();
    });
    cancel.addEventListener('click', () => dlg.close());
    dlg.addEventListener('close', () => { dlg.remove(); resolve(result); });
    document.body.appendChild(dlg);
    dlg.showModal();
    (input || cancel).focus();
  });
}

export function isRecent(t, ms) {
  const d = parseTime(t);
  return d ? Date.now() - d.getTime() < ms : false;
}

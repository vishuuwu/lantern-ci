// Settings: access tokens (list, replace), host capacity (read-only), sign out.
import { h, replace, uid } from '../lib/dom.js';
import { api } from '../lib/api.js';
import { bytes, date, daysUntil, expiry, gib, relative } from '../lib/format.js';
import { banner, busy, errorState, loading, pill } from '../lib/ui.js';

export async function mount(root, ctx) {
  const page = h('div.page', loading('Loading settings'));
  replace(root, page);
  let data;
  try {
    const [status, repos, creds] = await Promise.all([api.status(), api.repositories(), api.credentials()]);
    data = { status: status || {}, repos: repos || [], creds: creds || [] };
  } catch (err) {
    if (err.status === 401) return {};
    replace(page, errorState(err, () => ctx.rerender()));
    return {};
  }

  const tokensSlot = h('div.card.table-card');
  function drawTokens() {
    const byRef = new Map();
    for (const r of data.repos) {
      const ref = r.spec?.credentialRef || '';
      if (!byRef.has(ref)) byRef.set(ref, []);
      byRef.get(ref).push(r);
    }
    const rows = [];
    for (const ref of data.creds) {
      const users = byRef.get(ref) || [];
      rows.push(tokenRow(ref, users));
    }
    // refs referenced by repos but missing from the store
    for (const [ref, users] of byRef) {
      if (ref && !data.creds.includes(ref)) rows.push(tokenRow(ref, users, true));
    }
    replace(tokensSlot,
      h('div.card-head', h('h2.title-md', { text: 'Access tokens' })),
      rows.length
        ? h('div.table-wrap', h('table.t.stackable',
          h('thead', h('tr', ['Token', 'Used by', 'Expires', ''].map((t) => h('th', { scope: 'col', text: t })))),
          h('tbody', rows)))
        : h('p.body-sm.muted.state', { text: 'No tokens saved yet. Adding a repository saves its token here.' }));
  }

  function tokenRow(ref, users, missing = false) {
    const exp = users.map((u) => u.status?.tokenExpiresAt).find(Boolean);
    const n = daysUntil(exp);
    const cells = h('tr',
      h('td.first', h('code', { text: ref }), missing ? h('span.help.warn-text', { text: 'Not in the credential store' }) : null),
      h('td', { 'data-label': 'Used by' }, users.length
        ? users.map((u, i) => [i ? ', ' : '', h('a', { href: `/repos/${encodeURIComponent(u.metadata.name)}`, text: u.metadata.name })])
        : h('span.muted', { text: 'Not used' })),
      h(`td${n !== null && n < 7 ? '.warn-text' : ''}`, { 'data-label': 'Expires', text: exp ? `${date(exp)} · ${expiry(exp)}` : '—' }),
      h('td', users.length ? replaceControl(ref, users) : null));
    return cells;
  }

  // Replacing goes through a repository that uses the ref
  // (PUT /api/repositories/{name}/token), which also re-runs its checks.
  function replaceControl(ref, users) {
    const open = h('button.btn.btn-secondary.btn-sm', { type: 'button', text: 'Replace' });
    const slot = h('div.stack.s8', open);
    open.addEventListener('click', () => {
      const id = uid('rt');
      const input = h('input.input', { id, type: 'password', autocomplete: 'off', spellcheck: 'false', placeholder: 'github_pat_…' });
      const save = h('button.btn.btn-primary.btn-sm', { type: 'submit', text: 'Save' });
      const msg = h('div');
      const form = h('form.stack.s8', { novalidate: true },
        h('label.label', { for: id, text: `New token for ${ref}` }), input, msg,
        h('div.row.tight', save, h('button.btn.btn-text.btn-sm', { type: 'button', text: 'Cancel', onclick: () => replace(slot, open) })));
      form.addEventListener('submit', (e) => {
        e.preventDefault();
        const v = input.value.trim();
        if (!v) { replace(msg, h('span.err-text', { text: 'Paste the new token.' })); return; }
        busy(save, async () => {
          try {
            await api.replaceToken(users[0].metadata.name, v);
            input.value = '';
            data.repos = (await api.repositories()) || data.repos;
            drawTokens();
            replace(note, banner('ok', `Token ${ref} replaced. Checks ran again for ${users[0].metadata.name}.`));
          } catch (ex) {
            if (ex.status !== 401) replace(msg, h('span.err-text', { text: ex.message }));
          }
        });
      });
      replace(slot, form);
      input.focus();
    });
    return slot;
  }

  const note = h('div');
  drawTokens();

  const st = data.status;
  const host = st.host || {};
  const b = st.budget || {};
  const kv = h('dl.kv',
    h('dt', { text: 'CPU cores' }), h('dd', { text: String(host.numCPU || '—') }),
    h('dt', { text: 'Memory' }), h('dd', { text: host.memTotal ? `${gib(host.memTotal)} GiB` : '—' }),
    h('dt', { text: 'Reserved by other services' }), h('dd', { text: host.otherMemoryMin ? `${gib(host.otherMemoryMin)} GiB (MemoryMin)` : 'None' }),
    h('dt', { text: 'CI memory budget' }), h('dd', { text: `${gib(b.memoryBudget)} GiB` }),
    h('dt', { text: 'At most in parallel' }), h('dd', { text: b.maxRunners ? `${b.maxRunners} jobs` : '—' }),
    h('dt', { text: 'CI disk' }), h('dd', { text: `${Math.round(b.diskUsedPct || 0)}% used · ${bytes(b.diskFreeBytes, 0)} free${host.dataDirBytes ? ` of ${bytes(host.dataDirBytes, 0)}` : ''}${host.dataDirFS ? ` · ${host.dataDirFS}` : ''}` }),
    h('dt', { text: 'Disk quotas' }), h('dd', { text: host.xfsProjectQuota ? 'XFS project quotas' : 'Not available (soft limits only)' }),
    h('dt', { text: 'Runner runtime' }), h('dd', { text: st.runtime || '—' }),
    h('dt', { text: 'cgroup' }), h('dd', { text: host.cgroupV2 ? `v2${host.systemdCgroup ? ' · systemd driver' : ''}` : 'v1' }),
    h('dt', { text: 'Kernel' }), h('dd', { text: host.kernelVersion || '—' }),
    h('dt', { text: 'Lantern' }), h('dd', { text: `${st.version || '—'}${st.startedAt ? ` · up for ${relative(st.startedAt).replace(' ago', '')}` : ''}` }));

  const signOut = h('button.btn.btn-secondary.btn-sm', { type: 'button', text: 'Sign out' });
  signOut.addEventListener('click', () => busy(signOut, async () => {
    try { await api.signOut(); } catch { /* the cookie may already be gone */ }
    ctx.navigate('/sign-in', { replace: true });
  }));

  replace(page,
    h('div.page-head', h('div.stack', h('span.eyebrow', { text: 'Settings' }), h('h1.display-md', { text: 'Tokens, capacity and sign-in' }))),
    note,
    h('div.split',
      h('div.stack.s24',
        tokensSlot,
        h('div.card.stack',
          h('div.row', h('h2.title-md', { text: 'Host capacity' }), pill('Read-only', 'st-hosted')),
          kv,
          (st.warnings || []).length ? h('div.stack.s8', st.warnings.map((w) => h('div.card-cream.body-sm', { text: w }))) : null,
          h('p.help', 'Set in ', h('code', { text: '/etc/lantern/lantern.yaml' }), '. See ', h('code', { text: 'lanternd config resolve' }), '.'))),
      h('div.stack',
        h('div.card.stack',
          h('h2.title-md', { text: 'Console sign-in' }),
          h('p.body-sm', 'Everyone signs in with the same API key. Print it on the server with ', h('code', { text: 'lanternctl ui key' }), '.'),
          h('p.body-sm', h('code', { text: 'lanternctl ui key --rotate' }), ' issues a new key and signs out every browser.'),
          h('div.row', signOut)))));
  return {};
}

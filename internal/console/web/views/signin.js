import { h, replace } from '../lib/dom.js';
import { api } from '../lib/api.js';
import { banner, busy, lanternArt } from '../lib/ui.js';

function hostLabel() {
  const host = location.hostname;
  if (!host || host === 'localhost' || /^127\./.test(host) || host === '::1' || host === '[::1]') return '';
  return host;
}

function safeNext(q) {
  const n = q.get('next') || '/';
  return n.startsWith('/') && !n.startsWith('//') && !n.startsWith('/sign-in') ? n : '/';
}

export function mount(root, ctx) {
  const host = hostLabel();
  const err = h('div');
  const key = h('input.input', {
    id: 'f-key', name: 'key', type: 'password', autocomplete: 'off', spellcheck: 'false',
    required: true, placeholder: 'lk_…', 'aria-describedby': 'f-key-help',
  });
  const remember = h('input', { type: 'checkbox', id: 'f-remember', checked: true });
  const submit = h('button.btn.btn-primary', { type: 'submit', text: 'Sign in' });

  const form = h('form', { novalidate: true },
    h('span.brand', h('span.glyph', { 'aria-hidden': 'true' }), 'Lantern'),
    h('h1.display-md', { text: host ? `Sign in to Lantern on ${host}` : 'Sign in to Lantern' }),
    err,
    h('div.field',
      h('label.label', { for: 'f-key', text: 'API key' }),
      key,
      h('span.help', { id: 'f-key-help' },
        'Print it on the server with ', h('code', { text: 'lanternctl ui key' }),
        '. Only members of the ', h('code', { text: 'lantern' }), ' group can read it.')),
    h('label.check-label', { for: 'f-remember' }, remember, 'Keep me signed in on this browser for 7 days'),
    h('div.row', submit),
    h('p.help', 'Lost access for everyone? ', h('code', { text: 'lanternctl ui key --rotate' }),
      ' issues a new key and signs out every browser.'));

  form.addEventListener('submit', async (e) => {
    e.preventDefault();
    const value = key.value.trim();
    if (!value) {
      key.setAttribute('aria-invalid', 'true');
      replace(err, banner('err', 'Paste the API key first.'));
      key.focus();
      return;
    }
    await busy(submit, async () => {
      try {
        await api.signIn(value, remember.checked);
        key.value = '';
        ctx.navigate(safeNext(ctx.query), { replace: true });
      } catch (ex) {
        key.setAttribute('aria-invalid', 'true');
        const msg = ex.status === 401 || ex.code === 'bad_key'
          ? "That key doesn't match. Print the current one with lanternctl ui key."
          : ex.message;
        replace(err, banner('err', msg));
        key.select();
      }
    });
  });

  replace(root, h('div.signin', form, lanternArt()));
  key.focus();
  return {};
}

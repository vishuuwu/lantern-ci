import { h, replace } from '../lib/dom.js';
import { api } from '../lib/api.js';
import { plural } from '../lib/format.js';
import { emptyState, errorState, loading } from '../lib/ui.js';
import { repoTable } from './overview.js';

export async function mount(root, ctx) {
  const body = h('div', loading('Loading repositories'));
  const count = h('span.eyebrow', { text: 'Repositories' });
  replace(root, h('div.page',
    h('div.page-head',
      h('div.stack', count, h('h1.display-md', { text: 'Repositories' })),
      h('a.btn.btn-primary', { href: '/repos/new', text: 'Add repository' })),
    body));

  async function load() {
    const repos = (await api.repositories()) || [];
    repos.sort((a, b) => (a.metadata?.name || '').localeCompare(b.metadata?.name || ''));
    count.textContent = plural(repos.length, 'repository', 'repositories');
    replace(body, repos.length
      ? h('div.card.table-card', h('div.table-wrap', repoTable(repos)))
      : emptyState('No repositories yet',
        'Add one to let Lantern run its CI jobs on this host. It takes about two minutes, most of it on GitHub creating the token.',
        h('a.btn.btn-primary', { href: '/repos/new', text: 'Add repository' })));
  }

  try {
    await load();
  } catch (err) {
    if (err.status === 401) return {};
    replace(body, errorState(err, () => ctx.rerender()));
  }
  return { refresh: () => load().catch(() => {}) };
}

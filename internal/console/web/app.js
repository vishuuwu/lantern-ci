// Lantern console: router, app shell, auth guard and polling.
// Views live in views/*.js and export mount(root, ctx) → {refresh?, unmount?}.
import { h, replace } from './lib/dom.js';
import { setUnauthorizedHandler } from './lib/api.js';
import { errorState } from './lib/ui.js';

const POLL_MS = 5000;

const routes = [
  { path: /^\/sign-in$/, view: () => import('./views/signin.js'), bare: true, title: 'Sign in' },
  { path: /^\/$/, view: () => import('./views/overview.js'), nav: 'overview', title: 'Overview' },
  { path: /^\/repos$/, view: () => import('./views/repos.js'), nav: 'repos', title: 'Repositories' },
  { path: /^\/repos\/new$/, view: () => import('./views/repo-new.js'), nav: 'repos', title: 'Add a repository' },
  { path: /^\/repos\/([a-z0-9][a-z0-9._-]*)$/i, view: () => import('./views/repo.js'), nav: 'repos', title: 'Repository', params: ['name'] },
  { path: /^\/runners$/, view: () => import('./views/runners.js'), nav: 'runners', title: 'Runners' },
  { path: /^\/settings$/, view: () => import('./views/settings.js'), nav: 'settings', title: 'Settings' },
];

const NAV = [
  ['overview', '/', 'Overview'],
  ['repos', '/repos', 'Repositories'],
  ['runners', '/runners', 'Runners'],
  ['settings', '/settings', 'Settings'],
];

const app = document.getElementById('app');
let current = null; // {instance, route}
let pollTimer = null;
let seq = 0;

export function navigate(to, { replace: rep = false } = {}) {
  const url = new URL(to, location.origin);
  if (url.origin !== location.origin) return;
  if (url.pathname + url.search === location.pathname + location.search) {
    render();
    return;
  }
  if (rep) history.replaceState(null, '', url.pathname + url.search);
  else history.pushState(null, '', url.pathname + url.search);
  render();
}

function goSignIn() {
  if (location.pathname === '/sign-in') return;
  const next = location.pathname + location.search;
  navigate(`/sign-in${next && next !== '/' ? `?next=${encodeURIComponent(next)}` : ''}`, { replace: true });
}
setUnauthorizedHandler(goSignIn);

function shell(active) {
  const menuBtn = h('button.menu-btn', { type: 'button', 'aria-expanded': 'false', 'aria-controls': 'mainnav' },
    h('span.bars', { 'aria-hidden': 'true' }, h('i'), h('i'), h('i')), 'Menu');
  const nav = h('nav', { id: 'mainnav', 'aria-label': 'Main' },
    NAV.map(([key, href, label]) => h('a', { href, 'aria-current': key === active ? 'page' : null, text: label })));
  const bar = h('header.appnav',
    h('a.brand', { href: '/', 'aria-label': 'Lantern, overview' }, h('span.glyph', { 'aria-hidden': 'true' }), 'Lantern'),
    nav,
    h('span.grow'),
    menuBtn,
    active !== 'repos' ? h('a.btn.btn-primary.btn-sm.add-btn', { href: '/repos/new', text: 'Add repository' }) : null,
    h('a.avatar', { href: '/settings', title: 'Settings and sign out', 'aria-label': 'Settings and sign out', text: 'LK' }));
  menuBtn.addEventListener('click', () => {
    const open = bar.classList.toggle('open');
    menuBtn.setAttribute('aria-expanded', String(open));
  });
  const main = h('main', { id: 'main', tabindex: '-1' });
  return { bar, main };
}

async function render() {
  const my = ++seq;
  stopPolling();
  if (current && current.instance && current.instance.unmount) {
    try { current.instance.unmount(); } catch { /* ignore */ }
  }
  current = null;

  const path = location.pathname.replace(/\/+$/, '') || '/';
  let route = null;
  let m = null;
  for (const r of routes) {
    m = path.match(r.path);
    if (m) { route = r; break; }
  }
  if (!route) {
    const { bar, main } = shell('');
    replace(app, bar, main);
    main.appendChild(h('div.page', h('div.card.state',
      h('h1.title-lg', { text: 'Page not found' }),
      h('p', { text: `Nothing lives at ${path}.` }),
      h('a.btn.btn-secondary.btn-sm', { href: '/', text: 'Go to overview' }))));
    document.title = 'Not found · Lantern';
    return;
  }
  const params = {};
  (route.params || []).forEach((p, i) => { params[p] = decodeURIComponent(m[i + 1]); });
  document.title = `${route.title} · Lantern`;

  let root;
  if (route.bare) {
    root = h('main', { id: 'main', tabindex: '-1' });
    replace(app, root);
  } else {
    const { bar, main } = shell(route.nav);
    replace(app, bar, main);
    root = main;
  }

  let mod;
  try {
    mod = await route.view();
  } catch (err) {
    if (my !== seq) return;
    replace(root, h('div.page', errorState(err, () => render())));
    return;
  }
  if (my !== seq) return;
  const ctx = {
    params,
    query: new URLSearchParams(location.search),
    navigate,
    setTitle: (t) => { document.title = `${t} · Lantern`; },
    rerender: render,
  };
  let instance;
  try {
    instance = (await mod.mount(root, ctx)) || {};
  } catch (err) {
    if (my !== seq) return;
    if (err && err.status === 401) return;
    replace(root, h('div.page', errorState(err, () => render())));
    return;
  }
  if (my !== seq) {
    if (instance.unmount) instance.unmount();
    return;
  }
  current = { instance, route };
  startPolling();
}

function startPolling() {
  stopPolling();
  if (!current || !current.instance.refresh || document.visibilityState !== 'visible') return;
  pollTimer = setInterval(() => {
    if (document.visibilityState !== 'visible' || !current || !current.instance.refresh) return;
    Promise.resolve(current.instance.refresh()).catch(() => { /* views show their own errors */ });
  }, POLL_MS);
}

function stopPolling() {
  if (pollTimer) clearInterval(pollTimer);
  pollTimer = null;
}

document.addEventListener('visibilitychange', () => {
  if (document.visibilityState === 'visible') {
    if (current && current.instance.refresh) Promise.resolve(current.instance.refresh()).catch(() => {});
    startPolling();
  } else {
    stopPolling();
  }
});

// Intercept same-origin link clicks for history routing.
document.addEventListener('click', (e) => {
  if (e.defaultPrevented || e.button !== 0 || e.metaKey || e.ctrlKey || e.shiftKey || e.altKey) return;
  const a = e.target.closest && e.target.closest('a[href]');
  if (!a || a.target === '_blank' || a.hasAttribute('download')) return;
  const url = new URL(a.href, location.href);
  if (url.origin !== location.origin || url.pathname.startsWith('/api/')) return;
  if (url.hash && url.pathname === location.pathname) return;
  e.preventDefault();
  navigate(url.pathname + url.search);
  const main = document.getElementById('main');
  if (main) main.focus({ preventScroll: true });
  window.scrollTo(0, 0);
});

window.addEventListener('popstate', render);
render();

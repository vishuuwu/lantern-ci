// Fetch wrapper for the console API (docs/console/CONTRACT.md).
// - JSON in, JSON out; errors are {"error","code"}.
// - Every mutation carries X-Lantern-Console: 1 (CSRF guard).
// - A 401 anywhere except sign-in sends the browser to /sign-in.

export class ApiError extends Error {
  constructor(status, message, code) {
    super(message || `request failed (${status})`);
    this.name = 'ApiError';
    this.status = status;
    this.code = code || '';
  }
}

let onUnauthorized = () => {};
export function setUnauthorizedHandler(fn) {
  onUnauthorized = fn;
}

const MUTATING = new Set(['POST', 'PUT', 'PATCH', 'DELETE']);

export async function request(method, path, body, { signal, noRedirect = false } = {}) {
  const headers = { Accept: 'application/json' };
  if (MUTATING.has(method)) headers['X-Lantern-Console'] = '1';
  const init = { method, headers, credentials: 'same-origin', cache: 'no-store', signal };
  if (body !== undefined) {
    headers['Content-Type'] = 'application/json';
    init.body = JSON.stringify(body);
  }
  let res;
  try {
    res = await fetch(`/api${path}`, init);
  } catch (err) {
    if (err && err.name === 'AbortError') throw err;
    throw new ApiError(0, 'Lantern is not reachable. Is lanternd running?', 'network');
  }
  let data = null;
  const text = await res.text();
  if (text) {
    try {
      data = JSON.parse(text);
    } catch {
      data = null;
    }
  }
  if (res.status === 401 && !noRedirect) {
    onUnauthorized();
    throw new ApiError(401, (data && data.error) || 'signed out', (data && data.code) || 'unauthorized');
  }
  if (!res.ok) {
    throw new ApiError(res.status, (data && data.error) || res.statusText, data && data.code);
  }
  return data;
}

const enc = encodeURIComponent;

export const api = {
  signIn: (key, remember) => request('POST', '/session', { key, remember }, { noRedirect: true }),
  signOut: () => request('DELETE', '/session', undefined, { noRedirect: true }),
  status: (opts) => request('GET', '/status', undefined, opts),
  repositories: (opts) => request('GET', '/repositories', undefined, opts),
  repository: (name, opts) => request('GET', `/repositories/${enc(name)}`, undefined, opts),
  preview: (body, opts) => request('POST', '/preview', body, opts),
  saveRepository: (repository, token) =>
    request('POST', '/repositories', token ? { repository, token } : { repository }),
  patchJobs: (name, jobs) => request('PATCH', `/repositories/${enc(name)}/jobs`, jobs),
  replaceToken: (name, token) => request('PUT', `/repositories/${enc(name)}/token`, { token }),
  preflight: (name) => request('POST', `/repositories/${enc(name)}/preflight`),
  suspend: (name) => request('POST', `/repositories/${enc(name)}/suspend`),
  resume: (name) => request('POST', `/repositories/${enc(name)}/resume`),
  purgeCache: (name) => request('POST', `/repositories/${enc(name)}/cache/purge`),
  deleteRepository: (name) => request('DELETE', `/repositories/${enc(name)}`),
  repoRunners: (name, limit = 50, opts) =>
    request('GET', `/repositories/${enc(name)}/runners?limit=${limit}`, undefined, opts),
  repoRuns: (name, limit = 50, opts) =>
    request('GET', `/repositories/${enc(name)}/runs?limit=${limit}`, undefined, opts),
  repoEvents: (name, limit = 50, opts) =>
    request('GET', `/repositories/${enc(name)}/events?limit=${limit}`, undefined, opts),
  runners: (opts) => request('GET', '/runners', undefined, opts),
  events: (limit = 50, opts) => request('GET', `/events?limit=${limit}`, undefined, opts),
  credentials: (opts) => request('GET', '/credentials', undefined, opts),
};

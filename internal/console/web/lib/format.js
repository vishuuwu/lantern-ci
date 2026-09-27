// Formatting helpers: bytes, durations, relative and clock times.

const GiB = 1024 ** 3;

export function bytes(n, digits = 1) {
  n = Number(n) || 0;
  const units = ['B', 'KiB', 'MiB', 'GiB', 'TiB'];
  let i = 0;
  while (Math.abs(n) >= 1024 && i < units.length - 1) {
    n /= 1024;
    i += 1;
  }
  const s = i === 0 ? String(Math.round(n)) : n.toFixed(n >= 100 ? 0 : digits).replace(/\.0$/, '');
  return `${s} ${units[i]}`;
}

export function gib(n, digits = 1) {
  const v = (Number(n) || 0) / GiB;
  return v.toFixed(v >= 100 ? 0 : digits).replace(/\.0$/, '');
}

export function pct(n, digits = 0) {
  const v = Number(n) || 0;
  return `${v.toFixed(digits)}%`;
}

export function parseTime(t) {
  if (!t) return null;
  const d = t instanceof Date ? t : new Date(t);
  if (Number.isNaN(d.getTime()) || d.getUTCFullYear() < 1971) return null; // Go zero time
  return d;
}

// duration formats milliseconds as "6m 12s", "4s", "2h 05m".
export function duration(ms) {
  if (ms === null || ms === undefined || Number.isNaN(ms)) return '—';
  const s = Math.max(0, Math.round(ms / 1000));
  if (s < 60) return `${s}s`;
  const m = Math.floor(s / 60);
  if (m < 60) return `${m}m ${String(s % 60).padStart(2, '0')}s`;
  const hh = Math.floor(m / 60);
  if (hh < 48) return `${hh}h ${String(m % 60).padStart(2, '0')}m`;
  return `${Math.floor(hh / 24)}d ${hh % 24}h`;
}

export function between(a, b) {
  const x = parseTime(a);
  const y = parseTime(b);
  if (!x || !y) return null;
  return y - x;
}

export function relative(t, now = Date.now()) {
  const d = parseTime(t);
  if (!d) return 'never';
  const diff = Math.round((now - d.getTime()) / 1000);
  const future = diff < 0;
  const s = Math.abs(diff);
  let v;
  if (s < 45) return future ? 'in a moment' : 'just now';
  if (s < 3600) v = `${Math.round(s / 60)} min`;
  else if (s < 86400) v = `${Math.round(s / 3600)} h`;
  else v = `${Math.round(s / 86400)} days`;
  if (v === '1 days') v = '1 day';
  return future ? `in ${v}` : `${v} ago`;
}

// daysUntil returns whole days until t (negative when past), or null.
export function daysUntil(t, now = Date.now()) {
  const d = parseTime(t);
  if (!d) return null;
  return Math.floor((d.getTime() - now) / 86400000);
}

export function expiry(t) {
  const n = daysUntil(t);
  if (n === null) return 'no expiry';
  if (n < 0) return 'expired';
  if (n === 0) return 'expires today';
  if (n === 1) return 'expires tomorrow';
  return `expires in ${n} days`;
}

export function clock(t) {
  const d = parseTime(t);
  if (!d) return '';
  const today = new Date();
  const hm = d.toLocaleTimeString([], { hour: '2-digit', minute: '2-digit', hour12: false });
  if (d.toDateString() === today.toDateString()) return hm;
  return `${d.toLocaleDateString([], { day: 'numeric', month: 'short' })} ${hm}`;
}

export function date(t) {
  const d = parseTime(t);
  if (!d) return '';
  return d.toLocaleDateString('en-GB', { day: 'numeric', month: 'short', year: 'numeric' });
}

export function plural(n, one, many = `${one}s`) {
  return `${n} ${n === 1 ? one : many}`;
}

// workflowFile extracts "ci.yml" from "owner/repo/.github/workflows/ci.yml@refs/heads/main".
export function workflowFile(ref) {
  if (!ref) return '';
  const noRef = String(ref).split('@')[0];
  const parts = noRef.split('/');
  return parts[parts.length - 1] || noRef;
}

// pick reads the first defined key: Go structs without json tags (RepoInfo,
// TokenInfo) marshal PascalCase, tagged ones lowerCamel.
export function pick(obj, ...keys) {
  if (!obj) return undefined;
  for (const k of keys) {
    if (obj[k] !== undefined && obj[k] !== null) return obj[k];
  }
  return undefined;
}

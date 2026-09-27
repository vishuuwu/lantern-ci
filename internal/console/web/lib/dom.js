// Safe element creation. Server data only ever reaches the page through
// textContent and attribute setters; innerHTML is never used.

// h(tag, attrs, ...children). tag may carry classes: "div.card.stack".
// attrs: class, text, on<event> (functions), dataset (object), hidden, and
// any other attribute. Boolean true sets an empty attribute; false/null/
// undefined skips it. Children: nodes, strings (as text), arrays, or falsy
// values (skipped).
export function h(tag, attrs, ...children) {
  const [name, ...classes] = tag.split('.');
  const el = document.createElement(name || 'div');
  if (classes.length) el.className = classes.join(' ');
  if (attrs && (typeof attrs !== 'object' || attrs instanceof Node || Array.isArray(attrs))) {
    children.unshift(attrs);
    attrs = null;
  }
  if (attrs) {
    for (const [k, v] of Object.entries(attrs)) {
      if (v === undefined || v === null || v === false) continue;
      if (k === 'class') {
        el.className = [el.className, v].filter(Boolean).join(' ');
      } else if (k === 'text') {
        el.textContent = String(v);
      } else if (k === 'dataset') {
        for (const [dk, dv] of Object.entries(v)) el.dataset[dk] = String(dv);
      } else if (k.startsWith('on') && typeof v === 'function') {
        el.addEventListener(k.slice(2).toLowerCase(), v);
      } else if (k === 'value' && 'value' in el) {
        el.value = String(v);
      } else if (k === 'checked' || k === 'disabled' || k === 'hidden' || k === 'selected') {
        el[k] = Boolean(v);
      } else if (k === 'style') {
        throw new Error('dom: inline style attributes are not allowed (CSP); use a class');
      } else {
        el.setAttribute(k, v === true ? '' : String(v));
      }
    }
  }
  append(el, children);
  return el;
}

export function append(el, children) {
  for (const c of children.flat(Infinity)) {
    if (c === null || c === undefined || c === false || c === '') continue;
    el.appendChild(c instanceof Node ? c : document.createTextNode(String(c)));
  }
  return el;
}

// replace swaps all children of el for the given ones.
export function replace(el, ...children) {
  el.replaceChildren();
  return append(el, children);
}

// text builds a fragment where `code` segments (wrapped in backticks in the
// source string) become <code> elements. Safe: every piece is text.
export function richText(s) {
  const frag = document.createDocumentFragment();
  String(s ?? '').split(/(`[^`]+`)/).forEach((part) => {
    if (!part) return;
    if (part.startsWith('`') && part.endsWith('`') && part.length > 2) {
      frag.appendChild(h('code', { text: part.slice(1, -1) }));
    } else {
      frag.appendChild(document.createTextNode(part));
    }
  });
  return frag;
}

let idSeq = 0;
export function uid(prefix = 'id') {
  idSeq += 1;
  return `${prefix}-${idSeq}`;
}

// setWidth sets a percentage width through the CSSOM (allowed by a CSP
// without 'unsafe-inline'; style attributes are not).
export function setWidth(el, pct) {
  const v = Math.max(0, Math.min(100, Number(pct) || 0));
  el.style.setProperty('width', `${v}%`);
  return el;
}

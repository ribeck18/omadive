package cdp

// Share label and visibility rules. Only the Elements listing truncates names.
const elementHelpersJS = `
  const SEL = 'a[href], button, input, textarea, select, [role=button], [role=link], [role=tab], [role=menuitem], [role=checkbox], [role=textbox], [contenteditable=true], [onclick], summary';
  const vw = window.innerWidth, vh = window.innerHeight;
  const clean = (s) => (s || '').replace(/\s+/g, ' ').trim();
  const shown = (el) => {
    if (typeof el.checkVisibility === 'function') {
      return el.checkVisibility({ visibilityProperty: true, opacityProperty: true });
    }
    for (let n = el; n && n.nodeType === 1; n = n.parentElement) {
      const cs = getComputedStyle(n);
      if (cs.display === 'none' || cs.visibility === 'hidden' || cs.opacity === '0') return false;
    }
    return true;
  };
  const roleOf = (el) => {
    const explicit = (el.getAttribute('role') || '').trim().split(/\s+/)[0];
    if (explicit) return explicit;
    const t = el.tagName.toLowerCase();
    if (t === 'a') return 'link';
    if (t === 'button' || t === 'summary') return 'button';
    if (t === 'select') return 'combobox';
    if (t === 'textarea') return 'textbox';
    if (t === 'input') {
      const ty = (el.type || 'text').toLowerCase();
      if (['button', 'submit', 'reset', 'image'].includes(ty)) return 'button';
      if (ty === 'checkbox' || ty === 'radio') return ty;
      if (ty === 'range') return 'slider';
      return 'textbox';
    }
    if (el.isContentEditable) return 'textbox';
    return 'clickable';
  };
  const nameOf = (el) => {
    const t = el.tagName.toLowerCase();
    let n = clean(el.getAttribute('aria-label'));
    if (!n && el.getAttribute('aria-labelledby')) {
      n = clean(el.getAttribute('aria-labelledby').split(/\s+/).map((id) => {
        const e = document.getElementById(id);
        return e ? (e.innerText || e.textContent) : '';
      }).join(' '));
    }
    if (!n && el.labels && el.labels.length) {
      n = clean(Array.from(el.labels).map((l) => l.innerText || l.textContent).join(' '));
    }
    if (!n && t === 'input' && ['button', 'submit', 'reset'].includes(el.type)) n = clean(el.value);
    if (!n && t === 'select') {
      const o = el.options && el.options[el.selectedIndex];
      n = clean(o ? o.text : '');
    } else if (!n && t !== 'input' && t !== 'textarea') {
      n = clean(el.innerText ?? el.textContent);
    }
    if (!n) n = clean(el.getAttribute('placeholder'));
    if (!n) n = clean(el.getAttribute('title'));
    if (!n) n = clean(el.getAttribute('data-tooltip'));
    if (!n) {
      const img = el.matches('img') ? el : el.querySelector('img[alt]');
      if (img) n = clean(img.getAttribute('alt'));
    }
    if (!n && t === 'input' && el.type === 'image') n = clean(el.alt);
    return n;
  };
`

// elementsJS collects visible interactive elements. __LIMIT__ is replaced
// with the cap. The result is an array of plain objects; each returned element
// gets data-omadive-idx equal to its position in the array.
const elementsJS = `(() => {` + elementHelpersJS + `
  const LIMIT = __LIMIT__;
  for (const old of document.querySelectorAll('[data-omadive-idx]')) old.removeAttribute('data-omadive-idx');
  const found = [];
  for (const el of document.querySelectorAll(SEL)) {
    if (el.tagName === 'INPUT' && el.type === 'hidden') continue;
    if (!shown(el)) continue;
    const r = el.getBoundingClientRect();
    if (r.width < 1 || r.height < 1) continue;
    if (r.bottom <= 0 || r.right <= 0 || r.top >= vh || r.left >= vw) continue;
    found.push({ el: el, r: r });
  }
  found.sort((a, b) => (a.r.top - b.r.top) || (a.r.left - b.r.left));
  const round = (v) => Math.round(v * 10) / 10;
  const out = [];
  for (const o of found.slice(0, LIMIT)) {
    const i = out.length;
    o.el.setAttribute('data-omadive-idx', String(i));
    out.push({
      index: i,
      role: roleOf(o.el),
      tag: o.el.tagName.toLowerCase(),
      name: Array.from(nameOf(o.el)).slice(0, 80).join(''),
      href: o.el.tagName === 'A' ? (o.el.href || '') : '',
      x: round(o.r.left), y: round(o.r.top), w: round(o.r.width), h: round(o.r.height)
    });
  }
  return out;
})()`

// Resolve a unique, actionable control in the current viewport. Never scroll
// the page or change its DOM. A different interactive descendant at the
// centre also counts as an obstruction.
const findLabelJS = `(() => {
  const target = __TARGET__;
  if (document.visibilityState !== 'visible' || !document.hasFocus()) return {error: 'focus'};
  if (location.href !== target.url) return {error: 'changed'};
` + elementHelpersJS + `
  const wanted = clean(target.label).toLowerCase();
  if (!wanted) return {error: 'missing'};
  let match;
  for (const el of document.querySelectorAll(SEL)) {
    if (!shown(el) || el.matches(':disabled') ||
        el.closest('[aria-disabled="true" i], [aria-hidden="true" i], [inert]')) continue;
    const r = el.getBoundingClientRect();
    if (r.width < 1 || r.height < 1 || r.bottom <= 0 || r.right <= 0 ||
        r.top >= vh || r.left >= vw) continue;
    if (nameOf(el).toLowerCase() !== wanted) continue;
    if (match) return {error: 'ambiguous'};
    match = {el, x: Math.floor(r.left + r.width / 2), y: Math.floor(r.top + r.height / 2)};
  }
  if (!match) return {error: 'missing'};
  const {el, x, y} = match;
  const hit = document.elementFromPoint(x, y);
  if (!hit || hit.closest(SEL) !== el) return {error: 'blocked'};
  return {x, y};
})()`

// prepClickJS scrolls the element to the viewport centre and reports its box.
// __SEL__ is replaced with the element selector.
const prepClickJS = `(() => {
  const el = document.querySelector('__SEL__');
  if (!el) return { found: false };
  el.scrollIntoView({ block: 'center', inline: 'center', behavior: 'instant' });
  const r = el.getBoundingClientRect();
  return { found: true, x: r.left, y: r.top, w: r.width, h: r.height };
})()`

// domClickJS is the fallback when the element has no box.
const domClickJS = `(() => {
  const el = document.querySelector('__SEL__');
  if (!el) return false;
  el.click();
  return true;
})()`

// clearJS focuses the element and empties its text. It returns false when the
// element does not exist.
const clearJS = `(() => {
  const el = document.querySelector('__SEL__');
  if (!el) return false;
  el.focus();
  const t = el.tagName;
  const nonText = ['button', 'submit', 'reset', 'checkbox', 'radio', 'file', 'image', 'range', 'color', 'hidden'];
  if (t === 'TEXTAREA' || (t === 'INPUT' && !nonText.includes((el.type || '').toLowerCase()))) {
    const proto = t === 'TEXTAREA' ? HTMLTextAreaElement.prototype : HTMLInputElement.prototype;
    const desc = Object.getOwnPropertyDescriptor(proto, 'value');
    if (desc && desc.set) desc.set.call(el, ''); else el.value = '';
    el.dispatchEvent(new Event('input', { bubbles: true }));
  } else if (el.isContentEditable) {
    document.execCommand('selectAll', false, null);
  }
  return true;
})()`

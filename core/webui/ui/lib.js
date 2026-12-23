// Small helpers shared by the pages: elements, requests, events, dialogs.

/** True in the browser, false in the desktop app. */
export const web = location.pathname.startsWith('/app')

// ---- elements ----

/** h('div.card', {onclick}, 'text', child…): text is never read as HTML. */
export function h(spec, props, ...kids) {
  const [tag, ...classes] = spec.split('.')
  const e = document.createElement(tag || 'div')
  if (classes.length) e.className = classes.join(' ')
  if (props && (typeof props !== 'object' || props instanceof Node || Array.isArray(props))) { kids.unshift(props); props = null }
  for (const [k, v] of Object.entries(props || {})) {
    if (v === undefined || v === null || v === false) continue
    if (k.startsWith('on')) e.addEventListener(k.slice(2), v)
    else if (k in e && k !== 'list' && k !== 'form') e[k] = v
    else e.setAttribute(k, v === true ? '' : v)
  }
  e.append(...solid(kids))
  return e
}
const solid = (kids) => kids.flat(9).filter((x) => x !== null && x !== undefined && x !== false && x !== '')
/** Replaces what is inside an element; empty values are left out. */
export const fill = (e, ...kids) => e.replaceChildren(...solid(kids))

const icons = {
  home: 'M4 5h16M4 12h16M4 19h10', calendar: 'M4 6h16v14H4zM4 10h16M8 3v4M16 3v4', search: 'M11 18a7 7 0 1 0 0-14 7 7 0 0 0 0 14zM16 16l5 5', chat: 'M4 5h16v11H9l-5 4z', note: 'M6 3h9l4 4v14H6zM9 12h7M9 16h7',
  task: 'M4 12l5 5L20 6', people: 'M9 11a4 4 0 1 0 0-8 4 4 0 0 0 0 8zM2 21c0-4 3-7 7-7s7 3 7 7M17 4a4 4 0 0 1 0 7M18 14c3 1 4 4 4 7', folder: 'M3 6h7l2 2h9v11H3z', gear: 'M12 15a3 3 0 1 0 0-6 3 3 0 0 0 0 6zM4 12H2M22 12h-2M12 4V2M12 22v-2M6 6L5 5M19 19l-1-1M18 6l1-1M5 19l1-1', plus: 'M12 5v14M5 12h14',
}
export function icon(name) {
  const s = document.createElementNS('http://www.w3.org/2000/svg', 'svg'), p = document.createElementNS(s.namespaceURI, 'path')
  s.setAttribute('viewBox', '0 0 24 24'); s.setAttribute('aria-hidden', 'true'); p.setAttribute('d', icons[name]); s.append(p)
  return s
}

// ---- requests ----

export class ApiError extends Error {
  constructor(status, code, message) { super(message); this.status = status; this.code = code }
}

async function request(method, path, body, headers) {
  const init = { method, headers: { 'X-Botless': '1', ...headers } }
  if (body instanceof Blob || body instanceof ArrayBuffer) init.body = body
  else if (body !== undefined) { init.body = JSON.stringify(body); init.headers['Content-Type'] = 'application/json' }
  let r
  try { r = await fetch(path, init) } catch { throw new ApiError(0, 'offline', 'Il server non risponde. Controlla la connessione.') }
  if (r.ok) return r
  let e = {}
  try { e = (await r.json()).error || {} } catch { /* not JSON */ }
  if (web && r.status === 401) location.href = '/login?next=/app/'
  throw new ApiError(r.status, e.code || 'http', e.message || `Errore ${r.status}.`)
}
async function data(p) {
  const t = await (await p).text()
  return t && /^\s*[[{]/.test(t) ? JSON.parse(t) : t
}
export const api = {
  get: (p) => data(request('GET', '/v1/' + p)), post: (p, b, h) => data(request('POST', '/v1/' + p, b, h)), put: (p, b, h) => data(request('PUT', '/v1/' + p, b, h)),
  patch: (p, b) => data(request('PATCH', '/v1/' + p, b)), del: (p) => data(request('DELETE', '/v1/' + p)), raw: (m, p, b) => request(m, '/v1/' + p, b),
}
export const local = { get: (p) => data(request('GET', '/local/' + p)), post: (p, b) => data(request('POST', '/local/' + p, b ?? {})), patch: (p, b) => data(request('PATCH', '/local/' + p, b)), del: (p) => data(request('DELETE', '/local/' + p)) }
export const esc = encodeURIComponent
export const query = (o) => { const q = new URLSearchParams(Object.entries(o).filter(([, v]) => v)); return q.size ? '?' + q : '' }

// ---- events and state ----

const bus = new EventTarget()
export const emit = (name, detail) => bus.dispatchEvent(new CustomEvent(name, { detail }))
export function on(name, f) { const g = (e) => f(e.detail); bus.addEventListener(name, g); return () => bus.removeEventListener(name, g) }
/** What the whole interface knows: device state, user, folders. */
export const app = { state: null, me: null, folders: [] }
export const signedIn = () => web || !!app.state?.signed_in
export const policy = () => app.me?.policy || app.state?.policy || {}

// ---- text ----

const day = new Intl.DateTimeFormat('it', { weekday: 'long', day: 'numeric', month: 'long', year: 'numeric' }), hour = new Intl.DateTimeFormat('it', { hour: '2-digit', minute: '2-digit' }), short = new Intl.DateTimeFormat('it', { day: 'numeric', month: 'short', year: 'numeric' })
export const fmt = {
  hour: (d) => hour.format(new Date(d)), date: (d) => short.format(new Date(d)), when: (d) => short.format(new Date(d)) + ', ' + hour.format(new Date(d)),
  iso: (d) => { const x = new Date(d); return new Date(x - x.getTimezoneOffset() * 60000).toISOString().slice(0, 10) },
  day(d) { const n = Math.round((new Date(fmt.iso(new Date())) - new Date(fmt.iso(d))) / 864e5); return n === 0 ? 'Oggi' : n === 1 ? 'Ieri' : n === -1 ? 'Domani' : day.format(new Date(d)) },
  clock(ms) { const s = Math.floor(ms / 1000), p = (n) => String(n).padStart(2, '0'); return (s >= 3600 ? Math.floor(s / 3600) + ':' : '') + p(Math.floor(s / 60) % 60) + ':' + p(s % 60) },
  long(ms) { const m = Math.round(ms / 60000); return m < 1 ? 'meno di 1 min' : m < 60 ? m + ' min' : Math.floor(m / 60) + ' h' + (m % 60 ? ' ' + (m % 60) + ' min' : '') },
  size: (b) => b > 1e9 ? (b / 1e9).toFixed(1).replace('.', ',') + ' GB' : Math.round(b / 1e6) + ' MB', person: (p) => p?.name || p?.email || '',
}
export const platforms = { zoom: 'Zoom', teams: 'Teams', google_meet: 'Google Meet', meet: 'Google Meet', slack: 'Slack', webex: 'Webex', in_person: 'Di persona', other: 'Altro' }
export const languages = { it: 'Italiano', en: 'Inglese', es: 'Spagnolo', fr: 'Francese', de: 'Tedesco' }

/** The Markdown that notes and answers use, as elements. */
export function markdown(text) {
  const out = h('div.md'); let list = null, para = null, pre = null
  const inline = (s) => {
    const n = []; const re = /\*\*(.+?)\*\*|`([^`]+)`|\*([^*\s][^*]*)\*|\[([^\]]+)\]\((https?:[^)\s]+)\)|(https?:\/\/[^\s<>)]+)/g; let last = 0, m
    while ((m = re.exec(s))) {
      n.push(s.slice(last, m.index)); last = re.lastIndex
      if (m[1]) n.push(h('strong', m[1])); else if (m[2]) n.push(h('code', m[2])); else if (m[3]) n.push(h('em', m[3])); else { const u = m[5] || m[6]; n.push(h('a', { href: u, onclick: (e) => { e.preventDefault(); openURL(u) } }, m[4] || u)) }
    }
    n.push(s.slice(last)); return n
  }
  for (const line of (text || '').split('\n')) {
    if (line.startsWith('```')) { pre = pre ? null : out.appendChild(h('pre')); list = para = null; continue }
    if (pre) { pre.append(line + '\n'); continue }
    let m
    if ((m = /^(#{1,4})\s+(.*)/.exec(line))) { out.append(h('h' + Math.min(m[1].length, 3), inline(m[2]))); list = para = null }
    else if ((m = /^\s*(?:[-*•]|(\d+)[.)])\s+(?:\[([ xX])\]\s+)?(.*)/.exec(line))) {
      const tag = m[1] ? 'ol' : 'ul'
      if (list?.localName !== tag) list = out.appendChild(h(tag, m[1] > 1 ? { start: +m[1] } : null))
      list.append(h('li', m[2] ? (m[2] === ' ' ? '☐ ' : '☑ ') : '', inline(m[3]))); para = null
    } else if (!line.trim()) list = para = null
    else if (para) para.append('\n', h('br'), ...inline(line))
    else { para = out.appendChild(h('p', inline(line))); list = null }
  }
  return out
}

// ---- actions ----

export function toast(text, bad) { const t = h(bad ? 'div.bad' : 'div', text); document.getElementById('toasts').append(t); setTimeout(() => t.remove(), bad ? 7000 : 3000) }
export function failed(e) { if (e?.code === 'cancelled') return; if (!(e instanceof ApiError)) console.error(e); toast(e.message || String(e), true) }
/** A button that is off while its work goes on and says what went wrong. */
export function button(spec, label, work, props) {
  const b = h('button' + spec, { type: 'button', ...props, onclick: async (e) => { if (b.disabled) return; b.disabled = true; try { await work(e) } catch (x) { failed(x) } finally { b.disabled = false } } }, label)
  return b
}
export async function openURL(u) { if (web) window.open(u, '_blank', 'noopener'); else await local.post('open', { url: u }).catch(failed) }
export async function copy(text, said = 'Copiato.') {
  if (!web) await local.post('copy', { text })
  else try { await navigator.clipboard.writeText(text) } catch { throw new ApiError(0, 'clipboard', 'Il browser non permette di copiare.') }
  toast(said)
}
export const go = (path) => { location.hash = '#/' + path }

// ---- dialogs ----

/** Opens a dialog; resolves with what save returns, or undefined if closed. */
export function dialog(title, body, { ok = 'Salva', bad = false, save = () => true, wide } = {}) {
  return new Promise((done) => {
    let result
    const err = h('p.err', { role: 'alert', hidden: true }), close = () => d.close()
    const submit = h('button' + (bad ? '.rec' : '.main'), { type: 'submit' }, ok || '')
    const form = h('form', { onsubmit: async (e) => {
      e.preventDefault(); submit.disabled = true; err.hidden = true
      try { result = await save(form); if (result !== false) d.close() } catch (x) { err.textContent = x.message; err.hidden = false } finally { submit.disabled = false }
    } }, h('h2', title), body, err, h('footer', h('button', { type: 'button', onclick: close }, ok ? 'Annulla' : 'Chiudi'), ok ? submit : null))
    const d = h('dialog', { onclose: () => { d.remove(); done(result === false ? undefined : result) } }, form)
    if (wide) d.style.width = 'min(48rem, calc(100vw - 1.5rem))'
    document.body.append(d); d.showModal()
  })
}
export const confirm = (title, text, ok = 'Continua', bad = false) => dialog(title, h('p', text), { ok, bad })
export function field(label, input, hint) { return h('label.field', h('span', label), input, hint ? h('small', hint) : null) }
export function check(label, checked, change, hint, props) {
  const i = h('input', { type: 'checkbox', checked, ...props, onchange: async () => { if (!change) return; i.disabled = true; try { await change(i.checked) } catch (e) { i.checked = !i.checked; failed(e) } finally { i.disabled = !!props?.disabled } } })
  return h('label.check', i, h('span', label, hint ? h('small', hint) : null))
}
export function select(options, value, change, props) {
  const s = h('select', { ...props, onchange: change && (async () => { try { await change(s.value) } catch (e) { failed(e) } }) }, options.map(([v, t]) => h('option', { value: v, selected: v === value }, t)))
  return s
}
export function menu(label, items) {
  const box = h('div', { hidden: true }), b = h('button', { type: 'button', 'aria-haspopup': 'true', onclick: (e) => { e.stopPropagation(); box.hidden = !box.hidden; if (!box.hidden) document.addEventListener('click', () => { box.hidden = true }, { once: true }) } }, label)
  box.append(...items.filter(Boolean).map(([t, f, bad]) => button(bad ? '.bad' : '', t, f)))
  return h('div.menu', { onkeydown: (e) => { if (e.key === 'Escape') { box.hidden = true; b.focus() } } }, b, box)
}
export function tabs(names, current, pick) {
  const bar = h('div.tabs', { role: 'tablist' }, names.map(([id, t]) => h('button', { type: 'button', role: 'tab', 'aria-selected': String(id === current), onclick: () => { for (const x of bar.children) x.setAttribute('aria-selected', String(x.dataset.id === id)); pick(id) }, 'data-id': id }, t)))
  return bar
}
export const empty = (text, ...more) => h('div.empty', h('p', text), more)
export function pickFile(accept) { return new Promise((done) => { const i = h('input', { type: 'file', accept, onchange: () => done(i.files[0]), oncancel: () => done(null) }); i.click() }) }

/** Reads the answer of a chat while it is written. */
export async function stream(path, body, onText) {
  const r = await api.raw('POST', path, body), read = r.body.getReader(), dec = new TextDecoder(); let buf = '', result = null
  for (;;) {
    const { done, value } = await read.read(); buf += dec.decode(value || new Uint8Array(), { stream: !done })
    for (let i; (i = buf.indexOf('\n\n')) >= 0; buf = buf.slice(i + 2)) {
      const name = /^event: (.*)$/m.exec(buf.slice(0, i))?.[1], d = /^data: (.*)$/m.exec(buf.slice(0, i))?.[1]
      if (!d) continue
      const v = JSON.parse(d)
      if (name === 'text') onText(typeof v === 'string' ? v : v.text)
      else if (name === 'error') throw new ApiError(0, v.code, v.message)
      else if (name === 'done') result = v
    }
    if (done) break
  }
  if (!result) throw new ApiError(0, 'offline', 'La risposta si è interrotta. Riprova.')
  return result
}

import { h, fill, api, local, app, web, on, emit, icon, go, failed, signedIn, button, dialog, field, empty, toast } from './lib.js'
import * as webrec from './webrec.js'
import * as home from './home.js'
import * as meeting from './meeting.js'
import * as library from './library.js'
import * as chat from './chat.js'
import * as settings from './settings.js'

// Pages: address, title, what builds them.
const pages = [
  ['', 'Riunioni', home.page], ['m/:id', 'Riunione', meeting.page], ['cartella/:id', 'Cartella', home.folder], ['calendario', 'Calendario', library.calendar], ['cerca', 'Cerca', library.search],
  ['chat', 'Chiedi', chat.page], ['chat/:id', 'Chiedi', chat.page], ['note', 'Note', library.notes], ['note/:id', 'Nota', library.note], ['attivita', 'Attività', library.tasks],
  ['persone', 'Persone', library.people], ['persone/:id', 'Persona', library.person], ['altro', 'Altro', more], ['impostazioni', 'Impostazioni', settings.page], ['impostazioni/:tab', 'Impostazioni', settings.page],
]
const nav = [['', 'Riunioni', 'home'], ['calendario', 'Calendario', 'calendar', 1], ['cerca', 'Cerca', 'search'], ['chat', 'Chiedi', 'chat'], ['note', 'Note', 'note', 1], ['attivita', 'Attività', 'task'], ['persone', 'Persone', 'people', 1]]

const side = h('nav', { id: 'side', 'aria-label': 'Sezioni' }), main = h('main', { id: 'page', tabIndex: -1 })
let leave = [], turn = 0

function route() {
  const [path, q] = decodeURI(location.hash.replace(/^#\/?/, '')).split('?')
  const parts = path.split('/').filter(Boolean)
  for (const [pat, title, build] of pages) {
    const want = pat.split('/').filter(Boolean)
    if (want.length !== parts.length || !want.every((w, i) => w[0] === ':' || w === parts[i])) continue
    const params = {}; want.forEach((w, i) => { if (w[0] === ':') params[w.slice(1)] = decodeURIComponent(parts[i]) })
    return { title, build, params, q: new URLSearchParams(q || ''), base: parts[0] || '' }
  }
  return { title: 'Non trovato', build: () => empty('Questa pagina non esiste.'), params: {}, q: new URLSearchParams(), base: '-' }
}

/** Shows the page of the current address. */
async function show() {
  const r = route(), mine = ++turn
  leave.forEach((f) => f()); leave = []
  // What a page starts here stops when the user leaves it.
  const ctx = { ...r, on: (n, f) => leave.push(on(n, f)), every: (t, f) => { const i = setInterval(f, t); leave.push(() => clearInterval(i)) }, leave: (f) => leave.push(f), here: () => mine === turn, reload: show }
  document.title = r.title + ' – Botless'; mark(r.base)
  let node
  try { node = await r.build(ctx) } catch (e) { if (e.code !== 'offline' && e.status !== 404) console.warn(e); node = empty(e.status === 404 ? 'Non trovato: forse è stato eliminato.' : e.message, button('', 'Riprova', show)) }
  if (mine !== turn) return
  fill(main, node); main.scrollTop = 0; ctx.shown?.()
}
function mark(base) { for (const a of side.querySelectorAll('a')) if (a.dataset.to === base) a.setAttribute('aria-current', 'page'); else a.removeAttribute('aria-current') }

function drawSide() {
  const link = (to, text, ic, cls = '') => h('a' + cls, { href: '#/' + to, 'data-to': to.split('/')[0] === 'cartella' ? to : to.split('/')[0] }, icon(ic), h('span', text))
  fill(side, 
    h('div.brand', h('img', { src: 'icon.svg', alt: '' }), 'Botless'),
    ...nav.map(([to, t, ic, extra]) => link(to, t, ic, extra ? '.extra' : '')),
    ...(signedIn() ? [h('div.group', 'Cartelle', button('.link', '+', newFolder, { title: 'Nuova cartella', 'aria-label': 'Nuova cartella' })), ...app.folders.map((f) => link('cartella/' + f.id, f.name, 'folder', '.folder'))] : []),
    h('div.bottom', link('impostazioni', 'Impostazioni', 'gear', '.extra'), link('altro', 'Altro', 'gear', '.phone')))
  mark(route().base)
}
function more() {
  return h('div', h('h1', 'Altro'), h('ul.list', { style: 'margin-top:1rem' }, [['calendario', 'Calendario'], ['note', 'Note'], ['persone', 'Persone'], ...app.folders.map((f) => ['cartella/' + f.id, 'Cartella: ' + f.name]), ['impostazioni', 'Impostazioni']].map(([to, t]) => h('li', h('a.item', { href: '#/' + to }, h('span.t', t))))))
}
async function newFolder() {
  const name = h('input', { required: true, maxLength: 200 })
  const f = await dialog('Nuova cartella', h('div', field('Nome', name)), { ok: 'Crea', save: () => api.post('folders', { name: name.value }) })
  if (f) { await loadFolders(); go('cartella/' + f.id) }
}
async function loadFolders() { app.folders = signedIn() ? (await api.get('folders').catch(() => ({ items: app.folders }))).items : []; drawSide() }

// ---- start ----

async function connect() {
  if (web) return
  const names = ['state', 'levels', 'ready', 'live', 'models', 'library', 'open', 'dictate']
  try {
    const { Events } = await import('/wails/runtime.js')
    for (const n of names) Events.On(n, (e) => emit(n, Array.isArray(e.data) && e.data.length === 1 ? e.data[0] : e.data))
  } catch { // the interface served by the command line tool
    const s = new EventSource('/local/events')
    for (const n of names) s.addEventListener(n, (e) => { if (e.data) emit(n, JSON.parse(e.data)) }) // EventSource has an "open" of its own
  }
}
let was
on('state', (s) => {
  if (!s) return
  app.state = s; if (!web) app.me = s.user
  if (!web && was !== undefined && was !== s.signed_in) { loadFolders(); if (route().base !== '') show() }
  was = s.signed_in
})
on('folders', loadFolders)
on('open', (x) => {
  if (x?.path) location.hash = '#' + x.path
  if (x?.code === 'notice_required') home.record({}).catch(failed) // a notification started it: ask here
  else if (x?.error) toast(x.error, true)
})
on('dictate', (x) => { if (x?.state === 'error') toast(x.text, true) })
addEventListener('hashchange', show)
addEventListener('unhandledrejection', (e) => { e.preventDefault(); failed(e.reason) })

async function start() {
  const root = document.getElementById('app')
  try {
    if (web) { app.me = await api.get('me'); await webrec.boot() } else { app.state = await local.get('state'); app.me = app.state.user; was = app.state.signed_in }
  } catch (e) {
    root.replaceWith(h('div', { id: 'app' }, h('main', { style: 'grid-column:1/-1;margin:auto' }, empty(e.message, button('.main', 'Riprova', () => location.reload()))))); return
  }
  root.append(side, main); drawSide(); await connect(); loadFolders(); show()
  if (!web && !app.state.config.onboarded) settings.onboarding()
  if (web && 'serviceWorker' in navigator) navigator.serviceWorker.register('sw.js').catch(() => {})
}
start()

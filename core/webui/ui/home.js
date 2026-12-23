// The first page: what is being recorded, what comes next, the meetings.
import { h, fill, api, local, app, web, on, fmt, button, dialog, field, select, check, menu, toast, go, openURL, copy, confirm, empty, query, platforms, languages, signedIn, policy, pickFile, ApiError, emit, failed } from './lib.js'
import { device as browser } from './webrec.js'

const desktop = {
  start: (x) => local.post('recording', x), stop: () => local.post('recording/stop'), pause: () => local.post('recording/pause'), resume: () => local.post('recording/resume'), discard: () => local.post('recording/discard'),
  note: (text) => local.post('recording/note', { text }), forget: (minutes) => local.post('recording/forget', { minutes }), retry: (id) => local.post(`pending/${id}/retry`), drop: (id) => local.del('pending/' + id),
}
export const device = web ? browser : desktop

/** Starts a recording, asking first whether people know when the company wants it. */
export async function record(x) {
  try { await device.start(x) } catch (e) {
    if (e.code !== 'notice_required') throw e
    if (await confirm('Hai avvisato i partecipanti?', 'La tua azienda chiede di dire a tutti che la riunione viene registrata, prima di iniziare.', 'Sì, li ho avvisati')) await device.start({ ...x, notified: true })
    else return
  }
  if (app.state?.config?.consent_message || policy().notice_text) emit('started')
}

export async function options(x = {}) {
  const templates = (await api.get('templates').catch(() => ({ items: [] }))).items
  const c = app.state?.config || {}, s = app.me?.settings || {}
  const title = h('input', { value: x.title || '', placeholder: 'Riunione', maxLength: 300 }), people = h('textarea', { value: (x.participants || []).map((p) => p.name && p.email ? `${p.name} <${p.email}>` : fmt.person(p)).join('\n'), placeholder: 'Anna Rossi <anna@esempio.it>' })
  const where = select(web ? [['in_person', 'Di persona']] : [['other', 'In una chiamata'], ['in_person', 'Di persona (solo microfono)'], ...['zoom', 'teams', 'google_meet', 'slack', 'webex'].map((k) => [k, platforms[k]])], x.platform || (web ? 'in_person' : 'other'))
  const lang = select([['auto', 'Riconosci da solo'], ...Object.entries(languages)], c.language_hint || s.default_language || 'auto'), tpl = select(templates.map((t) => [t.id, t.name]), c.template || s.default_template || 'general')
  return dialog('Nuova registrazione', h('div', field('Titolo', title), field('Dove', where), field('Partecipanti', people, 'Uno per riga. Servono a riconoscere chi parla e a scrivere bene i nomi.'), h('div.row', h('div.grow', field('Lingua', lang)), h('div.grow', field('Tipo di riassunto', tpl)))),
    { ok: 'Registra', save: () => record({ title: title.value, platform: where.value, language: lang.value, template: tpl.value, participants: parsePeople(people.value), event_id: x.event_id || '' }) })
}
export function parsePeople(text) {
  return text.split(/[\n;]/).map((l) => l.trim()).filter(Boolean).map((l) => { const m = /^(.*?)\s*<?([^\s<>,]+@[^\s<>,]+)>?$/.exec(l); return m ? { name: m[1].replace(/^"|"$/g, '').trim() || undefined, email: m[2] } : { name: l } })
}

const words = (list, from) => list.slice(from).map((s) => h('p', h('span.who' + (s.speaker.label === 'me' ? '.me' : ''), who(s.speaker)), s.text))
export const who = (s) => fmt.person(s.participant) || (s.label === 'me' ? 'Io' : s.label?.startsWith('speaker_') ? 'Voce ' + s.label.slice(8) : 'Altri')

/** The card of the recording in progress. */
function recordingCard(ctx) {
  const box = h('div', { id: 'live' }); let state = '', parts = {}
  const draw = () => {
    const r = app.state?.recorder; if (!r) return
    if (r.state === 'idle') { fill(box, ); state = ''; return }
    if (state === r.meeting_id + r.state && parts.clock) { parts.clock.textContent = fmt.clock(r.elapsed_ms); return }
    const first = !state; state = r.meeting_id + r.state
    if (!first && parts.card) { // only the head changes: what the user is writing stays
      parts.head.replaceWith(parts.head = head(r)); return
    }
    const bar = (label) => { const b = h('b'); return [h('div.meter', label, h('i', b)), b] }
    const [m1, mic] = bar('Tu'), [m2, sys] = bar('Altri'), note = h('input', { placeholder: 'Scrivi una nota: finirà nel riassunto', 'aria-label': 'Nota', maxLength: 2000 }), saved = h('div.small.mut')
    const text = h('div.live.words', h('p.mut.small', 'Il testo compare qui qualche secondo dopo.')), help = h('div')
    parts = { mic, sys, head: head(r) }
    const add = async () => { const t = note.value.trim(); if (!t) return; await device.note(t); note.value = ''; saved.append(h('div', '✎ ' + t)) }
    parts.card = h('div.card', parts.head, h('div', { style: 'display:grid;gap:.3rem;margin:.7rem 0' }, m1, web || r.platform === 'in_person' ? null : m2),
      h('form.row', { onsubmit: (e) => { e.preventDefault(); add().catch(failed) } }, note, h('button', 'Aggiungi')), saved,
      h('div.row', { style: 'margin-top:.7rem' }, button('', 'Suggerimenti', suggest(help)),
        menu('Cancella…', [1, 5, 10, 15].map((n) => [n === 1 ? "L'ultimo minuto" : `Gli ultimi ${n} minuti`, async () => { if (await confirm('Cancellare questa parte?', 'Audio e testo di questi minuti vengono eliminati subito e non si recuperano.', 'Cancella', true)) { await device.forget(n); toast('Cancellato.'); load(true) } }]).concat([["Tutta la registrazione", async () => { if (await confirm('Buttare la registrazione?', 'Audio, testo e note vengono eliminati.', 'Butta via', true)) await device.discard() }, true]])),
        web || r.platform === 'in_person' ? null : button('', 'Avvisa in chat', async () => { const { result } = await local.post('notice'); toast({ posted: "Avviso scritto nella chat della chiamata." }[result] || "Non riesco a scrivere nella chat: l'avviso è negli appunti, incollalo tu.") })),
      help, text)
    let n = 0
    const load = async (fresh) => {
      if (box.isConnected === false && !first) return
      const id = app.state?.recorder?.meeting_id
      const d = web ? id && await api.get(`meetings/${id}/live`).catch(() => null) : await local.get('live').catch(() => null)
      if (!d) return
      const list = d.segments || []; if (fresh || list.length < n) { n = 0; fill(text, ) }
      const low = text.scrollHeight - text.scrollTop - text.clientHeight < 60
      if (n === 0 && list.length) fill(text, )
      text.append(...words(list, n)); n = list.length
      if (low) text.scrollTop = text.scrollHeight
    }
    parts.load = load; fill(box, parts.card); load()
  }
  function head(r) {
    parts.clock = h('span.clock.right', fmt.clock(r.elapsed_ms))
    return h('div.row', h('span.dot' + (r.state === 'paused' ? '.still' : '')), h('div.grow', h('strong', r.title || 'Riunione'), h('div.small.mut', r.state === 'paused' ? 'In pausa' : 'Sto registrando', ' · ', web ? 'elaborata dal server' : r.local ? 'resta su questo computer' : 'elaborata nel cloud')), parts.clock,
      r.state === 'paused' ? button('', 'Riprendi', () => device.resume()) : button('', 'Pausa', () => device.pause()), button('.rec', 'Termina', () => device.stop()))
  }
  ctx.on('state', draw); ctx.on('clock', (t) => { if (parts.clock) parts.clock.textContent = fmt.clock(t) })
  ctx.on('levels', (l) => { if (parts.mic) { parts.mic.style.width = Math.min(100, Math.sqrt(l.mic || 0) * 120) + '%'; parts.sys.style.width = Math.min(100, Math.sqrt(l.system || 0) * 120) + '%' } })
  ctx.on('live', () => parts.load?.()); ctx.every(8000, () => { if (app.state?.recorder?.state !== 'idle') parts.load?.() })
  if (!web) ctx.every(1000, async () => { const r = app.state?.recorder; if (r?.state === 'recording' && parts.clock) parts.clock.textContent = fmt.clock(r.elapsed_ms += 1000) })
  draw(); return box
}
function suggest(help) {
  return async () => {
    fill(help, h('p.mut.small', 'Ci penso…'))
    try {
      const id = app.state.recorder.meeting_id
      if (web && !id) throw new ApiError(0, '', 'Non è ancora stato detto nulla.')
      const s = web ? await api.post(`meetings/${id}/suggestions`) : await local.post('suggestions')
      const l = (t, a) => a?.length ? [h('h3', t), h('ul', { style: 'margin:0;padding-left:1.2rem' }, a.map((x) => h('li', x)))] : null
      fill(help, h('div.note', { style: 'margin-top:.7rem' }, h('p', s.recap), l('Potresti chiedere', s.questions), l('Ancora aperto', s.open)))
    } catch (e) { fill(help, ); throw e }
  }
}

const states = { finalizing: 'In elaborazione', uploading: 'Invio in corso', processing: 'In elaborazione', failed: 'Non riuscita', recording: 'In registrazione', ready: 'Pronta' }
function pendingList(ctx) {
  const box = h('div')
  const draw = () => {
    const l = app.state?.pending || []
    fill(box, l.length ? h('ul.list', l.map((p) => h('li', h('div.grow', h('div.t', p.title), p.error ? h('div.small.err', p.error) : h('div.small.mut', states[p.state] || p.state, p.percent ? ` · ${p.percent}%` : ''), p.percent && !p.error ? h('progress', { max: 100, value: p.percent }) : null),
      p.error ? button('', 'Riprova', () => device.retry(p.client_id)) : null, button('.link.bad', 'Elimina', async () => { if (await confirm('Eliminare la registrazione?', 'Non è ancora diventata una nota: audio e testo andranno persi.', 'Elimina', true)) await device.drop(p.client_id) })))) : '')
  }
  ctx.on('state', draw); draw(); return box
}

function nextCard(ctx) {
  const box = h('div')
  const draw = (e) => fill(box, e && app.state?.recorder?.state === 'idle' ? h('div.note.row', h('div.grow', h('strong', e.title || 'Riunione'), h('div.small', fmt.day(e.start), ', ', fmt.hour(e.start), e.participants?.length ? ' · ' + e.participants.map(fmt.person).slice(0, 4).join(', ') : '')),
    e.join_url ? button('.main', web ? 'Partecipa' : 'Partecipa e registra', () => web ? openURL(e.join_url) : local.post('join', { event_id: e.id })) : button('', 'Registra', () => options({ ...e, event_id: e.id, platform: 'in_person' }))) : '')
  const call = h('div')
  const drawCall = () => { const c = app.state?.detected_call; fill(call, c && app.state.recorder.state === 'idle' ? h('div.note.row', h('div.grow', h('strong', 'Sei in una chiamata' + (platforms[c.platform] && c.platform !== 'other' ? ' su ' + platforms[c.platform] : '')), h('div.small', c.app)), button('.main', 'Registra', () => record({ platform: c.platform })), button('', 'Non ora', () => local.post('detected/dismiss'))) : '') }
  if (web) api.get('calendar/events' + query({ from: fmt.iso(new Date()), to: fmt.iso(new Date()) })).then((d) => draw(d.items?.find((e) => new Date(e.end) > new Date()))).catch(() => {})
  else { const f = () => { draw(app.state?.next_event); drawCall() }; ctx.on('state', f); f() }
  return h('div', call, box)
}

export function meetingItem(m) {
  return h('li', h('a.item', { href: '#/m/' + m.id }, h('div.t', m.title), h('div.small.mut', fmt.hour(m.started_at), m.duration_ms ? ' · ' + fmt.long(m.duration_ms) : '', m.participants?.length ? ' · ' + m.participants.map(fmt.person).filter(Boolean).slice(0, 4).join(', ') + (m.participants.length > 4 ? ` e altri ${m.participants.length - 4}` : '') : '')),
    m.status && m.status !== 'ready' ? h('span.tag' + (m.status === 'failed' ? '.bad' : '.on'), states[m.status] || m.status) : null, m.on_device && !m.synced ? h('span.tag', 'Solo qui') : null)
}
/** Meetings by day, a page at a time. */
export function meetingList(ctx, filter, none) {
  const box = h('div'), foot = h('div.row', { style: 'justify-content:center' }); let next = '', last = '', count = 0
  const load = async (fresh) => {
    const d = await api.get('meetings' + query({ ...filter, limit: fresh && count > 30 ? Math.min(100, count) : 30, cursor: fresh ? '' : next }))
    if (fresh) { fill(box, ); last = ''; count = 0 }
    if (d.offline) box.prepend(h('p.small.mut', 'Il server non risponde: vedi solo quello che è su questo computer.'))
    for (const m of d.items) { const k = fmt.day(m.started_at); if (k !== last) { last = k; box.append(h('div.day', k), h('ul.list')) } box.lastChild.append(meetingItem(m)); count++ }
    if (!count) fill(box, none)
    next = d.next_cursor; fill(foot, next ? button('', 'Mostra altre', () => load()) : '')
    return d.items
  }
  let wait
  const again = () => { clearTimeout(wait); wait = setTimeout(() => load(true).catch(() => {}), 300) }
  for (const e of ['ready', 'library']) ctx.on(e, again)
  ctx.every(10000, () => { if (box.querySelector('.tag.on')) again() }) // some are being processed
  const first = load().catch((e) => fill(box, empty(e.message, button('', 'Riprova', () => load(true)))))
  return { node: h('div', box, foot), first }
}

export async function page(ctx) {
  const buttons = h('div.row.right'), notes = h('div')
  const draw = () => {
    const s = app.state, idle = s?.recorder?.state === 'idle'
    fill(buttons, ...(idle ? [button('', 'Importa', importDialog), web ? null : button('', 'Opzioni…', () => options()), button('.rec', '● Registra', () => web ? options() : record({}))].filter(Boolean) : []))
    fill(notes, ...[
      !web && s.outdated ? h('div.note.warn', 'La tua azienda chiede una versione più recente di Botless: aggiorna per continuare a registrare.') : null,
      !web && s.update ? h('div.note.row', h('div.grow', `È uscita la versione ${s.update.version} di Botless.`), button('', 'Scarica', () => openURL(s.update.url))) : null,
      !web && s.local && !s.asr_ready ? h('div.note.row', h('div.grow', h('strong', 'Mancano i modelli per lavorare su questo computer'), h('div.small', signedIn() ? 'Scaricali, oppure scegli il cloud nelle impostazioni.' : 'Scaricali, oppure accedi per usare il cloud.')), button('.main', 'Scegli i modelli', () => go('impostazioni/modelli'))) : null,
      !web && !s.local && !s.signed_in ? h('div.note.row', h('div.grow', 'Accedi per elaborare le riunioni nel cloud.'), button('.main', 'Accedi', () => local.post('signin'))) : null,
    ].filter(Boolean))
  }
  ctx.on('state', draw)
  ctx.on('started', () => { const t = app.state?.config?.consent_message || policy().notice_text; if (t && !app.state?.config?.post_notice) notes.append(h('div.note.row', h('div.grow.small', 'Ricorda di avvisare chi partecipa: «' + t + '»'), button('', 'Copia', () => copy(t)))) })
  draw()
  const list = meetingList(ctx, {}, empty('Qui troverai le tue riunioni. Avvia una registrazione, oppure importa un file.'))
  await list.first
  if (web && ctx.q.get('registra')) { history.replaceState(null, '', '#/'); setTimeout(() => options().catch(failed)) }
  return h('div', h('header.top', h('h1', 'Riunioni'), buttons), notes, recordingCard(ctx), nextCard(ctx), pendingList(ctx), list.node)
}

async function importDialog() {
  const box = h('div.stack'); let close
  const link = h('input', { type: 'url', placeholder: 'https://…', 'aria-label': 'Link' })
  box.append(h('div', h('h3', 'Un file audio o video'), button('.main', 'Scegli il file…', async () => {
    if (!web) { const r = await local.post('import'); if (r.cancelled) return } else {
      const f = await pickFile('audio/*,video/*'); if (!f) return
      toast('Invio di «' + f.name + '» in corso: non chiudere la pagina.'); await api.post('imports' + query({ title: f.name.replace(/\.[^.]+$/, '') }), f, { 'Content-Type': f.type.startsWith('audio/') || f.type.startsWith('video/') ? f.type : 'application/octet-stream' })
    }
    toast('Importazione avviata.'); emit('library'); close()
  })))
  if (signedIn()) box.append(h('div', h('h3', 'Un link'), h('div.row', link, button('', 'Importa', async () => { if (!link.value) return; await api.post('imports', { url: link.value }); toast('Importazione avviata.'); emit('library'); close() })), h('p.small.mut', 'Un file sul web, oppure un video di YouTube o Vimeo se il server lo permette. Se ne occupa sempre il server.')),
    h('div', h('h3', "Le note di un'altra app"), button('', 'Granola e altri (CSV)…', async () => {
      const r = web ? await (async () => { const f = await pickFile('.csv,.json,.md,.txt,.zip'); return f ? api.post('imports/notes?source=' + (/granola/i.test(f.name) ? 'granola' : 'csv'), f, { 'Content-Type': 'text/csv' }) : { cancelled: true } })() : await local.post('import_notes?source=granola')
      if (!r.cancelled) { toast(r.imported === 1 ? 'Una nota importata.' : r.imported + ' note importate.'); close(); go('note') }
    })))
  const d = dialog('Importa', box, { ok: '' }); close = () => box.closest('dialog')?.close(); await d
}

export async function folder(ctx) {
  const f = app.folders.find((x) => x.id === ctx.params.id) || (await api.get('folders')).items.find((x) => x.id === ctx.params.id)
  if (!f) throw new ApiError(404, '', '')
  const mine = f.owner_id === app.me?.id
  document.title = f.name + ' – Botless'
  const edit = async () => {
    const name = h('input', { value: f.name, required: true }), team = check('Condivisa con il team', f.shared), can = check('Il team può modificare', f.team_can_edit)
    const r = await dialog('Cartella', h('div', field('Nome', name), app.me?.workspace ? [team, can] : h('p.small.mut', 'Per condividerla crea prima un team, dalle impostazioni.')), { save: () => api.patch('folders/' + f.id, { name: name.value, shared: team.querySelector('input').checked, team_can_edit: can.querySelector('input').checked }) })
    if (r) { emit('folders'); ctx.reload() }
  }
  const list = meetingList(ctx, { folder_id: f.id }, empty('Nessuna riunione. Aprine una e scegli «Sposta in una cartella».')), notes = (await api.get('notes' + query({ folder_id: f.id })).catch(() => ({ items: [] }))).items
  await list.first
  return h('div', h('header.top', h('h1', f.name), f.shared ? h('span.tag.on', 'Team') : null, mine ? h('div.row.right', button('', 'Modifica', edit), button('.bad', 'Elimina', async () => { if (await confirm('Eliminare la cartella?', 'Le riunioni e le note restano, fuori dalla cartella.', 'Elimina', true)) { await api.del('folders/' + f.id); emit('folders'); go('') } })) : null),
    notes.length ? [h('h2', 'Note'), h('ul.list', notes.map((n) => h('li', h('a.item', { href: '#/note/' + n.id }, h('div.t', n.title || 'Senza titolo')))))] : null, list.node)
}

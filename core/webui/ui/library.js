// Search, calendar, notes, tasks, people.
import { h, fill, api, local, app, web, fmt, button, dialog, confirm, field, check, select, toast, go, openURL, markdown, empty, query, signedIn, failed, icon, esc, emit, platforms } from './lib.js'
import { meetingList, options } from './home.js'
import { earlier } from './meeting.js'

const signIn = (text) => h('div', h('h1', ''), empty(text, web ? null : button('.main', 'Accedi', () => local.post('signin'))))

export async function search(ctx) {
  const q = h('input', { type: 'search', value: ctx.q.get('q') || '', placeholder: 'Parole dette, scritte o riassunte', 'aria-label': 'Cerca', autofocus: true }), from = h('input', { type: 'date', 'aria-label': 'Dal', value: ctx.q.get('from') || '' }), to = h('input', { type: 'date', 'aria-label': 'Al', value: ctx.q.get('to') || '' }), out = h('div'); let turn = 0
  const run = async () => {
    const t = q.value.trim(), n = ++turn; if (!t) { fill(out, ); return }
    history.replaceState(null, '', '#/cerca' + query({ q: t, from: from.value, to: to.value }))
    let l; try { l = (await api.get('search' + query({ q: t, from: from.value, to: to.value, limit: 40 }))).items } catch (e) { failed(e); return }
    if (n !== turn) return
    fill(out, l.length ? h('ul.list', l.map((x) => h('li', h('a.item', { href: x.note_id ? '#/note/' + x.note_id : `#/m/${x.meeting_id}${x.kind === 'transcript' ? '?t=' + x.start_ms : ''}` }, h('div.t', x.title), h('div.small', mark(x.text, t)), h('div.small.mut', x.started_at ? fmt.date(x.started_at) : '', { transcript: ' · detto a ' + fmt.clock(x.start_ms), summary: ' · nel riassunto', note: 'Nota' }[x.kind] || ''))))) : empty('Nessun risultato.', button('', 'Chiedilo all’assistente', () => go('chat'))))
  }
  let wait; for (const i of [q, from, to]) i.addEventListener('input', () => { clearTimeout(wait); wait = setTimeout(run, 300) })
  ctx.shown = () => { q.focus(); run() }
  return h('div', h('header.top', h('h1', 'Cerca')), h('div.row', { style: 'margin-bottom:1rem' }, q, h('label.row.small.mut', 'Dal', from), h('label.row.small.mut', 'al', to)), out)
}
/** The passage with the words looked for in bold. */
function mark(text, q) {
  const w = q.toLowerCase().split(/\s+/).filter((x) => x.length > 2).map((x) => x.replace(/[.*+?^${}()|[\]\\]/g, '\\$&')); let t = text
  if (!w.length) return t.slice(0, 280)
  const at = t.toLowerCase().search(new RegExp(w.join('|'))); if (at > 140) t = '…' + t.slice(at - 100); if (t.length > 300) t = t.slice(0, 300) + '…'
  return t.split(new RegExp('(' + w.join('|') + ')', 'gi')).map((p, i) => i % 2 ? h('strong', p) : p)
}

export async function calendar(ctx) {
  if (!signedIn()) return signIn('Accedi per vedere il tuo calendario Google o Outlook.')
  const at = ctx.q.get('dal') ? new Date(ctx.q.get('dal') + 'T00:00') : new Date(), end = new Date(at); end.setDate(end.getDate() + 13)
  let d
  try { d = await api.get('calendar/events' + query({ from: fmt.iso(at), to: fmt.iso(end) })) } catch (e) {
    if (e.status !== 409) throw e
    return h('div', h('h1', 'Calendario'), empty(e.message, button('.main', 'Collega un calendario', () => go('impostazioni/integrazioni'))))
  }
  const move = (n) => () => { const x = new Date(at); x.setDate(x.getDate() + n); go('calendario?dal=' + fmt.iso(x)) }
  const box = h('div'); let last = ''
  for (const e of d.items) {
    const k = fmt.day(e.start); if (k !== last) { last = k; box.append(h('div.day', k), h('ul.list')) }
    const over = new Date(e.end) < new Date()
    box.lastChild.append(h('li', h('div', { style: 'width:5.6rem' }, h('div', fmt.hour(e.start)), h('div.small.mut', fmt.hour(e.end))), h('div.grow', h('div.t', e.title || 'Senza titolo'), h('div.small.mut', [platforms[e.platform], e.participants?.map(fmt.person).filter(Boolean).slice(0, 5).join(', ')].filter(Boolean).join(' · '))),
      button('', 'Prepara', () => prepare(e)), over ? null : e.join_url ? button('', web ? 'Partecipa' : 'Partecipa e registra', () => web ? openURL(e.join_url) : local.post('join', { event_id: e.id })) : button('', 'Registra', () => options({ title: e.title, participants: e.participants, event_id: e.id, platform: 'in_person' }))))
  }
  if (!d.items.length) {
    const c = d.problems?.length ? [] : (await api.get('connections')).items.filter((x) => x.kind === 'calendar')
    box.append(c.length && c.every((x) => x.status !== 'ok') ? empty('Collega il calendario per avere titoli, partecipanti e promemoria.', button('.main', 'Collega il calendario', () => go('impostazioni/integrazioni'))) : empty('Nessun evento in queste due settimane.'))
  }
  return h('div', h('header.top', h('h1', 'Calendario'), h('div.row.right', button('', '←', move(-14), { 'aria-label': 'Due settimane prima' }), button('', 'Oggi', () => go('calendario')), button('', '→', move(14), { 'aria-label': 'Due settimane dopo' }))),
    d.problems?.length ? h('div.note.warn', h('p', { style: 'margin:0' }, typeof d.problems[0] === 'string' ? d.problems.join(' ') : d.problems.map((p) => p.message || p.provider).join(' ')), h('a', { href: '#/impostazioni/integrazioni' }, 'Controlla i collegamenti')) : null, box)
}
/** What was said before with the people of an event. */
async function prepare(e) {
  const me = app.me?.email?.toLowerCase(), people = (e.participants || []).filter((p) => p.email && p.email.toLowerCase() !== me).slice(0, 8)
  const all = (await Promise.all(people.map((p) => api.get('people/' + esc(p.email)).catch(() => ({ meetings: [] }))))).flatMap((x) => x.meetings), seen = new Set()
  const l = all.filter((m) => !seen.has(m.id) && seen.add(m.id)).sort((a, b) => b.started_at.localeCompare(a.started_at)).slice(0, 6)
  await dialog(e.title || 'Riunione', h('div', e.agenda ? h('div.card.mail.small', e.agenda) : null, l.length ? [h('h3', 'Riunioni precedenti con queste persone'), l.map(earlier)] : h('p.mut', 'Nessuna riunione precedente con queste persone.')), { ok: '', wide: true })
}

export async function notes(ctx) {
  if (!signedIn()) return signIn('Accedi per scrivere note e ritrovarle ovunque.')
  const l = (await api.get('notes')).items
  return h('div', h('header.top', h('h1', 'Note'), h('div.row.right', button('.main', 'Nuova nota', async () => { const n = await api.post('notes', { title: 'Senza titolo', body: '' }); go('note/' + n.id + '?modifica=1') }))),
    l.length ? h('ul.list', l.map((n) => h('li', h('a.item', { href: '#/note/' + n.id }, h('div.t', n.title || 'Senza titolo'), h('div.small.mut', fmt.date(n.updated_at), n.body ? ' · ' + n.body.replace(/[#*`_>\-[\]]/g, ' ').replace(/\s+/g, ' ').trim().slice(0, 110) : '')), n.source ? h('span.tag', n.source === 'agent' ? 'Assistente' : 'Importata') : null))) : empty('Nessuna nota. Scrivine una, oppure importale da Granola dalla pagina Riunioni.'))
}
export async function note(ctx) {
  let n = await api.get('notes/' + ctx.params.id), saved = JSON.stringify([n.title, n.body]), timer
  const title = h('input.title', { value: n.title, 'aria-label': 'Titolo', readOnly: !n.can_edit, maxLength: 500 }), body = h('textarea', { value: n.body, 'aria-label': 'Testo', rows: 18, placeholder: 'Scrivi qui. Puoi usare il Markdown: # titolo, - elenco, **grassetto**.' }), view = h('div'), state = h('span.small.mut')
  const save = async () => { clearTimeout(timer); const now = JSON.stringify([title.value, body.value]); if (now === saved || !n.can_edit) return; state.textContent = 'Salvo…'; try { n = await api.patch('notes/' + n.id, { title: title.value, body: body.value }); saved = now; state.textContent = 'Salvata' } catch (e) { state.textContent = 'Non salvata'; timer = setTimeout(save, 5000); toast(e.message, true) } }
  const later = () => { state.textContent = ''; clearTimeout(timer); timer = setTimeout(save, 900) }
  title.addEventListener('input', later); body.addEventListener('input', later); ctx.leave(() => { save() })
  let writing = n.can_edit && (!n.body || !!ctx.q.get('modifica'))
  const draw = () => { toggle.textContent = writing ? 'Fine' : 'Modifica'; fill(view, writing ? body : n.body || body.value ? markdown(body.value) : h('p.mut', 'Vuota.')) }
  const toggle = button('', '', async () => { if (writing) await save(); writing = !writing; draw(); if (writing) body.focus() })
  draw(); ctx.shown = () => { if (ctx.q.get('modifica')) { title.focus(); title.select() } }
  const move = async () => { const s = select([['', 'Nessuna'], ...app.folders.map((f) => [f.id, f.name])], n.folder_id || ''); const r = await dialog('Sposta la nota', field('Cartella', s), { ok: 'Sposta', save: () => api.patch('notes/' + n.id, { folder_id: s.value || null }) }); if (r) { n = r; toast('Spostata.') } }
  return h('div', title, h('div.row', { style: 'margin:.5rem 0 1rem' }, n.can_edit ? toggle : null, n.can_edit && app.folders.length ? button('', 'Sposta', move) : null, n.meeting_id ? h('a', { href: '#/m/' + n.meeting_id }, 'Apri la riunione') : null, state, n.can_edit ? h('div.right', button('.link.bad', 'Elimina', async () => { if (await confirm('Eliminare la nota?', 'Non si può recuperare.', 'Elimina', true)) { saved = JSON.stringify([title.value, body.value]); await api.del('notes/' + n.id); go('note') } })) : null), view)
}

export async function tasks(ctx) {
  const all = ctx.q.get('tutte') === '1', l = (await api.get('tasks' + (all ? '?all=1' : ''))).items, mine = ctx.q.get('mie') === '1'
  const me = (app.me?.email || app.state?.config?.email || '').toLowerCase(), name = (app.me?.name || app.state?.config?.name || '').toLowerCase()
  const own = (o) => o && (me && o.email?.toLowerCase() === me || name && o.name?.toLowerCase() === name || o.name === 'Io')
  const show = mine ? l.filter((t) => own(t.item.owner)) : l, today = fmt.iso(new Date())
  show.sort((a, b) => (a.item.due_date || '9999').localeCompare(b.item.due_date || '9999') || b.meeting_at.localeCompare(a.meeting_at))
  const to = (o) => go('attivita' + query({ tutte: all ? '1' : '', mie: mine ? '1' : '', ...o }))
  return h('div', h('header.top', h('h1', 'Attività')), h('div.row', { style: 'margin-bottom:1rem;gap:1.4rem' }, check('Solo le mie', mine, (v) => to({ mie: v ? '1' : '' })), check('Anche quelle fatte', all, (v) => to({ tutte: v ? '1' : '' }))),
    show.length ? h('ul.list', show.map((t) => { const a = t.item, li = h('li' + (a.done ? '.done' : ''), h('input', { type: 'checkbox', checked: !!a.done, 'aria-label': 'Fatto: ' + a.text, onchange: async (e) => { const v = e.target.checked; try { await api.patch(`meetings/${t.meeting_id}/action_items/${t.n}`, { done: v }); li.classList.toggle('done', v) } catch (x) { e.target.checked = !v; failed(x) } } }), h('a.item', { href: '#/m/' + t.meeting_id }, h('div.t', a.text), h('div.small.mut', [fmt.person(a.owner), t.meeting_title, fmt.date(t.meeting_at)].filter(Boolean).join(' · '))), a.due_date ? h('span.tag' + (a.due_date < today && !a.done ? '.bad' : ''), fmt.date(a.due_date + 'T12:00')) : null); return li })) : empty(mine ? 'Nessuna attività a tuo nome.' : 'Nessuna attività aperta.'))
}

export async function people(ctx) {
  const l = (await api.get('people')).items, list = h('div')
  const q = h('input', { type: 'search', placeholder: 'Nome, email o azienda', 'aria-label': 'Filtra', oninput: () => draw() })
  const group = check('Raggruppa per azienda', false, () => draw())
  const item = (p) => h('li', h('a.item', { href: '#/persone/' + esc(p.email) }, h('div.t', p.name || p.email), h('div.small.mut', [p.name ? p.email : '', p.meetings === 1 ? '1 riunione' : p.meetings + ' riunioni', 'ultima il ' + fmt.date(p.last_meeting)].filter(Boolean).join(' · '))))
  const draw = () => {
    const t = q.value.toLowerCase(), f = l.filter((p) => `${p.name} ${p.email} ${p.company}`.toLowerCase().includes(t))
    if (!f.length) { fill(list, empty(l.length ? 'Nessuno con questo nome.' : 'Qui compaiono le persone che incontri, prese dai partecipanti delle riunioni.')); return }
    if (!group.querySelector('input').checked) { fill(list, h('ul.list', f.map(item))); return }
    const by = Map.groupBy ? Map.groupBy(f, (p) => p.company || 'Altri') : f.reduce((m, p) => m.set(p.company || 'Altri', [...(m.get(p.company || 'Altri') || []), p]), new Map())
    fill(list, ...[...by].sort().flatMap(([c, x]) => [h('h2', c), h('ul.list', x.map(item))]))
  }
  draw(); return h('div', h('header.top', h('h1', 'Persone')), h('div.row', { style: 'margin-bottom:1rem' }, q, group), list)
}
export async function person(ctx) {
  const d = await api.get('people/' + esc(ctx.params.id)), all = (await api.get('people').catch(() => ({ items: [] }))).items.find((p) => p.email === d.email)
  const open = d.meetings.flatMap((m) => (m.open_items || []).map((t) => [m, t]))
  return h('div', h('header.top', h('div', h('h1', all?.name || d.email), h('p.mut', all?.name ? d.email : '', all?.company ? ' · ' + all.company : ''))), open.length ? [h('h2', 'Ancora aperto'), h('ul.list', open.slice(0, 10).map(([m, t]) => h('li', h('a.item', { href: '#/m/' + m.id }, h('div', t), h('div.small.mut', m.title, ' · ', fmt.date(m.started_at))))))] : null, h('h2', 'Riunioni insieme'), d.meetings.length ? d.meetings.map(earlier) : empty('Nessuna riunione.'))
}

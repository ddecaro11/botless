// A meeting: summary, words, notes, what came before, questions.
import { h, fill, api, local, app, web, fmt, button, dialog, confirm, field, select, check, menu, tabs, toast, copy, openURL, markdown, empty, platforms, languages, signedIn, policy, go, emit, esc } from './lib.js'
import { who, parsePeople } from './home.js'
import { box as chatBox } from './chat.js'

const stages = { importing: 'Scarico il file', transcribing: 'Trascrivo', diarizing: 'Riconosco le voci', summarizing: 'Scrivo il riassunto' }

export async function page(ctx) {
  const id = ctx.params.id
  let m = await api.get('meetings/' + id)
  const root = h('div')
  if (m.status !== 'ready') return waiting(ctx, m, root)
  let sum = await api.get(`meetings/${id}/summary`), words = null
  const edit = m.can_edit
  document.title = m.title + ' – Botless'

  const title = h('input.title', { value: m.title, 'aria-label': 'Titolo', readOnly: !edit, maxLength: 500, onchange: async () => { try { m = await api.patch('meetings/' + id, { title: title.value }); document.title = m.title + ' – Botless' } catch (e) { title.value = m.title; toast(e.message, true) } } })
  const people = h('div.row'), body = h('div')
  const drawPeople = () => fill(people, ...m.participants.map((p) => p.email ? h('a.tag', { href: '#/persone/' + esc(p.email), title: p.email }, fmt.person(p)) : h('span.tag', fmt.person(p))), ...(edit ? [button('.link', m.participants.length ? 'Modifica' : 'Aggiungi partecipanti', async () => {
    const t = h('textarea', { value: m.participants.map((p) => p.name && p.email ? `${p.name} <${p.email}>` : fmt.person(p)).join('\n') })
    const r = await dialog('Partecipanti', field('Uno per riga', t, 'Per esempio: Anna Rossi <anna@esempio.it>'), { save: () => api.patch('meetings/' + id, { participants: parsePeople(t.value) }) })
    if (r) { m = r; drawPeople() }
  })] : []))
  drawPeople()

  const quick = async (action) => {
    const out = h('div', h('p.mut', 'Un attimo…')); let text = ''
    const d = dialog({ shorter: 'Più breve', tldr: 'In due righe', todo: 'Cose da fare', slack: 'Aggiornamento per Slack', email: 'Email di follow-up' }[action], out, { ok: 'Copia', save: async () => { if (!text) return false; await copy(text) } })
    try { text = (await api.post(`meetings/${id}/actions`, { action })).text; fill(out, action === 'slack' || action === 'email' ? h('div.mail', text) : markdown(text)) } catch (e) { fill(out, h('p.err', e.message)) }
    await d
  }
  const rewrite = async () => {
    const l = (await api.get('templates')).items, s = select(l.map((t) => [t.id, t.name]), m.template)
    const r = await dialog('Riscrivi il riassunto', h('div', field('Tipo di riassunto', s), h('p.small.mut', 'Le modifiche che hai fatto al riassunto andranno perse.')), { ok: 'Riscrivi', save: () => api.post(`meetings/${id}/summary`, { template: s.value }).then(() => true) })
    if (r) ctx.reload()
  }
  const move = async () => {
    const s = select([['', 'Nessuna'], ...app.folders.map((f) => [f.id, f.name + (f.shared ? ' (team)' : '')])], m.folder_id || '')
    const r = await dialog('Sposta in una cartella', app.folders.length ? field('Cartella', s, 'Chi vede una cartella del team vede anche le sue riunioni.') : h('p', 'Non hai ancora cartelle: creane una con il + nella barra a sinistra.'), { ok: app.folders.length ? 'Sposta' : '', save: () => api.patch('meetings/' + id, { folder_id: s.value }) })
    if (r) { m = r; toast('Spostata.') }
  }
  const sync = m.on_device && !m.synced && signedIn() && !policy().disable_sync ? async () => { const r = await local.post(`meetings/${id}/sync`); toast('Testo inviato al tuo account.'); emit('library'); if (r.id !== id) go('m/' + r.id); else ctx.reload() } : null
  const only = m.on_device && !m.synced
  const actions = h('div.row',
    only ? (sync ? button('', 'Invia al mio account', sync, { title: "Solo il testo, mai l'audio" }) : null) : signedIn() && edit ? [button('', 'Condividi', () => share(m)), button('', 'Esporta', () => exportTo(m, sum))] : null,
    menu('Copia', [['Il riassunto', async () => copy(await api.get(`meetings/${id}/markdown`))], m.can_read_transcript && ['Riassunto e trascrizione', async () => copy(await api.get(`meetings/${id}/markdown?transcript=1`))], m.can_read_transcript && ['La trascrizione', async () => copy(await api.get(`meetings/${id}/transcript?format=txt`))], m.can_read_transcript && ['I sottotitoli (SRT)', async () => copy(await api.get(`meetings/${id}/transcript?format=srt`))]]),
    menu('Azioni rapide', [['Più breve', () => quick('shorter')], ['In due righe', () => quick('tldr')], ['Cose da fare', () => quick('todo')], ['Aggiornamento per Slack', () => quick('slack')], ['Email di follow-up', () => quick('email')]]),
    edit ? menu('Altro', [['Modifica il riassunto', () => editSummary()], ['Riscrivi con un altro modello', rewrite], !only && ['Sposta in una cartella', move], ['Elimina', async () => { if (await confirm('Eliminare la riunione?', 'Riassunto, trascrizione e audio vengono eliminati per sempre, anche per chi la vede con un link.', 'Elimina', true)) { await api.del('meetings/' + id); emit('library'); go('') } }, true]]) : null)

  // ---- summary ----
  const refs = (r) => m.can_read_transcript ? (r || []).slice(0, 3).map((x) => h('button.time', { type: 'button', title: 'Vai a questo punto', onclick: () => openAt(x.start_ms) }, fmt.clock(x.start_ms))) : null
  const points = (t, l) => l?.length ? [h('h2', t), h('ul', l.map((x) => h('li', x.text, refs(x.refs))))] : null
  const toggle = (n) => async (e) => { const v = e.target.checked; try { await api.patch(`meetings/${id}/action_items/${n}`, { done: v }); sum.action_items[n].done = v } catch (x) { e.target.checked = !v; toast(x.message, true) } }
  const summary = () => h('div.sum',
    sum.engine === 'extractive' ? h('div.note.warn.small', 'Senza un modello linguistico il riassunto è fatto solo di frasi prese dalla riunione. ', web ? '' : h('a', { href: '#/impostazioni/modelli' }, 'Scegli un modello'), edit && !web ? ', poi riscrivilo.' : '') : null,
    sum.overview ? h('p', sum.overview) : null, points('Punti principali', sum.key_points), points('Decisioni', sum.decisions),
    sum.action_items?.length ? [h('h2', 'Cose da fare'), h('ul.todo', sum.action_items.map((a, n) => h('li', h('input', { type: 'checkbox', checked: !!a.done, disabled: !edit, 'aria-label': 'Fatto: ' + a.text, onchange: toggle(n) }), h('div', a.text, refs(a.refs), a.owner || a.due_date ? h('div.small.mut', [fmt.person(a.owner), a.due_date && 'entro il ' + fmt.date(a.due_date + 'T12:00')].filter(Boolean).join(' · ')) : null))))] : null,
    (sum.sections || []).map((s) => points(s.title, s.items)),
    sum.follow_up_email ? [h('h2', 'Email di follow-up'), h('div.card', h('p', h('strong', sum.follow_up_email.subject)), h('div.mail', sum.follow_up_email.body), h('div.row', { style: 'margin-top:.8rem' }, button('', 'Copia', () => copy(sum.follow_up_email.body)), button('', 'Scrivi email', () => openURL('mailto:' + m.participants.map((p) => p.email).filter((e) => e && e !== app.me?.email).map(esc).join(',') + '?subject=' + esc(sum.follow_up_email.subject) + '&body=' + esc(sum.follow_up_email.body)))))] : null,
    !sum.overview && !sum.key_points?.length ? empty('In questa registrazione non si è sentito nulla da riassumere.') : null)
  const editSummary = async () => {
    const lines = (items, blank, extra) => { const ul = h('ul'); const add = (x) => { const i = h('input', { value: x.text, 'aria-label': 'Testo' }), li = h('li', i, extra?.(x), button('.link.bad', '✕', () => li.remove(), { 'aria-label': 'Togli' })); li.get = () => ({ ...x, text: i.value.trim(), ...(li.more?.() || {}) }); ul.append(li); if (extra) { const [o, d] = li.querySelectorAll('.o,.d'); li.more = () => ({ owner: o.value.trim() ? (fmt.person(x.owner) === o.value.trim() ? x.owner : parsePeople(o.value)[0]) : undefined, due_date: d.value || undefined }) } }; (items || []).forEach(add); return { node: h('div', ul, button('.link', '+ Aggiungi', () => { add({ text: '', ...blank }); ul.lastChild.querySelector('input').focus() })), get: () => [...ul.children].map((l) => l.get()).filter((x) => x.text) } }
    const over = h('textarea', { value: sum.overview }), k = lines(sum.key_points, { refs: [] }), d = lines(sum.decisions, { refs: [] }), a = lines(sum.action_items, { refs: [] }, (x) => [h('input.o', { value: fmt.person(x.owner), placeholder: 'Chi', 'aria-label': 'Chi', style: 'max-width:8rem' }), h('input.d', { type: 'date', value: x.due_date || '', 'aria-label': 'Entro', style: 'max-width:9rem' })]), secs = (sum.sections || []).map((s) => [s, lines(s.items, { refs: [] })])
    const mail = sum.follow_up_email, ms = mail && h('input', { value: mail.subject }), mb = mail && h('textarea', { value: mail.body, rows: 8 })
    const r = await dialog('Modifica il riassunto', h('div.edit', field('In breve', over), h('h3', 'Punti principali'), k.node, h('h3', 'Decisioni'), d.node, h('h3', 'Cose da fare'), a.node, secs.map(([s, l]) => [h('h3', s.title), l.node]), mail ? [h('h3', 'Email'), field('Oggetto', ms), field('Testo', mb)] : null), { wide: true, save: () => api.put(`meetings/${id}/summary`, { ...sum, overview: over.value.trim(), key_points: k.get(), decisions: d.get(), action_items: a.get(), sections: secs.map(([s, l]) => ({ ...s, items: l.get() })), follow_up_email: mail && { subject: ms.value, body: mb.value } }) })
    if (r) { sum = r; pick('sum') }
  }

  // ---- words ----
  const transcript = async (at) => {
    words ||= await api.get(`meetings/${id}/transcript`)
    if (!words.segments?.length) return empty('Nessuna parola riconosciuta.')
    let last = ''
    const find = h('input', { type: 'search', placeholder: 'Cerca nella trascrizione', 'aria-label': 'Cerca nella trascrizione', oninput: () => { const q = find.value.toLowerCase(); for (const p of list.children) p.hidden = !!q && !p.textContent.toLowerCase().includes(q) } })
    const name = async (sp) => {
      const n = h('input', { value: fmt.person(sp.participant), placeholder: 'Nome', 'data-focus': '' }), known = m.participants.filter((p) => fmt.person(p))
      const r = await dialog('Chi è questa voce?', h('div', field('Nome', n, 'Vale per tutta la riunione. Lascia vuoto per togliere il nome.'), known.length ? h('div.row', known.map((p) => h('button', { type: 'button', onclick: () => { n.value = fmt.person(p) } }, fmt.person(p)))) : null, h('p.small.mut', { style: 'margin-top:.8rem' }, (app.me?.settings?.voiceprints || app.state?.config?.voiceprints) ? 'Botless ricorderà questa voce per le prossime riunioni.' : null)), { save: () => { const v = n.value.trim(), p = known.find((x) => fmt.person(x) === v); return api.put(`meetings/${id}/speakers/${esc(sp.label)}`, p || { name: v }).then((t) => t || true) } })
      if (r) { words = r.segments ? r : null; pick('words') }
    }
    const list = h('div.words', words.segments.map((s) => { const same = s.speaker.label === last; last = s.speaker.label; return h('p', { 'data-at': s.start_ms, 'data-end': s.end_ms }, same ? null : edit ? h('button.link.who' + (s.speaker.label === 'me' ? '.me' : ''), { type: 'button', title: 'Cambia nome', onclick: () => name(s.speaker) }, who(s.speaker)) : h('span.who', who(s.speaker)), s.text, ' ', h('span.small.mut', fmt.clock(s.start_ms))) }))
    if (at !== undefined) requestAnimationFrame(() => { const p = [...list.children].findLast((x) => +x.dataset.at <= at + 500) || list.firstChild; p.classList.add('hit'); p.scrollIntoView({ block: 'center' }) })
    return h('div', h('div', { style: 'margin-bottom:1rem' }, find), list)
  }

  // ---- notes ----
  const notes = async () => {
    const own = only ? [] : (await api.get('notes?meeting_id=' + id).catch(() => ({ items: [] }))).items
    const taken = h('textarea', { rows: Math.max(4, m.notes?.length || 0), value: (m.notes || []).map((n) => n.text).join('\n'), 'aria-label': 'Note prese durante la riunione', readOnly: !edit })
    return h('div', h('h2', 'Prese durante la riunione'), taken, edit ? h('div.row', { style: 'margin-top:.5rem' }, button('', 'Salva', async () => { const old = m.notes || []; m = await api.patch('meetings/' + id, { notes: taken.value.split('\n').map((t) => t.trim()).filter(Boolean).map((t) => ({ text: t, offset_ms: old.find((o) => o.text === t)?.offset_ms || 0 })) }); toast('Salvato.') })) : null,
      only || !signedIn() ? null : [h('h2', 'Note collegate'), own.length ? h('ul.list', own.map((n) => h('li', h('a.item', { href: '#/note/' + n.id }, h('div.t', n.title || 'Senza titolo'))))) : h('p.mut', 'Nessuna.'), button('', 'Nuova nota', async () => { const n = await api.post('notes', { title: m.title, body: '', meeting_id: id }); go('note/' + n.id) })])
  }
  const before = async () => {
    const l = (await api.get(`meetings/${id}/context`)).meetings
    return l.length ? h('div', h('p.mut', 'Le ultime riunioni con le stesse persone.'), l.map(earlier)) : empty('Nessuna riunione precedente con queste persone.')
  }

  const list = [['sum', 'Riassunto'], m.can_read_transcript && ['words', 'Trascrizione'], (m.notes || edit) && ['notes', 'Note'], ['before', 'Riunioni precedenti'], ['ask', 'Chiedi']].filter(Boolean)
  let bar, turn = 0
  const pick = async (tab, at) => {
    const n = ++turn; for (const b of bar.children) b.setAttribute('aria-selected', String(b.dataset.id === tab))
    let node; try { node = await { sum: summary, words: transcript, notes, before, ask: () => chatBox(ctx, { meeting: id, here: only }) }[tab](at) } catch (e) { node = empty(e.message) }
    if (n === turn) fill(body, node)
  }
  const openAt = (t) => pick('words', t)
  bar = tabs(list, 'sum', pick)
  await pick(ctx.q.get('t') && m.can_read_transcript ? 'words' : 'sum', +ctx.q.get('t') || 0)
  root.append(title, h('p.small.mut', { style: 'margin:.2rem 0 .6rem' }, fmt.day(m.started_at), ', ', fmt.hour(m.started_at), m.duration_ms ? ' · ' + fmt.long(m.duration_ms) : '', m.platform && m.platform !== 'other' ? ' · ' + (platforms[m.platform] || m.platform) : '', languages[m.language] ? ' · ' + languages[m.language] : '', only ? ' · solo su questo computer' : ''), people, h('div', { style: 'margin-top:1rem' }, actions), bar, body)
  return root
}

export const earlier = (p) => h('div.card', h('a', { href: '#/m/' + p.id }, h('strong', p.title)), h('div.small.mut', fmt.date(p.started_at)), p.overview ? h('p', { style: 'margin:.5rem 0 0' }, p.overview) : null, p.open_items?.length ? [h('h3', 'Ancora da fare'), h('ul', { style: 'margin:0;padding-left:1.2rem' }, p.open_items.map((x) => h('li', x)))] : null)

function waiting(ctx, m, root) {
  const text = h('p'), bar = h('progress', { max: 100 }), buttons = h('div.row')
  const draw = () => {
    text.textContent = m.status === 'failed' ? m.error?.message || 'Elaborazione non riuscita.' : m.status === 'recording' ? 'Registrazione in corso.' : (stages[m.progress?.stage] || 'Elaborazione in corso') + '…'
    text.className = m.status === 'failed' ? 'err' : ''; bar.hidden = m.status !== 'processing'; if (m.progress?.percent) bar.value = m.progress.percent; else bar.removeAttribute('value')
    fill(buttons, ...[m.status === 'failed' ? button('.main', 'Riprova', async () => { await api.post(`meetings/${m.id}/retry`); m.status = 'processing'; draw() }) : null, button('.bad', 'Elimina', async () => { if (await confirm('Eliminare la riunione?', 'Audio e testo vengono eliminati per sempre.', 'Elimina', true)) { await api.del('meetings/' + m.id); emit('library'); go('') } })].filter(Boolean))
  }
  ctx.every(3000, async () => { if (m.status === 'failed') return; const n = await api.get('meetings/' + m.id).catch(() => null); if (!n || !ctx.here()) return; m = n; if (m.status === 'ready') ctx.reload(); else draw() })
  draw(); root.append(h('h1', m.title), h('p.small.mut', fmt.when(m.started_at)), h('div.card', { style: 'margin-top:1rem' }, text, bar, buttons)); return root
}

// ---- sharing ----

async function share(m) {
  const body = h('div'), p = policy()
  const domain = (app.me?.email || '').split('@')[1]
  const draw = async () => {
    const l = (await api.get(`meetings/${m.id}/shares`)).items
    const who = h('input', { type: 'email', placeholder: 'email@esempio.it', 'aria-label': 'Email' }), role = select([['viewer', 'Può leggere'], ['editor', 'Può modificare']], 'viewer', null, { 'aria-label': 'Permesso' }), msg = h('textarea', { placeholder: 'Messaggio (facoltativo)', 'aria-label': 'Messaggio', maxLength: 2000, style: 'min-height:3rem' })
    const words = check('Comprendi la trascrizione', false), ends = select([['', 'Nessuna scadenza'], ['7', 'Scade tra 7 giorni'], ['30', 'Scade tra 30 giorni']], '', null, { 'aria-label': 'Scadenza' })
    const make = async (x) => { const r = await api.post(`meetings/${m.id}/shares`, { ...x, include_transcript: words.querySelector('input').checked, expires_at: ends.value ? new Date(Date.now() + ends.value * 864e5).toISOString() : undefined }); await draw(); return r }
    fill(body, h('div.row', who, role), h('div', { style: 'margin:.5rem 0' }, msg), h('div.row', { style: 'margin-bottom:.8rem' }, words, ends),
      h('div.row', button('.main', 'Invita per email', async () => { if (!who.value) return; await make({ kind: 'invite', target: who.value, role: role.value, message: msg.value }); toast('Invito inviato.') }), p.public_links === false ? null : button('', 'Crea un link', async () => { const r = await make({ kind: 'link' }); await copy(r.url, 'Link copiato: chi lo ha può leggere.') }), app.me?.workspace && domain ? button('', 'Link per ' + domain, async () => { const r = await make({ kind: 'domain', target: domain, role: role.value }); await copy(r.url, 'Link copiato.') }) : null),
      l.length ? [h('h3', 'Chi può vederla'), h('ul.list', l.map((s) => h('li', h('div.grow', h('div.t', { link: 'Chiunque abbia il link', domain: 'Chi ha un’email ' + s.target, invite: s.target }[s.kind]), h('div.small.mut', s.role === 'editor' ? 'Può modificare' : 'Può leggere', s.include_transcript ? ', anche la trascrizione' : '', s.expires_at ? ' · fino al ' + fmt.date(s.expires_at) : '')), button('', 'Copia link', () => copy(s.url)), button('.link.bad', 'Revoca', async () => { await api.del(`meetings/${m.id}/shares/${s.id}`); await draw() }))))] : h('p.small.mut', { style: 'margin-top:1rem' }, 'Per ora la vedi solo tu', m.folder_id ? ' e chi ha accesso alla cartella' : '', '.'))
  }
  await draw(); await dialog('Condividi', body, { ok: '' })
}

async function exportTo(m, sum) {
  const [c, done] = await Promise.all([api.get('connections'), api.get(`meetings/${m.id}/exports`)])
  const l = c.items.filter((x) => x.status === 'ok' && x.kind !== 'calendar'), body = h('div')
  if (!l.length) { if (await dialog('Esporta', h('p', 'Collega prima un servizio: HubSpot, Salesforce, Notion, Slack, Jira, Linear, Asana, GitHub o Gmail.'), { ok: 'Vai alle integrazioni' })) go('impostazioni/integrazioni'); return }
  const draw = (items) => fill(body, h('ul.list', l.map((x) => {
    const sent = items.filter((e) => e.provider === x.provider)
    return h('li', h('div.grow', h('div.t', x.name), sent.length ? h('div.small', sent.map((e) => e.url ? [h('button.link', { type: 'button', onclick: () => openURL(e.url) }, 'Apri ' + e.item.replace(/^action:/, '«').replace(/^(«.*)$/, '$1»')), ' '] : null)) : h('div.small.mut', x.kind === 'tasks' ? 'Crea un’attività per ogni cosa da fare' : x.kind === 'crm' ? 'Aggiunge il riassunto ai contatti della riunione' : x.kind === 'email' ? 'Prepara una bozza di email' : 'Invia il riassunto')),
      button('', sent.length ? 'Invia ancora' : 'Invia', async () => { const r = await api.post(`meetings/${m.id}/exports`, { provider: x.provider, action_items: x.kind === 'tasks' ? await choose(sum) : undefined }); toast('Fatto.'); draw(r.items) }))
  })))
  draw(done.items); await dialog('Esporta', body, { ok: '' })
}
async function choose(sum) {
  const l = (sum.action_items || []).map((a, n) => [n, a]).filter(([, a]) => !a.done)
  if (!l.length) throw new Error('Non ci sono cose da fare in questa riunione.')
  const boxes = l.map(([n, a]) => { const c = check(a.text, true); c.n = n; return c })
  const r = await dialog('Quali attività creare?', h('div', boxes), { ok: 'Crea', save: () => boxes.filter((c) => c.querySelector('input').checked).map((c) => c.n) })
  if (!r?.length) throw Object.assign(new Error(''), { code: 'cancelled' })
  return r
}

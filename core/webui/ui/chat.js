// Questions about the meetings, answered with their sources. The assistant
// asks before changing anything.
import { h, fill, api, app, web, fmt, button, stream, markdown, go, confirm, empty, failed, signedIn, policy, on } from './lib.js'

const source = (s) => h('a.tag', { href: s.note_id ? '#/note/' + s.note_id : `#/m/${s.meeting_id}${s.start_ms ? '?t=' + s.start_ms : ''}`, title: s.text }, s.title, s.started_at ? ' · ' + fmt.date(s.started_at) : '')
const unique = (l) => { const seen = new Set(); return (l || []).filter((s) => { const k = (s.meeting_id || s.note_id) + '/' + (s.start_ms || 0); return !seen.has(k) && seen.add(k) }).slice(0, 8) }

/** A conversation, on its own page or inside a meeting. */
export async function box(ctx, { id = '', meeting, here } = {}) {
  const log = h('div.chat', { 'aria-live': 'polite' }), text = h('textarea', { rows: 1, 'aria-label': 'Domanda', placeholder: meeting ? 'Chiedi qualcosa su questa riunione' : 'Chiedi qualcosa sulle tue riunioni', oninput: () => { text.style.height = 'auto'; text.style.height = Math.min(text.scrollHeight + 2, 190) + 'px' }, onkeydown: (e) => { if (e.key === 'Enter' && !e.shiftKey && !e.isComposing) { e.preventDefault(); form.requestSubmit() } } })
  const send = h('button.main', 'Chiedi'); let busy = false
  const action = (a) => {
    const el = h('div.card'); const draw = () => fill(el, h('strong', a.title), preview(a), a.status === 'pending' ? h('div.row', { style: 'margin-top:.7rem' }, button('.main', 'Approva', decide(true)), button('', 'No', decide(false))) : h('div.small.' + (a.status === 'failed' ? 'err' : 'mut'), { done: '✓ ', rejected: 'Non fatto.', failed: '', running: 'In corso…' }[a.status], a.status === 'rejected' ? '' : a.result || ''))
    const decide = (approve) => async () => { a = await api.post(`chats/${id}/actions/${a.id}`, { approve }); draw() }
    draw(); return el
  }
  const answer = (m) => h('div.a', markdown(m.text), (m.actions || []).map(action), m.sources?.length ? h('div.sources', unique(m.sources).map(source)) : null)
  const form = h('form.ask', { onsubmit: async (e) => {
    e.preventDefault(); const q = text.value.trim(); if (!q || busy) return
    busy = send.disabled = true; text.value = ''; text.style.height = 'auto'; log.querySelector('.empty')?.remove()
    const mine = h('div.q', q), out = h('div.a', h('p.mut', 'Cerco…')); log.append(mine, out); mine.scrollIntoView({ block: 'start', behavior: 'smooth' }); let said = ''
    try {
      const r = await stream('chats' + (id ? '/' + id : ''), { text: q, meeting_id: meeting, on_device: here || undefined }, (t) => { said += t; fill(out, markdown(said)) })
      const fresh = !id; id = r.chat_id || id; out.replaceWith(answer(r.message)); if (fresh && !meeting) { history.replaceState(null, '', '#/chat/' + id); ctx.fresh?.() }
    } catch (x) { out.remove(); mine.remove(); text.value = q; failed(x) } finally { busy = send.disabled = false; text.focus() }
  } }, text, send)
  if (id) for (const m of (await api.get('chats/' + id)).messages) log.append(m.role === 'user' ? h('div.q', m.text) : answer(m))
  else if (!meeting) log.append(empty('Per esempio: «Cosa abbiamo deciso sui prezzi con Acme?», «Di cosa devo occuparmi questa settimana?», «Crea una nota con i punti aperti».'))
  return h('div', log, form)
}
function preview(a) {
  const i = a.input || {}; const l = Object.entries(i).filter(([k, v]) => typeof v === 'string' && v && !/id$/.test(k) && !a.title.includes(v))
  return l.length ? h('div.small.mail', { style: 'margin-top:.4rem;max-height:12rem;overflow:auto' }, l.map(([, v]) => v).join('\n\n')) : null
}

export async function page(ctx) {
  const id = ctx.params.id || '', list = h('div')
  ctx.fresh = async () => {
    const l = (await api.get('chats').catch(() => ({ items: [] }))).items
    fill(list, l.length ? h('details', { open: !location.hash.includes('/chat/') && l.length < 6 }, h('summary.small.mut', 'Conversazioni precedenti'), h('ul.list', { style: 'margin-top:.5rem' }, l.slice(0, 50).map((c) => h('li', h('a.item', { href: '#/chat/' + c.id }, h('div.t', c.title), h('div.small.mut', fmt.when(c.updated_at), c.on_device ? ' · su questo computer' : '')), button('.link.bad', 'Elimina', async () => { if (await confirm('Eliminare la conversazione?', 'Le note e le attività che ha creato restano.', 'Elimina', true)) { await api.del('chats/' + c.id); if (c.id === id) go('chat'); else ctx.fresh() } }))))) : '')
  }
  ctx.fresh()
  return h('div', h('header.top', h('h1', 'Chiedi'), id ? h('div.row.right', button('', 'Nuova conversazione', () => go('chat'))) : null), list, await box(ctx, { id, here: !web && (!signedIn() || policy().processing === 'local' || app.state.config.processing === 'local' && !app.state.config.sync_text) }))
}

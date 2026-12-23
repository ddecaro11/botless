// Settings of the account and of this computer.
import { h, fill, api, local, app, web, fmt, button, dialog, confirm, field, check, select, toast, copy, openURL, go, empty, languages, signedIn, policy, esc, emit, failed } from './lib.js'
import * as team from './team.js'

const tabsFor = () => [
  ['generali', 'Generali', general], !web && ['registrazione', 'Registrazione', recording], !web && ['modelli', 'Dove elaborare', models], ['riassunti', 'Tipi di riassunto', templates], ['dizionario', 'Dizionario', dictionary], ['voci', 'Voci', voices], !web && ['dettatura', 'Dettatura', dictation],
  signedIn() && ['integrazioni', 'Integrazioni', integrations], signedIn() && ['team', 'Team', team.page], signedIn() && ['sviluppatori', 'API e webhook', developers], ['privacy', 'Privacy', privacy],
].filter(Boolean)

export async function page(ctx) {
  const list = tabsFor(), cur = list.find(([id]) => id === ctx.params.tab) || list[0]
  const body = await cur[2](ctx)
  return h('div.wide', h('header.top', h('h1', 'Impostazioni')), h('div.pin', h('nav', { 'aria-label': 'Impostazioni' }, list.map(([id, t]) => h('a', { href: '#/impostazioni/' + id, 'aria-current': id === cur[0] ? 'page' : null }, t))), h('div', body)))
}
const set = async (x) => { app.state = await local.patch('config', x); emit('state', app.state) }
/** A preference that follows the account, or stays here without one. */
const pref = async (remote, here) => { if (signedIn()) { app.me = await api.patch('me', { settings: { ...app.me.settings, ...remote } }) } else await set(here); toast('Salvato.') }

async function general() {
  const c = app.state.config, u = app.me, s = u?.settings || { default_language: c.language_hint, default_template: c.template, summary_language: c.summary_language }
  const tpl = (await api.get('templates')).items
  const name = h('input', { value: (signedIn() ? u?.name : c.name) || '', onchange: async () => { try { if (signedIn()) app.me = await api.patch('me', { name: name.value }); else await set({ name: name.value }); toast('Salvato.') } catch (e) { failed(e) } } })
  return h('div', signedIn() ? h('div.card', h('div.row', h('div.grow', h('strong', u?.email), h('div.small.mut', u?.workspace ? 'Team ' + u.workspace.name : 'Account personale', u?.limits?.monthly_minutes ? ` · ${u.limits.used_minutes} minuti su ${u.limits.monthly_minutes} questo mese` : '')), button('', 'Esci', async () => {
      if (!await confirm('Uscire?', web ? 'Dovrai accedere di nuovo per vedere le tue riunioni.' : 'Le riunioni salvate su questo computer restano qui.', 'Esci')) return
      if (web) { await fetch('/logout', { method: 'POST', headers: { 'X-Botless': '1' } }); location.href = '/login?next=/app/' } else await local.post('signout')
    })), u?.limits?.monthly_minutes ? h('progress', { max: u.limits.monthly_minutes, value: Math.min(u.limits.used_minutes, u.limits.monthly_minutes), style: 'margin-top:.6rem' }) : null)
    : h('div.card.row', h('div.grow', h('strong', 'Non hai fatto l’accesso'), h('div.small.mut', 'Botless funziona anche così, tutto su questo computer. Con un account hai sincronizzazione, calendario, condivisione e integrazioni.')), button('.main', 'Accedi', () => local.post('signin'))),
    field('Il tuo nome', name, 'Serve ad attribuirti le cose da fare.'), signedIn() || web ? null : field('La tua email', h('input', { type: 'email', value: c.email, onchange: (e) => set({ email: e.target.value }).catch(failed) }), 'Resta su questo computer: serve a riconoscerti tra i partecipanti.'),
    field('Lingua delle riunioni', select([['auto', 'Riconosci da solo'], ...Object.entries(languages)], s.default_language || 'auto', (v) => pref({ default_language: v }, { language_hint: v })), 'Con il riconoscimento automatico vanno bene anche le riunioni in più lingue.'),
    field('Lingua del riassunto', select([['', 'Quella della riunione'], ...Object.entries(languages)], s.summary_language || '', (v) => pref({ summary_language: v }, { summary_language: v }))),
    field('Tipo di riassunto', select(tpl.map((t) => [t.id, t.name]), s.default_template || 'general', (v) => pref({ default_template: v }, { template: v }))),
    web ? null : [check('Apri Botless all’accensione del computer', c.auto_start, (v) => set({ auto_start: v })),
      policy().disable_markdown_folder ? null : h('div', h('h2', 'Copia in Markdown'), h('p.mut.small', 'Riunioni e note vengono salvate anche come file di testo in una cartella, per esempio quella di Obsidian.'), h('div.row', h('code', c.markdown_dir || 'Nessuna cartella'), button('', 'Scegli…', async (e) => { const { path } = await local.post('pick_folder'); if (path) { await set({ markdown_dir: path }); go('impostazioni/generali?' + Date.now()) } }), c.markdown_dir ? button('.link', 'Togli', async () => { await set({ markdown_dir: '' }); go('impostazioni/generali?' + Date.now()) }) : null)),
      h('p.small.mut', { style: 'margin-top:2rem' }, 'Botless ', app.state.version)])
}

function recording() {
  const c = app.state.config, p = policy(), msg = h('textarea', { value: c.consent_message, onchange: () => set({ consent_message: msg.value }).then(() => toast('Salvato.'), failed) })
  return h('div', h('h2', { style: 'margin-top:0' }, 'Chiamate'),
    check('Accorgiti quando inizia una chiamata', c.auto_detect_calls, (v) => set({ auto_detect_calls: v }), 'Zoom, Teams, Meet, Slack e le chiamate nel browser.', { disabled: p.disable_call_detection }),
    check('Registra subito, senza chiedere', c.auto_record, (v) => set({ auto_record: v })), check('Avvisami un minuto prima delle riunioni in calendario', c.reminders, (v) => set({ reminders: v })),
    h('h2', 'Audio'), check('Togli l’eco degli altri dal microfono', c.cancel_echo, (v) => set({ cancel_echo: v }), 'Utile quando non usi le cuffie.'),
    h('h2', 'Avviso ai partecipanti'), p.require_notice ? h('div.note.small', 'La tua azienda chiede di avvisare sempre chi partecipa.') : null, field('Messaggio', msg),
    check('Scrivilo da solo nella chat', c.post_notice, (v) => set({ post_notice: v }), 'Su Zoom e Teams, all’inizio della registrazione. Negli altri casi il messaggio viene copiato negli appunti.'),
    h('p.small.mut', 'Per scrivere nella chat, macOS chiede il permesso «Accessibilità».'))
}

async function models(ctx) {
  const c = app.state.config, p = policy(), d = await local.get('models'), hw = d.hardware, forced = p.processing
  const where = h('div', [['auto', 'Decidi tu', d.strong ? 'Questo computer è abbastanza potente: le riunioni restano qui.' : 'Questo computer farebbe fatica: le riunioni vanno nel cloud.'], ['local', 'Solo su questo computer', "L'audio non esce mai. Serve scaricare i modelli."], ['cloud', 'Nel cloud', 'Su server in Europa. Serve un account.']].map(([v, t, n]) => h('label.check', h('input', { type: 'radio', name: 'where', checked: (forced || c.processing) === v, disabled: !!forced, onchange: () => set({ processing: v }).catch(failed) }), h('span', t, h('small', n)))))
  const list = h('div'), bars = {}
  const row = (m) => {
    const bar = h('progress', { max: 100, hidden: true }), note = h('div.small.mut')
    const side = h('div'); let dl = m.download
    const draw = () => {
      const going = dl && !dl.error; bar.hidden = !going; if (going) bar.value = dl.total ? dl.done / dl.total * 100 : 0
      note.className = 'small ' + (dl?.error ? 'err' : 'mut'); note.textContent = dl?.error || (going ? `${fmt.size(dl.done)} di ${fmt.size(dl.total)}` : [fmt.size(m.size), m.ram_gb ? `da ${m.ram_gb} GB di memoria` : '', m.license].filter(Boolean).join(' · '))
      fill(side, !m.allowed ? h('span.tag', 'Non consentito') : going ? button('', 'Annulla', async () => { await local.del('models/' + esc(m.id)); dl = null; draw() }) : m.installed ? h('div.row', h('span.tag.on', 'Installato'), button('.link.bad', 'Elimina', async () => { if (await confirm('Eliminare il modello?', 'Potrai scaricarlo di nuovo.', 'Elimina', true)) { await local.del('models/' + esc(m.id)); ctx.reload() } })) : button(m.recommended ? '.main' : '', 'Scarica', async () => { await local.post('models/' + esc(m.id)); dl = { done: 0, total: m.size }; draw() }))
    }
    bars[m.id] = (x) => { dl = x; if (!x.error && x.total && x.done >= x.total) ctx.reload(); else draw() }
    draw(); return h('li', h('div.grow', h('div.t', m.name, ' ', m.recommended ? h('span.tag.on', 'Consigliato') : null, m.fits ? null : h('span.tag', 'Troppo grande per questo computer')), m.description ? h('div.small', m.description) : null, note, bar), side)
  }
  const kind = (k) => d.items.filter((m) => m.kind === k), llms = kind('llm'), asr = kind('asr')
  const custom = h('div', { hidden: c.llm !== 'custom' }, field('Indirizzo', h('input', { value: c.custom_llm_url, placeholder: 'http://127.0.0.1:11434/v1', onchange: (e) => set({ custom_llm_url: e.target.value }).catch(failed) }), 'Ollama, LM Studio o un altro server compatibile con OpenAI.'), field('Modello', h('input', { value: c.custom_llm_model, placeholder: 'qwen3.5:4b', onchange: (e) => set({ custom_llm_model: e.target.value }).catch(failed) })), field('Chiave', h('input', { type: 'password', autocomplete: 'off', placeholder: 'Se serve', onchange: (e) => set({ custom_llm_key: e.target.value }).then(() => toast('Chiave salvata.'), failed) }), 'Conservata nel portachiavi del sistema.'))
  fill(list, h('h2', 'Per trascrivere'), h('ul.list', asr.map(row)), asr.filter((m) => m.installed).length > 1 ? field('Modello in uso', select([['', 'Il primo installato'], ...asr.filter((m) => m.installed).map((m) => [m.id, m.name])], c.asr_model, (v) => set({ asr_model: v }))) : null,
    h('h2', 'Per riassumere e rispondere'), llms.length ? h('ul.list', llms.map(row)) : null,
    field('Modello in uso', select([['', 'Il migliore disponibile'], ...llms.filter((m) => m.installed).map((m) => [m.id, m.name]), hw.apple_intelligence && ['apple', 'Apple Intelligence'], !p.disable_custom_llm && ['custom', 'Un mio server (Ollama e simili)'], ['none', 'Nessuno: solo frasi prese dalla riunione']].filter(Boolean), c.llm, async (v) => { await set({ llm: v }); custom.hidden = v !== 'custom' })), custom)
  ctx.on('models', (x) => bars[x.id]?.(x))
  return h('div', h('h2', { style: 'margin-top:0' }, 'Dove elaborare le riunioni'), forced ? h('div.note.small', 'Scelta fatta dalla tua azienda.') : null, where,
    signedIn() && !p.disable_sync ? check('Sincronizza il testo delle riunioni fatte qui', c.sync_text, (v) => set({ sync_text: v }), "Le ritrovi sugli altri dispositivi. L'audio resta sul computer.") : null,
    h('p.small.mut', `Questo computer: ${hw.ram_gb} GB di memoria, ${hw.cores} core`, hw.gpu ? ', ' + hw.gpu : '', hw.neural_engine ? ', Neural Engine' : '', '.'), list)
}

async function templates(ctx) {
  const l = (await api.get('templates')).items
  const edit = async (t = { name: '', instructions: '', sections: [] }) => {
    const name = h('input', { value: t.name, required: true, maxLength: 100 }), ins = h('textarea', { value: t.instructions, placeholder: 'Per esempio: metti in evidenza budget, tempi e chi decide.' }), secs = h('div')
    const add = (s = { title: '', prompt: '' }) => { const d = h('div.card', field('Titolo della sezione', h('input.t', { value: s.title })), field('Cosa metterci', h('input.p', { value: s.prompt })), h('button.link.bad', { type: 'button', onclick: () => d.remove() }, 'Togli')); secs.append(d) }
    ;(t.sections || []).forEach(add)
    const shared = app.me?.workspace ? check('Disponibile per tutto il team', t.shared) : null
    const r = await dialog(t.id ? 'Modifica' : 'Nuovo tipo di riassunto', h('div', field('Nome', name), field('Istruzioni', ins), h('h3', 'Sezioni in più'), secs, button('.link', '+ Aggiungi una sezione', () => add()), shared), { save: () => { const x = { name: name.value, instructions: ins.value, sections: [...secs.children].map((d) => ({ title: d.querySelector('.t').value.trim(), prompt: d.querySelector('.p').value.trim() })).filter((s) => s.title), shared: !!shared?.querySelector('input').checked }; return t.id && !t.built_in ? api.put('templates/' + t.id, x) : api.post('templates', x) } })
    if (r) ctx.reload()
  }
  return h('div', h('div.row', { style: 'margin-bottom:1rem' }, h('p.mut.grow', { style: 'margin:0' }, 'Decidono cosa mettere nel riassunto.'), button('.main', 'Nuovo', () => edit())), h('ul.list', l.map((t) => h('li', h('div.grow', h('div.t', t.name), h('div.small.mut', (t.sections || []).map((s) => s.title).join(', '))), t.shared ? h('span.tag.on', 'Team') : null,
    t.built_in ? button('', 'Duplica', () => edit({ ...t, id: '', built_in: false, name: t.name + ' (copia)' })) : t.mine !== false ? [button('', 'Modifica', () => edit(t)), button('.link.bad', 'Elimina', async () => { if (await confirm('Eliminare?', 'I riassunti già scritti non cambiano.', 'Elimina', true)) { await api.del('templates/' + t.id); ctx.reload() } })] : null))))
}

async function dictionary(ctx) {
  const l = (await api.get('dictionary')).items, word = h('input', { placeholder: 'Parola giusta, es. Acme', 'aria-label': 'Parola', required: true, maxLength: 100 }), wrong = h('input', { placeholder: 'Scritta male come… (facoltativo)', 'aria-label': 'Correzioni' }), shared = app.me?.workspace ? check('Per tutto il team', false) : null
  return h('div', h('p.mut', 'Nomi, sigle e termini che Botless deve scrivere bene. I nomi dei partecipanti li conosce già.'), h('form.card', { onsubmit: async (e) => { e.preventDefault(); try { await api.put('dictionary/' + esc(word.value.trim()), { replaces: wrong.value.split(',').map((x) => x.trim()).filter(Boolean), shared: !!shared?.querySelector('input').checked }); ctx.reload() } catch (x) { failed(x) } } }, h('div.row', word, wrong, h('button.main', 'Aggiungi')), h('p.small.mut', { style: 'margin:.5rem 0' }, 'Più correzioni: separale con una virgola.'), shared),
    l.length ? h('ul.list', l.map((d) => h('li', h('div.grow', h('div.t', d.word), d.replaces?.length ? h('div.small.mut', 'al posto di: ' + d.replaces.join(', ')) : null), d.shared ? h('span.tag.on', 'Team') : null, d.mine === false ? null : button('.link.bad', 'Elimina', async () => { await api.del('dictionary/' + esc(d.word)); ctx.reload() })))) : empty('Nessuna parola.'))
}

async function voices(ctx) {
  const off = policy().disable_voiceprints, l = off ? [] : (await api.get('voiceprints')).items, on = signedIn() ? app.me?.settings?.voiceprints : app.state.config.voiceprints
  return h('div', off ? h('div.note', 'La tua azienda ha disattivato il riconoscimento delle voci.') : [check('Riconosci le persone dalla voce', on, async (v) => {
    if (v && !await confirm('Attivare le impronte vocali?', 'Quando dai un nome a una voce, Botless ne conserva una descrizione numerica per riconoscerla la volta dopo. È un dato biometrico: attivalo solo se hai il consenso delle persone. Puoi cancellare tutto quando vuoi.', 'Ho il consenso, attiva')) throw Object.assign(new Error(''), { code: 'cancelled' })
    if (!v && l.length && !await confirm('Disattivare?', 'Le voci salvate vengono cancellate.', 'Disattiva', true)) throw Object.assign(new Error(''), { code: 'cancelled' })
    await pref({ voiceprints: v }, { voiceprints: v }); ctx.reload()
  }, 'Cerca prima tra i partecipanti della riunione.'), l.length ? h('ul.list', l.map((v) => h('li', h('div.grow', h('div.t', v.name || v.email), v.name && v.email ? h('div.small.mut', v.email) : null), v.on_device ? h('span.tag', 'Su questo computer') : null, button('.link.bad', 'Elimina', async () => { await api.del('voiceprints/' + esc(v.id)); ctx.reload() })))) : on ? empty('Nessuna voce. Apri una trascrizione e dai un nome a chi parla.') : null])
}

function dictation() {
  const c = app.state.config, p = policy()
  if (p.disable_dictation) return h('div.note', 'La tua azienda ha disattivato la dettatura.')
  const key = h('input', { value: keyName(c.dictate_key), readOnly: true, 'aria-label': 'Combinazione di tasti', onkeydown: async (e) => {
    if (e.key === 'Tab') return; e.preventDefault(); if (['Control', 'Shift', 'Alt', 'Meta'].includes(e.key)) return
    const mods = [(e.ctrlKey || e.metaKey) && 'CmdOrCtrl', e.altKey && 'OptionOrAlt', e.shiftKey && 'Shift'].filter(Boolean); if (!mods.length && !/^F\d+$/.test(e.key)) return toast('Usa almeno un tasto tra Ctrl, Cmd, Alt e Maiusc.', true)
    const k = [...mods, e.code === 'Space' ? 'Space' : /^Key|^Digit/.test(e.code) ? e.code.slice(-1) : e.key].join('+'); try { await set({ dictate_key: k }); key.value = keyName(k); toast('Salvato.') } catch (x) { failed(x) }
  } })
  return h('div', h('p.mut', 'Premi i tasti, parla, premili di nuovo: il testo ripulito compare dove stai scrivendo, in qualsiasi app.'), check('Dettatura attiva', c.dictation, (v) => set({ dictation: v })), field('Tasti', key, 'Fai clic e premi la nuova combinazione.'), field('Traduci in', select([['', 'Non tradurre'], ...Object.entries(languages)], c.dictate_to, (v) => set({ dictate_to: v })), 'Per tradurre serve un modello linguistico.'),
    h('p.small.mut', 'Per incollare il testo, macOS chiede il permesso «Accessibilità».'))
}
const keyName = (k) => (k || '').replace('CmdOrCtrl', /Mac/.test(navigator.platform) ? '⌘' : 'Ctrl').replace('OptionOrAlt', /Mac/.test(navigator.platform) ? '⌥' : 'Alt').replace('Shift', 'Maiusc').replace('Space', 'Spazio').replaceAll('+', ' + ')

async function integrations(ctx) {
  const l = (await api.get('connections')).items
  const kinds = [['calendar', 'Calendari'], ['email', 'Email'], ['crm', 'CRM'], ['document', 'Documenti e messaggi'], ['tasks', 'Attività']]
  const connect = async (x, manual) => {
    if (!manual) { // back here the page shows the new state
      if (web) { location.href = '/connect/' + x.provider; return }
      await openURL('/connect/' + x.provider); toast('Continua nel browser.'); return
    }
    const names = { token: 'Token', site: 'Indirizzo del sito', email: 'Email dell’account' }, inputs = Object.fromEntries(x.manual_fields.map((f) => [f, h('input', { required: true, type: f === 'token' ? 'password' : 'text', autocomplete: 'off', placeholder: f === 'site' ? 'azienda.atlassian.net' : '' })]))
    if (await dialog('Collega ' + x.name, h('div', Object.entries(inputs).map(([f, i]) => field(names[f], i)), h('p.small.mut', 'Il token viene cifrato e usato solo per inviare ciò che chiedi.')), { ok: 'Collega', save: () => api.put('connections/' + x.provider, Object.fromEntries(Object.entries(inputs).map(([f, i]) => [f, i.value.trim()]))).then(() => true) })) ctx.reload()
  }
  const options = async (x) => {
    const s = x.settings || {}; let t = null
    if (x.kind !== 'crm') t = (await api.get(`connections/${x.provider}/targets`)).items
    const target = t && select([['', 'Scegli…'], ...t.map((y) => [y.id, y.name])], s.target?.id || ''), auto = check('Invia da solo ogni riunione pronta', s.auto), tasks = x.kind === 'crm' ? check('Crea anche le attività', s.tasks) : null
    const r = await dialog(x.name, h('div', target ? field({ slack: 'Canale', notion: 'Pagina o database', github: 'Repository', jira: 'Progetto', linear: 'Team', asana: 'Progetto' }[x.provider] || 'Destinazione', target) : null, auto, tasks), { save: () => api.patch('connections/' + x.provider, { target: target ? t.find((y) => y.id === target.value) || null : undefined, auto: auto.querySelector('input').checked, tasks: !!tasks?.querySelector('input').checked }) })
    if (r) ctx.reload()
  }
  const row = (x) => h('li', h('div.grow', h('div.t', x.name), h('div.small.mut', x.status === 'none' ? (x.oauth || x.manual_fields?.length ? '' : 'Da attivare sul server') : [x.account, x.status === 'expired' ? 'accesso scaduto' : x.settings?.target?.name, x.settings?.auto ? 'automatico' : ''].filter(Boolean).join(' · '))),
    x.status === 'ok' ? [['calendar', 'email'].includes(x.kind) ? null : button('', x.settings?.target || x.kind === 'crm' ? 'Opzioni' : 'Scegli dove', () => options(x)), button('.link.bad', 'Scollega', async () => { if (await confirm('Scollegare ' + x.name + '?', 'Quello che è già stato inviato resta lì.', 'Scollega', true)) { await api.del('connections/' + x.provider); ctx.reload() } })]
      : [x.oauth ? button('.main', x.status === 'expired' ? 'Ricollega' : 'Collega', () => connect(x)) : null, x.manual_fields?.length ? button('', 'Con un token', () => connect(x, true)) : null])
  // The browser is in front during the sign-in: look again when back.
  const again = () => { if (document.visibilityState === 'visible' && !document.querySelector('dialog')) ctx.reload() }; addEventListener('focus', again); ctx.leave(() => removeEventListener('focus', again))
  return h('div', kinds.map(([k, t]) => { const g = l.filter((x) => x.kind === k); return g.length ? [h('h2', { style: k === 'calendar' ? 'margin-top:0' : '' }, t), h('ul.list', g.map(row))] : null }))
}

async function developers(ctx) {
  const [keys, hooks] = await Promise.all([policy().disable_api_keys ? { items: [] } : api.get('api_keys'), api.get('webhooks')]), base = web ? location.origin : app.state.backend_url
  const secret = (title, value, note) => dialog(title, h('div', h('p', note), h('div.row', h('code', value), button('', 'Copia', () => copy(value)))), { ok: '' })
  const newKey = async () => {
    const name = h('input', { required: true, maxLength: 80, placeholder: 'Zapier' }), scope = select([['read', 'Solo lettura'], ['write', 'Lettura e scrittura']], 'read'), days = select([['90', '90 giorni'], ['365', 'Un anno'], ['0', 'Senza scadenza']], '90')
    const r = await dialog('Nuova chiave API', h('div', field('Nome', name), field('Permesso', scope), field('Durata', days)), { ok: 'Crea', save: () => api.post('api_keys', { name: name.value, scope: scope.value, expires_in_days: +days.value }) })
    if (r) { await secret('Chiave creata', r.key, 'Copiala adesso: non la vedrai più.'); ctx.reload() }
  }
  const newHook = async () => {
    const url = h('input', { type: 'url', required: true, placeholder: 'https://' }), ev = [['meeting.ready', 'Riunione pronta'], ['meeting.failed', 'Elaborazione non riuscita'], ['meeting.deleted', 'Riunione eliminata']].map(([v, t]) => { const c = check(t, v === 'meeting.ready'); c.v = v; return c })
    const r = await dialog('Nuovo webhook', h('div', field('Indirizzo', url), ev), { ok: 'Crea', save: () => api.post('webhooks', { url: url.value, events: ev.filter((c) => c.querySelector('input').checked).map((c) => c.v) }) })
    if (r) { await secret('Webhook creato', r.secret, 'Con questo segreto verifichi la firma di ogni invio. Copialo adesso: non lo vedrai più.'); ctx.reload() }
  }
  return h('div', h('h2', { style: 'margin-top:0' }, 'Chiavi API'), policy().disable_api_keys ? h('div.note', 'La tua azienda non permette le chiavi API.') : [keys.items.length ? h('ul.list', keys.items.map((k) => h('li', h('div.grow', h('div.t', k.name), h('div.small.mut', k.scope === 'write' ? 'Lettura e scrittura' : 'Solo lettura', k.last_used_at ? ' · usata il ' + fmt.date(k.last_used_at) : ' · mai usata', k.expires_at ? ' · scade il ' + fmt.date(k.expires_at) : '')), button('.link.bad', 'Revoca', async () => { if (await confirm('Revocare la chiave?', 'Chi la usa smetterà di funzionare subito.', 'Revoca', true)) { await api.del('api_keys/' + k.id); ctx.reload() } })))) : h('p.mut', 'Nessuna chiave.'), button('', 'Nuova chiave', newKey)],
    h('h2', 'Webhook'), hooks.items.length ? h('ul.list', hooks.items.map((k) => h('li', h('div.grow', h('div.t', k.url), h('div.small.mut', k.events.join(', '), k.last_status ? ' · ultimo invio: ' + k.last_status : '')), k.active ? null : h('span.tag.bad', 'Fermo'), button('.link.bad', 'Elimina', async () => { if (await confirm('Eliminare il webhook?', 'Non riceverai più avvisi a questo indirizzo.', 'Elimina', true)) { await api.del('webhooks/' + k.id); ctx.reload() } })))) : h('p.mut', 'Nessun webhook.'), button('', 'Nuovo webhook', newHook),
    h('h2', 'Assistenti AI (MCP)'), h('p.mut', 'Collega Claude o un altro assistente alle tue riunioni: aggiungi questo indirizzo come connettore, poi accedi.'), h('div.row', h('code', base + '/mcp'), button('', 'Copia', () => copy(base + '/mcp'))))
}

async function privacy(ctx) {
  const c = app.state.config, p = policy(), s = app.me?.settings
  const days = s && h('input', { type: 'number', min: 0, max: 3650, value: s.keep_audio_days, onchange: async () => { try { app.me = await api.patch('me', { settings: { ...app.me.settings, keep_audio_days: +days.value } }); toast('Salvato.') } catch (e) { failed(e) } } })
  const rules = [p.processing === 'local' && 'Le riunioni si elaborano solo sui computer.', p.processing === 'cloud' && 'Le riunioni si elaborano solo sul server.', p.require_notice && 'Bisogna avvisare i partecipanti prima di registrare.', p.block_external && 'Le riunioni con persone esterne non si registrano e non si condividono fuori.', p.retention_days && `Le riunioni vengono eliminate dopo ${p.retention_days} giorni.`, p.public_links === false && 'Niente link pubblici.', p.allowed_exports?.length && 'Esportazioni permesse: ' + p.allowed_exports.join(', ') + '.', p.models?.length && 'Modelli linguistici permessi: ' + p.models.join(', ') + '.', p.disable_sync && 'Il testo delle riunioni non lascia questo computer.'].filter(Boolean)
  return h('div', signedIn() && days ? field("Giorni di conservazione dell'audio sul server", days, 'Con 0 l’audio viene cancellato appena la trascrizione è pronta. Il testo resta finché non elimini la riunione.') : null,
    h('h2', 'Regole della tua azienda'), rules.length ? h('ul', rules.map((r) => h('li', r))) : h('p.mut', 'Nessuna.'),
    web ? null : [h('h2', 'Registro di questo computer'), h('p.mut', 'Cosa ha fatto Botless qui: registrazioni, invii, eliminazioni. Senza nessun contenuto delle riunioni.'), button('', 'Mostra', async () => { const t = await local.get('audit'); await dialog('Registro', h('pre.small.scroll', { style: 'max-height:50vh' }, typeof t === 'string' ? t || 'Vuoto.' : JSON.stringify(t)), { ok: 'Copia', wide: true, save: () => copy(typeof t === 'string' ? t : JSON.stringify(t)) }) })])
}

/** First start on a computer. */
export async function onboarding() {
  const s = app.state, d = await local.get('models').catch(() => null), forced = policy().processing
  const best = (k) => d?.items.find((m) => m.kind === k && m.recommended && m.allowed && !m.installed), asr = best('asr'), llm = best('llm')
  const pick = { v: forced || (s.config.processing !== 'auto' ? s.config.processing : d?.strong ? 'local' : 'cloud') }
  const opt = (v, t, n) => h('label.check.card', { style: 'padding:.8rem' }, h('input', { type: 'radio', name: 'w', checked: pick.v === v, disabled: !!forced, onchange: () => { pick.v = v } }), h('span', h('strong', t), h('small', n)))
  await dialog('Benvenuto in Botless', h('div', h('p', 'Botless ascolta l’audio del computer e scrive appunti e riassunti: nessun bot entra nella chiamata. Il sistema ti chiederà il permesso di usare microfono e audio la prima volta che registri.'), h('h3', 'Dove vuoi elaborare le riunioni?'),
    opt('local', 'Su questo computer', `L'audio non esce mai.${asr ? ' Scaricherà ' + fmt.size(asr.size + (llm?.size || 0)) + ' di modelli.' : ''}${d && !d.strong ? ' Questo computer è un po’ lento per farlo.' : ''}`), opt('cloud', 'Nel cloud', 'Su server in Europa, più veloce. Serve accedere.'),
    h('p.small.mut', 'Puoi cambiare idea nelle impostazioni. Ricorda di avvisare sempre chi partecipa che stai registrando.')), { ok: 'Inizia', save: async () => {
    await set({ onboarded: true, ...(forced ? {} : { processing: pick.v }) })
    if (pick.v === 'local') { for (const m of [asr, llm]) if (m) await local.post('models/' + esc(m.id)); if (asr) go('impostazioni/modelli') } else if (!s.signed_in) local.post('signin').catch(failed)
  } })
  if (!app.state.config.onboarded) set({ onboarded: true }).catch(() => {})
}

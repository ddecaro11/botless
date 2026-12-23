// The team: members, rules, sign-in, model, log. Most of it for admins.
import { h, fill, api, app, fmt, button, dialog, confirm, field, check, select, toast, copy, tabs, failed, esc, emit, empty } from './lib.js'

const roles = { owner: 'Proprietario', admin: 'Amministratore', member: 'Membro' }
export async function page(ctx) {
  if (!app.me?.workspace) {
    const name = h('input', { required: true, maxLength: 100, placeholder: 'Nome dell’azienda o del gruppo', 'aria-label': 'Nome' })
    return h('div', h('p', 'Con un team condividi cartelle, tipi di riassunto e dizionario, e decidi le regole per tutti.'), h('form.row', { onsubmit: async (e) => { e.preventDefault(); try { await api.post('workspace', { name: name.value }); await again(ctx) } catch (x) { failed(x) } } }, name, h('button.main', 'Crea il team')))
  }
  const w = await api.get('workspace'), admin = w.role !== 'member', body = h('div'), list = [['members', 'Persone'], ...(admin ? [['rules', 'Regole'], ['access', 'Accesso'], ['model', 'Modello'], ['log', 'Registro']] : [])]
  let turn = 0
  const pick = async (t) => { const n = ++turn; ctx.tab = t; try { const x = await { members, rules, access, model, log }[t](w, () => refresh(), admin); if (n === turn) fill(body, x) } catch (e) { fill(body, empty(e.message)) } }
  const refresh = async () => { Object.assign(w, await api.get('workspace')); await pick(ctx.tab) }
  await pick('members')
  return h('div', h('div.row', h('h2', { style: 'margin:0' }, w.name), admin ? button('.link', 'Rinomina', async () => { const n = h('input', { value: w.name, required: true }); if (await dialog('Nome del team', field('Nome', n), { save: () => api.patch('workspace', { name: n.value }).then(() => true) })) await again(ctx) }) : null), list.length > 1 ? tabs(list, 'members', pick) : null, body)
}
const again = async (ctx) => { app.me = await api.get('me'); emit('folders'); ctx.reload() }

async function members(w, refresh, admin) {
  const [m, inv] = await Promise.all([api.get('workspace/members'), admin ? api.get('workspace/invitations') : { items: [] }])
  const email = h('input', { type: 'email', required: true, placeholder: 'email@azienda.it', 'aria-label': 'Email' }), role = select([['member', 'Membro'], ['admin', 'Amministratore']], 'member', null, { 'aria-label': 'Ruolo' })
  return h('div', { style: 'margin-top:1rem' }, admin ? h('form.row', { style: 'margin-bottom:1rem', onsubmit: async (e) => { e.preventDefault(); try { await api.post('workspace/invitations', { email: email.value, role: role.value }); toast('Invito inviato.'); await refresh() } catch (x) { failed(x); refresh() } } }, email, role, h('button.main', 'Invita')) : null,
    h('ul.list', m.items.map((p) => { const me = p.id === app.me.id, can = admin && (w.role === 'owner' || p.role !== 'owner'); return h('li', h('div.grow', h('div.t', p.name || p.email, me ? ' (tu)' : ''), p.name ? h('div.small.mut', p.email) : null), p.active === false ? h('span.tag.bad', 'Disattivato') : null,
      can ? select(Object.entries(roles).filter(([r]) => r !== 'owner' || w.role === 'owner'), p.role, async (v) => { try { await api.patch('workspace/members/' + p.id, { role: v }); toast('Ruolo cambiato.') } finally { await refresh() } }, { style: 'width:auto', 'aria-label': 'Ruolo di ' + p.email }) : h('span.tag', roles[p.role]),
      can || me ? button('.link.bad', me ? 'Lascia' : 'Togli', async () => { if (await confirm(me ? 'Lasciare il team?' : 'Togliere ' + p.email + '?', 'Le sue riunioni restano sue; le cartelle che ha condiviso tornano private.', me ? 'Lascia' : 'Togli', true)) { await api.del('workspace/members/' + p.id); if (me) { app.me = await api.get('me'); location.hash = '#/impostazioni/generali' } else await refresh() } }) : null) })),
    inv.items.length ? [h('h3', 'Inviti in attesa'), h('ul.list', inv.items.map((i) => h('li', h('div.grow', i.email, h('div.small.mut', roles[i.role], ' · ', fmt.date(i.created_at))), button('.link.bad', 'Annulla', async () => { await api.del('workspace/invitations/' + esc(i.email)); await refresh() }))))] : null)
}

function rules(w) {
  let p = { ...w.policy }
  const save = async (x) => { const next = { ...p, ...x }; await api.patch('workspace', { policy: next }); p = w.policy = next; toast('Salvato: vale subito per tutti.') }
  const yes = (k, t, hint) => check(t, p[k], (v) => save({ [k]: v }), hint)
  const list = (k, label, hint, ph) => { const i = h('input', { value: (p[k] || []).join(', '), placeholder: ph || '', onchange: () => save({ [k]: i.value.split(',').map((x) => x.trim()).filter(Boolean) }).catch(failed) }); return field(label, i, hint) }
  const num = (k, label, hint, none) => { const i = h('input', { type: 'number', min: 0, value: p[k] ?? '', onchange: () => save({ [k]: i.value === '' ? none : +i.value }).catch(failed) }); return field(label, i, hint) }
  const text = h('textarea', { value: p.notice_text || '', onchange: () => save({ notice_text: text.value }).catch(failed) }), ver = h('input', { value: p.minimum_version || '', placeholder: '0.2.0', onchange: () => save({ minimum_version: ver.value.trim() }).catch(failed) })
  return h('div', h('h3', 'Registrazione'), field('Dove si elaborano le riunioni', select([['', 'Sceglie ognuno'], ['local', 'Solo sui computer'], ['cloud', 'Solo sul server']], p.processing, (v) => save({ processing: v }))),
    yes('require_notice', 'Bisogna avvisare i partecipanti prima di registrare'), field('Testo dell’avviso', text), yes('block_external', 'Niente riunioni con persone esterne', 'Vale per registrare e per condividere.'), list('internal_domains', 'Altri domini interni', 'Separati da virgole.', 'azienda.com, controllata.it'),
    h('h3', 'Conservazione'), num('retention_days', 'Elimina le riunioni dopo (giorni)', '0: mai.', 0), num('max_audio_days', "Conserva l'audio al massimo (giorni)", 'Vuoto: decide ognuno.', null),
    h('h3', 'Condivisione'), check('Permetti i link pubblici', p.public_links !== false, (v) => save({ public_links: v })), list('allowed_exports', 'Integrazioni permesse', 'Vuoto: tutte. Per esempio: hubspot, slack.'), yes('disable_api_keys', 'Niente chiavi API personali'),
    h('h3', 'Modelli e funzioni'), list('models', 'Modelli linguistici permessi', 'Vuoto: tutti.'), yes('disable_voiceprints', 'Niente riconoscimento delle voci', 'Cancella anche le voci già salvate.'), yes('disable_dictation', 'Niente dettatura'),
    h('h3', 'App'), field('Versione minima', ver, 'Chi ha una versione più vecchia deve aggiornare per registrare.'), yes('disable_updates', 'Gli aggiornamenti li distribuisce l’azienda'))
}

function access(w, refresh) {
  const d = h('input', { placeholder: 'azienda.it', 'aria-label': 'Dominio', required: true }), verify = async (x) => { const r = await api.put('workspace/domains/' + esc(x)); toast(r.verified ? 'Dominio verificato.' : 'Il record non si vede ancora: può servire qualche ora.', !r.verified); await refresh() }
  const s = w.sso || {}, type = select([['', 'Nessuno'], ['oidc', 'OpenID Connect'], ['saml', 'SAML 2.0']], s.type || '', () => draw()), form = h('div')
  const line = (t, v) => h('div', { style: 'margin-bottom:.5rem' }, h('div.small.mut', t), h('div.row.nowrap', h('code', v), button('', 'Copia', () => copy(v))))
  const draw = () => {
    const i = { issuer: h('input', { value: s.issuer || '', placeholder: 'https://login.microsoftonline.com/…/v2.0' }), id: h('input', { value: s.client_id || '' }), secret: h('input', { type: 'password', autocomplete: 'off' }), meta: h('textarea', { value: s.metadata || '', rows: 6, placeholder: '<EntityDescriptor …>' }) }, t = type.value
    fill(form, ...[t === 'oidc' && [line('Indirizzo di ritorno da registrare', w.oidc_redirect_url), field('Issuer', i.issuer), field('Client ID', i.id), field('Client secret', i.secret, 'Va inserito a ogni modifica.')], t === 'saml' && [line('Entity ID e metadati di Botless', w.saml_metadata_url), line('ACS', w.saml_acs_url), field('Metadati XML del tuo provider', i.meta)],
      button('.main', 'Salva', async () => { await api.put('workspace/sso', { type: t, issuer: i.issuer.value, client_id: i.id.value, client_secret: i.secret.value, metadata: i.meta.value }); toast('Salvato.'); await refresh() })].flat(3).filter(Boolean))
  }
  draw()
  return h('div', h('h3', 'Domini'), h('p.small.mut', 'Chi ha un’email di un dominio verificato accede con il sistema dell’azienda ed entra nel team.'), h('ul.list', w.domains.map((x) => h('li', h('div.grow', h('div.t', x.domain), x.verified ? null : h('div.small', 'Aggiungi al DNS questo record TXT: ', h('code', x.txt_record))), x.verified ? h('span.tag.on', 'Verificato') : button('', 'Verifica', () => verify(x.domain)), button('.link.bad', 'Elimina', async () => { if (await confirm('Eliminare il dominio?', 'Le persone non potranno più accedere con il sistema dell’azienda.', 'Elimina', true)) { await api.del('workspace/domains/' + esc(x.domain)); await refresh() } })))), h('form.row', { onsubmit: (e) => { e.preventDefault(); verify(d.value.trim().toLowerCase()).catch(failed) } }, d, h('button', 'Aggiungi')),
    h('h3', 'Accesso unico (SSO)'), field('Tipo', type), form, check('Obbliga a usarlo', w.policy.require_sso, async (v) => { await api.patch('workspace', { policy: { ...w.policy, require_sso: v } }); w.policy.require_sso = v }, 'Provalo prima con il tuo account.'),
    h('h3', 'Utenti dalla directory (SCIM)'), line('Indirizzo', w.scim_url), h('div.row', button('', w.scim_enabled ? 'Nuovo token' : 'Attiva', async () => { if (w.scim_enabled && !await confirm('Creare un nuovo token?', 'Quello attuale smette di funzionare.', 'Crea')) return; const { token } = await api.post('workspace/scim_token'); await dialog('Token SCIM', h('div', h('p', 'Copialo adesso: non lo vedrai più.'), h('div.row', h('code', token), button('', 'Copia', () => copy(token)))), { ok: '' }); await refresh() }), w.scim_enabled ? button('.link.bad', 'Disattiva', async () => { await api.del('workspace/scim_token'); await refresh() }) : null))
}

function model(w, refresh) {
  const c = w.llm || {}, form = h('div'), kind = select([['', 'Quello di Botless'], ['bedrock', 'Amazon Bedrock'], ['azure', 'Azure OpenAI'], ['vertex', 'Google Vertex AI']], c.provider || '', () => draw())
  const fields = { bedrock: [['model', 'Modello'], ['region', 'Regione'], ['role_arn', 'Ruolo IAM da assumere', `External ID da mettere nella fiducia del ruolo: ${w.id}`]], azure: [['model', 'Deployment'], ['resource', 'Risorsa'], ['tenant', 'Directory (tenant) ID'], ['client_id', 'Application (client) ID', 'Aggiungi una credenziale federata per l’identità di questo server.']], vertex: [['model', 'Modello'], ['project', 'Progetto'], ['region', 'Regione']] }
  const draw = () => { const f = (fields[kind.value] || []).map(([k, t, n]) => [k, h('input', { value: c.provider === kind.value ? c[k] || '' : '' }), t, n]); fill(form, ...f.map(([, i, t, n]) => field(t, i, n)), button('.main', 'Salva', async () => { await api.put('workspace/llm', { provider: kind.value, ...Object.fromEntries(f.map(([k, i]) => [k, i.value.trim()])) }); toast('Salvato.'); await refresh() })) }
  draw(); return h('div', { style: 'margin-top:1rem' }, h('p.mut', 'Riassunti e risposte possono usare il modello nel cloud della tua azienda. Non servono chiavi: autorizzi l’identità di questo server.'), field('Modello', kind), form)
}

async function log() {
  const body = h('tbody'), more = h('div.row'); let last = ''
  const names = { 'workspace.create': 'Team creato', 'workspace.policy': 'Regole cambiate', 'workspace.sso': 'Accesso unico cambiato', 'workspace.llm': 'Modello cambiato', 'workspace.scim_token': 'Nuovo token SCIM', 'member.invite': 'Invito', 'member.change': 'Membro cambiato', 'domain.verify': 'Dominio verificato', 'meeting.share.link': 'Link creato', 'meeting.share.invite': 'Riunione condivisa', 'meeting.share.domain': 'Riunione condivisa col dominio', 'meeting.delete': 'Riunione eliminata', 'api_key.create': 'Chiave API creata', 'webhook.create': 'Webhook creato', 'connection.create': 'Servizio collegato' }
  const load = async () => { const l = (await api.get('workspace/audit' + (last ? '?before=' + last : ''))).items; body.append(...l.map((e) => h('tr', h('td', fmt.when(e.at)), h('td', e.user), h('td', names[e.action] || (e.action.startsWith('meeting.export.') ? 'Esportata in ' + e.action.slice(15) : e.action)), h('td.small.mut', e.target), h('td.small.mut', e.ip)))); last = l.at(-1)?.id || last; fill(more, l.length === 200 ? button('', 'Mostra altri', load) : '') }
  await load(); return h('div', { style: 'margin-top:1rem' }, h('div.scroll', h('table', h('thead', h('tr', ['Quando', 'Chi', 'Cosa', 'Su', 'IP'].map((t) => h('th', t)))), body)), more)
}

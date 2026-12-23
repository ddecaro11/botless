// Recording in the browser, for meetings in person: the microphone goes to
// the backend in blocks, which stay in the browser until they have arrived.
import { api, ApiError, emit, toast, app } from './lib.js'

const RATE = 16000
let db
function open() {
  return db ||= new Promise((ok, no) => {
    const r = indexedDB.open('botless', 1)
    r.onupgradeneeded = () => { r.result.createObjectStore('meetings', { keyPath: 'id' }); r.result.createObjectStore('chunks', { keyPath: ['id', 'seq'] }) }
    r.onsuccess = () => ok(r.result); r.onerror = () => { db = null; no(r.error) }
  })
}
async function tx(store, mode, f) {
  const d = await open()
  return new Promise((ok, no) => { const t = d.transaction(store, mode), r = f(t.objectStore(store)); t.oncomplete = () => ok(r?.result); t.onerror = t.onabort = () => no(t.error) })
}
const all = (id) => IDBKeyRange.bound([id, -1], [id, 1e9])
const meetings = () => tx('meetings', 'readonly', (s) => s.getAll())
const meeting = (id) => tx('meetings', 'readonly', (s) => s.get(id))
const chunksOf = (id) => tx('chunks', 'readonly', (s) => s.getAll(all(id)))
/** Changes a stored meeting in one step, whoever else is writing. */
const update = async (id, f) => { const d = await open(); return new Promise((ok, no) => { const t = d.transaction('meetings', 'readwrite'), s = t.objectStore('meetings'), r = s.get(id); r.onsuccess = () => { if (r.result) { f(r.result); s.put(r.result) } }; t.oncomplete = () => ok(r.result); t.onerror = t.onabort = () => no(t.error) }) }
const forgetAll = async (id) => { await tx('chunks', 'readwrite', (s) => s.delete(all(id))); await tx('meetings', 'readwrite', (s) => s.delete(id)) }

function wav(pcm) {
  const b = new ArrayBuffer(44 + pcm.length * 2), v = new DataView(b), str = (o, s) => { for (let i = 0; i < s.length; i++) v.setUint8(o + i, s.charCodeAt(i)) }
  str(0, 'RIFF'); v.setUint32(4, 36 + pcm.length * 2, true); str(8, 'WAVEfmt '); v.setUint32(16, 16, true); v.setUint16(20, 1, true); v.setUint16(22, 1, true); v.setUint32(24, RATE, true); v.setUint32(28, RATE * 2, true); v.setUint16(32, 2, true); v.setUint16(34, 16, true); str(36, 'data'); v.setUint32(40, pcm.length * 2, true)
  new Int16Array(b, 44).set(pcm)
  return b
}
const ms = (n) => Math.floor(n * 1000 / RATE)

let cur = null // { id, title, platform, state, samples, parts, have, seq, from, stream, ctx, lock }

function status() { return cur ? { state: cur.state, meeting_id: cur.server || '', title: cur.title, started_at: cur.started, elapsed_ms: ms(cur.samples), platform: cur.platform } : { state: 'idle', elapsed_ms: 0 } }
export async function refresh() {
  const pending = []
  for (const m of await meetings().catch(() => [])) if (m.id !== cur?.id) pending.push({ client_id: m.id, server_id: m.server, title: m.title, state: m.error ? 'failed' : 'uploading', started_at: m.started, error: m.error })
  app.state = { signed_in: true, recorder: status(), pending, local: false, config: {}, policy: {} }
  emit('state', app.state)
}

function flush(rest) {
  // Whole blocks of 10 seconds, so that the live text arrives soon.
  const size = 10 * RATE
  while (cur.have >= size || rest && cur.have > 0) {
    const n = Math.min(size, cur.have), pcm = new Int16Array(n); let at = 0
    while (at < n) { const p = cur.parts[0], k = Math.min(p.length, n - at); pcm.set(p.subarray(0, k), at); at += k; if (k === p.length) cur.parts.shift(); else cur.parts[0] = p.subarray(k) }
    const c = { id: cur.id, seq: cur.seq++, start: ms(cur.from), dur: ms(n), pcm }
    cur.from += n; cur.have -= n
    cur.saving = (cur.saving || Promise.resolve()).then(() => tx('chunks', 'readwrite', (s) => s.put(c))).then(() => update(c.id, (m) => { m.last = Math.max(m.last, c.seq); m.duration = Math.max(m.duration, c.start + c.dur) })).then(kick).catch((e) => { console.error(e); toast('Spazio esaurito nel browser: ferma la registrazione.', true) })
  }
}

async function listen(x) {
  if (!navigator.mediaDevices?.getUserMedia) throw new ApiError(0, 'audio', 'Questo browser non permette di registrare.')
  try { x.stream = await navigator.mediaDevices.getUserMedia({ audio: { channelCount: 1, echoCancellation: false, noiseSuppression: false, autoGainControl: true } }) } catch (e) {
    throw new ApiError(0, 'audio', e.name === 'NotAllowedError' ? 'Permetti a Botless di usare il microfono nelle impostazioni del browser.' : 'Nessun microfono disponibile.')
  }
  try {
    x.ctx = new AudioContext(); await x.ctx.audioWorklet.addModule('pcm.js')
    const node = new AudioWorkletNode(x.ctx, 'pcm', { numberOfOutputs: 0 })
    node.port.onmessage = ({ data }) => {
      if (x !== cur || x.state !== 'recording') return
      let top = 0; for (const s of data) top = Math.max(top, Math.abs(s))
      x.parts.push(data); x.have += data.length; x.samples += data.length; flush(false); emit('levels', { mic: top / 32768 })
      const sec = Math.floor(x.samples / RATE); if (sec !== x.sec) { x.sec = sec; emit('clock', ms(x.samples)) }
    }
    x.ctx.createMediaStreamSource(x.stream).connect(node); await x.ctx.resume()
  } catch (e) { quiet(x); throw e }
  // A call or another app can take the microphone away.
  x.stream.getTracks()[0].addEventListener('ended', () => { if (x === cur) { toast('Il microfono si è scollegato: la registrazione è stata chiusa.', true); device.stop() } })
}
function quiet(x) { x.stream?.getTracks().forEach((t) => t.stop()); x.ctx?.close().catch(() => {}); x.lock?.release().catch(() => {}) }
const awake = async () => { try { if (cur) cur.lock = await navigator.wakeLock?.request('screen') } catch { /* not allowed: the user keeps the screen on */ } }
document.addEventListener('visibilitychange', () => { if (cur && document.visibilityState === 'visible') { cur.ctx.resume(); awake() } })
addEventListener('beforeunload', (e) => { if (cur) e.preventDefault() })

// ---- upload ----

let running = false, again = false, timer
export async function kick() {
  if (running) { again = true; return }
  running = true; clearTimeout(timer)
  const work = async () => {
    do { again = false; for (const m of await meetings()) if (!m.error) await send(m.id) } while (again)
  }
  try {
    // One tab at a time.
    if (navigator.locks) await navigator.locks.request('botless-upload', work); else await work()
  } catch (e) { if (!(e instanceof ApiError)) console.error(e); timer = setTimeout(kick, 8000) } finally { running = false }
}
addEventListener('online', kick)
const permanent = (e) => e instanceof ApiError && e.status >= 400 && e.status < 500 && ![401, 408, 429].includes(e.status)

async function send(id) {
  let m = await meeting(id)
  try {
    if (!m.server) {
      const r = await api.post('meetings', { client_meeting_id: id, title: m.title, started_at: m.started, platform: 'in_person', detection: 'manual', language_hint: m.language || 'auto', template: m.template || '', participants: m.participants || [], calendar_event_id: m.event || '', live: true, audio: { codec: 'pcm_s16le', container: 'wav', sample_rate: RATE, channels: 1, tracks: ['mic'] } })
      m = await update(id, (x) => { x.server = r.id })
      if (cur?.id === id) { cur.server = r.id; refresh() }
    }
    while (m.redact?.length) { const r = m.redact[0]; await api.post(`meetings/${m.server}/redact`, r); m = await update(id, (x) => { x.redact = x.redact.slice(1) }) }
    for (const key of await tx('chunks', 'readonly', (s) => s.getAllKeys(all(id)))) {
      const c = await tx('chunks', 'readonly', (s) => s.get(key)); if (!c) continue
      const body = wav(c.pcm), sum = [...new Uint8Array(await crypto.subtle.digest('SHA-256', body))].map((b) => b.toString(16).padStart(2, '0')).join('')
      try { await api.put(`meetings/${m.server}/tracks/mic/chunks/${c.seq}`, body, { 'Content-Type': 'audio/wav', 'X-Chunk-Start-Ms': String(c.start), 'X-Chunk-Duration-Ms': String(c.dur), 'X-Content-SHA256': sum }) } catch (e) {
        if (!(e.code === 'chunk_conflict' && m.forgot)) throw e // it arrived before a part was deleted
      }
      await tx('chunks', 'readwrite', (s) => s.delete(key))
    }
    m = await meeting(id)
    if (!m?.ended) return
    if ((await tx('chunks', 'readonly', (s) => s.count(all(id)))) || m.redact?.length) { again = true; return }
    if (m.last < 0) await api.del('meetings/' + m.server); else await api.post(`meetings/${m.server}/finalize`, { ended_at: m.ended, duration_ms: m.duration, last_seq: { mic: m.last }, notes: m.notes || [] })
    await forgetAll(id); emit('library'); refresh()
  } catch (e) {
    if (e.status === 404 && m?.server) await forgetAll(id) // deleted elsewhere
    else if (permanent(e)) await update(id, (x) => { x.error = e.message })
    else throw e
    refresh()
  }
}

// ---- same actions as the desktop ----

export const device = {
  async start(in_) {
    if (cur) throw new ApiError(0, 'busy', "C'è già una registrazione in corso.")
    if (app.me?.policy?.require_notice && !in_.notified) throw new ApiError(0, 'notice_required', '')
    const x = { id: crypto.randomUUID(), title: in_.title || 'Riunione del ' + new Date().toLocaleString('it-IT', { day: '2-digit', month: '2-digit', year: 'numeric', hour: '2-digit', minute: '2-digit' }).replace(',', ''), platform: 'in_person', state: 'recording', started: new Date().toISOString(), samples: 0, parts: [], have: 0, seq: 0, from: 0, sec: -1 }
    cur = x
    try {
      await listen(x)
      await tx('meetings', 'readwrite', (s) => s.put({ id: x.id, title: x.title, started: x.started, language: in_.language, template: in_.template, participants: in_.participants, event: in_.event_id, last: -1, duration: 0, notes: [], redact: [] }))
    } catch (e) { quiet(x); cur = null; refresh(); throw e }
    navigator.locks?.request('rec-' + x.id, () => new Promise((ok) => { x.release = ok }))
    navigator.storage?.persist?.(); awake(); kick(); refresh()
  },
  async stop() {
    const x = cur; if (!x) return
    flush(true); quiet(x); cur = null; await x.saving
    await update(x.id, (m) => { m.ended = new Date().toISOString() }); x.release?.(); await refresh(); kick()
  },
  async pause() { if (cur) { cur.state = 'paused'; refresh() } },
  async resume() { if (cur) { cur.state = 'recording'; cur.ctx.resume(); refresh() } },
  async note(text) { if (cur) { const at = ms(cur.samples); await update(cur.id, (m) => { m.notes.push({ offset_ms: at, text }) }) } },
  async forget(minutes) {
    if (!cur) return
    flush(true); await cur.saving
    const to = ms(cur.samples), from = Math.max(0, to - minutes * 60000)
    await update(cur.id, (m) => { m.forgot = true; m.redact.push({ from_ms: from, to_ms: to }) })
    for (const c of await chunksOf(cur.id)) if (c.start + c.dur > from) { c.pcm.fill(0, Math.max(0, Math.floor((from - c.start) * RATE / 1000))); await tx('chunks', 'readwrite', (s) => s.put(c)) }
    kick()
  },
  async discard() { const x = cur; if (!x) return; quiet(x); cur = null; await x.saving; await drop(x.id); x.release?.() },
  retry: async (id) => { await update(id, (m) => { delete m.error }); refresh(); kick() }, drop,
}
async function drop(id) { const m = await meeting(id); await forgetAll(id); if (m?.server) await api.del('meetings/' + m.server).catch(() => {}); refresh() }

/** What was left by a tab that closed goes on from here. */
export async function boot() {
  for (const m of await meetings().catch(() => [])) if (!m.ended && m.id !== cur?.id) {
    const end = () => update(m.id, (x) => { x.ended = new Date(new Date(x.started).getTime() + x.duration).toISOString() })
    // The tab that is recording holds the lock.
    if (navigator.locks) await navigator.locks.request('rec-' + m.id, { ifAvailable: true }, (l) => l && end()); else await end()
  }
  await refresh(); kick()
}

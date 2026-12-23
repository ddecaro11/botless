// Runs next to the audio: turns the microphone into 16 kHz mono samples.
class PCM extends AudioWorkletProcessor {
  constructor() {
    super()
    this.step = sampleRate / 16000
    // Low-pass filter, so that high sounds do not come back as noise.
    const half = Math.ceil(12 * Math.max(1, this.step)), cut = Math.min(1, 1 / this.step) * 0.92
    this.half = half
    this.taps = (x) => { if (Math.abs(x) >= half) return 0; const a = Math.PI * x * cut, w = 0.5 + 0.5 * Math.cos(Math.PI * x / half); return (x === 0 ? 1 : Math.sin(a) / a) * w * cut }
    this.table = new Float32Array(half * 128 + 2)
    for (let i = 0; i < this.table.length; i++) this.table[i] = this.taps(i / 128)
    this.buf = new Float32Array(half * 2)
    this.pos = half
    this.out = []
  }
  process(inputs) {
    const ch = inputs[0]
    if (!ch || !ch.length) return true
    const n = ch[0].length, b = new Float32Array(this.buf.length + n)
    b.set(this.buf)
    for (const c of ch) for (let i = 0; i < n; i++) b[this.buf.length + i] += c[i] / ch.length
    let p = this.pos
    for (; p + this.half < b.length; p += this.step) {
      let s = 0
      for (let k = Math.ceil(p - this.half); k <= p + this.half; k++) if (k >= 0) s += b[k] * this.table[Math.round(Math.abs(p - k) * 128)]
      this.out.push(Math.max(-32768, Math.min(32767, Math.round(s * 32767))))
    }
    const drop = Math.max(0, Math.floor(p) - this.half)
    this.buf = b.slice(drop); this.pos = p - drop
    if (this.out.length >= 1600) { const x = Int16Array.from(this.out); this.port.postMessage(x, [x.buffer]); this.out = [] }
    return true
  }
}
registerProcessor('pcm', PCM)

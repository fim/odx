// Audio worklet for the record page: measures the input's level for the meter (peak and RMS every 50 ms) and, while
// recording, hands the samples of the first input channel to the page in blocks. It runs on the audio thread at the
// AudioContext's rate, which the page opens at the device's native rate.
class Recorder extends AudioWorkletProcessor {
  constructor() {
    super();
    this.recording = false;
    this.buf = new Float32Array(8192);
    this.fill = 0;
    this.peak = 0;
    this.ss = 0;
    this.n = 0;
    this.every = Math.round(sampleRate / 20);
    this.port.onmessage = (e) => {
      if (e.data === 'start') {
        this.fill = 0;
        this.next = -1;
        this.recording = true;
      } else if (e.data === 'stop') {
        this.flush();
        this.recording = false;
        this.port.postMessage({ type: 'stopped' });
      }
    };
  }

  flush() {
    if (this.fill > 0) this.port.postMessage({ type: 'data', samples: this.buf.slice(0, this.fill) });
    this.fill = 0;
  }

  // silence records n frames of zeros: a quantum that came with no input, or frames the audio thread went past
  // without calling process. Left out, each would shift the recording a few milliseconds against what played (seen
  // live: 128-frame steps every ten seconds or so, which the live measurement's clock fit could not follow).
  silence(n) {
    for (let i = 0; i < n; i++) {
      this.buf[this.fill++] = 0;
      if (this.fill === this.buf.length) this.flush();
    }
  }

  process(inputs) {
    const ch = inputs[0] && inputs[0][0];
    if (this.recording) {
      const now = typeof currentFrame === 'number' ? currentFrame : -1;
      // Frames that went by since the last quantum, beyond its own length, were never seen: up to a second of them.
      if (now >= 0 && this.next >= 0 && now > this.next) this.silence(Math.min(now - this.next, sampleRate));
      this.next = now >= 0 ? now + (ch ? ch.length : 128) : -1;
      if (!ch) {
        this.silence(128);
        return true;
      }
    }
    if (!ch) return true;
    for (let i = 0; i < ch.length; i++) {
      const v = ch[i];
      const a = Math.abs(v);
      if (a > this.peak) this.peak = a;
      this.ss += v * v;
      if (this.recording) {
        this.buf[this.fill++] = v;
        if (this.fill === this.buf.length) this.flush();
      }
    }
    this.n += ch.length;
    if (this.n >= this.every) {
      this.port.postMessage({ type: 'level', peak: this.peak, rms: Math.sqrt(this.ss / this.n) });
      this.peak = 0;
      this.ss = 0;
      this.n = 0;
    }
    return true;
  }
}

registerProcessor('odx-recorder', Recorder);

// LivePlayer — HTTP CMAF fMP4 into MediaSource. duration is Infinity (live).
// GET /live starts immediately so the first IDR is not missed. A new ftyp
// rebuilds the SourceBuffer on the same HTTP stream (pipeline restart).
(function (global) {
  "use strict";

  const HEVC_TYPES = [
    'video/mp4; codecs="hvc1.1.6.L120.B0"',
    'video/mp4; codecs="hvc1.1.6.L93.B0"',
    'video/mp4; codecs="hev1.1.6.L120.B0"',
    'video/mp4; codecs="hvc1"',
  ];

  // Live-edge control. A reload is handed the whole in-progress GOP, so playback
  // starts behind the newest frame; these keep pulling it back to the edge.
  const LIVE_SEEK_TARGET = 0.5;   // start this far behind the buffered end
  const LIVE_SOFT_AHEAD = 1.0;    // speed up slightly past this much buffer
  const LIVE_HARD_AHEAD = 2.5;    // jump forward past this much buffer
  const LIVE_MAX_RATE = 1.15;
  const LIVE_ATTACH_WAIT = 1500;  // start even if the edge marker never arrives

  // Failure handling for /live attempts. The camera can take 10–15+ s to wake
  // (sometimes the first wake attempt fails), and the EZVIZ cloud cuts an
  // established stream every ~170–180 s. A cut of a stream that played fine is
  // normal and reconnects almost immediately; only failed-in-a-row attempts
  // (no fragment at all, or a drop less than FAST_DROP_MIN after media started)
  // count as a streak and back off.
  const FIRST_MEDIA_TIMEOUT = 27000; // no useful fragment after open → wake failure
  const STALL_TIMEOUT = 20000;      // silence mid-stream → dead connection
  const SOURCEOPEN_TIMEOUT = 10000; // MediaSource never opens → attempt failure
  const WATCHDOG_TICK = 5000;       // watchdog check interval
  const WAKE_RETRIES = 3;           // auto reopen attempts without a single fragment
  const WAKE_DELAYS = [5000, 10000, 15000];
  const REOPEN_FAST = 1500;         // stream played fine → reopen almost immediately
  const FAST_DROP_MIN = 10000;      // a drop sooner than this after media = anomalous
  const ANOMALY_RETRIES = 8;        // consecutive too-quick drops → give up
  const REOPEN_BACKOFF = 1000;      // base delay of the anomalous streak backoff
  const REOPEN_BACKOFF_MAX = 30000;

  // Statuses the page template does not pass yet: picked by the page language.
  const TEXT = {
    en: {
      waking: "Camera is waking up — no video yet…",
      retry: "Retry",
      videoFail: "Could not get video from the camera.",
      serverError: "Server error…",
    },
    ru: {
      waking: "Камера просыпается — нет видеосигнала…",
      retry: "Повторить",
      videoFail: "Не удалось получить видео от камеры.",
      serverError: "Ошибка сервера…",
    },
  };

  function qs(token) {
    return token ? ("?token=" + encodeURIComponent(token)) : "";
  }

  // A hung server must not stall the tick/schedule loop: abort after ms.
  function fetchWithTimeout(url, opts, ms) {
    const ac = new AbortController();
    const timer = setTimeout(function () { ac.abort(); }, ms);
    const merged = Object.assign({}, opts || {}, { signal: ac.signal });
    return fetch(url, merged).finally(function () { clearTimeout(timer); });
  }

  function mediaSourceCtor() {
    return global.ManagedMediaSource || global.MediaSource || null;
  }

  function mimeFromCodec(codec) {
    if (!codec) return "";
    return 'video/mp4; codecs="' + codec + '"';
  }

  function pickMime(MS, codec) {
    if (!MS || typeof MS.isTypeSupported !== "function") return "";
    const listed = [];
    const fromStatus = mimeFromCodec(codec);
    if (fromStatus) listed.push(fromStatus);
    for (let i = 0; i < HEVC_TYPES.length; i++) listed.push(HEVC_TYPES[i]);
    for (let i = 0; i < listed.length; i++) {
      try {
        if (MS.isTypeSupported(listed[i])) return listed[i];
      } catch (_) {}
    }
    return "";
  }

  function isUserStatus(text, strings) {
    if (!text) return false;
    const s = strings || {};
    return (
      text === s.saving ||
      (s.downloaded && text.indexOf(s.downloaded) === 0) ||
      (s.saveFail && text.indexOf(s.saveFail) === 0)
    );
  }

  function boxType(u8) {
    if (!u8 || u8.length < 8) return "";
    return String.fromCharCode(u8[4], u8[5], u8[6], u8[7]);
  }

  function isInitSeg(u8) {
    return boxType(u8) === "ftyp";
  }

  // Sent by the server right after the pre-attach GOP. Four bytes "EDGE", so it
  // never collides with an fMP4 box (those are at least 8 bytes).
  function isLiveEdge(u8) {
    return u8 && u8.length === 4 && u8[0] === 0x45 && u8[1] === 0x44 && u8[2] === 0x47 && u8[3] === 0x45;
  }

  function LivePlayer() {
    this.base = "";
    this.token = "";
    this.strings = {};
    this.gen = 0;
    this.busy = false;
    this.running = false;
    this.playing = false;
    this.liveOn = false;
    this.lastSerial = "";
    this.codec = "";
    this.loopTimer = 0;
    this.needFresh = false;
    this.abort = null;
    this.objectURL = "";
    this.reopenTimer = 0;
    this.watchdogTimer = 0;
    this.attemptStart = 0;
    this.attemptMedia = false;
    this.lastDataAt = 0;
    this.failStreak = 0;
    this.fatal = false;
    this.retryBtn = null;
  }

  LivePlayer.prototype.start = function (opts) {
    if (this.running) return this;
    opts = opts || {};
    this.base = opts.base || "";
    this.token = opts.token || "";
    this.strings = opts.strings || {};
    this.running = true;
    // #st renders empty in the page template: show the waiting status right
    // away instead of an empty line until the first attempt speaks up.
    this.setStatus(this.strings.waiting || "Waiting for camera…");
    const self = this;
    document.addEventListener("visibilitychange", function () {
      const v = document.getElementById("v");
      if (document.hidden) {
        if (v) v.pause();
        return;
      }
      if (v && (v.src || v.srcObject)) v.play().catch(function () {});
      self.tick();
    });
    this.tick();
    this.schedule();
    return this;
  };

  LivePlayer.prototype.stop = function () {
    this.running = false;
    this.gen++;
    if (this.loopTimer) clearTimeout(this.loopTimer);
    this.fatal = false;
    this.failStreak = 0;
    this.hideRetry();
    this.closeLive();
  };

  LivePlayer.prototype.notifyDeviceSwitch = function () {
    this.gen++;
    this.playing = false;
    this.needFresh = true;
    this.fatal = false;
    this.failStreak = 0;
    this.hideRetry();
    this.closeLive();
    this.setStatus(this.strings.waiting || "Waiting for camera…");
  };

  LivePlayer.prototype.schedule = function () {
    const self = this;
    if (!this.running) return;
    const delay = this.playing ? 2000 : 150;
    this.loopTimer = setTimeout(function () {
      self.tick().finally(function () {
        self.schedule();
      });
    }, delay);
  };

  LivePlayer.prototype.url = function (path) {
    return this.base + path + qs(this.token);
  };

  LivePlayer.prototype.setStatus = function (text) {
    const el = document.getElementById("st");
    if (!el) return;
    if (isUserStatus(el.textContent, this.strings) && !text) return;
    el.textContent = text || "";
  };

  LivePlayer.prototype.setBattery = function (device) {
    const el = document.getElementById("bat");
    if (!el) return;
    const d = device || {};
    if (d.battery === undefined || d.battery === null || d.battery === "") {
      el.textContent = "";
      return;
    }
    const s = this.strings;
    let t = (s.battery || "Battery") + ": " + d.battery + "%";
    if (d.wifi_signal) t += " · Wi-Fi: " + d.wifi_signal + "%";
    t += " · " + (d.online ? (s.online || "online") : (s.offline || "offline"));
    if (d.upgrade_available === 1) t += " · " + (s.upgrade || "firmware update available");
    el.textContent = t;
  };

  LivePlayer.prototype.setMode = function (st) {
    const el = document.getElementById("mode");
    if (!el) return;
    el.textContent = st.stream_mode === "always" ? (this.strings.alwaysOn || "") : "";
  };

  LivePlayer.prototype.closeLive = function () {
    this.busy = false;
    this.playing = false;
    this.liveOn = false;
    this.clearReopenTimer();
    this.clearWatchdog();
    if (this.abort) {
      try { this.abort.abort(); } catch (_) {}
      this.abort = null;
    }
    if (this.objectURL) {
      try { URL.revokeObjectURL(this.objectURL); } catch (_) {}
      this.objectURL = "";
    }
  };

  // --- Failure handling / manual retry -------------------------------------

  LivePlayer.prototype.text = function (key, fallback) {
    if (this.strings && this.strings[key]) return this.strings[key];
    const lang = ((document.documentElement && document.documentElement.lang) || "").toLowerCase().slice(0, 2);
    const t = TEXT[lang] || TEXT.en;
    return t[key] || fallback || "";
  };

  LivePlayer.prototype.clearReopenTimer = function () {
    if (this.reopenTimer) { clearTimeout(this.reopenTimer); this.reopenTimer = 0; }
  };

  LivePlayer.prototype.clearWatchdog = function () {
    if (this.watchdogTimer) { clearTimeout(this.watchdogTimer); this.watchdogTimer = 0; }
  };

  LivePlayer.prototype.noteData = function () {
    this.lastDataAt = Date.now();
  };

  // A useful (non-init) fragment arrived: this attempt produced video, so the
  // watchdog switches from the wake budget to the stall budget.
  LivePlayer.prototype.noteMedia = function () {
    this.attemptMedia = true;
    this.noteData();
    this.hideRetry(); // video flows — the retry button is not needed anymore
  };

  // /live can be accepted (HTTP 200) while the camera is still asleep and send
  // nothing, or go silent mid-stream. Abort the attempt so endAttempt can retry
  // it instead of a silent spinner. Only the current generation may abort.
  LivePlayer.prototype.armWatchdog = function (gen) {
    const self = this;
    this.clearWatchdog();
    function check() {
      self.watchdogTimer = 0;
      if (gen !== self.gen || !self.running) return;
      const since = self.attemptMedia
        ? Date.now() - self.lastDataAt
        : Date.now() - self.attemptStart;
      const budget = self.attemptMedia ? STALL_TIMEOUT : FIRST_MEDIA_TIMEOUT;
      if (since > budget) {
        if (self.abort) { try { self.abort.abort(); } catch (_) {} }
        return;
      }
      self.watchdogTimer = setTimeout(check, WATCHDOG_TICK);
    }
    this.watchdogTimer = setTimeout(check, WATCHDOG_TICK);
  };

  LivePlayer.prototype.scheduleReopen = function (delay) {
    this.clearReopenTimer();
    const self = this;
    const gen = this.gen;
    this.reopenTimer = setTimeout(function () {
      self.reopenTimer = 0;
      if (!self.running || gen !== self.gen) return;
      self.openLive();
    }, delay);
  };

  // One /live attempt ended (stream done, read error, watchdog abort). Classify
  // it and pick the next step; every path leaves a visible status behind.
  LivePlayer.prototype.endAttempt = function (httpStatus) {
    this.closeLive();
    const now = Date.now();
    const hadMedia = this.attemptMedia;
    const lasted = now - this.attemptStart;
    const freshData = now - this.lastDataAt < STALL_TIMEOUT;
    if (hadMedia && lasted >= FAST_DROP_MIN && freshData) {
      // The stream really played for a while — this is the usual cloud cut:
      // a success resets the failure counter, reconnect almost immediately.
      this.failStreak = 0;
      this.setStatus(this.strings.reconnecting || "Reconnecting…");
      this.scheduleReopen(REOPEN_FAST);
      return;
    }
    this.failStreak++;
    if (!hadMedia) {
      if (this.failStreak > WAKE_RETRIES) {
        this.enterFatal(this.text("videoFail"));
        return;
      }
      this.setStatus(httpStatus >= 500 ? this.text("serverError") : this.text("waking"));
      // The button appears with the first wake failure and stays through the
      // wake retries (openLive no longer hides it) — no per-iteration blink.
      this.showRetry();
      this.scheduleReopen(WAKE_DELAYS[Math.min(this.failStreak - 1, WAKE_DELAYS.length - 1)]);
      return;
    }
    // Media arrived but the stream died (or went silent) too soon — count it
    // as part of a failure streak and back off.
    if (this.failStreak > ANOMALY_RETRIES) {
      this.enterFatal(this.text("videoFail"));
      return;
    }
    this.setStatus(this.strings.reconnecting || "Reconnecting…");
    this.scheduleReopen(Math.min(REOPEN_BACKOFF * Math.pow(2, this.failStreak - 1), REOPEN_BACKOFF_MAX));
  };

  LivePlayer.prototype.enterFatal = function (text) {
    this.fatal = true;
    this.closeLive();
    this.setStatus(text);
    this.showRetry();
  };

  LivePlayer.prototype.retry = function () {
    if (!this.running) return;
    this.fatal = false;
    this.failStreak = 0;
    this.hideRetry(); // hidden on purpose until the new attempt ends
    // The attempt can take up to FIRST_MEDIA_TIMEOUT: do not leave the old
    // fatal text on screen while a retry is actually in flight.
    this.setStatus(this.strings.reconnecting || "Reconnecting…");
    this.closeLive();
    this.openLive();
  };

  LivePlayer.prototype.showRetry = function () {
    if (this.retryBtn) return;
    const bar = document.querySelector(".actions");
    if (!bar) return;
    const btn = document.createElement("button");
    btn.type = "button";
    btn.className = "textbtn";
    btn.textContent = this.text("retry");
    const self = this;
    btn.onclick = function () { self.retry(); };
    bar.appendChild(btn);
    this.retryBtn = btn;
  };

  LivePlayer.prototype.hideRetry = function () {
    if (this.retryBtn) {
      try { this.retryBtn.remove(); } catch (_) {}
      this.retryBtn = null;
    }
  };

  LivePlayer.prototype.armVideo = function (v) {
    if (!v) return;
    v.muted = true;
    v.defaultMuted = true;
    v.volume = 0;
    v.autoplay = true;
    v.playsInline = true;
    v.setAttribute("playsinline", "");
    v.setAttribute("webkit-playsinline", "");
    try { v.disableRemotePlayback = true; } catch (_) {}
    const self = this;
    if (!v._liveKeep) {
      v._liveKeep = true;
      ["waiting", "stalled", "suspend"].forEach(function (ev) {
        v.addEventListener(ev, function () {
          if (!self.running || document.hidden || (!v.src && !v.srcObject)) return;
          v.play().catch(function () {});
        });
      });
    }
  };

  LivePlayer.prototype.tick = async function () {
    if (!this.running || document.hidden) return;
    const fresh = this.needFresh;
    let st;
    try {
      const statusURL = this.url("/api/status") + (fresh ? (this.token ? "&fresh=1" : "?fresh=1") : "");
      const r = await fetchWithTimeout(statusURL, { cache: "no-store" }, 5000);
      if (r.status === 401) {
        this.setStatus(this.strings.relogin || "Please sign in again.");
        return;
      }
      st = await r.json();
      if (fresh) this.needFresh = false;
    } catch (_) {
      // With a fatal error the final status and the retry button are shown;
      // "Reconnecting…" there would promise an auto-retry that never comes.
      if (!this.fatal) this.setStatus(this.strings.reconnecting || "Reconnecting…");
      return;
    }
    this.setBattery(st.device);
    this.setMode(st);
    if (st.codec) this.codec = st.codec;

    if (!st.configured) {
      this.setStatus(this.strings.notConfigured || "Camera is not set up — open Settings.");
      return;
    }

    if (st.active_serial && this.lastSerial && st.active_serial !== this.lastSerial && this.liveOn) {
      this.notifyDeviceSwitch();
    }
    if (st.active_serial) this.lastSerial = st.active_serial;

    if (!this.liveOn && !this.busy && !this.reopenTimer && !this.fatal) {
      this.openLive();
    }
    // While an attempt is in flight its own status (waking / reconnecting)
    // owns the status line — do not overwrite it with "Waiting for camera…".
    if (!this.playing && !this.busy && !this.liveOn && !this.reopenTimer && !this.fatal) {
      if (st.starting || st.running) {
        this.setStatus(this.strings.waiting || "Waiting for camera…");
      } else {
        const err = st.last_error ? ((this.strings.lastError || "Last error: ") + st.last_error) : "";
        this.setStatus(err || this.strings.waiting || "Waiting for camera…");
      }
    }
  };

  LivePlayer.prototype.openLive = async function () {
    if (this.busy || !this.running) return;
    const MS = mediaSourceCtor();
    const mime = pickMime(MS, this.codec);
    if (!MS || !mime) {
      // No browser support will fix itself: stop the 150 ms retry loop.
      this.fatal = true;
      this.setStatus(this.strings.noRtc || "This browser cannot play HEVC video.");
      return;
    }
    const gen = ++this.gen;
    this.busy = true;
    this.liveOn = true;
    this.attemptStart = Date.now();
    this.attemptMedia = false;
    this.lastDataAt = this.attemptStart;
    const ac = new AbortController();
    this.abort = ac;
    const v = document.getElementById("v");
    this.armVideo(v);
    const liveFetch = fetch(this.url("/live"), { signal: ac.signal, cache: "no-store" });
    const self = this;
    this.armWatchdog(gen);

    try {
      const r = await liveFetch;
      if (gen !== self.gen) return;
      if (r.status === 401) {
        self.enterFatal(self.strings.relogin || "Please sign in again.");
        return;
      }
      if (!r.ok || !r.body) {
        self.endAttempt(r.status);
        return;
      }
      const stream = { reader: r.body.getReader(), buf: new Uint8Array(0), off: 0 };
      let leftover = null;
      while (gen === self.gen) {
        leftover = await attachMSE(MS, mime, stream, v, self, gen, leftover);
        if (!leftover) break;
      }
      if (gen === self.gen) {
        self.endAttempt();
      }
    } catch (_) {
      if (gen !== self.gen) return;
      self.endAttempt();
    }
  };

  async function attachMSE(MS, mime, stream, v, self, gen, first) {
    const ms = new MS();
    if (self.objectURL) {
      try { URL.revokeObjectURL(self.objectURL); } catch (_) {}
    }
    self.objectURL = URL.createObjectURL(ms);
    v.srcObject = null;
    v.src = self.objectURL;
    await new Promise(function (resolve, reject) {
      const to = setTimeout(function () { reject(new Error("sourceopen timeout")); }, SOURCEOPEN_TIMEOUT);
      ms.addEventListener("sourceopen", function () { clearTimeout(to); resolve(); }, { once: true });
      ms.addEventListener("error", function () { clearTimeout(to); reject(new Error("mse")); }, { once: true });
    });
    if (gen !== self.gen) return null;
    try { ms.duration = Infinity; } catch (_) {}
    const sb = ms.addSourceBuffer(mime);
    sb.mode = "sequence";
    return pumpLive(stream, sb, v, self, gen, first);
  }

  function compactStream(stream) {
    if (stream.off === 0) return;
    stream.buf = stream.buf.subarray(stream.off);
    stream.off = 0;
  }

  function nextFragFromBuf(stream) {
    compactStream(stream);
    if (stream.buf.length - stream.off < 4) return null;
    const o = stream.off;
    const n = ((stream.buf[o] << 24) | (stream.buf[o + 1] << 16) | (stream.buf[o + 2] << 8) | stream.buf[o + 3]) >>> 0;
    if (n <= 0 || stream.buf.length - o < 4 + n) return null;
    const frag = stream.buf.subarray(o + 4, o + 4 + n).slice();
    stream.off = o + 4 + n;
    return frag;
  }

  async function readFrag(stream, onData) {
    while (true) {
      const frag = nextFragFromBuf(stream);
      if (frag) return frag;
      const next = await stream.reader.read();
      if (next.done) return null;
      if (onData) onData();
      compactStream(stream);
      const chunk = next.value;
      const merged = new Uint8Array(stream.buf.length + chunk.length);
      merged.set(stream.buf, 0);
      merged.set(chunk, stream.buf.length);
      stream.buf = merged;
    }
  }

  async function pumpLive(stream, sb, v, self, gen, first) {
    const queue = [];
    let lastPrune = 0;
    let sawMedia = false;
    let backlogComplete = false;
    let liveStarted = false;
    let attachTimer = 0;
    let governorTimer = 0;

    function bufferedRange() {
      if (!v.buffered || !v.buffered.length) return null;
      return { start: v.buffered.start(0), end: v.buffered.end(v.buffered.length - 1) };
    }

    function flush() {
      if (sb.updating || !queue.length) return;
      try {
        sb.appendBuffer(queue[0]);
        queue.shift();
      } catch (e) {
        const quota = e && (e.name === "QuotaExceededError" || e.code === 22);
        if (quota) {
          try {
            if (v.buffered && v.buffered.length) {
              const t = v.currentTime || v.buffered.end(0);
              const s0 = v.buffered.start(0);
              if (t - s0 > 15) sb.remove(s0, t - 12);
            }
          } catch (_) {}
        }
      }
    }

    function prune() {
      const now = Date.now();
      if (now - lastPrune < 8000 || !self.playing || sb.updating) return;
      if (!v.buffered || !v.buffered.length) return;
      const t = v.currentTime;
      if (!(t > 12)) return;
      try {
        const start = v.buffered.start(0);
        if (t - start > 20) {
          sb.remove(start, t - 15);
          lastPrune = now;
        }
      } catch (_) {}
    }

    function startPlayback() {
      if (self.playing || gen !== self.gen) return;
      v.play().then(function () {
        self.playing = true;
        self.setStatus("");
      }).catch(function () {});
    }

    function releaseTimers() {
      if (attachTimer) { clearTimeout(attachTimer); attachTimer = 0; }
      if (governorTimer) { clearInterval(governorTimer); governorTimer = 0; }
    }

    function setRate(r) {
      if (v.playbackRate === r) return;
      try { v.playbackRate = r; } catch (_) {}
    }

    function seekToEdge() {
      const b = bufferedRange();
      if (!b) return;
      const target = Math.max(b.start, b.end - LIVE_SEEK_TARGET);
      if (target - (v.currentTime || 0) < 0.05) return;
      try { v.currentTime = target; } catch (_) {}
    }

    // Keep playback pinned to the newest buffered frame. Without this a stall
    // during the attach GOP leaves playback a whole GOP behind for good, which
    // is what a reload used to feel like. Small excess is absorbed with a slight
    // speed-up (there is no audio, so it is imperceptible); a large one is a jump.
    function govern() {
      if (!self.playing || gen !== self.gen) return;
      const b = bufferedRange();
      if (!b) return;
      const ahead = b.end - v.currentTime;
      if (ahead > LIVE_HARD_AHEAD) {
        setRate(1);
        seekToEdge();
      } else if (ahead > LIVE_SOFT_AHEAD) {
        setRate(LIVE_MAX_RATE);
      } else {
        setRate(1);
      }
    }

    // The server marks the exact end of the pre-attach GOP, which beats guessing
    // from buffer growth: growth can stall mid-GOP and settle too early.
    function goLive() {
      if (liveStarted || gen !== self.gen) return;
      liveStarted = true;
      releaseTimers();
      seekToEdge();
      startPlayback();
      governorTimer = setInterval(govern, 500);
    }

    function maybeGoLive() {
      if (liveStarted || gen !== self.gen) return;
      if (sb.updating || queue.length) return;
      goLive();
    }

    // Fallback when the edge marker never arrives (lost stream, older server):
    // start on a timer and let the governor close the remaining gap.
    function armAttachWait() {
      if (attachTimer || liveStarted) return;
      attachTimer = setTimeout(function () {
        attachTimer = 0;
        maybeGoLive();
        armAttachWait();
      }, LIVE_ATTACH_WAIT);
    }

    sb.addEventListener("updateend", function () {
      prune();
      flush();
      if (liveStarted) govern();
      else if (backlogComplete && !queue.length && !sb.updating) maybeGoLive();
    });

    if (first && first.length) {
      queue.push(first);
      if (!isInitSeg(first)) {
        self.noteMedia();
        sawMedia = true;
        armAttachWait();
      }
      flush();
    }

    try {
      while (true) {
        if (gen !== self.gen) { releaseTimers(); return null; }
        const frag = await readFrag(stream, function () { self.noteData(); });
        if (!frag) { releaseTimers(); return null; }
        if (isLiveEdge(frag)) {
          backlogComplete = true;
          maybeGoLive();
          continue;
        }
        if (isInitSeg(frag) && sawMedia) { releaseTimers(); return frag; }
        queue.push(frag);
        if (!isInitSeg(frag)) {
          self.noteMedia();
          sawMedia = true;
          armAttachWait();
        }
        flush();
      }
    } finally {
      releaseTimers();
    }
  }

  global.LivePlayer = LivePlayer;
})(typeof window !== "undefined" ? window : this);

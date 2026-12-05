/* ubersdr_wefax — multi-channel HF weather-fax decoder UI
 *
 * Architecture:
 *  - SSE /api/live  → fax_line, new_image, channel_start, image_deleted events
 *  - GET /api/channels → list of configured channels + status
 *  - GET /api/images?label=&limit=&offset= → paginated gallery
 *  - GET /api/audio/preview?label= → streaming WAV for audio preview
 *  - DELETE /api/images/{id} → delete image
 */

'use strict';

// Base path injected by the server (empty string when accessed directly,
// e.g. "/addon/wefax" when behind the ka9q_ubersdr addon proxy).
const BASE_PATH = (typeof window.BASE_PATH === 'string') ? window.BASE_PATH : '';

// ---------------------------------------------------------------------------
// Auth state
// ---------------------------------------------------------------------------
// Whether the server has a password configured (fetched on boot from /api/auth/status).
let authPasswordConfigured = false;
// Whether the current browser session is authenticated.
let authAuthenticated = false;
// Queue of callbacks waiting for the user to authenticate.
let authPendingCallbacks = [];

const AUTH_STORAGE_KEY = 'ubersdr_wefax_ui_password';

// Attempt to authenticate silently using a password string.
// Returns a Promise that resolves true on success, false on failure.
function _tryPassword(pw) {
  return fetch(BASE_PATH + '/api/auth/login', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ password: pw }),
  })
    .then(r => {
      if (!r.ok) return false;
      authAuthenticated = true;
      localStorage.setItem(AUTH_STORAGE_KEY, pw);
      return true;
    })
    .catch(() => false);
}

// Try the password saved in localStorage silently.
// Calls onSuccess() if it works, onFail() if not (or nothing stored).
function tryStoredPassword(onSuccess, onFail) {
  const stored = localStorage.getItem(AUTH_STORAGE_KEY);
  if (!stored) { onFail(); return; }
  _tryPassword(stored).then(ok => {
    if (ok) { onSuccess(); }
    else {
      localStorage.removeItem(AUTH_STORAGE_KEY);
      onFail();
    }
  });
}

// ---------------------------------------------------------------------------
// Auth modal
// ---------------------------------------------------------------------------
function openAuthModal(onSuccess, onCancel) {
  authPendingCallbacks.push({ onSuccess, onCancel });
  if (authPendingCallbacks.length > 1) return; // modal already open

  const modal    = document.getElementById('auth-modal');
  const input    = document.getElementById('auth-password-input');
  const errorEl  = document.getElementById('auth-modal-error');
  const submitBtn = document.getElementById('auth-submit-btn');
  const cancelBtn = document.getElementById('auth-cancel-btn');

  if (!modal) return;
  errorEl.textContent = '';
  input.value = '';
  modal.classList.add('open');
  setTimeout(() => input.focus(), 50);

  function doSubmit() {
    const pw = input.value;
    if (!pw) { errorEl.textContent = 'Please enter a password.'; return; }
    submitBtn.disabled = true;
    submitBtn.textContent = '…';
    fetch(BASE_PATH + '/api/auth/login', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ password: pw }),
    })
      .then(r => {
        if (!r.ok) return r.json().then(d => { throw new Error(d.error || 'Incorrect password'); });
        return r.json();
      })
      .then(() => {
        authAuthenticated = true;
        localStorage.setItem(AUTH_STORAGE_KEY, pw);
        modal.classList.remove('open');
        submitBtn.disabled = false;
        submitBtn.textContent = 'Unlock';
        input.removeEventListener('keydown', onKeydown);
        // Fire all queued success callbacks.
        const cbs = authPendingCallbacks.splice(0);
        for (const cb of cbs) cb.onSuccess();
      })
      .catch(err => {
        localStorage.removeItem(AUTH_STORAGE_KEY);
        errorEl.textContent = err.message || 'Incorrect password.';
        submitBtn.disabled = false;
        submitBtn.textContent = 'Unlock';
        input.value = '';
        input.focus();
      });
  }

  function doCancel() {
    modal.classList.remove('open');
    input.removeEventListener('keydown', onKeydown);
    const cbs = authPendingCallbacks.splice(0);
    for (const cb of cbs) { if (cb.onCancel) cb.onCancel(); }
  }

  function onKeydown(e) {
    if (e.key === 'Enter') { e.preventDefault(); doSubmit(); }
    if (e.key === 'Escape') { e.preventDefault(); doCancel(); }
  }

  submitBtn.onclick = doSubmit;
  cancelBtn.onclick = doCancel;
  input.addEventListener('keydown', onKeydown);
}

// requireAuth wraps an action: if auth is not needed (no password configured)
// it shows a "not available" notice; if already authenticated it runs the action
// immediately; otherwise tries the stored password silently, then opens the modal.
function requireAuth(action) {
  if (!authPasswordConfigured) {
    // No password set — write actions are disabled.
    showAuthNotice('Write actions are disabled. Set UI_PASSWORD to enable them.');
    return;
  }
  if (authAuthenticated) {
    action();
    return;
  }
  // Try the stored password silently before showing the modal.
  tryStoredPassword(
    () => action(),          // stored password worked — run action directly
    () => openAuthModal(     // no stored password or it failed — show modal
      () => action(),
      () => {},
    ),
  );
}

// Show a brief inline notice (reuses the auth modal as a toast).
function showAuthNotice(msg) {
  const modal    = document.getElementById('auth-modal');
  const errorEl  = document.getElementById('auth-modal-error');
  const input    = document.getElementById('auth-password-input');
  const submitBtn = document.getElementById('auth-submit-btn');
  const cancelBtn = document.getElementById('auth-cancel-btn');
  if (!modal) { alert(msg); return; }
  // Show modal in read-only notice mode.
  if (input)    input.style.display = 'none';
  if (submitBtn) submitBtn.style.display = 'none';
  if (cancelBtn) cancelBtn.textContent = 'Close';
  const msgEl = document.getElementById('auth-modal-message');
  if (msgEl) msgEl.textContent = msg;
  if (errorEl) errorEl.textContent = '';
  modal.classList.add('open');
  if (cancelBtn) {
    cancelBtn.onclick = () => {
      modal.classList.remove('open');
      // Restore for next real auth use.
      if (input)    input.style.display = '';
      if (submitBtn) submitBtn.style.display = '';
      cancelBtn.textContent = 'Cancel';
      if (msgEl) msgEl.textContent = 'Enter the UI password to continue.';
    };
  }
}

// ---------------------------------------------------------------------------
// State
// ---------------------------------------------------------------------------

let channels = [];          // [{label, freq_hz, audio_mode, status, decoding, …}]
let activeLabel = '';       // currently selected channel filter ('' = all)

// Gallery
let galleryRecords = [];    // [{id, label, freq_hz, filename, thumb_file, lines, width, saved_at, …}]
let galleryOffset = 0;
const GALLERY_PAGE = 50;
let galleryExhausted = false;

// Quality filter: the lowest quality class the gallery shows. Pictures not yet
// scored are always shown. See quality.go for how a picture is scored.
const QUALITY_STORAGE_KEY = 'wefax-quality-filter';
const QUALITY_RANK = { garbage: 0, partial: 1, good: 2 };
const QUALITY_NAME = { garbage: 'Garbage', partial: 'Partly readable', good: 'Good' };
// Shorter names for the pill on each gallery card, where space is tight.
const QUALITY_SHORT_NAME = { garbage: 'Garbage', partial: 'Partly', good: 'Good' };
let qualityFilter = (k => (k in QUALITY_RANK ? k : 'partial'))(localStorage.getItem(QUALITY_STORAGE_KEY));

function passesQualityFilter(rec) {
  if (!rec.quality_class || !(rec.quality_class in QUALITY_RANK)) return true;
  return QUALITY_RANK[rec.quality_class] >= QUALITY_RANK[qualityFilter];
}

// qualityLabelHTML: the coloured class-and-score label, or '' if unscored.
// short picks the card pill's shorter class names.
function qualityLabelHTML(rec, short = false) {
  if (rec.quality == null || !(rec.quality_class in QUALITY_NAME)) return '';
  const names = short ? QUALITY_SHORT_NAME : QUALITY_NAME;
  return `<span class="quality-label quality-${rec.quality_class}" title="Share of the picture that is chart rather than noise">` +
    `${names[rec.quality_class]} · ${rec.quality.toFixed(2)}</span>`;
}

// Live canvas
let liveCanvas = null;
let liveCtx = null;
let liveWidth = 0;
let liveLineCount = 0;
let liveLabel = '';

// The channel label currently being drawn on the live canvas (null = none locked).
// When "all" is selected, the first channel_start locks this; subsequent starts
// from other channels are ignored until the current one finishes.
let liveDrawingLabel = null;

// Detail view
let selectedID = null;

// Audio preview
let audioCtx = null;
let audioSource = null;
let audioReader = null;
let audioPlaying = false;
let audioMuted = true;   // start muted; user clicks the mute button to hear audio

// Audio panel — spectrum / waterfall
const audioPanel = {
  maxDb:   -25,  // top of dB scale  (must match #ctrl-maxdb value attr)
  range:    60,  // dB span          (must match #ctrl-range value attr)
  // WEFAX marker frequencies (Hz) — IOC576 carrier + sidebands
  markers: [1500, 1900, 2300],
  fftLow:   200,
  fftHigh: 2900,
};
let waterfallImg = null;   // ImageData
let waterfallCtx = null;   // CanvasRenderingContext2D for waterfall-canvas
let fftES = null;          // EventSource for /api/fft
let fftLabel = '';

// SNR SSE
let snrES = null;
let snrLabel = '';

// SNR colour scale, and the two scales it has to straddle.
//
// The UberSDR audio protocol changed the meaning of the header's noise field at
// version 3: version 2 sent a noise DENSITY in dBFS/Hz, so baseband - noise was
// an S/N0 in dB·Hz, while version 3 and up send the noise power in the
// demodulator passband, making the same subtraction a true SNR. A record's
// colour therefore depends on which protocol recorded it: records carry
// audio_protocol, and anything live is on the current scale.
//
// The LIVE window below is fitted to MEASURED values, not derived by shifting
// the old one. The old 30..50 window was calibrated when the server's reported
// noise was floored near -30, which compressed SNR into a narrow band; that
// floor is gone, so any range carried across by arithmetic would be wrong.
// Measured against m9psy.tunnel.ubersdr.org, 12 kHz USB, ~1500 packets each:
//
//   empty channel (4610 & 13500 kHz):  SNR ≈ 0 dB   (6 s means -0.7 .. +0.6)
//   strong fax    (7880 kHz):          SNR ≈ 30 dB  (6 s means 29.4 .. 32.9,
//                                                    p05 24.0, p95 35.2, max 42.4)
//
// So the live ramp runs 0 (dead) to 35 (excellent), and the sparkline axis
// leaves headroom to the observed 42 dB peak.
const SNR_COLOR_SPAN_DB  = 35;   // live: red at ≤0 → green at ≥35 dB
const SNR_COLOR_LO       = 0;    // live floor: an empty channel measures ~0 dB

// Legacy records only. Their stored figures are on the old dB·Hz scale AND from
// the clamped-noise era, and this is the window they have always been displayed
// with. Nothing here can re-derive it, so it is left exactly as it was.
const SNR_COLOR_SPAN_V2  = 20;
const SNR_COLOR_LO_V2    = 30;   // old scale: red at ≤30 → green at ≥50 dB·Hz

// Live SNR sparkline (badges-bar chart) — exact port from ubersdr_qsstv
const LIVE_SNR_MAX_POINTS = 120; // ~30 s at ~4 Hz SNR cadence
// Sparkline y-axis, fitted to the measured range above. Was 25..60, from the
// old scale and the clamped-noise era; a trace on that window never leaves the
// floor now.
const LIVE_SNR_MIN = -5;  // just under the measured empty-channel level (~0 dB)
const LIVE_SNR_MAX = 45;  // just over the measured peak on a strong fax (42.4 dB)
let liveSNRChart = null;
let liveSNRData  = []; // plain dB numbers; re-indexed as {x,y} on each update

// SSE
let sseSource = null;

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

function fmtFreq(hz) {
  if (hz >= 1e6) return (hz / 1e6).toFixed(3) + ' MHz';
  if (hz >= 1e3) return (hz / 1e3).toFixed(1) + ' kHz';
  return hz + ' Hz';
}

function fmtTime(iso) {
  if (!iso) return '—';
  const d = new Date(iso);
  return d.toLocaleString();
}

function fmtDuration(startIso, endIso) {
  if (!startIso || !endIso) return '—';
  const s = Math.round((new Date(endIso) - new Date(startIso)) / 1000);
  if (s < 60) return s + 's';
  return Math.floor(s / 60) + 'm ' + (s % 60) + 's';
}

// ---------------------------------------------------------------------------
// Channel selector
// ---------------------------------------------------------------------------

async function loadChannels() {
  try {
    const resp = await fetch(BASE_PATH + '/api/channels');
    if (!resp.ok) return;
    channels = await resp.json();
    if (!Array.isArray(channels)) channels = [];
    // Always display channels in ascending frequency order.
    channels.sort((a, b) => a.freq_hz - b.freq_hz);
  } catch (e) {
    console.warn('loadChannels:', e);
    return;
  }
  renderChannelSelector();
  renderStatusBadges();
  renderAudioChannelSelector();
}

function renderChannelSelector() {
  const sel = document.getElementById('channel-select');
  const prev = sel.value;
  // Keep the "all" option, rebuild the rest.
  while (sel.options.length > 1) sel.remove(1);
  for (const ch of channels) {
    const opt = document.createElement('option');
    opt.value = ch.label;
    opt.textContent = `${fmtFreq(ch.freq_hz)} ${ch.audio_mode.toUpperCase()} [${ch.status}]`;
    sel.appendChild(opt);
  }
  if (prev) sel.value = prev;
}

function renderAudioChannelSelector() {
  const sel = document.getElementById('audio-channel-select');
  const prev = sel.value;
  while (sel.options.length > 1) sel.remove(1);
  for (const ch of channels) {
    const opt = document.createElement('option');
    opt.value = ch.label;
    opt.textContent = `${fmtFreq(ch.freq_hz)} ${ch.audio_mode.toUpperCase()}`;
    sel.appendChild(opt);
  }
  // Restore the user's previous audio channel selection (independent of the
  // main channel filter — do NOT mirror activeLabel here).
  if (prev) sel.value = prev;
}

function renderStatusBadges() {
  const el = document.getElementById('status-badges');
  el.innerHTML = '';
  for (const ch of channels) {
    const badge = document.createElement('span');
    // Use 'receiving' class when actively decoding an image, otherwise use
    // the connection status ('running', 'reconnecting', 'stopped').
    const stateClass = ch.decoding ? 'receiving' : (ch.status || 'unknown');
    badge.className = 'status-badge status-' + stateClass;
    badge.dataset.label = ch.label;
    badge.textContent = `${fmtFreq(ch.freq_hz)} ${ch.decoding ? 'receiving' : ch.status}`;
    badge.title = ch.label;
    // Click badge to switch channel filter (dispatches 'change' which also
    // calls syncAudioToChannel via the channel-select change handler).
    // Also close any open detail view so the live panel is shown.
    badge.style.cursor = 'pointer';
    badge.addEventListener('click', () => {
      closeDetail();
      const sel = document.getElementById('channel-select');
      sel.value = ch.label;
      sel.dispatchEvent(new Event('change'));
    });
    el.appendChild(badge);
  }
}

// Update a single badge's state without a full re-render.
function updateBadgeState(label, decoding, status) {
  const badge = document.querySelector(`.status-badge[data-label="${label}"]`);
  if (!badge) return;
  const stateClass = decoding ? 'receiving' : (status || 'unknown');
  badge.className = 'status-badge status-' + stateClass;
  badge.textContent = fmtFreq(channels.find(c => c.label === label)?.freq_hz || 0) +
    ' ' + (decoding ? 'receiving' : (status || ''));
}

document.getElementById('channel-select').addEventListener('change', function () {
  activeLabel = this.value;
  resetLiveCanvas();

  if (activeLabel) {
    // If this channel is currently receiving, lock the live canvas onto it
    // immediately so incoming lines start drawing without waiting for the
    // next channel_start event.
    const ch = channels.find(c => c.label === activeLabel);
    if (ch && ch.decoding) {
      liveDrawingLabel = activeLabel;
      document.getElementById('live-label').textContent =
        `Live: ${fmtFreq(ch.freq_hz)} — ${ch.label}`;
      // Show the SNR bar for the mid-reception join.
      showLiveSNRBar();
      // Replay buffered rows so the user sees the image so far.
      replayLiveCanvas(activeLabel);
    } else {
      liveDrawingLabel = null;
      document.getElementById('live-label').textContent = 'Waiting for signal…';
    }
  } else {
    // "all channels" — clear lock; next channel_start will take over.
    liveDrawingLabel = null;
    document.getElementById('live-label').textContent = 'Waiting for signal…';
  }

  // Sync the audio preview dropdown to follow the main channel selector.
  // (syncAudioToChannel only updates sel.value and restarts audio if playing;
  // it does NOT cause the periodic renderAudioChannelSelector() to reset it.)
  syncAudioToChannel(activeLabel);
  // Connect SNR stream for the selected channel (or disconnect if "all").
  connectSNR(activeLabel);
  resetGallery();
  // Signal loadMoreImages() to auto-open the most recent image after the
  // first page loads, provided the channel is not currently decoding.
  autoSelectAfterLoad = true;
  loadMoreImages();
  reconnectSSE();
});

// Fetch buffered rows from the server for a mid-receive channel and draw them
// onto the live canvas.  Called when the user switches to a channel that is
// already decoding so they see the image so far rather than a blank canvas.
async function replayLiveCanvas(label) {
  try {
    const resp = await fetch(BASE_PATH + '/api/live/replay?label=' + encodeURIComponent(label));
    if (!resp.ok) return;
    const body = await resp.json();
    if (!body.rows || body.rows.length === 0) return;
    // Only replay if we are still watching this channel.
    if (liveDrawingLabel !== label) return;

    // Pre-populate SNR bar with per-line values from the replay snapshot.
    // snr_values is a float32 array with one entry per row (may be absent on
    // older server versions — fall back to latestLiveSNR in that case).
    const replaySNR = (body.snr_values && body.snr_values.length === body.rows.length)
      ? body.snr_values
      : null;

    for (let i = 0; i < body.rows.length; i++) {
      // Stop replaying if the user switched away mid-replay.
      if (liveDrawingLabel !== label) break;
      const b64 = body.rows[i];
      const bin = atob(b64);
      const pixels = new Uint8Array(bin.length);
      for (let j = 0; j < bin.length; j++) pixels[j] = bin.charCodeAt(j);
      appendLiveLine(pixels);
      // Record SNR for this replayed line.
      const snr = replaySNR ? replaySNR[i] : (latestLiveSNR !== null ? latestLiveSNR : SNR_COLOR_LO);
      liveBarSNRValues.push(snr);
      liveBarCurrentLine++;
    }

    // Draw the bar once after all replayed lines are loaded.
    if (liveCanvas && liveBarSNRValues.length > 0) {
      const renderedCanvasH = liveCanvas.getBoundingClientRect().height;
      const pixelH = liveCanvas.height || 1;
      const renderedLineH = renderedCanvasH / pixelH;
      const barH = Math.round(renderedLineH * liveBarCurrentLine);
      drawSNRBarFixed('live-snr-bar', liveBarSNRValues, barH);
    }
  } catch (e) {
    console.warn('[replay]', e);
  }
}

// ---------------------------------------------------------------------------
// Gallery
// ---------------------------------------------------------------------------

// Set to true by the channel-select change handler so that the first
// loadMoreImages() call after a channel switch auto-selects the most recent
// image when the channel is not currently decoding.
let autoSelectAfterLoad = false;

function resetGallery() {
  galleryRecords = [];
  galleryOffset = 0;
  galleryExhausted = false;
  // Remove all day-groups but keep the sentinel in place.
  const grid = document.getElementById('gallery-grid');
  grid.querySelectorAll('.day-group').forEach(g => g.remove());
  document.getElementById('gallery-count').textContent = '';
}

async function loadMoreImages() {
  if (galleryExhausted) return;
  const params = new URLSearchParams({ limit: GALLERY_PAGE, offset: galleryOffset, quality: qualityFilter });
  if (activeLabel) params.set('label', activeLabel);
  const isFirstLoad = autoSelectAfterLoad;
  autoSelectAfterLoad = false; // consume the flag
  try {
    const resp = await fetch(BASE_PATH + '/api/images?' + params);
    if (!resp.ok) return;
    const data = await resp.json();
    const imgs = data.images || [];
    if (imgs.length < GALLERY_PAGE) galleryExhausted = true;
    for (const rec of imgs) {
      galleryRecords.push(rec);
      appendCardToGroup(rec);
    }
    galleryOffset += imgs.length;
    updateGalleryCount();

    // After the first page loads following a channel switch, auto-open the
    // most recent image in the detail view if the channel is not currently
    // decoding (i.e. there is no live canvas to show).
    if (isFirstLoad && galleryRecords.length > 0) {
      const ch = channels.find(c => c.label === activeLabel);
      const isDecoding = ch && ch.decoding;
      if (!isDecoding) {
        selectRecord(galleryRecords[0].id);
      }
    }
  } catch (e) {
    console.warn('loadMoreImages:', e);
  }
}

function updateGalleryCount() {
  const el = document.getElementById('gallery-count');
  el.textContent = galleryRecords.length + (galleryExhausted ? '' : '+') + ' images';
}

// ---------------------------------------------------------------------------
// Day-group helpers
// ---------------------------------------------------------------------------

function recDateKey(rec) {
  // Use saved_at (ISO string) — slice to 'YYYY-MM-DD'.
  if (!rec.saved_at) return 'Unknown';
  return rec.saved_at.slice(0, 10);
}

function fmtDateLabel(key) {
  if (key === 'Unknown') return 'Unknown date';
  const d = new Date(key + 'T00:00:00Z');
  return d.toLocaleDateString(undefined, {
    weekday: 'long', year: 'numeric', month: 'long', day: 'numeric', timeZone: 'UTC',
  });
}

// Returns the existing .day-group for dateKey, or creates one before the sentinel.
function getOrCreateDayGroup(dateKey) {
  const grid = document.getElementById('gallery-grid');
  const existing = grid.querySelector(`.day-group[data-date="${dateKey}"]`);
  if (existing) return existing;
  const group = document.createElement('div');
  group.className = 'day-group';
  group.dataset.date = dateKey;
  group.innerHTML =
    `<div class="day-group-label">${fmtDateLabel(dateKey)}<span class="day-group-count"></span></div>` +
    `<div class="day-group-grid"></div>`;
  const sentinel = document.getElementById('gallery-sentinel');
  grid.insertBefore(group, sentinel);
  return group;
}

function updateGroupCount(group) {
  const badge = group.querySelector('.day-group-count');
  if (!badge) return;
  const n = group.querySelectorAll('.thumb-card').length;
  badge.textContent = n > 0 ? String(n) : '';
}

// Append a card to the correct day-group (used when loading older pages).
function appendCardToGroup(rec) {
  const dateKey = recDateKey(rec);
  const group   = getOrCreateDayGroup(dateKey);
  const inner   = group.querySelector('.day-group-grid');
  inner.appendChild(buildThumbCard(rec));
  updateGroupCount(group);
}

// Prepend a card to the top of its day-group (used for newly received images).
function prependThumbCard(rec) {
  const dateKey = recDateKey(rec);
  const grid    = document.getElementById('gallery-grid');
  let group     = grid.querySelector(`.day-group[data-date="${dateKey}"]`);
  if (!group) {
    // New day — insert a fresh group at the very top (before any existing groups).
    group = document.createElement('div');
    group.className = 'day-group';
    group.dataset.date = dateKey;
    group.innerHTML =
      `<div class="day-group-label">${fmtDateLabel(dateKey)}<span class="day-group-count"></span></div>` +
      `<div class="day-group-grid"></div>`;
    grid.insertBefore(group, grid.firstChild);
  }
  const inner = group.querySelector('.day-group-grid');
  inner.insertBefore(buildThumbCard(rec), inner.firstChild);
  updateGroupCount(group);
}

function buildThumbCard(rec) {
  const card = document.createElement('div');
  card.className = 'thumb-card';
  card.dataset.id = rec.id;

  const imgSrc = rec.thumb_file
    ? BASE_PATH + '/images/' + rec.thumb_file
    : BASE_PATH + '/images/' + rec.filename;

  card.innerHTML = `
    <div class="thumb-img-wrap">
      <img class="thumb-img" src="${imgSrc}" alt="fax" loading="lazy" />
    </div>
    <div class="thumb-meta">
      <div class="thumb-freq">${fmtFreq(rec.freq_hz)}</div>
      <div class="thumb-time">${fmtTime(rec.saved_at)}</div>
      <div class="thumb-size">${rec.width}×${rec.lines}px</div>
      ${qualityLabelHTML(rec, true)}
    </div>`;

  card.addEventListener('click', () => selectRecord(rec.id));
  return card;
}

// ---------------------------------------------------------------------------
// Infinite scroll — load more images when the sentinel enters the viewport.
// ---------------------------------------------------------------------------

(function initQualityFilter() {
  const sel = document.getElementById('quality-filter');
  if (!sel) return;
  sel.value = qualityFilter;
  sel.addEventListener('change', () => {
    qualityFilter = sel.value in QUALITY_RANK ? sel.value : 'partial';
    localStorage.setItem(QUALITY_STORAGE_KEY, qualityFilter);
    resetGallery();
    loadMoreImages();
  });
})();

(function initInfiniteScroll() {
  const sentinel = document.getElementById('gallery-sentinel');
  if (!sentinel || typeof IntersectionObserver === 'undefined') return;
  const observer = new IntersectionObserver(entries => {
    if (entries[0].isIntersecting && !galleryExhausted) {
      loadMoreImages();
    }
  }, { rootMargin: '200px' });
  observer.observe(sentinel);
})();

// ---------------------------------------------------------------------------
// SNR colour + quality bar (ported from ubersdr_qsstv)
// ---------------------------------------------------------------------------

// snrColorRamp: [floor, span] for a record from the given protocol.
// Omitted or >= 3 means the current passband-SNR scale.
function snrColorRamp(audioProtocol) {
  return (audioProtocol != null && audioProtocol > 0 && audioProtocol < 3)
    ? [SNR_COLOR_LO_V2, SNR_COLOR_SPAN_V2]
    : [SNR_COLOR_LO, SNR_COLOR_SPAN_DB];
}

// snrColor: maps an SNR dB value to a CSS colour string.
// red at the floor → green one span above it.
function snrColor(snrDB, audioProtocol) {
  const [lo, span] = snrColorRamp(audioProtocol);
  const t = Math.max(0, Math.min(1, (snrDB - lo) / span));
  const hue = Math.round(t * 120); // 0 → 120
  return `hsl(${hue}, 100%, 50%)`;
}

// renderSNRBar: draws a colour-scaled vertical gradient on a <canvas>.
//   canvas      — the <canvas> element
//   snrValues   — array of SNR dB numbers, index 0 = top of image (earliest)
//   totalLines  — full image height in lines (denominator for fill fraction)
//   filledLines — lines actually decoded (numerator); defaults to snrValues.length
// Identical to ubersdr_qsstv app.js renderSNRBar().
function renderSNRBar(canvas, snrValues, totalLines, filledLines, audioProtocol) {
  if (!canvas || !snrValues || snrValues.length === 0) {
    if (canvas) {
      const ctx = canvas.getContext('2d');
      ctx.clearRect(0, 0, canvas.width, canvas.height);
    }
    return;
  }

  const h = canvas.offsetHeight || canvas.height || 200;
  const w = canvas.offsetWidth  || canvas.width  || 10;
  canvas.width  = w;
  canvas.height = h;

  const ctx = canvas.getContext('2d');
  ctx.clearRect(0, 0, w, h);

  const n = snrValues.length;
  // filledLines is the authoritative "how far down" count.
  // Fall back to snrValues.length if not provided.
  const filled = (filledLines != null && filledLines > 0) ? filledLines : n;
  // How far down the bar the received data reaches (0–1).
  const fillFraction = (totalLines && totalLines > 0)
    ? Math.min(1, filled / totalLines)
    : 1;
  const filledH = Math.round(h * fillFraction);

  if (filledH <= 0) return;

  // Build a linear gradient from top to bottom of the filled region.
  // Each SNR sample contributes one colour stop.
  const grad = ctx.createLinearGradient(0, 0, 0, filledH);
  for (let i = 0; i < n; i++) {
    const stop = i / Math.max(n - 1, 1);
    grad.addColorStop(stop, snrColor(snrValues[i], audioProtocol));
  }

  ctx.fillStyle = grad;
  ctx.beginPath();
  // Rounded rectangle for the filled portion
  const r = Math.min(4, w / 2);
  ctx.roundRect(0, 0, w, filledH, r);
  ctx.fill();

  // Unfilled portion (below received data) — dark placeholder
  if (filledH < h) {
    ctx.fillStyle = 'rgba(15,52,96,0.5)';
    ctx.beginPath();
    ctx.roundRect(0, filledH, w, h - filledH, r);
    ctx.fill();
  }
}

// drawSNRBar: render snrValues into a named SNR bar canvas.
//   id         — element id of the <canvas> ('live-snr-bar' or 'detail-snr-bar')
//   snrValues  — array of SNR dB numbers
//   totalLines — full image height in lines (0 = fill whole bar)
//   filledLines— lines decoded so far
//   imageEl    — the image/canvas element whose rendered height the bar should match
function drawSNRBar(id, snrValues, totalLines, filledLines, imageEl, audioProtocol) {
  const canvas = document.getElementById(id);
  if (!canvas) return;
  const w = canvas.offsetWidth || 14;
  // Match bar height to the rendered height of the image element.
  // getBoundingClientRect() gives the actual CSS-scaled height.
  let h = 0;
  if (imageEl) {
    h = Math.round(imageEl.getBoundingClientRect().height);
  }
  if (h <= 0) h = canvas.offsetHeight || 200;
  // Set CSS height so the canvas element occupies exactly that space.
  canvas.style.height = h + 'px';
  canvas.width  = w;
  canvas.height = h;
  renderSNRBar(canvas, snrValues, totalLines, filledLines != null ? filledLines : snrValues.length, audioProtocol);
}

// drawSNRBarFixed: render snrValues into a named SNR bar canvas at an explicit pixel height.
// Used for live mode where the bar height is computed directly from rendered line height
// to avoid fill-fraction jumps when liveCanvas.height grows in 200-line chunks.
// The bar always fills 100% of the given height (totalLines == filledLines == snrValues.length).
function drawSNRBarFixed(id, snrValues, barHeightPx) {
  const canvas = document.getElementById(id);
  if (!canvas || barHeightPx <= 0) return;
  const w = canvas.offsetWidth || 14;
  canvas.style.height = barHeightPx + 'px';
  canvas.width  = w;
  canvas.height = barHeightPx;
  // Pass snrValues.length as both totalLines and filledLines → fillFraction = 1 always.
  renderSNRBar(canvas, snrValues, snrValues.length, snrValues.length);
}

// clearSNRBar: blank a named SNR bar canvas.
function clearSNRBar(id) {
  const canvas = document.getElementById(id);
  if (!canvas) return;
  const ctx = canvas.getContext('2d');
  ctx.clearRect(0, 0, canvas.width, canvas.height);
}

// Live SNR bar state
let latestLiveSNR    = null;  // most-recent avg_db from the SNR SSE stream
let liveBarSNRValues = [];    // one entry per fax_line received
let liveBarCurrentLine = 0;   // lines received so far in this reception

// ---------------------------------------------------------------------------
// Detail view
// ---------------------------------------------------------------------------

// Detail-view rotation state
let detailRotation = 0;

function applyDetailRotation() {
  const img = document.getElementById('detail-img');
  img.style.transform = detailRotation ? `rotate(${detailRotation}deg)` : '';
  const transposed = detailRotation === 90 || detailRotation === 270;
  img.style.maxWidth  = transposed ? '100%' : '';
  img.style.maxHeight = transposed ? '100%' : '';
}

function selectRecord(id) {
  selectedID = id;
  const rec = galleryRecords.find(r => r.id === id);
  if (!rec) return;

  // Reset rotation for each new image.
  detailRotation = 0;
  applyDetailRotation();

  // Highlight selected card.
  document.querySelectorAll('.thumb-card').forEach(c => c.classList.remove('selected'));
  const card = document.querySelector(`.thumb-card[data-id="${id}"]`);
  if (card) card.classList.add('selected');

  // Show detail panel.
  document.getElementById('live-panel').classList.add('hidden');
  const dv = document.getElementById('detail-view');
  dv.classList.remove('hidden');

  document.getElementById('detail-img').src = BASE_PATH + '/images/' + rec.filename;

  // Update download link to point at the full-resolution PNG.
  const dlBtn = document.getElementById('btn-download');
  dlBtn.href = BASE_PATH + '/images/' + rec.filename;
  dlBtn.download = rec.filename;

  const table = document.getElementById('detail-meta-table');
  const snr = rec.snr || {};
  // Colour this record's figures on the scale they were recorded on.
  const recProto = rec.audio_protocol;
  const snrAvgStyle = snr.avg_db != null ? ` style="color:${snrColor(snr.avg_db, recProto)}"` : '';
  const snrMinStyle = snr.min_db != null ? ` style="color:${snrColor(snr.min_db, recProto)}"` : '';
  const snrMaxStyle = snr.max_db != null ? ` style="color:${snrColor(snr.max_db, recProto)}"` : '';
  const snrRow = snr.count > 0
    ? `<tr><th>SNR avg</th><td${snrAvgStyle}>${snr.avg_db != null ? snr.avg_db.toFixed(1) + ' dB' : '—'}</td></tr>
       <tr><th>SNR min/max</th><td><span${snrMinStyle}>${snr.min_db != null ? snr.min_db.toFixed(1) : '—'}</span> / <span${snrMaxStyle}>${snr.max_db != null ? snr.max_db.toFixed(1) : '—'}</span> dB</td></tr>
       <tr><th>Baseband</th><td>${snr.baseband_avg_dbfs != null ? snr.baseband_avg_dbfs.toFixed(1) + ' dBFS' : '—'}</td></tr>
       <tr><th>Noise floor</th><td>${snr.noise_avg_dbfs != null ? snr.noise_avg_dbfs.toFixed(1) + ' dBFS' : '—'}</td></tr>
       <tr><th>SNR samples</th><td>${snr.count}</td></tr>`
    : `<tr><th>SNR</th><td>—</td></tr>`;

  table.innerHTML = `
    <tr><th>Frequency</th><td>${fmtFreq(rec.freq_hz)}</td></tr>
    <tr><th>Mode</th><td>${rec.audio_mode.toUpperCase()}</td></tr>
    <tr><th>Channel</th><td>${rec.label}</td></tr>
    <tr><th>Started</th><td>${fmtTime(rec.started_at)}</td></tr>
    <tr><th>Saved</th><td>${fmtTime(rec.saved_at)}</td></tr>
    <tr><th>Duration</th><td>${fmtDuration(rec.started_at, rec.saved_at)}</td></tr>
    <tr><th>Size</th><td>${rec.width} × ${rec.lines} px</td></tr>
    <tr><th>Lines</th><td>${rec.lines != null ? rec.lines : '—'}</td></tr>
    <tr><th>Quality</th><td>${qualityLabelHTML(rec) || '—'}</td></tr>
    ${snrRow}`;

  // SNR quality bar — drawn into #detail-snr-bar beside the image.
  // snr.series is an array of {t, snr_db} 1-second buckets (absent on old sidecars).
  const snrValues = (snr.series && snr.series.length > 0)
    ? snr.series.map(p => p.snr_db)
    : [];
  // Draw after the image has loaded so getBoundingClientRect() returns the rendered height.
  const detailImg = document.getElementById('detail-img');
  const _drawDetailBar = () =>
    drawSNRBar('detail-snr-bar', snrValues, rec.image_height || 0, rec.lines_decoded || 0, detailImg, recProto);
  if (detailImg.complete && detailImg.naturalHeight > 0) {
    _drawDetailBar();
  } else {
    detailImg.addEventListener('load', _drawDetailBar, { once: true });
  }

  updateDetailNav();
}

function closeDetail() {
  selectedID = null;
  document.getElementById('detail-view').classList.add('hidden');
  document.getElementById('live-panel').classList.remove('hidden');
  document.querySelectorAll('.thumb-card').forEach(c => c.classList.remove('selected'));
  // Clear the detail SNR bar (live bar is separate and always up-to-date).
  clearSNRBar('detail-snr-bar');
}

function updateDetailNav() {
  const idx = galleryRecords.findIndex(r => r.id === selectedID);
  document.getElementById('btn-prev').disabled = idx <= 0;
  document.getElementById('btn-next').disabled = idx < 0 || idx >= galleryRecords.length - 1;
}

document.getElementById('btn-close-detail').addEventListener('click', closeDetail);

document.getElementById('btn-rotate-left').addEventListener('click', () => {
  detailRotation = (detailRotation - 90 + 360) % 360;
  applyDetailRotation();
});

document.getElementById('btn-rotate-right').addEventListener('click', () => {
  detailRotation = (detailRotation + 90) % 360;
  applyDetailRotation();
});

document.getElementById('btn-prev').addEventListener('click', () => {
  const idx = galleryRecords.findIndex(r => r.id === selectedID);
  if (idx > 0) selectRecord(galleryRecords[idx - 1].id);
});

document.getElementById('btn-next').addEventListener('click', () => {
  const idx = galleryRecords.findIndex(r => r.id === selectedID);
  if (idx >= 0 && idx < galleryRecords.length - 1) selectRecord(galleryRecords[idx + 1].id);
});

document.getElementById('btn-delete').addEventListener('click', () => {
  if (!selectedID) return;
  requireAuth(() => _doDelete(selectedID));
});

async function _doDelete(id) {
  if (!confirm('Delete this image?')) return;
  const btn = document.getElementById('btn-delete');
  if (btn) { btn.disabled = true; btn.textContent = '…'; }
  try {
    const resp = await fetch(BASE_PATH + '/api/images/' + id, { method: 'DELETE' });
    if (!resp.ok) {
      const d = await resp.json().catch(() => ({}));
      alert('Delete failed: ' + (d.error || resp.status));
      if (btn) { btn.disabled = false; btn.textContent = 'Delete'; }
      return;
    }
    if (btn) { btn.disabled = false; btn.textContent = 'Delete'; }
    removeRecordLocally(id);
    closeDetail();
  } catch (e) {
    alert('Delete error: ' + e);
    if (btn) { btn.disabled = false; btn.textContent = 'Delete'; }
  }
}

function removeRecordLocally(id) {
  const idx = galleryRecords.findIndex(r => r.id === id);
  if (idx >= 0) galleryRecords.splice(idx, 1);
  const card = document.querySelector(`.thumb-card[data-id="${id}"]`);
  if (card) {
    const inner = card.parentElement; // .day-group-grid
    card.remove();
    // Remove the day-group entirely if it is now empty.
    if (inner && inner.querySelectorAll('.thumb-card').length === 0) {
      const group = inner.closest('.day-group');
      if (group) group.remove();
    } else if (inner) {
      updateGroupCount(inner.closest('.day-group'));
    }
  }
  updateGalleryCount();
}

// Lightbox on image click.
let lightboxRotation = 0;

function applyLightboxRotation() {
  const img = document.getElementById('lightbox-img');
  img.style.transform = lightboxRotation ? `rotate(${lightboxRotation}deg)` : '';
  // When rotated 90/270 degrees the image is transposed — swap the visual
  // dimensions so it still fits within the viewport without clipping.
  const transposed = lightboxRotation === 90 || lightboxRotation === 270;
  img.style.maxWidth  = transposed ? '90vh' : '';
  img.style.maxHeight = transposed ? '90vw' : '';
}

document.getElementById('detail-img').addEventListener('click', function () {
  lightboxRotation = 0;
  const lb = document.getElementById('lightbox');
  const lbImg = document.getElementById('lightbox-img');
  lbImg.src = this.src;
  applyLightboxRotation();
  lb.classList.remove('hidden');
});
document.getElementById('lightbox-close').addEventListener('click', () => {
  document.getElementById('lightbox').classList.add('hidden');
});
document.getElementById('lightbox-rotate-left').addEventListener('click', () => {
  lightboxRotation = (lightboxRotation - 90 + 360) % 360;
  applyLightboxRotation();
});
document.getElementById('lightbox-rotate-right').addEventListener('click', () => {
  lightboxRotation = (lightboxRotation + 90) % 360;
  applyLightboxRotation();
});
document.getElementById('lightbox').addEventListener('click', function (e) {
  if (e.target === this) this.classList.add('hidden');
});

// ---------------------------------------------------------------------------
// Live canvas — scrolling fax strip
// ---------------------------------------------------------------------------

function initLiveCanvas(width) {
  liveCanvas = document.getElementById('live-canvas');
  liveCtx = liveCanvas.getContext('2d');
  liveWidth = width;
  liveLineCount = 0;

  // Canvas height grows dynamically; start with 200 px.
  liveCanvas.width = width;
  liveCanvas.height = 200;
  liveCtx.fillStyle = '#888';
  liveCtx.fillRect(0, 0, width, 200);
}

function appendLiveLine(pixels) {
  if (!liveCanvas) {
    initLiveCanvas(pixels.length);
  }

  // Grow canvas if needed.
  if (liveLineCount >= liveCanvas.height) {
    const newH = liveCanvas.height + 200;
    const tmp = document.createElement('canvas');
    tmp.width = liveCanvas.width;
    tmp.height = liveCanvas.height;
    tmp.getContext('2d').drawImage(liveCanvas, 0, 0);
    liveCanvas.height = newH;
    liveCtx.drawImage(tmp, 0, 0);
  }

  // Draw one row.
  const imgData = liveCtx.createImageData(pixels.length, 1);
  for (let x = 0; x < pixels.length; x++) {
    const v = pixels[x];
    imgData.data[x * 4 + 0] = v;
    imgData.data[x * 4 + 1] = v;
    imgData.data[x * 4 + 2] = v;
    imgData.data[x * 4 + 3] = 255;
  }
  liveCtx.putImageData(imgData, 0, liveLineCount);
  liveLineCount++;

  // Auto-scroll the canvas wrap.
  const wrap = document.getElementById('live-canvas-wrap');
  wrap.scrollTop = wrap.scrollHeight;

  document.getElementById('live-line-count').textContent = liveLineCount + ' lines';
}

function resetLiveCanvas() {
  liveCanvas = null;
  liveCtx = null;
  liveWidth = 0;
  liveLineCount = 0;
  const c = document.getElementById('live-canvas');
  c.width = 1;
  c.height = 1;
  document.getElementById('live-line-count').textContent = '';

  // Reset live SNR bar state and clear the live bar canvas.
  liveBarSNRValues = [];
  liveBarCurrentLine = 0;
  clearSNRBar('live-snr-bar');
}

// showLiveSNRBar: no-op — the SNR bar canvas is always in the DOM beside #live-canvas-wrap.
function showLiveSNRBar() {}

// ---------------------------------------------------------------------------
// SSE
// ---------------------------------------------------------------------------

function reconnectSSE() {
  if (sseSource) {
    sseSource.close();
    sseSource = null;
  }
  connectSSE();
}

function connectSSE() {
  const url = activeLabel
    ? BASE_PATH + '/api/live?label=' + encodeURIComponent(activeLabel)
    : BASE_PATH + '/api/live';

  sseSource = new EventSource(url);

  sseSource.addEventListener('fax_line', e => {
    const ev = JSON.parse(e.data);
    const data = ev.data;
    if (!data) return;

    // Only draw lines from the channel currently locked for live display.
    if (data.label !== liveDrawingLabel) return;

    // Decode base64 pixels.
    const b64 = data.pixels_b64;
    if (!b64) return;
    const bin = atob(b64);
    const pixels = new Uint8Array(bin.length);
    for (let i = 0; i < bin.length; i++) pixels[i] = bin.charCodeAt(i);

    appendLiveLine(pixels);

    // Use the per-line SNR value sent by the server in the fax_line event.
    // Fall back to latestLiveSNR (from the SNR SSE stream) if absent.
    // snr_db is null when the server had no measurement. It must NOT be
    // rejected for being <= 0: on the passband-SNR scale a weak but real
    // signal reads 0 dB or below.
    const lineSNR = (data.snr_db != null)
      ? data.snr_db
      : (latestLiveSNR !== null ? latestLiveSNR : SNR_COLOR_LO);
    liveBarSNRValues.push(lineSNR);
    liveBarCurrentLine++;
    if (liveCanvas) {
      const renderedCanvasH = liveCanvas.getBoundingClientRect().height;
      const pixelH = liveCanvas.height || 1;
      const renderedLineH = renderedCanvasH / pixelH;
      const barH = Math.round(renderedLineH * liveBarCurrentLine);
      drawSNRBarFixed('live-snr-bar', liveBarSNRValues, barH);
    }
  });

  sseSource.addEventListener('channel_start', e => {
    const ev = JSON.parse(e.data);
    const data = ev.data;
    if (!data) return;

    // Update badge for this channel immediately.
    updateBadgeState(data.label, true, 'running');

    // If a specific channel is selected, only respond to that one.
    if (activeLabel && data.label !== activeLabel) return;

    // If we are already drawing a different channel, ignore this start —
    // the user will see the badge turn 'receiving' and can switch if desired.
    if (liveDrawingLabel !== null && liveDrawingLabel !== data.label) return;

    // Lock onto this channel and start a fresh canvas.
    liveDrawingLabel = data.label;
    resetLiveCanvas();
    liveLabel = data.label;
    document.getElementById('live-label').textContent =
      `Live: ${fmtFreq(data.freq_hz)} — ${data.label}`;
    // Show live panel if detail is not open.
    if (!selectedID) {
      document.getElementById('live-panel').classList.remove('hidden');
    }
    // When "all" is selected, follow the live channel for SNR.
    if (!activeLabel) connectSNR(data.label);
  });

  sseSource.addEventListener('channel_stop', e => {
    const ev = JSON.parse(e.data);
    const data = ev.data;
    if (!data) return;

    // Update badge for this channel immediately.
    updateBadgeState(data.label, false, 'running');

    // Unlock live canvas if this was the channel being drawn.
    if (liveDrawingLabel === data.label) {
      liveDrawingLabel = null;
      document.getElementById('live-label').textContent = 'Waiting for signal…';
      // Disconnect SNR when "all" mode loses its live channel.
      if (!activeLabel) disconnectSNR();
      // SNR column bar stays showing the final state — cleared on next channel_start.
    }
  });

  sseSource.addEventListener('new_image', e => {
    const ev = JSON.parse(e.data);
    const rec = ev.data;
    if (!rec) return;

    // Unlock live canvas when the image is saved (channel finished).
    if (liveDrawingLabel === rec.label) {
      liveDrawingLabel = null;
      document.getElementById('live-label').textContent = 'Waiting for signal…';
    }

    if (activeLabel && rec.label !== activeLabel) return;
    if (!passesQualityFilter(rec)) return;
    // Prepend to gallery.
    galleryRecords.unshift(rec);
    prependThumbCard(rec);
    galleryOffset++;
    updateGalleryCount();
  });

  sseSource.addEventListener('image_deleted', e => {
    const ev = JSON.parse(e.data);
    const data = ev.data;
    if (!data) return;
    removeRecordLocally(data.id);
  });

  sseSource.onerror = () => {
    // Browser will auto-reconnect for EventSource; just log.
    console.warn('[SSE] connection error, browser will retry');
  };
}

// ---------------------------------------------------------------------------
// Audio preview
// ---------------------------------------------------------------------------

async function startAudioPreview(label) {
  stopAudioPreview();
  if (!label) return;

  // Create a local context so the pump() closure below is not affected by
  // a subsequent stopAudioPreview() nulling the module-level audioCtx.
  let localCtx;
  try {
    localCtx = new (window.AudioContext || window.webkitAudioContext)();
  } catch (e) {
    console.warn('Web Audio API not available:', e);
    return;
  }
  if (!localCtx) return;
  audioCtx = localCtx;

  // Start muted by default — the stream and FFT still flow, but no sound.
  if (audioMuted) localCtx.suspend();

  let resp;
  try {
    resp = await fetch(BASE_PATH + '/api/audio/preview?label=' + encodeURIComponent(label));
  } catch (e) {
    localCtx.close();
    if (audioCtx === localCtx) audioCtx = null;
    return;
  }
  // If another startAudioPreview call replaced our context while we were
  // waiting for the fetch, bail out silently.
  if (audioCtx !== localCtx) {
    localCtx.close();
    return;
  }
  if (!resp.ok) {
    localCtx.close();
    audioCtx = null;
    return;
  }

  audioReader = resp.body.getReader();
  audioPlaying = true;
  connectFFT(label);
  updateMuteBtn();

  // WAV header is 44 bytes; skip it.
  let headerSkip = 44;
  let scheduledUntil = localCtx.currentTime;

  async function pump() {
    while (audioPlaying) {
      let result;
      try {
        result = await audioReader.read();
      } catch (e) {
        break;
      }
      if (result.done) break;
      // Stop if our context was replaced by a newer call.
      if (audioCtx !== localCtx) break;
      let chunk = result.value;

      if (headerSkip > 0) {
        if (chunk.length <= headerSkip) {
          headerSkip -= chunk.length;
          continue;
        }
        chunk = chunk.slice(headerSkip);
        headerSkip = 0;
      }

      // chunk is S16LE PCM; convert to float32.
      const samples = chunk.length / 2;
      const buf = localCtx.createBuffer(1, samples, 8000);
      const ch = buf.getChannelData(0);
      const view = new DataView(chunk.buffer, chunk.byteOffset, chunk.byteLength);
      for (let i = 0; i < samples; i++) {
        ch[i] = view.getInt16(i * 2, true) / 32768;
      }

      const src = localCtx.createBufferSource();
      src.buffer = buf;
      src.connect(localCtx.destination);
      const startAt = Math.max(scheduledUntil, localCtx.currentTime + 0.05);
      src.start(startAt);
      scheduledUntil = startAt + buf.duration;
    }
    // Only call stopAudioPreview if we are still the active context.
    if (audioCtx === localCtx) stopAudioPreview();
  }

  pump();
}

function stopAudioPreview() {
  audioPlaying = false;
  if (audioReader) {
    audioReader.cancel();
    audioReader = null;
  }
  if (audioCtx) {
    audioCtx.close();
    audioCtx = null;
  }
  updateMuteBtn();
  disconnectFFT();
}

// updateMuteBtn keeps the mute button label and disabled state in sync.
function updateMuteBtn() {
  const btn = document.getElementById('btn-audio-mute');
  if (!btn) return;
  if (!audioPlaying) {
    btn.disabled = true;
    btn.textContent = '🔇 Muted';
    btn.title = 'No channel selected';
    return;
  }
  btn.disabled = false;
  if (audioMuted) {
    btn.textContent = '🔇 Muted';
    btn.title = 'Click to unmute audio';
  } else {
    btn.textContent = '🔊 Unmute';
    btn.title = 'Click to mute audio';
  }
}

document.getElementById('btn-audio-mute').addEventListener('click', () => {
  if (!audioCtx) return;
  audioMuted = !audioMuted;
  if (audioMuted) {
    audioCtx.suspend();
  } else {
    audioCtx.resume();
  }
  updateMuteBtn();
});

// When the audio channel dropdown changes (user interaction), auto-start.
document.getElementById('audio-channel-select').addEventListener('change', function () {
  // User explicitly picked a channel in the audio dropdown — auto-start.
  if (this.value) {
    startAudioPreview(this.value);
  } else {
    stopAudioPreview();
  }
});

// syncAudioToChannel is called from any channel-selection method (main
// channel-select dropdown, badge clicks) to keep the audio dropdown in sync
// and auto-start the muted audio stream for the selected channel.
function syncAudioToChannel(label) {
  const sel = document.getElementById('audio-channel-select');
  sel.value = label || '';
  if (label) {
    startAudioPreview(label);
  } else {
    stopAudioPreview();
  }
}

// ---------------------------------------------------------------------------
// Audio panel — spectrum / waterfall / VU meter
// ---------------------------------------------------------------------------

// HSV → RGB helper (h in [0,360], s/v in [0,1]) → [r,g,b] in [0,255]
function hsvToRgb(h, s, v) {
  const c = v * s;
  const x = c * (1 - Math.abs((h / 60) % 2 - 1));
  const m = v - c;
  let r = 0, g = 0, b = 0;
  if      (h < 60)  { r = c; g = x; b = 0; }
  else if (h < 120) { r = x; g = c; b = 0; }
  else if (h < 180) { r = 0; g = c; b = x; }
  else if (h < 240) { r = 0; g = x; b = c; }
  else if (h < 300) { r = x; g = 0; b = c; }
  else              { r = c; g = 0; b = x; }
  return [Math.round((r + m) * 255), Math.round((g + m) * 255), Math.round((b + m) * 255)];
}

// Render one FFT frame onto the spectrum and waterfall canvases.
function renderFFTFrame(frame) {
  const bins = frame.bins;
  const nBins = bins.length;

  // ── Spectrum canvas ──────────────────────────────────────────────────────
  const specCanvas = document.getElementById('spectrum-canvas');
  if (specCanvas) {
    // Lazy-init backing dimensions from CSS layout.
    if (specCanvas.width !== specCanvas.offsetWidth && specCanvas.offsetWidth > 0) {
      specCanvas.width  = specCanvas.offsetWidth;
      specCanvas.height = specCanvas.offsetHeight || 80;
    }
    if (specCanvas.width > 0 && specCanvas.height > 0) {
      const ctx = specCanvas.getContext('2d');
      const w = specCanvas.width;
      const h = specCanvas.height;

      ctx.fillStyle = '#00007f';
      ctx.fillRect(0, 0, w, h);

      // Marker lines (red)
      ctx.strokeStyle = '#e94560';
      ctx.lineWidth = 1;
      const span = audioPanel.fftHigh - audioPanel.fftLow;
      for (const hz of audioPanel.markers) {
        const x = Math.round(((hz - audioPanel.fftLow) / span) * w);
        ctx.beginPath(); ctx.moveTo(x, 0); ctx.lineTo(x, h); ctx.stroke();
      }

      // Spectrum polyline (green)
      ctx.strokeStyle = '#00ff00';
      ctx.lineWidth = 1;
      ctx.beginPath();
      for (let j = 0; j < nBins; j++) {
        const x = Math.round((j / (nBins - 1)) * (w - 1));
        let t = (audioPanel.maxDb - bins[j]) / audioPanel.range;
        if (t < 0) t = 0; if (t > 1) t = 1;
        const y = Math.round(t * (h - 1));
        if (j === 0) ctx.moveTo(x, y); else ctx.lineTo(x, y);
      }
      ctx.stroke();
    }
  }

  // ── Waterfall canvas ─────────────────────────────────────────────────────
  if (!waterfallCtx || !waterfallImg) {
    const wc = document.getElementById('waterfall-canvas');
    if (wc && wc.offsetWidth > 0 && wc.offsetHeight > 0) {
      wc.width  = wc.offsetWidth;
      wc.height = wc.offsetHeight;
      waterfallCtx = wc.getContext('2d');
      waterfallImg = waterfallCtx.createImageData(wc.width, wc.height);
      for (let i = 0; i < waterfallImg.data.length; i += 4) {
        waterfallImg.data[i] = 0; waterfallImg.data[i+1] = 0;
        waterfallImg.data[i+2] = 0; waterfallImg.data[i+3] = 255;
      }
    }
  }
  if (waterfallCtx && waterfallImg) {
    const w = waterfallImg.width;
    const h = waterfallImg.height;
    const rowBytes = w * 4;
    // Scroll down by 1 row
    waterfallImg.data.copyWithin(rowBytes, 0, (h - 1) * rowBytes);
    // Write new top row
    for (let j = 0; j < w; j++) {
      const binIdx = Math.round((j / (w - 1)) * (nBins - 1));
      let t = 1 - (audioPanel.maxDb - bins[binIdx]) / audioPanel.range;
      if (t < 0) t = 0; if (t > 1) t = 1;
      const hue = 240 - t * 60;
      const [r, g, b] = hsvToRgb(hue, 1, t);
      const idx = j * 4;
      waterfallImg.data[idx]   = r;
      waterfallImg.data[idx+1] = g;
      waterfallImg.data[idx+2] = b;
      waterfallImg.data[idx+3] = 255;
    }
    waterfallCtx.putImageData(waterfallImg, 0, 0);
  }

  // ── VU meter ─────────────────────────────────────────────────────────────
  const vuBar = document.getElementById('vu-bar');
  if (vuBar) {
    const vdb = frame.volume_db;
    let pct = Math.max(0, Math.min(100, (vdb + 60) / 60 * 100));
    vuBar.style.width = pct + '%';
    vuBar.style.backgroundColor = pct > 85 ? '#eb5757' : pct > 60 ? '#f2c94c' : '#6fcf97';
  }
}

function drawAudioMarkers(canvas) {
  if (!canvas) return;
  const ctx = canvas.getContext('2d');
  const w = canvas.offsetWidth || canvas.width;
  canvas.width = w;
  ctx.clearRect(0, 0, w, canvas.height);
  const span = audioPanel.fftHigh - audioPanel.fftLow;
  for (const hz of audioPanel.markers) {
    const x = Math.round(((hz - audioPanel.fftLow) / span) * w);
    ctx.fillStyle = '#555';
    ctx.fillRect(x, 0, 1, canvas.height);
    ctx.fillStyle = '#888';
    ctx.font = '6px monospace';
    ctx.fillText((hz / 1000).toFixed(1) + 'k', x + 2, canvas.height - 1);
  }
}

function initAudioPanel() {
  const spectrumCanvas  = document.getElementById('spectrum-canvas');
  const waterfallCanvas = document.getElementById('waterfall-canvas');
  const markerSpectrum  = document.getElementById('marker-spectrum');
  const markerWaterfall = document.getElementById('marker-waterfall');
  const ctrlMaxDb = document.getElementById('ctrl-maxdb');
  const ctrlRange = document.getElementById('ctrl-range');

  if (ctrlMaxDb) {
    audioPanel.maxDb = parseFloat(ctrlMaxDb.value) || audioPanel.maxDb;
    ctrlMaxDb.addEventListener('input', () => { audioPanel.maxDb = parseFloat(ctrlMaxDb.value) || -25; });
  }
  if (ctrlRange) {
    audioPanel.range = parseFloat(ctrlRange.value) || audioPanel.range;
    ctrlRange.addEventListener('input', () => { audioPanel.range = parseFloat(ctrlRange.value) || 60; });
  }

  if (!spectrumCanvas || !waterfallCanvas) return;

  const ro = new ResizeObserver(() => {
    const w  = spectrumCanvas.offsetWidth;
    const sh = spectrumCanvas.offsetHeight;
    const wh = waterfallCanvas.offsetHeight;
    if (w <= 0 || sh <= 0 || wh <= 0) return;
    if (spectrumCanvas.width !== w || spectrumCanvas.height !== sh) {
      spectrumCanvas.width  = w;
      spectrumCanvas.height = sh;
    }
    if (waterfallCanvas.width !== w || waterfallCanvas.height !== wh) {
      waterfallCanvas.width  = w;
      waterfallCanvas.height = wh;
      waterfallCtx = waterfallCanvas.getContext('2d');
      waterfallImg = waterfallCtx.createImageData(w, wh);
      for (let i = 0; i < waterfallImg.data.length; i += 4) {
        waterfallImg.data[i] = 0; waterfallImg.data[i+1] = 0;
        waterfallImg.data[i+2] = 0; waterfallImg.data[i+3] = 255;
      }
    }
    drawAudioMarkers(markerSpectrum);
    drawAudioMarkers(markerWaterfall);
  });
  ro.observe(spectrumCanvas);
  ro.observe(waterfallCanvas);

  requestAnimationFrame(() => {
    drawAudioMarkers(markerSpectrum);
    drawAudioMarkers(markerWaterfall);
  });
}

function connectFFT(label) {
  if (fftES) { fftES.close(); fftES = null; }
  if (!label) return;
  fftLabel = label;
  const url = BASE_PATH + '/api/fft?label=' + encodeURIComponent(label);
  fftES = new EventSource(url);
  fftES.addEventListener('fft', e => {
    try { renderFFTFrame(JSON.parse(e.data)); }
    catch (err) { console.error('FFT parse error', err); }
  });
  fftES.onerror = () => {
    fftES.close(); fftES = null;
    // Reconnect after 5 s only if still playing.
    if (audioPlaying) setTimeout(() => connectFFT(fftLabel), 5000);
  };
}

function disconnectFFT() {
  if (fftES) { fftES.close(); fftES = null; }
}

// ---------------------------------------------------------------------------
// Live SNR sparkline — scrolling 30-second chart in the badges bar.
// Exact port of ubersdr_qsstv initLiveSNRChart() / pushLiveSNR().
// ---------------------------------------------------------------------------

function initLiveSNRChart() {
  const canvas = document.getElementById('live-snr-chart');
  if (!canvas) return;
  liveSNRChart = new Chart(canvas, {
    type: 'line',
    data: {
      datasets: [{
        data: [],
        borderColor: '#6fcf97',
        backgroundColor: 'rgba(111,207,151,0.15)',
        fill: true,
        tension: 0.3,
        pointRadius: 0,
        borderWidth: 1.5,
      }],
    },
    options: {
      responsive: false,
      animation: false,
      parsing: false,
      plugins: { legend: { display: false }, tooltip: { enabled: false } },
      scales: {
        x: {
          display: false,
          type: 'linear',
          min: 0,
          max: LIVE_SNR_MAX_POINTS - 1,
        },
        y: {
          display: false,
          min: LIVE_SNR_MIN,
          max: LIVE_SNR_MAX,
        },
      },
    },
  });
}

function pushLiveSNR(snrDB) {
  liveSNRData.push(snrDB);
  if (liveSNRData.length > LIVE_SNR_MAX_POINTS) liveSNRData.shift();

  // Update numeric value + colour in the widget.
  const valueEl = document.getElementById('live-snr-value');
  if (valueEl) {
    valueEl.textContent = snrDB.toFixed(1) + ' dB';
    valueEl.style.color = snrColor(snrDB);
  }

  // Re-index as 0..N-1 so the x-axis range is always [0, MAX_POINTS-1]
  // and the graph scrolls smoothly without rescaling.
  if (liveSNRChart) {
    liveSNRChart.data.datasets[0].data =
      liveSNRData.map((v, i) => ({ x: i, y: v }));
    liveSNRChart.data.datasets[0].borderColor = snrColor(snrDB);
    liveSNRChart.data.datasets[0].backgroundColor =
      snrColor(snrDB).replace('hsl(', 'hsla(').replace(')', ', 0.15)');
    liveSNRChart.update('none'); // no animation
  }
}

// ---------------------------------------------------------------------------
// SNR display — always active for the selected channel
// ---------------------------------------------------------------------------

function updateSNRDisplay(stats) {
  const valueEl = document.getElementById('snr-value');
  const barEl   = document.getElementById('snr-bar');
  if (!valueEl || !barEl) return;

  if (!stats || stats.count === 0) {
    latestLiveSNR = null;
    valueEl.textContent = '—';
    barEl.style.width = '0%';
    barEl.style.backgroundColor = snrColor(SNR_COLOR_LO);
    return;
  }

  const snr = stats.avg_db;
  latestLiveSNR = snr;   // capture for live bar sampling
  pushLiveSNR(snr);      // feed the sparkline
  valueEl.textContent = snr.toFixed(1) + ' dB';

  // Map SNR to the bar over the same ramp snrColor uses, on the live scale.
  const pct = Math.max(0, Math.min(100, ((snr - SNR_COLOR_LO) / SNR_COLOR_SPAN_DB) * 100));
  barEl.style.width = pct + '%';
  barEl.style.backgroundColor = snrColor(snr);
}

function resetLiveSNRChart() {
  liveSNRData = [];
  const valueEl = document.getElementById('live-snr-value');
  if (valueEl) { valueEl.textContent = '—'; valueEl.style.color = ''; }
  if (liveSNRChart) {
    liveSNRChart.data.datasets[0].data = [];
    liveSNRChart.update('none');
  }
}

function connectSNR(label) {
  if (snrES) { snrES.close(); snrES = null; }
  // Clear sparkline history whenever we switch channels.
  resetLiveSNRChart();
  // Reset display when no channel selected.
  if (!label) { updateSNRDisplay(null); return; }
  snrLabel = label;
  const url = BASE_PATH + '/api/snr?label=' + encodeURIComponent(label);
  snrES = new EventSource(url);
  snrES.addEventListener('snr', e => {
    try { updateSNRDisplay(JSON.parse(e.data)); }
    catch (err) { console.error('SNR parse error', err); }
  });
  snrES.onerror = () => {
    snrES.close(); snrES = null;
    setTimeout(() => { if (snrLabel) connectSNR(snrLabel); }, 5000);
  };
}

function disconnectSNR() {
  if (snrES) { snrES.close(); snrES = null; }
  resetLiveSNRChart();
  updateSNRDisplay(null);
}

// ---------------------------------------------------------------------------
// Poll channel status periodically
// ---------------------------------------------------------------------------

setInterval(() => {
  loadChannels();
}, 10000);

// ---------------------------------------------------------------------------
// Init
// ---------------------------------------------------------------------------

(async function init() {
  // Fetch auth status so requireAuth() knows whether a password is configured.
  try {
    const d = await fetch(BASE_PATH + '/api/auth/status').then(r => r.json());
    authPasswordConfigured = !!d.password_configured;
    authAuthenticated      = !!d.authenticated;
    if (authPasswordConfigured && !authAuthenticated) {
      // Session expired (or new tab) — try stored password silently.
      tryStoredPassword(
        () => { authAuthenticated = true; },
        () => {},
      );
    }
  } catch (e) {
    console.warn('auth status fetch failed:', e);
  }

  initAudioPanel();
  initLiveSNRChart();
  await loadChannels();
  await loadMoreImages();
  connectSSE();
  // Connect SNR for the initially selected channel (if any).
  if (activeLabel) connectSNR(activeLabel);
})();

'use strict';

const fs = require('node:fs');
const path = require('node:path');
const { spawn } = require('node:child_process');

const random = (min, max) => min + Math.random() * (max - min);
const clamp = (value, min, max) => Math.max(min, Math.min(max, value));
const pause = ms => new Promise(resolve => setTimeout(resolve, ms));
const DRAG_A = 0.00355, DRAG_B = 0.0770, DRAG_C = -0.005;

// Shared by the claim adapter and the registration browser bridge.
function geometry() {
  const rect = id => {
    const element = document.getElementById(id);
    if (!element) return null;
    const r = element.getBoundingClientRect();
    return { left: r.left, top: r.top, w: r.width, h: r.height };
  };
  const bg = document.getElementById('aliyunCaptcha-img');
  const piece = document.getElementById('aliyunCaptcha-puzzle');
  const panel = document.getElementById('aliyunCaptcha-window-float');
  return {
    img: rect('aliyunCaptcha-img'), strip: rect('aliyunCaptcha-puzzle'),
    handle: rect('aliyunCaptcha-sliding-slider'), track: rect('aliyunCaptcha-sliding-body'),
    bg: bg?.src || '', piece: piece?.src || '',
    scale: { bg: bg?.width ? bg.getBoundingClientRect().width / (bg.naturalWidth || bg.width) : 1,
      pz: piece?.width ? piece.getBoundingClientRect().width / (piece.naturalWidth || piece.width) : 1,
      pzOffset: bg && piece ? piece.getBoundingClientRect().left - bg.getBoundingClientRect().left : 0 },
    floatOpen: !!panel && getComputedStyle(panel).display !== 'none',
    text: (document.getElementById('aliyunCaptcha-captcha-text') || document.getElementById('aliyunCaptcha-sliding-text'))?.innerText || '',
    started: !!window.__captchaProgress?.sdk_executed,
    canTrigger: window.__captchaProgress?.sdk_traceless !== true || window.__captchaProgress?.stage === 'sdk_slider',
  };
}

async function imageData(page, src, deadline) {
  if (src.startsWith('data:image/') && src.length <= (3 << 20)) return src;
  const url = new URL(src);
  if (url.protocol !== 'https:' || !/(^|\.)(alicdn\.com|aliyuncs\.com|aliyun\.com)$/.test(url.hostname)) throw new Error('Unexpected challenge image');
  const response = await page.request.get(src, { timeout: Math.max(1, Math.min(5000, deadline - Date.now())), maxRedirects: 0 });
  try {
    if (!response.ok()) throw new Error('Challenge image unavailable');
    const bytes = await response.body();
    if (bytes.length > (2 << 20)) throw new Error('Challenge image too large');
    return 'data:image/png;base64,' + bytes.toString('base64');
  } finally { await response.dispose(); }
}

// Match the brightened silhouette using the actual challenge pixels in Canvas.
async function brightDistance({ background, piece, scale }) {
  const pixels = async src => {
    const image = new Image(); image.src = src; await image.decode();
    if (!image.naturalWidth || image.naturalWidth * image.naturalHeight > (4 << 20)) throw new Error('Invalid challenge dimensions');
    const canvas = document.createElement('canvas');
    canvas.width = image.naturalWidth; canvas.height = image.naturalHeight;
    const context = canvas.getContext('2d'); context.drawImage(image, 0, 0);
    return { width: canvas.width, height: canvas.height, data: context.getImageData(0, 0, canvas.width, canvas.height).data };
  };
  const [bg, pz] = await Promise.all([pixels(background), pixels(piece)]);
  let top = pz.height, bottom = 0, left = pz.width, right = 0;
  for (let y = 0; y < pz.height; y++) for (let x = 0; x < pz.width; x++) {
    if (pz.data[(y * pz.width + x) * 4 + 3] <= 100) continue;
    top = Math.min(top, y); bottom = Math.max(bottom, y + 1);
    left = Math.min(left, x); right = Math.max(right, x + 1);
  }
  const w = right - left, h = bottom - top;
  if (w <= 0 || h <= 0 || top + h > bg.height || w > bg.width) return null;
  const mask = new Uint8Array(w * h);
  for (let y = 0; y < h; y++) for (let x = 0; x < w; x++) {
    mask[y * w + x] = pz.data[((top + y) * pz.width + left + x) * 4 + 3] > 100 ? 1 : 0;
  }
  const dilate = steps => {
    let out = mask.slice();
    for (let step = 0; step < steps; step++) {
      const previous = out; out = previous.slice();
      for (let y = 0; y < h; y++) for (let x = 0; x < w; x++) {
        const i = y * w + x;
        out[i] |= (y ? previous[i - w] : 0) | (y + 1 < h ? previous[i + w] : 0)
          | (x ? previous[i - 1] : 0) | (x + 1 < w ? previous[i + 1] : 0);
      }
    }
    return out;
  };
  const near = dilate(2), far = dilate(6), inside = [], ring = [];
  for (let i = 0; i < mask.length; i++) {
    if (mask[i]) inside.push(i);
    if (far[i] && !near[i]) ring.push(i);
  }
  const gray = new Float32Array(bg.width * bg.height);
  for (let i = 0; i < gray.length; i++) gray[i] = bg.data[i * 4] * 0.299 + bg.data[i * 4 + 1] * 0.587 + bg.data[i * 4 + 2] * 0.114;
  const mean = (indices, x) => {
    let sum = 0;
    for (const i of indices) sum += gray[(top + Math.floor(i / w)) * bg.width + x + i % w];
    return indices.length ? sum / indices.length : 0;
  };
  let best = -Infinity, bestX = 0;
  for (let x = 0; x <= bg.width - w; x++) {
    const score = mean(inside, x) - mean(ring, x);
    if (score >= best) { best = score; bestX = x; }
  }
  return best > 0 ? Math.round(bestX * scale.bg - (scale.pzOffset + left * scale.pz)) : null;
}

let ocrWorker, ocrPython, ocrKey, ocrFailure = '', ocrQueue = Promise.resolve();
let ocrRetryAt = 0;

function closeOCR() {
  const worker = ocrWorker;
  ocrWorker = null;
  worker?.pending?.(null);
  worker?.child.stdin.end();
  worker?.child.kill();
}

function startOCR(python, config) {
  const args = ['-I', '-u', path.join(__dirname, 'captcha_slider.py')];
  if (config.ocr_packages) args.push(config.ocr_packages);
  const child = spawn(python, args, { stdio: ['pipe', 'pipe', 'ignore'], windowsHide: true });
  const worker = { child, pending: null, output: '' };
  ocrWorker = worker;
  const failed = error => {
    if (ocrWorker !== worker) return;
    if (error?.code === 'ENOENT') worker.pending?.({ available: false, error: 'dependency_missing' });
    closeOCR();
  };
  child.on('error', failed); child.on('close', failed); child.stdin.on('error', failed);
  child.stdout.on('data', chunk => {
    worker.output += chunk;
    if (worker.output.length > 1024) { failed(); return; }
    const end = worker.output.indexOf('\n');
    if (end < 0) return;
    const line = worker.output.slice(0, end);
    worker.output = worker.output.slice(end + 1);
    try { worker.pending?.(JSON.parse(line)); }
    catch { failed(); }
  });
  return worker;
}

function requestOCR(worker, request, expires, signal) {
  return new Promise(resolve => {
    const finish = value => {
      if (worker.pending !== finish) return;
      worker.pending = null;
      clearTimeout(timer); signal.removeEventListener('abort', cancel);
      if (!value && ocrWorker === worker) closeOCR();
      resolve(value);
    };
    const cancel = () => finish(null);
    const timer = setTimeout(cancel, Math.max(1, expires - Date.now()));
    worker.pending = finish;
    signal.addEventListener('abort', cancel, { once: true });
    worker.child.stdin.write(JSON.stringify(request) + '\n');
    if (signal.aborted) cancel();
  });
}

async function detectDistance(config, request, deadline, signal) {
  if (signal.aborted || Date.now() >= deadline) return null;
  const key = JSON.stringify([config.root, config.ocr_python || process.env.ZCODE2API_CAPTCHA_PYTHON, config.ocr_packages]);
  if (key !== ocrKey) {
    closeOCR(); ocrKey = key; ocrPython = undefined; ocrFailure = ''; ocrRetryAt = 0;
  }
  if (Date.now() < ocrRetryAt) return null;
  ocrFailure = '';
  const binary = process.platform === 'win32' ? 'Scripts/python.exe' : 'bin/python';
  const configured = config.ocr_python || process.env.ZCODE2API_CAPTCHA_PYTHON;
  const candidates = [...new Set([ocrPython, ...(configured ? [configured] : [
    ...['captcha_python/.venv', '.venv', 'grammar_python/.venv'].map(dir => path.join(config.root, dir, binary)).filter(file => fs.existsSync(file)),
    'python3', 'python',
  ])].filter(Boolean))];
  const expires = Math.min(deadline, Date.now() + 8000);
  let dependencyMissing = true;
  for (const candidate of candidates) {
    if (signal.aborted) return null;
    if (Date.now() >= expires) { dependencyMissing = false; break; }
    const worker = ocrWorker || startOCR(candidate, config);
    const detected = await requestOCR(worker, request, expires, signal);
    if (signal.aborted) return null;
    if (detected?.available === true) {
      ocrPython = candidate;
      ocrFailure = ''; ocrRetryAt = 0;
      return Number.isFinite(detected.distance) ? detected.distance : null;
    }
    if (detected?.error !== 'dependency_missing') dependencyMissing = false;
    closeOCR();
  }
  // A dead/initializing worker is inconclusive. Even confirmed missing
  // dependencies are re-probed so repairs do not require restarting Node.
  ocrFailure = dependencyMissing ? 'dependency_missing' : 'worker_error';
  ocrRetryAt = Date.now() + (dependencyMissing ? 60000 : 5000);
  console.error(dependencyMissing ? 'OCR 不可用，检测到依赖缺失' : 'OCR 不可用，工作进程异常');
  return null;
}

function ocrDistance(config, request, deadline, signal) {
  const result = ocrQueue.then(() => detectDistance(config, request, deadline, signal));
  ocrQueue = result.catch(() => {});
  return result;
}

async function clickVisible(page, selectors, deadline) {
  for (const selector of selectors) {
    const element = page.locator(selector).first();
    if (!await element.isVisible()) continue;
    await element.click({ timeout: Math.max(1, Math.min(1000, deadline - Date.now())) });
    return true;
  }
  return false;
}

const challengeKey = state => JSON.stringify([state.bg, state.piece]);

function sliderVisible(state) {
  return state.img?.w > 50 && state.handle?.w > 5 && state.strip?.w > 0 && !!state.bg && !!state.piece;
}

async function drag(page, distance, deadline, signal, key) {
  const sleep = async ms => {
    if (signal.aborted || Date.now() >= deadline) throw new Error('Slider canceled');
    await pause(ms);
  };
  let cdp, pressed = false;
  try {
    cdp = await page.context().newCDPSession(page);
    await cdp.send('Emulation.setFocusEmulationEnabled', { enabled: true });
    await page.bringToFront();
    await sleep(400);
    const initial = await page.evaluate(geometry);
    if (!sliderVisible(initial) || challengeKey(initial) !== key) return false;
    const sx = initial.handle.left + initial.handle.w / 2, sy = initial.handle.top + initial.handle.h / 2;
    const startLeft = initial.strip.left;
    for (let i = 0; i < 3; i++) {
      await page.mouse.move(sx + random(-70, 70), sy + random(-45, 45)); await sleep(random(50, 130));
    }
    await page.mouse.move(sx, sy); await sleep(random(120, 300));
    let engaged = false;
    for (let i = 0; i < 3; i++) {
      await page.mouse.move(sx, sy); await sleep(150);
      await page.mouse.down(); pressed = true; await sleep(100);
      await page.mouse.move(sx + 12, sy); await sleep(80);
      const state = await page.evaluate(geometry);
      if (challengeKey(state) !== key) return false;
      if (state.strip && Math.abs(state.strip.left - startLeft) > 0.2) { engaged = true; break; }
      await page.mouse.up(); pressed = false; await sleep(400);
    }
    if (!engaged) return false;
    const total = (-DRAG_B + Math.sqrt(DRAG_B * DRAG_B - 4 * DRAG_A * (DRAG_C - distance))) / (2 * DRAG_A);
    const duration = clamp(190 + total * 2.6, 260, 1000) * random(0.9, 1.15);
    const steps = clamp(Math.floor(total / 5.2), 22, 58);
    // Begin at the engagement probe's position; never jump backwards on the first frame.
    for (let i = 1; i <= steps; i++) {
      const t = i / steps, eased = 1 - (1 - t) ** 3;
      await page.mouse.move(sx + 12 + (total - 12) * eased, sy + Math.sin(t * Math.PI) * random(-0.7, 0.7));
      await sleep(duration / steps * random(0.75, 1.25));
    }
    let cx = sx + total;
    if (Math.random() < 0.5) {
      const over = random(2, 5);
      await page.mouse.move(cx + over, sy); await sleep(random(35, 75));
      for (let i = 1; i <= 6; i++) {
        await page.mouse.move(cx + over * (1 - i / 6), sy); await sleep(random(12, 26));
      }
    }
    await sleep(random(100, 200));
    for (let i = 0; i < 3; i++) {
      const state = await page.evaluate(geometry);
      if (!state.strip?.w || challengeKey(state) !== key) return false;
      const remaining = distance - (state.strip.left - startLeft);
      if (Math.abs(remaining) <= 1) break;
      cx += clamp(remaining / Math.max(0.35, 2 * DRAG_A * (cx - sx) + DRAG_B), -30, 30);
      await page.mouse.move(cx, sy); await sleep(random(70, 130));
    }
    await sleep(random(80, 150));
    return true;
  } finally {
    if (pressed) await page.mouse.up().catch(() => {});
    await cdp?.detach().catch(() => {});
  }
}

class SliderSolver {
  constructor(config) {
    this.config = config;
    this.key = '';
    this.candidateIndex = 0;
  }

  async solve(page, deadline, signal, stopped = () => false) {
    const state = await page.evaluate(geometry);
    if (!sliderVisible(state)) return { ok: false, code: 'captcha_slider_unavailable' };
    const key = challengeKey(state);
    if (key !== this.key) { this.key = key; this.candidateIndex = 0; }
    const [background, piece] = await Promise.all([imageData(page, state.bg, deadline), imageData(page, state.piece, deadline)]);
    const bright = await page.evaluate(brightDistance, { background, piece, scale: state.scale }).catch(() => null);
    const ocr = await ocrDistance(this.config, { background: background.slice(background.indexOf(',') + 1), piece: piece.slice(piece.indexOf(',') + 1), scale: state.scale }, deadline, signal);
    if (signal.aborted || Date.now() >= deadline || stopped()) return { ok: false, code: 'captcha_canceled' };
    const current = await page.evaluate(geometry);
    if (!sliderVisible(current) || challengeKey(current) !== key) return { ok: false, code: 'captcha_challenge_changed' };
    const candidates = [];
    for (let offset = 0; offset <= 8; offset++) for (const base of [ocr, bright]) {
      if (!Number.isFinite(base) || base < 5) continue;
      for (const value of offset ? [base + offset, base - offset] : [base]) {
        const candidate = Math.max(5, Math.round(value));
        if (!candidates.includes(candidate)) candidates.push(candidate);
      }
    }
    if (!candidates.length) return { ok: false, code: 'captcha_gap_not_found' };
    const distance = candidates[Math.min(this.candidateIndex, candidates.length - 1)];
    if (!await drag(page, distance, deadline, signal, key)) return { ok: false, code: 'captcha_slider_unavailable' };
    this.candidateIndex++;
    return { ok: true, distance };
  }
}

async function solveSlider(page, config, deadline, signal) {
  const solver = new SliderSolver(config);
  let verdict, attempts = 0, refresh = false, lastTrigger = 0, initialRefusal = false;
  const received = async response => {
    try {
      const host = new URL(response.url()).hostname;
      if (!host.endsWith('.captcha-open.aliyuncs.com') || !host.includes('-verify.')) return;
      const beforeInteraction = attempts === 0;
      const body = await response.json();
      if (signal.aborted || typeof body?.Result?.VerifyResult !== 'boolean') return;
      const code = String(body.Result.VerifyCode || '');
      if (!body.Result.VerifyResult && code === 'F001' && beforeInteraction && !initialRefusal) {
        initialRefusal = true;
        return; // Let the SDK open its interactive challenge; a later refusal is terminal.
      }
      verdict = { passed: body.Result.VerifyResult, code: /^[TF][0-9]{3}$/.test(code) ? code : 'unknown' };
    } catch {}
  };
  page.on('response', received);
  try {
    while (!signal.aborted && Date.now() < deadline) {
      if (verdict && !verdict.passed && verdict.code !== 'F015') {
        return { ok: false, code: 'captcha_verification_failed', verify_code: verdict.code, stage: 'sdk_slider' };
      }
      // A positive response is not a ticket. Wait for the SDK's success callback.
      if (verdict?.passed) { await pause(100); continue; }
      if (verdict?.code === 'F015') verdict = undefined;
      const state = await page.evaluate(geometry);
      if (!state.started) { await pause(150); continue; }
      const visible = sliderVisible(state);
      if (refresh || !visible) {
        if (!refresh && !state.canTrigger) { await pause(150); continue; }
        if (Date.now() - lastTrigger >= 1000) {
          lastTrigger = Date.now();
          const clicked = await clickVisible(page, refresh || state.floatOpen
            ? ['#aliyunCaptcha-btn-refresh']
            : ['#aliyunCaptcha-captcha-body', '#z2a-captcha', '#z2a-captcha-button'], deadline).catch(() => false);
          if (clicked) {
            refresh = false;
            if (verdict?.code === 'F015') verdict = undefined;
          }
        }
        await pause(250); continue;
      }
      if (++attempts > 8) return { ok: false, code: 'captcha_interaction_required', verify_code: 'F015', stage: 'sdk_slider' };
      await page.evaluate(attempt => {
        Object.assign(window.__captchaProgress, { stage: 'sdk_slider', slider_attempts: attempt });
      }, attempts);
      const result = await solver.solve(page, deadline, signal, () => verdict && (verdict.passed || verdict.code !== 'F015'));
      if (signal.aborted) return;
      if (verdict && (verdict.passed || verdict.code !== 'F015')) continue;
      if (result.code === 'captcha_challenge_changed') continue;
      if (!result.ok) { refresh = true; continue; }
      await page.evaluate(value => { window.__captchaProgress.slider_distance = value; }, result.distance);
      const until = Math.min(deadline, Date.now() + 6000);
      while (!signal.aborted && Date.now() < until && !verdict) {
        await pause(200);
        const current = await page.evaluate(geometry);
        if (/失败/.test(current.text)) { refresh = true; break; }
      }
      if (verdict && !verdict.passed && verdict.code === 'F015') refresh = true;
      if (!verdict && !refresh && !signal.aborted) return { ok: false, code: 'captcha_timeout', stage: 'sdk_slider' };
    }
  } catch {
    if (!signal.aborted) return { ok: false, code: 'captcha_runtime_error', stage: 'sdk_slider' };
  } finally {
    page.removeListener('response', received);
  }
}

module.exports = { solveSlider, SliderSolver, closeOCR, get ocrFailure() { return ocrFailure; } };

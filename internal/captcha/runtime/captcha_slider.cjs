'use strict';

const fs = require('node:fs');
const path = require('node:path');
const { spawn } = require('node:child_process');

const random = (min, max) => min + Math.random() * (max - min);
const clamp = (value, min, max) => Math.max(min, Math.min(max, value));
const pause = ms => new Promise(resolve => setTimeout(resolve, ms));
const DRAG_A = 0.00355, DRAG_B = 0.0770, DRAG_C = -0.005;

// These selectors and the drag calibration come from the working Python solver.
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

// Port of slider.py's brightened-silhouette matcher. Canvas uses the actual
// challenge pixels, so this fallback needs neither Python nor a rendering shim.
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

let ocrPython, ocrUnavailable = false;
async function ocrDistance(config, request, deadline, signal) {
  if (ocrUnavailable || signal.aborted) return null;
  const binary = process.platform === 'win32' ? 'Scripts/python.exe' : 'bin/python';
  const candidates = ocrPython ? [ocrPython] : process.env.ZCODE2API_CAPTCHA_PYTHON ? [process.env.ZCODE2API_CAPTCHA_PYTHON] : [
    ...['captcha_python/.venv', '.venv', 'grammar_python/.venv'].map(dir => path.join(config.root, dir, binary)).filter(file => fs.existsSync(file)),
    'python3', 'python',
  ];
  const expires = Math.min(deadline, Date.now() + 8000);
  for (const candidate of candidates) {
    if (signal.aborted || Date.now() >= expires) return null;
    const detected = await new Promise(resolve => {
      const child = spawn(candidate, ['-I', path.join(__dirname, 'captcha_slider.py')], { stdio: ['pipe', 'pipe', 'ignore'], windowsHide: true });
      let output = '', settled = false;
      const finish = value => {
        if (settled) return;
        settled = true; clearTimeout(timer); signal.removeEventListener('abort', cancel);
        if (child.exitCode === null && child.signalCode === null) child.kill();
        resolve(value);
      };
      const cancel = () => finish(null);
      const timer = setTimeout(cancel, Math.max(1, expires - Date.now()));
      signal.addEventListener('abort', cancel, { once: true });
      child.on('error', cancel); child.stdin.on('error', cancel);
      child.stdout.on('data', chunk => { output += chunk; if (output.length > 1024) cancel(); });
      child.on('close', () => {
        try {
          const value = JSON.parse(output);
          finish(value.available === true ? value : null);
        }
        catch { finish(null); }
      });
      child.stdin.end(JSON.stringify(request));
      if (signal.aborted) cancel();
    });
    if (detected) { ocrPython = candidate; return Number.isFinite(detected.distance) ? detected.distance : null; }
  }
  ocrUnavailable = true;
  return null;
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

async function drag(page, distance, deadline, signal) {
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
    if (!initial.handle?.w || !initial.strip?.w) return false;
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
      if (!state.strip?.w) return false;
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

async function solveSlider(page, config, deadline, signal) {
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
      const state = await page.evaluate(geometry);
      if (!state.started) { await pause(150); continue; }
      const visible = state.img?.w > 50 && state.handle?.w > 5 && state.strip?.w > 0 && state.bg && state.piece;
      if (refresh || !visible) {
        if (!refresh && !state.canTrigger) { await pause(150); continue; }
        if (Date.now() - lastTrigger >= 1000) {
          lastTrigger = Date.now();
          const clicked = await clickVisible(page, refresh || state.floatOpen
            ? ['#aliyunCaptcha-btn-refresh']
            : ['#aliyunCaptcha-captcha-body', '#z2a-captcha', '#z2a-captcha-button'], deadline).catch(() => false);
          if (clicked) { refresh = false; verdict = undefined; }
        }
        await pause(250); continue;
      }
      if (++attempts > 8) return { ok: false, code: 'captcha_interaction_required', verify_code: 'F015', stage: 'sdk_slider' };
      await page.evaluate(attempt => {
        Object.assign(window.__captchaProgress, { stage: 'sdk_slider', slider_attempts: attempt });
      }, attempts);
      const [background, piece] = await Promise.all([imageData(page, state.bg, deadline), imageData(page, state.piece, deadline)]);
      const bright = await page.evaluate(brightDistance, { background, piece, scale: state.scale }).catch(() => null);
      const ocr = await ocrDistance(config, { background: background.slice(background.indexOf(',') + 1), piece: piece.slice(piece.indexOf(',') + 1), scale: state.scale }, deadline, signal);
      if (signal.aborted) return;
      if (verdict && (verdict.passed || verdict.code !== 'F015')) continue;
      // A refreshed image needs its own estimates; coordinates never cross challenges.
      const current = await page.evaluate(geometry);
      if (current.bg !== state.bg || current.piece !== state.piece || !current.strip?.w) continue;
      const candidates = [];
      for (let offset = 0; offset <= 8; offset++) for (const base of [ocr, bright]) {
        if (!Number.isFinite(base) || base < 5) continue;
        for (const value of offset ? [base + offset, base - offset] : [base]) {
          const candidate = Math.max(5, Math.round(value));
          if (!candidates.includes(candidate)) candidates.push(candidate);
        }
      }
      if (!candidates.length) { refresh = true; continue; }
      const distance = candidates[Math.min(attempts - 1, candidates.length - 1)];
      await page.evaluate(value => { window.__captchaProgress.slider_distance = value; }, distance);
      verdict = undefined;
      if (!await drag(page, distance, deadline, signal)) { refresh = true; continue; }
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

module.exports = { solveSlider };

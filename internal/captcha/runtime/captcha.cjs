'use strict';

const SDK_URL = 'https://o.alicdn.com/captcha-frontend/aliyunCaptcha/AliyunCaptcha.js';

function browserLaunchTimeout(config) {
  return Math.max(5000, Math.min(60000, Number(config.browser_launch_timeout_ms) || 60000));
}

// Preparation keeps the browser instance alive without minting a ticket.
async function verifyInWindow(config, outcome) {
  const pause = ms => new Promise(resolve => setTimeout(resolve, ms));
  const key = JSON.stringify([config.sceneId, config.region, config.prefix, config.sessionKey, config.allowSlider]);
  const previous = window.__preparedCaptcha;
  if (config.reuse && previous?.key === key && !previous.completed && Date.now() - previous.createdAt < 15 * 60 * 1000) {
    return config.prepareOnly ? previous.ready : previous.verify();
  }
  window.__disposeCaptcha?.();
  const progress = window.__captchaProgress = { stage: 'sdk_load', sdk_initialized: false, sdk_executed: false };
  const loadingAt = performance.now();
  // Keep the real page and its lifecycle intact in Chromium.
  const mount = document.createElement('div'); document.body.appendChild(mount);
  const container = document.createElement('div'); container.id = 'z2a-captcha'; mount.appendChild(container);
  const button = document.createElement('button'); button.id = 'z2a-captcha-button'; button.type = 'button'; button.textContent = '开始验证'; mount.appendChild(button);
  window.__disposeCaptcha = () => { mount.remove(); };
  window.AliyunCaptchaConfig = { region: config.region, prefix: config.prefix };
  if (typeof window.initAliyunCaptcha !== 'function') {
    await new Promise((resolve, reject) => {
      const script = document.createElement('script');
      script.src = config.sdkURL;
      script.onload = () => typeof window.initAliyunCaptcha === 'function' ? resolve() : reject(new Error('SDK unavailable'));
      script.onerror = () => reject(new Error('SDK load failed'));
      document.head.appendChild(script);
    });
  }
  progress.sdk_load_ms = Math.round(performance.now() - loadingAt);
  let resolveReady, resolveResult;
  const ready = new Promise(resolve => { resolveReady = resolve; });
  const result = new Promise(resolve => { resolveResult = resolve; });
  const prepared = window.__preparedCaptcha = { key, createdAt: Date.now(), completed: false, ready };
  let settled = false, waitingForChallenge = false;
  let instance, verificationStartedAt, readyAt;
  const finish = value => {
    if (!settled) {
      settled = true;
      prepared.completed = true;
      if (verificationStartedAt) progress.sdk_verify_ms = Date.now() - verificationStartedAt;
      resolveReady(value.ok ? { ok: false, code: 'captcha_invalid_result' } : value);
      resolveResult(value.ok ? { ...value, issued_at_ms: verificationStartedAt || Date.now() } : value);
    }
  };
  const failed = error => {
    const code = String(error?.code || '');
    finish({ ok: false, code: 'captcha_sdk_error', sdk_error_code: /^[A-Za-z][A-Za-z0-9_.-]{0,63}$/.test(code) ? code : '', message: '验证码 SDK 初始化失败' });
  };
  const rejected = value => {
    const response = outcome(value, config.region);
    progress.verify_code = response.verify_code;
    // Match the page SDK: its first traceless F001 can open an interactive challenge.
    if (config.allowSlider && response.verify_code === 'F001' && typeof instance?.startTracelessVerification === 'function'
      && !waitingForChallenge && !progress.slider_attempts) {
      waitingForChallenge = true;
      progress.stage = 'sdk_slider';
      return;
    }
    if (config.allowSlider && response.code === 'captcha_interaction_required') {
      progress.stage = 'sdk_slider';
      return;
    }
    finish(response);
  };
  // Real pages report SDK failures through onError; unrelated page errors must not abort verification.
  if (!config.reuse) {
    window.addEventListener('error', failed);
    window.addEventListener('unhandledrejection', failed);
  }
  window.__disposeCaptcha = () => {
    finish({ ok: false, code: 'captcha_canceled' });
    window.removeEventListener('error', failed);
    window.removeEventListener('unhandledrejection', failed);
    try { instance?.destroy?.(); } catch {}
    mount.remove();
    if (window.__preparedCaptcha === prepared) delete window.__preparedCaptcha;
  };
  prepared.verify = async () => {
    const status = await ready;
    if (!status.ok) return status;
    if (settled || verificationStartedAt) return { ok: false, code: 'captcha_duplicate_result' };
    progress.sdk_prepared_age_ms = Math.round(performance.now() - readyAt);
    verificationStartedAt = Date.now();
    progress.stage = 'sdk_verify';
    progress.sdk_executed = true;
    try {
      // The SDK's trigger owns the transition from traceless to interactive verification.
      const operation = config.allowSlider ? button.click() : instance.startTracelessVerification();
      Promise.resolve(operation).then(value => {
        if (settled || !value || typeof value !== 'object') return;
        const response = outcome(value, config.region);
        if (response.ok) finish(response);
      }).catch(failed);
    } catch (error) { failed(error); }
    return result;
  };
  progress.stage = 'sdk_init';
  const initializedAt = performance.now();
  try {
    const initialization = window.initAliyunCaptcha({
      SceneId: config.sceneId, mode: 'popup', element: '#z2a-captcha', button: '#z2a-captcha-button',
      language: 'cn', delayBeforeSuccess: false,
      success: param => finish(typeof param === 'string' && param.trim()
        ? { ok: true, param, region: config.region }
        : { ok: false, code: 'captcha_empty_result', message: '验证结果为空' }),
      fail: rejected,
      onError: failed,
      getInstance: value => {
        if (settled) { try { value?.destroy?.(); } catch {} return; }
        if (!value) { failed(); return; }
        if (instance) { if (value !== instance) { try { value?.destroy?.(); } catch {} } return; }
        instance = value;
        progress.sdk_initialized = true;
        progress.sdk_traceless = typeof instance.startTracelessVerification === 'function';
        progress.sdk_init_ms = Math.round(performance.now() - initializedAt);
        if (!config.allowSlider && typeof instance?.startTracelessVerification !== 'function') {
          finish({ ok: false, code: 'captcha_interaction_required', message: '当前验证场景需要人工交互' });
          return;
        }
        // Device collection continues after getInstance; always allow its full preparation interval.
        progress.stage = 'sdk_ready';
        readyAt = performance.now();
        pause(config.delayMs).then(() => {
          if (settled) return;
          progress.sdk_ready_wait_ms = Math.round(performance.now() - readyAt);
          resolveReady({ ok: true, prepared: true });
        }).catch(failed);
      },
    });
    Promise.resolve(initialization).catch(failed);
  } catch (error) { failed(error); }
  return config.prepareOnly ? ready : prepared.verify();
}

function captchaExpression(config, delayMs = 2100) {
  // Browser channels share the same collection interval, within the request's timeout.
  delayMs = Math.min(delayMs, Math.max(2100, (Number(config.timeout_ms) || 30000) - 3000));
  const parameters = JSON.stringify({ sceneId: config.scene_id, region: config.region, prefix: config.prefix, sdkURL: SDK_URL, delayMs, prepareOnly: config.action === 'prepare', reuse: !!config.session_key, sessionKey: config.session_key, allowSlider: config.solve_slider === true });
  return `(${verifyInWindow.toString()})(${parameters}, ${captchaOutcome.toString()})`;
}

function captchaOutcome(value, region) {
  const result = value?.Result || value?.result || value || {};
  const rawCode = String(result.VerifyCode || result.verifyCode || value?.verifyCode || 'unknown');
  const code = /^[FT][0-9]{3}$/.test(rawCode) ? rawCode : 'unknown';
  const param = value?.captchaVerifyParam || value?.CaptchaVerifyParam || result.captchaVerifyParam || result.CaptchaVerifyParam;
  const accepted = (value?.success === true || result.success === true) && (result.VerifyResult === true || result.verifyResult === true);
  if ((accepted || code === 'T006') && typeof param === 'string' && param.trim()) return { ok: true, param, region };
  const requestID = String(value?.RequestId || value?.requestId || result.RequestId || result.requestId || '');
  return { ok: false, code: code === 'F015' ? 'captcha_interaction_required' : 'captcha_verification_failed', verify_code: code, request_id: /^[A-Za-z0-9_-]{1,128}$/.test(requestID) ? requestID : '', message: '阿里云验证未通过，需要按官方验证流程重新验证' };
}

module.exports = { browserLaunchTimeout, captchaExpression };

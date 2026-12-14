'use strict';

const readline = require('node:readline');
const path = require('node:path');
let browser = null, core, solver, controller, stopping = false, initializing = false, closing = false;
let sequence = 0, chain = Promise.resolve();
const pending = new Map();
const send = value => process.stdout.write(JSON.stringify(value) + '\n');

// Python owns the registration page. Forward only the Playwright operations
// needed by the shared solver, keeping its context, proxy and SDK untouched.
function call(method, args = {}) {
  if (stopping) return Promise.reject(new Error('Registration browser stopped'));
  const id = ++sequence;
  return new Promise((resolve, reject) => {
    pending.set(id, { resolve, reject });
    send({ call: id, method, args });
  });
}

const page = {
  evaluate: (fn, arg) => call('evaluate', { expression: fn.toString(), arg }),
  bringToFront: () => call('front'),
  mouse: {
    move: (x, y) => call('move', { x, y }),
    down: () => call('down'),
    up: () => call('up'),
  },
  request: {
    get: async (url, options) => {
      const result = await call('image', { url, options });
      return { ok: () => result.ok, body: async () => Buffer.from(result.body, 'base64'), dispose: async () => {} };
    },
  },
  context: () => ({
    newCDPSession: async () => {
      await call('cdp_open');
      return { send: (method, params) => call('cdp_send', { method, params }), detach: () => call('cdp_close') };
    },
  }),
};

async function shutdown() {
  if (closing) return;
  stopping = true;
  controller?.abort();
  for (const callback of pending.values()) callback.reject(new Error('Registration browser stopped'));
  pending.clear();
  core?.closeOCR();
  if (initializing) return;
  closing = true;
  try { await browser?.close(); } finally { process.exit(0); }
}
process.once('SIGTERM', () => void shutdown());
process.once('SIGINT', () => void shutdown());
process.stdin.once('end', () => void shutdown());
const input = readline.createInterface({ input: process.stdin });
process.once('exit', () => core?.closeOCR());
input.on('line', line => {
  if (stopping) return;
  let message;
  try { message = JSON.parse(line); }
  catch { return void shutdown(); }
  if (message.reply !== undefined) {
    const callback = pending.get(message.reply);
    pending.delete(message.reply);
    if (message.error) callback?.reject(new Error(message.error));
    else callback?.resolve(message.value);
    return;
  }
  chain = chain.then(async () => {
    if (stopping) return;
    if (!browser) {
      initializing = true;
      try {
        core = require(path.join(path.dirname(message.browser_helper), 'captcha_slider.cjs'));
        solver = new core.SliderSolver(message);
        browser = await require(message.browser_helper).launchRegistrationBrowser(message);
      } catch (error) {
        send({ ok: false, error: String(error.message || error), code: error.code || 'browser_launch_failed' });
        stopping = true;
      } finally { initializing = false; }
      if (stopping) return void shutdown();
      send({ ok: true, endpoint: browser.endpoint });
      return;
    }
    if (message.action !== 'slide') throw new Error('Unknown registration browser action');
    const timeout = Math.max(5000, Math.min(120000, Number(message.timeout_ms) || 30000));
    controller = new AbortController();
    // Outstanding calls can outlive the deadline. Retire the channel so a
    // late reply can never be consumed by a subsequent operation.
    const timer = setTimeout(() => {
      if (stopping) return;
      send({ ok: false, code: 'browser_bridge_timeout' });
      void shutdown();
    }, timeout);
    try {
      const result = await solver.solve(page, Date.now() + timeout, controller.signal);
      if (!stopping) send(result);
    } catch (error) {
      if (!stopping) send({ ok: false, code: 'captcha_runtime_error', error: String(error.message || error) });
    } finally {
      clearTimeout(timer);
      controller = null;
    }
  }).catch(() => void shutdown());
});

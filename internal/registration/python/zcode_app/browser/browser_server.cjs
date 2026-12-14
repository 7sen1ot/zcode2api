'use strict';

const readline = require('node:readline');
let browser = null, stopping = false, initializing = false;
async function shutdown() {
  stopping = true;
  if (initializing) return;
  try { await browser?.close(); } finally { process.exit(0); }
}
process.once('SIGTERM', () => void shutdown());
process.once('SIGINT', () => void shutdown());
process.stdin.once('end', () => void shutdown());
const input = readline.createInterface({ input: process.stdin });
input.once('line', async line => {
  initializing = true;
  try {
    const config = JSON.parse(line);
    browser = await require(config.browser_helper).launchRegistrationBrowser(config);
    initializing = false;
    if (stopping) return void shutdown();
    process.stdout.write(JSON.stringify({ ok: true, endpoint: browser.endpoint }) + '\n');
  } catch (error) {
    initializing = false;
    process.stdout.write(JSON.stringify({ ok: false, error: String(error.message || error), code: error.code || 'browser_launch_failed' }) + '\n');
    await shutdown();
  }
});

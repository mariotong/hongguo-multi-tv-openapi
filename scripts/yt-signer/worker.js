'use strict';

// Persistent JSDOM worker for server-side YouTube playback signing (base.js n-solver
// + BotGuard WebPO minter). Protocol: newline-delimited JSON on stdin/stdout:
//   Request:  {"id": 1, "js": "<async function body>"}
//   Response: {"id": 1, "value": <returned value>} or {"id": 1, "error": "<msg>"}

const readline = require('readline');
const { JSDOM } = require('jsdom');

const UA =
  process.env.YT_SIGNER_UA ||
  'Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36';

let dom = null;

function ensureWindow() {
  if (!dom) {
    dom = new JSDOM('<!doctype html><html><head></head><body></body></html>', {
      url: 'https://www.youtube.com/robots.txt',
      userAgent: UA,
      runScripts: 'dangerously',
    });
  }
  return dom.window;
}

async function runEval(js) {
  const win = ensureWindow();
  const fn = win.eval('(async () => {\n' + js + '\n})');
  return await fn();
}

const rl = readline.createInterface({
  input: process.stdin,
  crlfDelay: Infinity,
});

// Process requests strictly sequentially so JSDOM state stays race-free.
let queue = Promise.resolve();

rl.on('line', (line) => {
  const trimmed = line.trim();
  if (!trimmed) return;
  queue = queue.then(async () => {
    let req;
    try {
      req = JSON.parse(trimmed);
    } catch (e) {
      process.stdout.write(JSON.stringify({ id: 0, error: 'bad json: ' + String(e) }) + '\n');
      return;
    }
    const id = req.id || 0;
    try {
      const value = await runEval(String(req.js || ''));
      process.stdout.write(JSON.stringify({ id, value: value === undefined ? null : value }) + '\n');
    } catch (e) {
      const msg = e && e.message ? e.message : String(e);
      process.stdout.write(JSON.stringify({ id, error: msg }) + '\n');
    }
  });
});

rl.on('close', () => {
  queue.finally(() => process.exit(0));
});

// Approves a "pubpkg login" request the way a person does: in a real,
// headless Chrome, which signs in, presses Approve and then signs out.
// The Go tests send forms with an HTTP client; a browser sends more with
// them (where they come from), and the server looks at that.
//
// usage: node approve.mjs CHROME ADDRESS EMAIL    (password in PUBPKG_E2E_PASSWORD)
// Exits 0 when approved, 1 when something went wrong, 3 when this Node
// cannot drive a browser.
import { spawn } from 'node:child_process';
import { mkdtempSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';

const [chromePath, address, email] = process.argv.slice(2);
const password = process.env.PUBPKG_E2E_PASSWORD;
if (typeof WebSocket === 'undefined' || typeof fetch === 'undefined') {
  console.log('this Node has no WebSocket; version 22 or later is needed');
  process.exit(3);
}

const port = 9300 + Math.floor(Math.random() * 500);
const args = ['--headless=new', `--remote-debugging-port=${port}`, `--user-data-dir=${mkdtempSync(join(tmpdir(), 'pubpkg-e2e-'))}`,
  '--no-first-run', '--no-default-browser-check', '--disable-extensions', '--disable-gpu'];
// It only ever opens the test's own server, and CI runners refuse the sandbox.
if (process.platform === 'linux') args.push('--no-sandbox');
const chrome = spawn(chromePath, [...args, 'about:blank'], { stdio: 'ignore' });
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
let code = 1;
try {
  let wsURL;
  for (let i = 0; i < 100 && !wsURL; i++) {
    try { wsURL = (await (await fetch(`http://127.0.0.1:${port}/json`)).json()).find((t) => t.type === 'page')?.webSocketDebuggerUrl; } catch {}
    if (!wsURL) await sleep(200);
  }
  if (!wsURL) throw new Error('Chrome did not start');
  const ws = new WebSocket(wsURL);
  await new Promise((resolve, reject) => { ws.onopen = resolve; ws.onerror = reject; });
  let id = 0;
  const waiting = new Map();
  ws.onmessage = (m) => {
    const msg = JSON.parse(m.data);
    if (msg.id && waiting.has(msg.id)) { waiting.get(msg.id)(msg.result); waiting.delete(msg.id); }
  };
  const send = (method, params = {}) => new Promise((r) => { waiting.set(++id, r); ws.send(JSON.stringify({ id, method, params })); });
  const run = async (expression) => (await send('Runtime.evaluate', { returnByValue: true, expression }))?.result?.value;
  // Waits until the page is at a path and has finished loading.
  const at = async (path) => {
    let where;
    for (let i = 0; i < 50; i++) {
      where = await run('document.readyState === "complete" ? location.pathname : ""');
      if (where === path) return;
      await sleep(200);
    }
    throw new Error(`expected the page ${path}, the browser is at ${where}: ${await text()}`);
  };
  const text = async () => ((await run('document.body ? document.body.innerText : ""')) || '').replace(/\s+/g, ' ').slice(0, 300);

  await send('Page.enable');
  await send('Runtime.enable');
  await send('Page.navigate', { url: address });
  await at('/login');
  console.log('asked to sign in');
  await run(`document.querySelector('#email').value = ${JSON.stringify(email)};
    document.querySelector('#password').value = ${JSON.stringify(password)};
    document.querySelector('form[action$="/login"]').submit()`);
  await at('/device');
  if (!(await run('!!document.querySelector(\'button[value="approve"]\')'))) throw new Error('no Approve button: ' + await text());
  console.log('signed in; the request is shown');
  await run(`document.querySelector('#scope').value = 'publish'; document.querySelector('button[value="approve"]').click()`);
  await sleep(500);
  await at('/device');
  const after = await text();
  if (/expired|forbidden|denied/i.test(after) || (await run('!!document.querySelector(\'button[value="approve"]\')'))) throw new Error('not approved: ' + after);
  console.log('approved: ' + after.slice(0, 120));
  // Signing out is a form as well.
  await run(`document.querySelector('form[action$="/logout"]').submit()`);
  await at('/login');
  console.log('signed out');
  code = 0;
} catch (e) {
  console.log('failed: ' + (e.message || e));
} finally {
  chrome.kill();
}
process.exit(code);

// Verifies the orchestrator (bridge) chat pane uses the same markdown/formatting
// as the main transcript. Loads the real UI in headless Chrome via CDP and calls
// the page's own bridgeTurn() to inspect the rendered HTML.
const PORT = process.argv[2];
const TOKEN = process.argv[3];
const CDP = 'http://127.0.0.1:9333';

async function j(path, opts) { const r = await fetch(CDP + path, opts); return r.json(); }

const url = `http://127.0.0.1:${PORT}/#token=${TOKEN}`;
const target = await j('/json/new?' + encodeURIComponent(url), { method: 'PUT' });
const ws = new WebSocket(target.webSocketDebuggerUrl);
let id = 0; const pending = new Map();
const send = (method, params = {}) => new Promise((res) => { const mid = ++id; pending.set(mid, res); ws.send(JSON.stringify({ id: mid, method, params })); });
ws.addEventListener('message', (ev) => { const m = JSON.parse(ev.data); if (m.id && pending.has(m.id)) { pending.get(m.id)(m); pending.delete(m.id); } });
await new Promise((res) => ws.addEventListener('open', res));
await send('Runtime.enable');
const ev = async (expr) => {
  const r = await send('Runtime.evaluate', { expression: expr, awaitPromise: true, returnByValue: true });
  if (r.result && r.result.exceptionDetails) return { __err: String(r.result.exceptionDetails.exception && r.result.exceptionDetails.exception.description) };
  return r.result.result.value;
};
async function waitFor(expr, ms = 15000) {
  const s = Date.now();
  while (Date.now() - s < ms) { if (await ev(expr)) return true; await new Promise((r) => setTimeout(r, 150)); }
  return false;
}
await waitFor('typeof bridgeTurn === "function"');

const call = (obj) => `bridgeTurn(${JSON.stringify(obj)})`;

const out = {};
out.fnExists = await ev('typeof bridgeTurn === "function"');

// Assistant markdown must render as HTML (list + strong + code) with .md class.
out.assistant = await ev(call({ kind: 'assistant', text: 'hello **bold** and `code`\n\n- one\n- two' }));

// User bubble keeps escaping (no raw HTML injection) — no markdown.
out.user = await ev(call({ kind: 'user', text: '<img src=x onerror=alert(1)> **not md**' }));

// Pending user bubble gets the hourglass + pending class.
out.pending = await ev(call({ kind: 'user', text: 'queued', pending: true }));

// Thinking uses the animated dots, matching the transcript.
out.thinking = await ev(call({ kind: 'thinking' }));
out.error = await ev(call({ kind: 'error', text: 'boom' }));

// Sanity: main transcript markdown() behaves the same.
out.markdownHasList = await ev('/<ul>/.test(markdown("- a\\n- b")) && /<strong>/.test(markdown("**x**"))');

console.log(JSON.stringify(out, null, 2));
ws.close();

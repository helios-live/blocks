// opensession_test.js — run with: node core/internal/web/opensession_test.js
//
// A "session_opened" event must add the session to the sidebar without
// switching to it or redrawing the chat, and the approval card must show the
// first message. Runs app.js's own functions with the page stubbed out.
const assert = require('assert');
const fs = require('fs');
const path = require('path');
const src = fs.readFileSync(path.join(__dirname, 'app.js'), 'utf8');

const fn = (name) => {
  const m = new RegExp('^(?:async )?function ' + name + '\\([\\s\\S]*?^}', 'm').exec(src);
  assert(m, 'app.js has no function ' + name);
  return m[0];
};
const names = ['makeTab', 'basename', 'activeTab', 'tabBySession', 'esc', 'addThinking', 'clearThinking', 'setBusy',
  'resumeInBackground', 'sessionOpened', 'resumeTab', 'onEvent', 'sessionArgs', 'showPermit'];

function app(resumed) {
  const calls = [];
  const host = { innerHTML: '', querySelectorAll: () => [] };
  const stub = (n) => (...a) => { calls.push(n); return a[0]; };
  const env = {
    state: { tabs: [{ id: 'here', sessionId: 'cur', root: '/p', title: 'Current', turns: [], busy: true }], activeId: 'here' },
    uid: () => 'new', $: () => host, permitButtons: [], swRepaint: null,
    api: async (p) => { calls.push(p); return { status: 200, json: async () => resumed }; },
    llmCamel: (x) => x || null, dropPrune: () => {}, settleCalls: () => {}, startWatch: () => {}, stopWatch: () => {},
    setPermitFocus: () => {}, renderDiff: () => '', showQuestion: () => {},
  };
  for (const n of ['renderTabs', 'updateComposer', 'rerender', 'renderTranscript', 'selectTab', 'syncPermit', 'loadBridge', 'touchRoot', 'reconcile', 'focusInput']) env[n] = stub(n);
  const f = new Function(...Object.keys(env), names.map(fn).join('\n') + '\nreturn { onEvent, showPermit };')(...Object.values(env));
  return { ...f, env, calls, host };
}
const settle = () => new Promise((r) => setTimeout(r, 5));
const opened = { type: 'session_opened', session_id: 's2', root: '/other', title: 'Docs', text: 'write the docs' };

(async () => {
  for (const [name, messages] of [['message already saved', [{ role: 'user', content: 'write the docs' }]], ['message not saved yet', []]]) {
    const a = app({ id: 's2', root: '/other', title: 'Docs', mode: 'bypass', messages, running: true });
    a.onEvent(opened);
    await settle();
    const t = a.env.state.tabs.find((x) => x.sessionId === 's2');
    assert(t, name + ': not in the sidebar');
    assert.strictEqual(a.env.state.activeId, 'here', name + ': switched away');
    for (const c of ['rerender', 'renderTranscript', 'selectTab', 'syncPermit', 'focusInput']) assert(!a.calls.includes(c), name + ': called ' + c);
    assert.deepStrictEqual(t.turns.map((x) => x.kind), ['system', 'user', 'thinking'], name);
    assert.strictEqual(t.turns[1].text, 'write the docs', name);
    assert.deepStrictEqual([t.title, t.root, t.permMode, t.busy], ['Docs', '/other', 'bypass', true], name);
    a.onEvent(opened);
    await settle();
    assert.strictEqual(a.env.state.tabs.length, 2, name + ': added twice');
  }

  const a = app({});
  a.showPermit({ tool: 'open_session', reason: 'because', args: JSON.stringify({ message: 'line one\n<b>two</b>', title: 'Docs', folder: '/other' }) });
  assert(a.host.innerHTML.includes('<pre>line one\n&lt;b&gt;two&lt;/b&gt;</pre>'), 'first message missing');
  assert(a.host.innerHTML.includes('Docs · /other'), 'title and folder missing');
  assert(!a.host.innerHTML.includes('because'), 'explains itself');
  a.showPermit({ tool: 'bash', reason: 'because', args: '{"command":"ls"}' });
  assert(a.host.innerHTML.includes('Allow for session') && a.host.innerHTML.includes('because'), 'other cards changed');
  console.log('ok');
})().catch((e) => { console.error(e); process.exit(1); });

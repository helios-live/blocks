// highlight_test.js — run with: node core/internal/web/highlight_test.js
//
// The highlighter must be LOSSLESS: stripping its markup and unescaping must
// give back exactly the input, in every mode. A regex group-numbering slip once
// made words silently vanish from command output; this catches that class of
// bug for every language and mode at once. Not embedded in the app (embed.go
// lists its files explicitly).
global.window = {};
require('./highlight.js');
const { highlightCode, highlightCommand, highlightOutput } = window;

const unhtml = (h) => h.replace(/<[^>]*>/g, '')
  .replace(/&lt;/g, '<').replace(/&gt;/g, '>').replace(/&quot;/g, '"')
  .replace(/&#39;/g, "'").replace(/&amp;/g, '&');

const samples = [
  'ok  pkg 0.4s',
  'ok  github.com/helios-live/blocks/core/internal/tools\t1.065s',
  '--- FAIL: TestFoo (0.00s)\n    foo_test.go:12: want 3, got 4',
  'go test ./internal/... -run TestFoo -count=1 | grep PASS > out.txt',
  'echo "hi $USER" && ls -la ~/x; cat <in.txt # comment',
  "grep -rn 'a|b' . || true",
  'FOO=${BAR} make build 2>&1',
  '# not a comment in output',
  'func main() { x := "s"; return 42 } // c',
  '{"a": [1, 2.5, true, null], "b": "<script>"}',
  '.a > .b { color: #fff; } /* c */',
  '<div class="x" onclick="y">t &amp; u</div>',
  'key: "value" # c\n[section]\nn = 3',
  'unterminated "string and /* comment',
  '', ' ', '\n\n', '<>&"\'',
];
const langs = ['js', 'ts', 'go', 'py', 'rs', 'json', 'css', 'html', 'yaml', 'toml', 'sh', 'text'];

let pass = 0, fail = 0;
const check = (name, src, html) => {
  if (unhtml(html) === src && !/<script/i.test(html.replace(/<span[^>]*>|<\/span>/g, ''))) pass++;
  else { fail++; console.log('FAIL ' + name + '\n  in:  ' + JSON.stringify(src) + '\n  out: ' + JSON.stringify(unhtml(html))); }
};
for (const s of samples) {
  check('command', s, highlightCommand(s));
  check('output', s, highlightOutput(s));
  for (const l of langs) check('code:' + l, s, highlightCode(s, l));
}

// Output is data: no word in it may be styled as a program name.
if (/hl-cmd/.test(highlightOutput('ok  pkg 0.4s'))) { fail++; console.log('FAIL output styles words as commands'); } else pass++;
// Commands still get their program highlighted.
if (/hl-cmd">go</.test(highlightCommand('go test ./...'))) pass++; else { fail++; console.log('FAIL program not highlighted'); }

console.log(`${pass} passed, ${fail} failed`);
process.exit(fail ? 1 : 0);

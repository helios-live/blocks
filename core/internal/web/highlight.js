// highlight.js — dependency-free syntax highlighting for tool output.
//
// The UI is embedded into the Go binary at build time (internal/web/embed.go),
// so pulling in Prism or highlight.js would mean vendoring a large library for
// a handful of languages. Instead this is a small tokenizer purpose-built for
// what the agent actually shows: shell commands, shell output, and file
// contents.
//
// Design notes:
//   - Everything is matched against the RAW string and escaped on output, so
//     the highlighter can never introduce HTML (no innerHTML of user input).
//   - Each language is a single regex with named alternation groups; the first
//     match wins, which keeps ordering explicit and cheap.
//   - Token classes (hl-cmd, hl-str, …) are styled in style.css using the app's
//     existing CSS variables, so light/dark work with no extra rules.

/* ---------- escaping ---------- */
function hlEsc(s) {
  return String(s == null ? '' : s)
    .replace(/&/g, '&amp;')
    .replace(/</g, '&lt;')
    .replace(/>/g, '&gt;')
    .replace(/"/g, '&quot;');
}

/* ---------- language guessing ---------- */
// extLang maps a file extension to one of the languages below.
const hlExtLang = {
  js: 'js', mjs: 'js', cjs: 'js', jsx: 'js',
  ts: 'ts', tsx: 'ts',
  go: 'go',
  json: 'json',
  css: 'css',
  html: 'html', htm: 'html', xml: 'html', svg: 'html',
  sh: 'sh', bash: 'sh', zsh: 'sh',
  py: 'py',
  rs: 'rs',
  yml: 'yaml', yaml: 'yaml',
  toml: 'toml',
  md: 'md', markdown: 'md',
};

// hlLangForPath picks a language from a file path, defaulting to plain text.
function hlLangForPath(path) {
  const m = String(path || '').toLowerCase().match(/\.([a-z0-9]+)$/);
  return (m && hlExtLang[m[1]]) || 'text';
}

// hlLangForCommand guesses from the leading word of a shell command.
function hlLangForCommand(cmd) {
  const first = String(cmd || '').trim().split(/[\s|;&]+/)[0] || '';
  const base = first.split('/').pop();
  if (/^(go|gofmt|goimports)$/.test(base)) return 'sh';
  if (/^(node|npm|npx|yarn|pnpm|deno|bun)$/.test(base)) return 'sh';
  if (/^(python|python3|pip|pip3|pytest)$/.test(base)) return 'sh';
  if (/^(cargo|rustc)$/.test(base)) return 'sh';
  return 'sh';
}

/* ---------- keyword sets ---------- */
const hlKeywords = {
  js: 'break case catch class const continue debugger default delete do else export extends finally for function if import in instanceof let new of return super switch this throw try typeof var void while with yield async await static get set',
  ts: 'break case catch class const continue declare default delete do else enum export extends finally for function if implements import in instanceof interface let new of private protected public readonly return super switch this throw try type typeof var void while with yield async await abstract as any boolean number string',
  go: 'break case chan const continue default defer else fallthrough for func go goto if import interface map package range return select struct switch type var nil true false iota make new len cap append copy delete panic recover',
  py: 'and as assert async await break class continue def del elif else except finally for from global if import in is lambda nonlocal not or pass raise return try while with yield True False None self',
  rs: 'as async await break const continue crate dyn else enum extern false fn for if impl in let loop match mod move mut pub ref return self Self static struct super trait true type unsafe use where while',
  css: '@media @import @keyframes @supports @font-face important from to',
  sh: 'if then else elif fi for while until do done case esac function return local export readonly shift break continue',
};

// hlWord builds the alternation for a language's keywords.
function hlWord(lang) {
  const kws = (hlKeywords[lang] || '').split(/\s+/).filter(Boolean);
  return kws.length ? kws.map((k) => k.replace(/[.*+?^${}()|[\]\\]/g, '\\$&')).join('|') : '(?!x)x';
}

/* ---------- highlighters ----------
   Each returns escaped HTML. They run in order: comment, string, then code. */

function hlJS(src, lang) {
  // One pass: comments, strings, template strings, numbers, keywords, types.
  const re = new RegExp(
    '(/\\*[\\s\\S]*?\\*/|//[^\\n]*)' +                       // 1 comment
    '|(`(?:\\\\.|[^`\\\\])*`|\'(?:\\\\.|[^\'\\\\\\n])*\'|"(?:\\\\.|[^"\\\\\\n])*")' + // 2 string
    '|\\b(0[xX][0-9a-fA-F]+|\\d+(?:\\.\\d+)?(?:[eE][+-]?\\d+)?)\\b' +                  // 3 number
    '|\\b(' + hlWord(lang) + ')\\b' +                        // 4 keyword
    '|\\b([A-Z][A-Za-z0-9_]*)\\b',                           // 5 class-ish
    'g'
  );
  return hlEsc(src).replace(/\u0000/g, '').length >= 0
    ? hlRun(src, re, { comment: 1, str: 2, num: 3, kw: 4, type: 5 })
    : '';
}

// hlRun escapes between matches so token boundaries are preserved exactly.
function hlRun(src, re, groups) {
  let out = '', last = 0, m;
  const s = String(src);
  while ((m = re.exec(s)) !== null) {
    if (m.index > last) out += hlEsc(s.slice(last, m.index));
    let cls = '';
    for (const name in groups) {
      if (m[groups[name]] != null) { cls = name; break; }
    }
    out += cls ? `<span class="hl-${cls}">${hlEsc(m[0])}</span>` : hlEsc(m[0]);
    last = m.index + m[0].length;
    if (m[0].length === 0) re.lastIndex++; // guard against zero-width loops
  }
  out += hlEsc(s.slice(last));
  return out;
}

function hlCSS(src) {
  const re = /(\/\*[\s\S]*?\*\/)|(#[0-9a-fA-F]{3,8}\b)|(\b\d+(?:\.\d+)?(?:px|em|rem|%|s|ms|vh|vw|dvh)?\b)|(@[a-zA-Z-]+)|([.#][A-Za-z_-][\w-]*)|(--[a-zA-Z-][\w-]*)/g;
  return hlRun(src, re, { comment: 1, num: 2, str: 3, kw: 4, type: 5, attr: 6 });
}

const hlVoidTags = 'area|base|br|col|embed|hr|img|input|link|meta|source|track|wbr';

function hlHTML(src) {
  // Highlights tag delimiters, names, attribute names, and quoted values.
  const re = new RegExp(
    '(&lt;!--[\\s\\S]*?--&gt;)' +                 // 1 comment (already escaped)
    '|(&lt;/?)([A-Za-z][\\w:-]*)' +              // 2 punct, 3 tag
    '|([A-Za-z-:]+)(=)' +                        // 4 attr, 5 equals
    '|("(?:[^"]*)"|&quot;[^&]*&quot;|\'[^\']*\')', // 6 value
    'g'
  );
  // Escape first, then match against the escaped text so &lt; is what we see.
  const s = hlEsc(src);
  let out = '', last = 0, m;
  while ((m = re.exec(s)) !== null) {
    if (m.index > last) out += s.slice(last, m.index);
    if (m[1]) out += `<span class="hl-comment">${m[1]}</span>`;
    else if (m[3]) out += `<span class="hl-punct">${m[2]}</span><span class="hl-kw">${m[3]}</span>`;
    else if (m[4]) out += `<span class="hl-attr">${m[4]}</span><span class="hl-punct">${m[5]}</span>`;
    else if (m[6]) out += `<span class="hl-str">${m[6]}</span>`;
    last = m.index + m[0].length;
    if (m[0].length === 0) re.lastIndex++;
  }
  out += s.slice(last);
  return out;
}

function hlJSON(src) {
  // The whitespace before a key's ':' is captured WITH the colon, so it is
  // only consumed (and re-emitted) when a colon follows. Matching a bare \s*
  // after every string used to drop the space after plain string values.
  const re = /("(?:\\.|[^"\\])*")(\s*:)?|(\b-?\d+(?:\.\d+)?(?:[eE][+-]?\d+)?\b)|\b(true|false|null)\b/g;
  const s = String(src);
  let out = '', last = 0, m;
  while ((m = re.exec(s)) !== null) {
    if (m.index > last) out += hlEsc(s.slice(last, m.index));
    if (m[1]) {
      // A string followed by ':' is a key; otherwise a value.
      out += m[2]
        ? `<span class="hl-attr">${hlEsc(m[1])}</span><span class="hl-punct">${hlEsc(m[2])}</span>`
        : `<span class="hl-str">${hlEsc(m[1])}</span>`;
    } else if (m[3]) out += `<span class="hl-num">${hlEsc(m[3])}</span>`;
    else if (m[4]) out += `<span class="hl-kw">${hlEsc(m[4])}</span>`;
    last = m.index + m[0].length;
    if (m[0].length === 0) re.lastIndex++;
  }
  out += hlEsc(s.slice(last));
  return out;
}

// hlYAML/TOML: keys, strings, comments, numbers.
function hlKV(src) {
  const re = /(#[^\n]*)|("(?:\\.|[^"\\])*"|'(?:[^']*)')|^([ \t]*)([A-Za-z_][\w.\-]*)(\s*[:=])|(\b\d+(?:\.\d+)?\b)|(\btrue|false|null\b)/gm;
  const s = String(src);
  let out = '', last = 0, m;
  while ((m = re.exec(s)) !== null) {
    if (m.index > last) out += hlEsc(s.slice(last, m.index));
    if (m[1]) out += `<span class="hl-comment">${hlEsc(m[1])}</span>`;
    else if (m[2]) out += `<span class="hl-str">${hlEsc(m[2])}</span>`;
    else if (m[4]) out += hlEsc(m[3]) + `<span class="hl-attr">${hlEsc(m[4])}</span><span class="hl-punct">${hlEsc(m[5])}</span>`;
    else if (m[6]) out += `<span class="hl-num">${hlEsc(m[6])}</span>`;
    else if (m[7]) out += `<span class="hl-kw">${hlEsc(m[7])}</span>`;
    last = m.index + m[0].length;
    if (m[0].length === 0) re.lastIndex++;
  }
  out += hlEsc(s.slice(last));
  return out;
}

// hlShell highlights a shell command: the program, flags, strings, pipes,
// redirects and comments — the parts you actually scan for when reading a
// command line.
function hlShell(src, isOutput) {
  // Comments and program names only make sense on a command line, not in
  // captured output (where '#' and bare words are just data). Disabled parts
  // are replaced by a capture group that can never match, so the group
  // NUMBERS below stay identical in both modes. A plain '(?!)' here once
  // shifted every group by one and made words vanish from output.
  const NEVER = '((?!))';
  const comment = isOutput ? NEVER : '(#[^\\n]*)';
  const program = isOutput ? '(' + NEVER + ')' : '(^|[\\s|;&(])([A-Za-z_][\\w.-]*)';
  const re = new RegExp(
    comment +                                     // 1 comment
    '|("(?:\\\\.|[^"\\\\])*"|\'(?:[^\']*)\')' +   // 2 string
    '|(\\|\\||&&|\\||;|>>|>|<|\\$\\()' +          // 3 operator
    '|(\\s-[A-Za-z-]+|\\s--[A-Za-z][\\w-]*)' +    // 4 flag
    '|' + program +                               // 5 boundary, 6 program
    '|(\\$\\{?[A-Za-z_][\\w]*\\}?)',              // 7 variable
    'gm'
  );
  const s = String(src);
  let out = '', last = 0, m;
  while ((m = re.exec(s)) !== null) {
    if (m.index > last) out += hlEsc(s.slice(last, m.index));
    if (m[1]) out += `<span class="hl-comment">${hlEsc(m[1])}</span>`;
    else if (m[2]) out += `<span class="hl-str">${hlEsc(m[2])}</span>`;
    else if (m[3]) out += `<span class="hl-op">${hlEsc(m[3])}</span>`;
    else if (m[4]) out += `<span class="hl-flag">${hlEsc(m[4])}</span>`;
    else if (m[6]) out += hlEsc(m[5]) + `<span class="hl-cmd">${hlEsc(m[6])}</span>`;
    else if (m[7]) out += `<span class="hl-var">${hlEsc(m[7])}</span>`;
    last = m.index + m[0].length;
    if (m[0].length === 0) re.lastIndex++;
  }
  out += hlEsc(s.slice(last));
  return out;
}

/* ---------- public API ---------- */

// highlightCode returns escaped, highlighted HTML for a snippet.
//   lang: one of js|ts|go|py|rs|json|css|html|yaml|toml|sh|md, or 'text'.
function highlightCode(src, lang) {
  const s = String(src == null ? '' : src);
  if (!s) return '';
  switch (lang) {
    case 'js': case 'ts': return hlJS(s, lang);
    case 'go': case 'py': case 'rs': return hlJS(s, lang);
    case 'json': return hlJSON(s);
    case 'css': return hlCSS(s);
    case 'html': return hlHTML(s);
    case 'yaml': case 'toml': return hlKV(s);
    case 'sh': return hlShell(s, false);
    default: return hlEsc(s);
  }
}

// highlightCommand highlights a shell command line (adds a prompt).
function highlightCommand(cmd) {
  return hlShell(String(cmd || ''), false);
}

// highlightOutput highlights captured command output. It is shell-aware so
// paths, flags and quoted arguments stay legible, but it never treats '#'
// as a comment because output lines are data, not commands.
function highlightOutput(text) {
  return hlShell(String(text || ''), true);
}

// highlightFile highlights file contents, picking the language from the path.
function highlightFile(text, path) {
  return highlightCode(text, hlLangForPath(path));
}

// Expose for the browser (no module system in the embedded UI).
window.highlightCode = highlightCode;
window.highlightCommand = highlightCommand;
window.highlightOutput = highlightOutput;
window.highlightFile = highlightFile;
window.hlLangForPath = hlLangForPath;
window.hlEsc = hlEsc;

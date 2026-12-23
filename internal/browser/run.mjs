#!/usr/bin/env node
// crew browser: a headless browser of Playwright's driven by what is on the page, not by coordinates and screenshots.
// Crew starts it (crew browser up) and runs this with CDP_PORT (its port), PW_DIR (Playwright) and BROWSER_DIR (its profile).
//   nav URL                  open URL, back once it has loaded or gone quiet (8 s at most)
//   click TARGET             wait for TARGET, then click it once it stands still, takes clicks and nothing covers it
//   click X until Y [SEC]    click X, wait for Y up to SEC (3); up to 3 clicks; until !Y - till Y is gone
//   fill TARGET TEXT         click TARGET, select what is in it, type TEXT (an input or a contenteditable)
//   fillpw TARGET            the same with $PW, never printed
//   key Enter|Tab|Escape     a key
//   wait TARGET [SEC]        until TARGET shows (10 s)
//   gone TARGET [SEC]        until TARGET is gone (10 s)
//   text [TARGET]            the visible text of TARGET or the page: read a question here, not off a picture
//   url                      where the page is
//   eval JS                  JS in the page, its value as JSON
//   shot FILE                a screenshot: for the evidence of a case, not to find the way
//   xhr on [RE]|off|clear    capture the page's XHR/fetch whose url matches RE, kept over reloads of the origin
//   xhr log [RE] [--pick a.b,c]  what was captured, each with its number (it stays: a later request takes the next): method, url, status, the picked response fields
//   xhr body N               request N whole: method, url, the headers the page set, the body uncut (to copy as a request of one's own)
//   xhr resend N [JS]        send request N again from the page with its headers; JS, an expression over b (its body), gives the body to send: 'b + "&x=1"'
//   cookies JAR              a curl cookie jar put into the browser: the page opens logged in
//   run [--dry] 'STEP; …'    the steps above in one call, a line each; stops at the first that fails; --dry: parsed, not run
// TARGET: a CSS selector, or text=Words for the smallest visible element whose text has them.
// In run a step's last argument takes the rest of the step: click text=Create account; fill [name=q] two words.
// The page driven is the first tab that is a web page.
// A command that hangs (a dead tab, a page that never answers) fails after 15 s (wait/gone: their SEC + 5) with what it was.
// CDP_MAX: how much of a run step's value is printed (400 chars), the rest cut with a note of how much.
import fs from 'node:fs';
import {createRequire} from 'node:module';
const port = process.env.CDP_PORT, dir = process.env.BROWSER_DIR || '.';
const argv = process.argv.slice(2);
const sleep = ms => new Promise(r => setTimeout(r, ms));
let dog;
const arm = (cmd, a, sec) => {
  clearTimeout(dog);
  dog = setTimeout(() => { console.error(`crew browser: ${cmd} ${a ?? ''} hung for ${sec}s: the browser on ${port} does not answer`); process.exit(1); }, sec * 1000);
};
const limitOf = (cmd, sec, y) => (['wait', 'gone'].includes(cmd) ? +(sec || 10) + 5
  : cmd === 'click' && y ? 3 * (12 + +(sec || 3)) + 5 : 15);
// click X until Y [SEC] on the command line: the same as the run step
if (argv[0] === 'click' && argv[2] === 'until') argv.splice(2, 3, argv[3], argv[4]);
arm(argv[0], argv[1], argv[0] === 'run' ? 15 : argv[0] === 'click' ? limitOf('click', argv[3], argv[2]) : limitOf(argv[0], argv[2]));

const CMDS = 'nav|click|fill|fillpw|key|wait|gone|text|url|eval|shot|xhr';
if (![...CMDS.split('|'), 'run', 'cookies'].includes(argv[0])) {
  console.error(fs.readFileSync(new URL(import.meta.url), 'utf8').split('\n').slice(3, 25).map(l => l.replace(/^\/\/ ?/, '')).join('\n'));
  process.exit(2);
}
const unq = s => (s ?? '').trim().replace(/^(['"])(.*)\1$/s, '$2');
// parse: a run step as cmd and its args; the last argument takes the rest, a trailing number of wait/gone is SEC.
const parse = s => {
  const m = s.trim().match(/^(\S+)\s*(.*)$/s), cmd = m[1], rest = m[2].trim();
  if (cmd === 'fill') {
    const t = rest.match(/^("[^"]*"|'[^']*'|\S+)\s*(.*)$/s) || ['', '', ''];
    return [cmd, unq(t[1]), unq(t[2])];
  }
  if (['wait', 'gone'].includes(cmd)) {
    const t = rest.match(/^(.*?)(?:\s+(\d+))?$/s);
    return [cmd, unq(t[1]), t[2]];
  }
  if (cmd === 'click') {
    const t = rest.match(/^(.*)\s+until\s+(.*?)(?:\s+(\d+(?:\.\d+)?))?$/s);
    return t ? [cmd, unq(t[1]), unq(t[2]), [t[3]]] : [cmd, unq(rest)];
  }
  if (cmd === 'xhr') return [cmd, rest.split(/\s+/)[0], undefined, rest.split(/\s+/).slice(1).map(unq)];
  return [cmd, unq(rest)];
};
// Steps checked before the browser is touched: a bad one fails the run before its first step. run --dry prints them parsed.
const quit = m => { console.error('crew browser: ' + m); process.exit(1); };
const bad = (c, x) => ['wait', 'gone'].includes(c) && (!x || /^\d+(\.\d+)?$/.test(x))
  ? `${c} takes a selector or text=…, not ${x ? 'seconds' : 'nothing'}: there is no pause, wait for what should appear (wait .modal-body 5)` : '';
let steps = [];
if (argv[0] === 'run') {
  const dry = argv[1] === '--dry';
  if (dry) argv.splice(1, 1);
  steps = (argv[1] || '').split(new RegExp(`;\\s*(?=(?:${CMDS})\\b)`)).map(s => s.trim()).filter(Boolean).map((s, i) => {
    const p = parse(s);
    if (!CMDS.split('|').includes(p[0])) quit(`step ${i + 1}: unknown command ${p[0]}`);
    if (bad(p[0], p[1])) quit(`step ${i + 1} (${s.slice(0, 80)}): ${bad(p[0], p[1])}`);
    return [s, p];
  });
  if (!steps.length) quit(`run 'STEP; STEP; …', steps: ${CMDS.replaceAll('|', ' ')}`);
  if (dry) { steps.forEach(([, p], i) => console.log(i + 1, JSON.stringify(p))); process.exit(0); }
} else if (bad(argv[0], argv[1])) quit(bad(argv[0], argv[1]));

let pw;
try { pw = createRequire(process.env.PW_DIR + '/')('playwright-core'); } catch { quit(`no Playwright in ${process.env.PW_DIR}: crew browser up puts it there`); }
const browser = await pw.chromium.connectOverCDP(`http://127.0.0.1:${port}`, {timeout: 5000})
  .catch(() => quit(`no browser on ${port}: crew browser up`));
const ctx = browser.contexts()[0];
const page = ctx?.pages().find(p => !/^(chrome|devtools|chrome-extension|chrome-untrusted):/.test(p.url())); // not the browser's own pages
if (!page) quit(`no web page in the browser on ${port}`);
page.setDefaultTimeout(15000);
// A headless tab found hidden (document.visibilityState) has its timers held to 1 s: a panel's slide and its handlers
// lag seconds behind what the DOM shows. Focus emulation makes it visible again.
await ctx.newCDPSession(page).then(s => s.send('Emulation.setFocusEmulationEnabled', {enabled: true})).catch(() => {});
// Playwright answers the page's alert and confirm «no» by itself and says nothing: a click that asked first did nothing, and read as ok.
page.on('dialog', d => {
  if (d.type() === 'beforeunload') return d.accept().catch(() => {}); // as Playwright does with no one listening
  console.error(`crew browser: the page asked (${d.type()}): «${d.message().slice(0, 300)}», dismissed`);
  return d.dismiss().catch(() => {});
});
const js = expr => page.evaluate(expr);
// TARGET's visible elements; text=Words: those whose text has the words, any case.
const all = t => (t.startsWith('text=') ? page.getByText(t.slice(5).trim()) : page.locator(t)).filter({visible: true});
const loc = t => all(t).first();
// one: the element meant — of those with the words, the one of the shortest text, as the steps of the cases were written for.
const one = async t => {
  if (!t.startsWith('text=')) return loc(t);
  const i = await all(t).evaluateAll(es => es.reduce((b, e, k) => (e.innerText || '').length < (es[b].innerText || '').length ? k : b, 0)).catch(() => 0);
  return all(t).nth(i);
};
// why: Playwright's failure in a few words: what covers the target, that it moves, or its first line.
const why = (e, t) => {
  const m = e.message, cover = m.match(/(<[^\n]*?>)[^\n]*?(?:from [^\n]*? )?subtree intercepts pointer events|(<[^\n]*?>)[^\n]*?intercepts pointer events/);
  if (/Unexpected token|is not a valid selector|while parsing (css )?selector/i.test(m)) return `${t} is not a CSS selector (words go as text=…)`;
  if (cover) return `${t}: covered by ${(cover[1] || cover[2]).slice(0, 120)}`;
  if (/not stable/.test(m)) return `${t}: still moving`;
  if (/not visible|detached|not attached/.test(m)) return `${t}: gone before the click`;
  if (/not enabled|disabled/.test(m)) return `${t}: disabled`;
  return `${t}: ${m.split('\n')[0].replace(/^\w+\.\w+: /, '')}`;
};
const until = async (target, sec = 10, want = true) => {
  try { await loc(target).waitFor({state: want ? 'visible' : 'hidden', timeout: sec * 1000}); } catch (e) {
    if (e.name !== 'TimeoutError') throw new Error(why(e, target));
    throw new Error(`${target}: ${want ? 'not there' : 'still there'} after ${sec}s`);
  }
};
const there = target => loc(target).isVisible().catch(e => { throw new Error(why(e, target)); });
// click: TARGET there within 10 s, then Playwright's checks — visible, standing still, enabled, nothing over its
// middle — up to 2 s (a panel sliding in, a fading overlay), hover and click.
const click = async target => {
  await until(target);
  try { await (await one(target)).click({timeout: 2000}); } catch (e) { throw new Error(why(e, target)); }
};
// clickUntil: click X, wait for Y (!Y: for it to be gone) up to sec; 3 tries. A click a page did not take is clicked again.
const clickUntil = async (x, y, sec = 3) => {
  const want = !y.startsWith('!'), t = want ? y : y.slice(1);
  for (let i = 1; i <= 3; i++) {
    if (i > 1 && await there(t) === want) return `${i - 1} clicks`;
    await click(x);
    try { await until(t, sec, want); return i > 1 ? `${i} clicks` : undefined; } catch (e) { if (i === 3) throw new Error(`clicked ${x} 3 times: ${e.message} each`); }
  }
};
// fill: the click may land before the field takes focus (a panel still wiring itself up), and the text would go to
// the page: the field is focused by hand and checked, up to a second, before anything is typed.
const fill = async (target, text) => {
  await click(target);
  if (target.startsWith('text=')) await js(`document.activeElement?.select ? document.activeElement.select() : document.execCommand('selectAll')`);
  else {
    const took = await js(`new Promise(done => { const t = ${JSON.stringify(target)}, t0 = Date.now();
      const seen = e => { const r = e.getBoundingClientRect(); return r.width > 0 && r.height > 0; };
      const tick = () => { const el = [...document.querySelectorAll(t)].find(seen); if (!el) return done('gone');
        el.focus();
        if (document.activeElement === el || el.contains(document.activeElement)) {
          if (el.select) el.select(); else { const r = document.createRange(); r.selectNodeContents(el); const s = getSelection(); s.removeAllRanges(); s.addRange(r); }
          return done('ok'); }
        Date.now() - t0 > 1000 ? done('no focus') : setTimeout(tick, 100); }; tick(); })`);
    if (took !== 'ok') throw new Error(`${target}: ${took === 'gone' ? 'gone before the text' : 'did not take focus in 1s, nothing typed'}`);
  }
  await page.keyboard.insertText(text);
};
const KEYS = ['Enter', 'Tab', 'Escape', 'Backspace'];

// pick: the fields a.b,c of a value; a step over an array that is no index goes into each item. * goes into each item
// of an array or object, keyed by its index or key; *name keys them by the item's own field: users.*id.rights_preset.
const get = (x, ks) => {
  if (!ks.length || x == null) return x;
  const [k, ...r] = ks;
  if (k[0] === '*' && typeof x === 'object')
    return Object.fromEntries((Array.isArray(x) ? x.map((v, i) => [i, v]) : Object.entries(x)).map(([i, v]) => [k.length > 1 && v ? v[k.slice(1)] : i, get(v, r)]));
  if (Array.isArray(x) && !/^\d+$/.test(k)) return x.map(i => get(i, ks));
  return get(x[k], r);
};
const pick = (v, paths) => Object.fromEntries(paths.split(',').map(p => [p, get(v, p.split('.'))]));

// XHR/fetch capture: entries in sessionStorage, so a reload of the same origin keeps them. The hook is put in
// again by every cdp call while the port's marker file is there, and into each new document of that call.
const xhrMark = `${dir}/xhr-mark`;
const xhrHook = re => `(() => {
  const was = window.__e2eX; window.__e2eX = new RegExp(${JSON.stringify(re)}); // hooked already: the last RE asked for
  if (was) return 'on';
  const K = '__e2e_xhr';
  const push = e => { if (!window.__e2eX.test(e.u)) return; let a; try { a = JSON.parse(sessionStorage.getItem(K) || '[]'); } catch { a = []; }
    e.i = (a.length ? a[a.length - 1].i || a.length : 0) + 1; a.push(e); try { sessionStorage.setItem(K, JSON.stringify(a.slice(-200))); } catch { try { sessionStorage.setItem(K, JSON.stringify(a.slice(-10))); } catch {} } };
  const s = v => { try { return typeof v === 'string' ? v : v == null ? '' : v instanceof URLSearchParams ? String(v) : JSON.stringify(v); } catch { return String(v); } };
  const X = XMLHttpRequest.prototype, open = X.open, send = X.send, head = X.setRequestHeader;
  X.setRequestHeader = function (k, v) { (this.__h = this.__h || {})[k] = String(v); return head.apply(this, arguments); };
  X.open = function (m, u) { this.__m = m; this.__u = String(u); return open.apply(this, arguments); };
  X.send = function (b) { this.addEventListener('loadend', () => { let r = ''; try { r = this.responseText; } catch { r = '<' + this.responseType + '>'; }
    push({m: this.__m, u: this.__u, h: this.__h || {}, s: this.status, b: s(b).slice(0, 50000), r: String(r).slice(0, 100000)}); }); return send.apply(this, arguments); };
  const F = window.fetch;
  const ct = i => { const h = i && i.headers; try { return !h ? {} : h.entries ? Object.fromEntries(h.entries()) : Array.isArray(h) ? Object.fromEntries(h) : {...h}; } catch { return {}; } };
  window.fetch = function (u, i) { const p = F.apply(this, arguments), url = String(u && u.url || u), m = (i && i.method) || (u && u.method) || 'GET';
    p.then(r => r.clone().text().then(t => push({m, u: url, h: ct(i), s: r.status, b: s(i && i.body).slice(0, 50000), r: t.slice(0, 100000)})), e => push({m, u: url, s: 'err ' + e, b: '', r: ''}));
    return p; };
  return 'on';
})()`;
if (fs.existsSync(xhrMark)) {
  const h = xhrHook(fs.readFileSync(xhrMark, 'utf8'));
  await page.addInitScript(h);
  await js(h).catch(() => {});
}
const xhr = async (sub, rest) => {
  switch (sub) {
    case 'on': {
      fs.mkdirSync(xhrMark.replace(/\/[^/]+$/, ''), {recursive: true});
      fs.writeFileSync(xhrMark, rest[0] || '.');
      await page.addInitScript(xhrHook(rest[0] || '.'));
      return await js(xhrHook(rest[0] || '.'));
    }
    case 'off': fs.rmSync(xhrMark, {force: true}); await js(`sessionStorage.removeItem('__e2e_xhr')`); return 'off (a reload drops the hook)';
    case 'clear': await js(`sessionStorage.removeItem('__e2e_xhr')`); return 'cleared';
    case 'log': {
      const i = rest.indexOf('--pick'), paths = i >= 0 ? rest[i + 1] : '', re = new RegExp((i === 0 ? '' : rest[0]) || '.');
      const all = JSON.parse(await js(`sessionStorage.getItem('__e2e_xhr') || '[]'`));
      const lines = all.map((e, k) => ({...e, n: e.i || k + 1})).filter(e => re.test(e.u)).map(e => {
        let body = e.r;
        try { const j = JSON.parse(e.r); body = JSON.stringify(paths ? pick(j, paths) : j); } catch { body = body.replace(/\s+/g, ' ').trim(); }
        const c = (t, n) => t.length > n ? `${t.slice(0, n)} … (+${t.length - n})` : t;
        return `#${e.n} ${e.m} ${e.u.replace(/^https?:\/\/[^/]+/, '')}${e.b ? ' ← ' + c(e.b, 150) : ''} ${e.s} | ${c(body, 300)}`;
      });
      return lines.length ? lines.join('\n') : `nothing captured${fs.existsSync(xhrMark) ? '' : ': xhr is off, xhr on first'}`;
    }
    case 'body': case 'resend': {
      const all = JSON.parse(await js(`sessionStorage.getItem('__e2e_xhr') || '[]'`)), n = +rest[0], e = n ? all.find((x, k) => (x.i || k + 1) === n) : all[all.length - 1];
      if (!e) throw new Error(`xhr ${sub}: no request #${rest[0]} captured (xhr log numbers them; no number: the last)`);
      const hs = typeof e.h === 'string' ? (e.h ? {'Content-Type': e.h} : {}) : e.h || {}; // the page's own headers of the request: its token goes with a resend
      if (sub === 'body') return `${e.m} ${e.u}\n${Object.entries(hs).map(([k, v]) => `${k}: ${v}`).join('\n') || '(no headers of its own)'}\n\n${e.b}`;
      // Sent from the page, so the session's cookies go with it; a multipart body (FormData) is not captured and cannot be sent again.
      const expr = rest.slice(1).join(' ');
      return await js(`(async () => { const e = ${JSON.stringify({m: e.m, u: e.u, h: hs, b: e.b})}; const b = ${expr ? `(b => (${expr}))(e.b)` : 'e.b'};
        const r = await fetch(e.u, {method: e.m, credentials: 'include', headers: {'X-Requested-With': 'XMLHttpRequest', ...e.h}, body: /^(GET|HEAD)$/i.test(e.m) ? undefined : b});
        const t = await r.text(); return r.status + ' | ' + (t.length > 2000 ? t.slice(0, 2000) + ' … (+' + (t.length - 2000) + ')' : t); })()`);
    }
    default: throw new Error('xhr on [RE]|off|clear|log [RE] [--pick a.b,c] | body N | resend N [JS]');
  }
};

// cookies: a curl (Netscape) jar into the browser.
const cookies = async jar => {
  const list = fs.readFileSync(jar, 'utf8').split('\n').map(l => l.split('\t')).filter(f => f.length >= 7 && (!f[0].startsWith('#') || f[0].startsWith('#HttpOnly_')))
    .map(([d, , path, secure, exp, name, value]) => ({
      name, value, path, domain: d.replace(/^#HttpOnly_/, ''), httpOnly: d.startsWith('#HttpOnly_'), secure: secure === 'TRUE', expires: +exp || -1,
    }));
  if (!list.length) throw new Error(`no cookies in ${jar}`);
  await ctx.addCookies(list);
  return `${list.length} cookies set`;
};

// step: one command; what it prints, if anything.
const step = async (cmd, a, b, rest = []) => {
  switch (cmd) {
    case 'nav': {
      // Back at the page's load, or once its DOM is in and the page goes quiet: a page's load event may never come
      // (a request of its own that hangs), and waiting for it cost every visit 30 s.
      const end = Date.now() + 8000, left = () => Math.max(1, end - Date.now());
      let loaded = false, moved = false;
      page.once('load', () => { loaded = true; });
      page.on('framenavigated', f => { moved ||= f === page.mainFrame(); });
      const got = await page.goto(a, {waitUntil: 'domcontentloaded', timeout: 8000}).catch(e => { if (e.name !== 'TimeoutError') throw e; });
      if (!got && !moved) throw new Error(`${a} gave no answer in 8 s: the page is still ${page.url()}`); // the next steps would read the old page as the new one
      await page.waitForLoadState('load', {timeout: Math.min(left(), 3000)}).catch(() => {});
      // With no load event, wait for the page to go quiet — complete, or no new resource for half a second — within the same 8 s.
      if (!loaded) {
        await js(`new Promise(done => { const t0 = Date.now(); let n = performance.getEntriesByType('resource').length, at = t0;
          const tick = () => { const m = performance.getEntriesByType('resource').length; if (m !== n) { n = m; at = Date.now(); }
            document.readyState === 'complete' || Date.now() - at >= 500 || Date.now() - t0 >= ${left()} ? done() : setTimeout(tick, 100); }; tick(); })`).catch(() => {});
      }
      return page.url() + (got?.status() >= 400 ? ` (HTTP ${got.status()})` : '');
    }
    case 'click': return b ? await clickUntil(a, b, +(rest[0] || 3)) : await click(a);
    case 'fill': await fill(a, b ?? ''); return;
    case 'fillpw':
      if (!process.env.PW) throw new Error('$PW is empty: nothing typed');
      await fill(a, process.env.PW);
      return;
    case 'key':
      if (!KEYS.includes(a)) throw new Error(`key: one of ${KEYS}`);
      await page.keyboard.press(a);
      return;
    case 'wait': await until(a, +(b || 10)); return;
    case 'gone': await until(a, +(b || 10), false); return;
    case 'text': {
      if (a && !await there(a)) throw new Error(`${a}: not there`); // not the whole page in its place, which read as its text
      const t = a ? await (await one(a)).innerText() : await js('document.body.innerText');
      return (t || '').replace(/\n{3,}/g, '\n\n');
    }
    case 'url': return page.url();
    case 'eval': return JSON.stringify(await js(a));
    case 'shot': await page.screenshot({path: a}); return a;
    case 'xhr': return await xhr(a, rest);
    case 'cookies': return await cookies(a);
    default: throw new Error(`unknown command ${cmd}`);
  }
};

const MAX = +(process.env.CDP_MAX || 400);
const cut = s => s.length > MAX ? `${s.slice(0, MAX)} … (+${s.length - MAX} chars)` : s;

const [cmd, a, b] = argv;
try {
  if (cmd === 'run') {
    for (const [i, [s, [c, x, y, rest]]] of steps.entries()) {
      arm(c, x, limitOf(c, c === 'click' ? rest?.[0] : y, c === 'click' && y));
      try {
        const out = await step(c, x, y, rest);
        const val = out === undefined ? ' ok' : c === 'xhr' ? ':\n  ' + String(out).replace(/\n/g, '\n  ') : ': ' + cut(String(out)).replace(/\n/g, ' ⏎ ');
        console.log(`${i + 1} ${c}${x && c !== 'eval' ? ' ' + (c === 'fill' ? x : x.slice(0, 80)) : ''}${val}`);
      } catch (e) {
        const shot = `${dir}/fail.png`;
        try { fs.mkdirSync(shot.replace(/\/[^/]+$/, ''), {recursive: true}); await page.screenshot({path: shot, timeout: 5000}); } catch {}
        // where it stopped and the dialog on top, so the picture need not be opened
        const at = await js(`(() => { const d = [...document.querySelectorAll('[role=dialog], [aria-modal=true], .modal, [class*=modal]')]
          .filter(e => { const r = e.getBoundingClientRect(); return r.width > 0 && r.height > 0 && getComputedStyle(e).visibility !== 'hidden' && (e.innerText || '').trim(); }).pop();
          return location.href + (d ? '\\n  dialog: ' + d.innerText.trim().replace(/\\s+/g, ' ').slice(0, 300) : ''); })()`).catch(() => '?');
        throw new Error(`FAIL step ${i + 1} (${s.slice(0, 80)}): ${e.message}\n  url: ${at}\n  the page: ${shot}`);
      }
    }
  } else {
    const out = await step(cmd, a, b, argv.slice(cmd === 'click' ? 3 : 2));
    if (out !== undefined) {
      const s = String(out);
      console.log(cmd === 'text' && s.length > 6000 ? `${s.slice(0, 6000)}\n… (+${s.length - 6000} chars)` : s);
    }
  }
} catch (e) {
  console.error('crew browser:', e.message);
  process.exitCode = 1;
} finally {
  clearTimeout(dog);
  process.exit(); // the connection dropped, not closed: browser.close() would close the person's browser of the run
}

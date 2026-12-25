// The page itself in a headless browser, its daemon played by the test: what it answers, and when, is the test's to
// say. Playwright is the one crew browser puts in place; TestPage (web_test.go) runs this file where it is there.
// PW_ENGINE=webkit or firefox runs it in Safari's engine or Firefox's, where Playwright has them: PW_DIR=~/.crew/browser/pw
// PW_ENGINE=webkit node --test page.test.mjs.
import {suite, test as run, after, before} from 'node:test';
import assert from 'node:assert/strict';
import http from 'node:http';
import fs from 'node:fs';
import {createRequire} from 'node:module';

const PAGE = new URL('./ui.html', import.meta.url);
const ENGINE = process.env.PW_ENGINE || 'chromium';
let browser;
before(async () => { browser = await createRequire(process.env.PW_DIR + '/')('playwright-core')[ENGINE].launch(); });
after(() => browser?.close());

// Eight at a time: each test has a page and a daemon of its own, and one after another they took a minute. The file is
// read to its end first, so all of them are gathered.
const all = [], test = (name, f) => all.push([name, f]);
suite('the page', {concurrency: 8}, async () => { await new Promise(setImmediate); for (const [name, f] of all) run(name, f); });

const ago = min => Date.now() - min * 6e4;
let seq = 0;
const entry = (room, from, kind, body, min = 5) => ({pos: ++seq, id: String(seq).padStart(8, '0') + 'e'.repeat(56), room, from, kind, ts: ago(min), body});
// crew: a daemon of two rooms and two agents, and a page open on it. hold(path) keeps the answers to a path back
// until release(), the last asked first if so told: what was read is as it was when asked. slow[path]: an answer's own
// time on the way, in ms. sent: what the page posted, each {path, body}.
async function crew(t, {path = '/one', now, from, ...opt} = {}) { // now: what the page's clock says, its timers running on; from: a clock that runs on from there, the test's to move
  const d = {
    people: {ann: {gender: 'she'}, bob: {gender: 'he'}}, asks: [], ui: '1', sent: [], seen: [], on: {}, slow: {},
    rooms: {one: [entry('one', 'ann', 'msg', {text: 'first words'}, 9)], two: [entry('two', 'bob', 'msg', {text: 'second words'}, 8)]}, cards: {}, pinned: {}, members: [{name: 'me', kind: 'human'}, {name: 'ann', kind: 'agent'}, {name: 'bob', kind: 'agent'}], watches: new Set(),
  };
  const hold = {};
  d.hold = p => { hold[p] = []; };
  d.release = (p, lastFirst) => { const q = hold[p] || []; delete hold[p]; if (lastFirst) q.reverse(); q.forEach((f, i) => setTimeout(f, i * 60)); };
  d.say = (room, from, kind, body) => { const v = entry(room, from, kind, body, 0); (d.rooms[room] ??= []).push(v); d.event(v); return v; };
  d.event = v => { for (const w of d.watches) w.write(`data: ${JSON.stringify(v)}\n\n`); };
  const open = es => es.filter(v => v.kind === 'ask' && !es.some(a => a.body.ask === v.id)).map(v => ({id: v.id, from: v.from, ts: v.ts, ...v.body}));
  const get = {
    '/api/whoami': () => ({name: 'me', names: ['me'], agents: ['ann', 'bob'], ui: d.ui}),
    '/api/rooms': () => Object.entries(d.rooms).map(([name, es]) => ({name, entries: es.length, last: es.at(-1)?.ts || 0, topic: d.cards[name]?.topic, folder: d.cards[name]?.folder, leases: 0, asks: 0, tasks: 0})),
    '/api/room': u => {
      const name = u.searchParams.get('name'), es = d.rooms[name], n = +u.searchParams.get('limit');
      return es ? {name, members: d.members, card: d.cards[name] || {}, leases: [], asks: open(es), tasks: [], pinned: d.pinned[name] || [], entries: es.slice(-n)} : [404, {error: 'no room ' + name}];
    },
    '/api/thread': u => { const es = d.rooms[u.searchParams.get('name')] || [], id = u.searchParams.get('id'); return es.some(v => v.id === id) ? es.filter(v => v.id === id || v.body.thread === id) : [404, {error: 'no entry'}]; },
    '/api/asks': () => d.asks, '/api/people': () => d.people, '/api/busy': () => ({busy: {}, doing: {}, ctx: {}, listening: [], seen: {}, asking: null}),
    '/api/flow': () => ({track: [], pipeline: [], plugins: [], card: []}), '/api/shares': () => [], '/api/loops': () => [], '/api/peers': () => ({peers: []}),
    '/api/usage': () => ({read: 0, write: 0, fresh: 0, hit: 0}), '/api/spent': () => ({rooms: {}, agents: {}, priced: true}), '/api/search': () => [],
  };
  const post = {
    '/api/post': ({room, kind, body}) => d.say(room, 'me', kind, body),
    '/api/blob': (_, u) => ({sha: 'f'.repeat(64), name: u.searchParams.get('name'), size: 3, type: 'text/plain'}),
  };
  const srv = http.createServer((req, res) => {
    const u = new URL(req.url.replace(/^\/s\/[^/]+(?=\/api\/)/, ''), 'http://x'); // a link's page asks under its own path
    let raw = '';
    req.on('data', b => { raw += b; });
    req.on('end', () => {
      const is = req.method === 'POST' ? post : get, call = body => (d.on[u.pathname] || is[u.pathname] || (() => ({})))(...req.method === 'POST' ? [body, u] : [u]);
      const read = req.method === 'GET' && u.pathname.startsWith('/api/') ? call() : null;
      const answer = () => {
        if (u.pathname === '/api/watch' && !d.on['/api/watch']) { res.writeHead(200, {'content-type': 'text/event-stream'}); res.write('retry: 200\n\n'); if (!res.destroyed) d.watches.add(res); return res.on('close', () => d.watches.delete(res)); }
        if (u.pathname === '/sw.js') { res.writeHead(200, {'content-type': 'text/javascript'}); return res.end(fs.readFileSync(new URL('./sw.js', import.meta.url))); }
        if (!u.pathname.startsWith('/api/')) { res.writeHead(u.pathname.includes('.') ? 404 : 200, {'content-type': 'text/html; charset=utf-8'}); return res.end(u.pathname.includes('.') ? '' : fs.readFileSync(PAGE)); }
        let body = null;
        try { body = JSON.parse(raw); } catch {}
        const got = read || call(body);
        if (req.method === 'POST') d.sent.push({path: u.pathname, body});
        const [code, out] = Array.isArray(got) && typeof got[0] === 'number' ? got : [200, got];
        const text = typeof out === 'string'; // the guard's word, not a route's
        res.writeHead(code, {'content-type': text ? 'text/plain; charset=utf-8' : 'application/json'});
        res.end(text ? out : JSON.stringify(out));
      };
      d.seen.push(req.method + ' ' + req.url);
      hold[u.pathname] ? hold[u.pathname].push(answer) : setTimeout(answer, d.slow[u.pathname] || 0);
    });
  });
  await new Promise(ok => srv.listen(0, '127.0.0.1', ok));
  const ctx = await browser.newContext({viewport: {width: 1300, height: 850}, locale: 'en-US', reducedMotion: 'reduce', ...opt}), page = await ctx.newPage();
  page.setDefaultTimeout(20000); // a machine at other work takes its time; one that is there is not waited for
  page.errors = [];
  // No errors, and WebKit alone brings them here: a size to be told of in the next frame, a request the page was left with.
  page.on('pageerror', e => { if (!/^ResizeObserver loop|due to access control checks\.$/.test(e.message)) page.errors.push(e.message); });
  const asked = new Set();
  page.on('request', q => { if (!q.url().endsWith('/api/watch')) asked.add(q); });
  for (const e of ['requestfinished', 'requestfailed']) page.on(e, q => asked.delete(q));
  d.url = `http://127.0.0.1:${srv.address().port}`;
  t.after(async () => { await ctx.close(); srv.closeAllConnections(); srv.close(); });
  if (now) await page.clock.setFixedTime(now);
  if (from) await page.clock.install({time: from});
  await page.goto(d.url + path);
  // Longer than five seconds: that long Chromium keeps the connection of a stream closed right after its head.
  const until = async (f, what) => { for (let i = 0; i < 700; i++) { if (await f()) return; await new Promise(r => setTimeout(r, 30)); } assert.fail('never: ' + what); };
  // Nothing on its way to the page and nothing due: a reading still coming draws it anew under the test's hands.
  const quiet = () => until(async () => !asked.size && await page.evaluate(() => !dueSince && !reading), 'the page at rest');
  // What f reads once it is the same two frames on: rows and messages out of sight take their height as they are drawn.
  const still = async f => { let was, at; await until(async () => { was = at; at = await f(); await page.evaluate(() => new Promise(ok => requestAnimationFrame(() => requestAnimationFrame(ok)))); return at === was; }, 'the page still'); return at; };
  if (path === '/one') {
    await page.getByText('first words').waitFor();
    await until(() => d.seen.filter(x => x.includes('/api/whoami')).length > 1, 'the stream open'); // and all read again after it
    await quiet();
  }
  const go = async (name, words) => { await page.evaluate(n => go(n), name); if (words) await page.locator('#log').getByText(words).first().waitFor(); };
  return {d, page, until, quiet, still, go, posts: () => d.sent.filter(x => x.path === '/api/post').map(({body: {once, ...said}}) => said)}; // the key it goes under aside
}

test('the page opens a room', async t => {
  const {page} = await crew(t);
  assert.deepEqual(page.errors, []);
});

// The rooms of the folder this one heads are in its docs, and what puts one there is said in that room, not in this.
test('the docs of a room show a room put into its folder meanwhile', async t => {
  const {d, page, until, quiet} = await crew(t);
  await page.evaluate(() => setView('docs'));
  await quiet();
  const under = [];
  d.on['/api/room'] = u => ({name: u.searchParams.get('name'), members: d.members, card: {}, leases: [], asks: [], tasks: [], pinned: [], entries: d.rooms.one, under});
  under.push('two');
  d.cards.two = {folder: 'one'};
  d.say('two', 'bob', 'card', {fields: {folder: 'one'}});
  await until(() => page.evaluate(() => /two/.test(document.querySelector('#docGraph').innerText)), 'two under one');
});

// The room's card edited in the docs, then another room picked: what was typed is the first room's.
test('a card field left for another room is written into its own', async t => {
  const {d, page, until, posts, go} = await crew(t);
  await go('two', 'second words'); // looked at before, it takes the first one's place at once
  await go('one', 'first words');
  d.cards.one = {note: 'old'};
  d.event({room: 'one'});
  await page.evaluate(() => setView('docs'));
  await page.locator('#card dd').getByText('old').dblclick();
  await page.locator('#card textarea').fill('new');
  await page.locator('nav').getByText('two', {exact: true}).click();
  await until(() => posts().length, 'the field saved');
  assert.deepEqual(posts()[0], {room: 'one', kind: 'card', body: {fields: {note: 'new'}}});
});

test('a card field the daemon refused stays typed', async t => {
  const {d, page, until, posts, go} = await crew(t);
  d.cards.one = {note: 'old'};
  d.event({room: 'one'});
  await page.evaluate(() => setView('docs'));
  await page.locator('#card dd').getByText('old').dblclick();
  await page.locator('#card textarea').fill('a long note');
  d.on['/api/post'] = () => [400, {error: 'not now'}];
  await page.keyboard.press('Enter');
  await page.locator('#err').getByText('not now').waitFor();
  d.event({room: 'one'}); // nor does the next event wipe it
  await until(() => d.seen.filter(x => x.includes('/api/room?')).length > 2, 'the room read again');
  assert.equal(await page.locator('#card textarea').inputValue(), 'a long note');
  delete d.on['/api/post'];
  await go('two', 'second words'); // the field is not the one in hand, so leaving its room says nothing to it: the page does
  await until(() => posts().filter(p => p.room === 'one' && p.body.fields.note === 'a long note').length === 2, 'saved on the way out');
});

const file = {name: 'log.txt', mimeType: 'text/plain', buffer: Buffer.from('abc')};

test('a message whose file is still going up lands in the room it was sent from, once', async t => {
  const {d, page, until, posts, go} = await crew(t);
  await page.locator('#fileInput').setInputFiles(file);
  await page.locator('#text').pressSequentially('for one');
  d.hold('/api/blob');
  await page.keyboard.press('Enter');
  await until(() => d.seen.some(x => x.includes('/api/blob')), 'the file sent');
  await page.keyboard.press('Enter');
  await go('two', 'second words');
  d.release('/api/blob');
  await until(() => posts().length, 'the message sent');
  await page.waitForTimeout(150);
  assert.deepEqual(posts().map(p => [p.room, p.body.text, p.body.files.length]), [['one', 'for one', 1]]);
  assert.equal(await page.locator('#text').innerText(), '');
});

test('a file that gets no answer is said in the page\'s own words, and stays in the box', async t => {
  const {d, page, posts} = await crew(t);
  await page.route('**/api/blob?*', r => r.abort());
  await page.locator('#fileInput').setInputFiles({name: 'log.txt', mimeType: 'text/plain', buffer: Buffer.from('log')});
  await page.locator('#text').pressSequentially('the log');
  await page.keyboard.press('Enter');
  await page.locator('#err').getByText('Crew is not answering, reconnecting…').waitFor();
  assert.deepEqual(posts(), []);
  assert.equal(await page.locator('#text .file').count(), 1);
  // Its session ended meanwhile: the page is its login, as with any word sent, and the words wait.
  await page.unroute('**/api/blob?*');
  d.on['/api/blob'] = () => [401, 'signed out'];
  await page.evaluate(() => { window.old = true; });
  await page.keyboard.press('Enter');
  await page.waitForFunction(() => !window.old);
});

test('a message not taken comes back to the box, before what is typed since', async t => {
  const {d, page, until} = await crew(t);
  d.on['/api/post'] = () => [500, {error: 'disk full'}];
  d.hold('/api/post');
  await page.locator('#text').pressSequentially('unsent');
  await page.keyboard.press('Enter');
  await until(() => d.seen.some(x => x.includes('/api/post')), 'the message sent');
  await page.locator('#text').pressSequentially('next');
  d.release('/api/post');
  await page.locator('#err').getByText('disk full').waitFor();
  assert.equal(await page.evaluate(() => mainBox.text.value), 'unsent\nnext');
});

test('a thread sends a message once and keeps what is typed next', async t => {
  const {d, page, until, posts} = await crew(t);
  await page.evaluate(id => openThread(id), d.rooms.one[0].id);
  await page.locator('#threadLog').getByText('first words').waitFor();
  d.hold('/api/post');
  await page.locator('#threadText').pressSequentially('reply');
  await page.keyboard.press('Enter');
  await until(() => d.seen.some(x => x.includes('/api/post')), 'the reply sent');
  await page.keyboard.press('Enter');
  await page.locator('#threadText').pressSequentially('more');
  d.release('/api/post');
  await page.locator('#threadLog').getByText('reply').first().waitFor();
  assert.deepEqual(posts().map(p => p.body.text), ['reply']);
  assert.equal(await page.evaluate(() => threadBox.text.value), 'more');
});

test('a question is answered from the box, its file in its thread', async t => {
  const {d, page, until, posts} = await crew(t);
  const q = d.say('one', 'ann', 'ask', {text: 'go on?', to: ['me']});
  await page.locator('#pins').getByText('go on?').or(page.locator('#pins .pin')).first().waitFor();
  await page.evaluate(id => answerIn({id, from: 'ann'}), q.id);
  await page.locator('#fileInput').setInputFiles(file);
  await page.locator('#text').pressSequentially('yes');
  await page.keyboard.press('Enter');
  await until(() => posts().length > 1, 'both sent');
  assert.deepEqual(posts().map(p => [p.room, p.kind, p.body.text]), [['one', 'msg', ''], ['one', 'answer', 'yes']]);
  await until(() => page.evaluate(() => !answering && !mainBox.text.value), 'the box free again');
});

test('an address that does not decode opens Crew, not a blank page', async t => {
  const {page} = await crew(t, {path: '/#100%'});
  await page.locator('nav').getByText('one', {exact: true}).waitFor();
  assert.deepEqual(page.errors, []);
});

test('the search shows what was asked last, whichever answer comes last', async t => {
  const {d, page, until} = await crew(t);
  const id = d.rooms.one[0].id, hit = {id, at: id, depth: 1};
  d.on['/api/search'] = u => u.searchParams.get('q') === 'first' ? [hit] : [hit, hit, hit];
  await page.locator('#searchBtn').click();
  d.hold('/api/search');
  await page.evaluate(() => { runFind('f'); });
  await until(() => d.seen.some(x => x.includes('q=f')), 'asked');
  await page.evaluate(() => { runFind('first'); });
  await until(() => d.seen.some(x => x.includes('q=first')), 'asked again');
  d.release('/api/search', true);
  await until(() => page.evaluate(() => !!$('#headMode .findN')?.textContent), 'counted');
  await page.waitForTimeout(150);
  assert.equal(await page.locator('#headMode .findN').textContent(), '1 / 1');
  assert.equal(await page.locator('#headMode').getByRole('status').textContent(), '1 / 1'); // said to a reader too
});

test('a link made as its room is left is not shown as the next room\'s', async t => {
  const {d, page, until, go} = await crew(t);
  d.on['/api/share'] = () => ({room: 'one', until: Date.now() + 36e5, urls: ['http://192.168.0.2/s/secret-of-one'], seeing: 0});
  await page.evaluate(() => askLink(false));
  d.hold('/api/share');
  await page.locator('#headMode button.go').click();
  await until(() => d.seen.some(x => x.includes('/api/share') && !x.includes('shares')), 'asked');
  await go('two', 'second words');
  d.release('/api/share');
  await page.waitForTimeout(200);
  assert.equal(await page.evaluate(() => headMode + '|' + JSON.stringify(linksKnown['two\nshare'] || null)), '|null');
});

// A daemon that came back with a newer page: the page is taken once nothing typed is lost by it.
test('a new page waits for what is typed: a draft in the box not in use, a password', async t => {
  const {d, page, until, go} = await crew(t);
  const stale = async () => {
    await page.evaluate(() => { window.here = true; $('#err').textContent = ''; pageStale = true; refresh(); });
    await until(() => page.evaluate(() => !window.here || !!$('#err').textContent).catch(() => false), 'a word on the new page');
    return page.evaluate(() => !!window.here);
  };
  await page.locator('#text').pressSequentially('a draft');
  await page.evaluate(id => openThread(id), d.rooms.one[0].id);
  await page.locator('#threadLog').getByText('first words').waitFor();
  assert.equal(await stale(), true);
  assert.equal(await page.evaluate(() => mainBox.text.value), 'a draft');
  await page.evaluate(() => { clearBox(mainBox); go(SETTINGS); });
  await page.locator('.setTabs button[data-k=signin]').click();
  await page.locator('.pwForm input[type=password]').first().fill('a new password');
  await page.locator('.pwForm input').first().focus();
  assert.equal(await stale(), true);
  await page.locator('.pwForm input[type=password]').first().fill('');
  await page.evaluate(() => document.activeElement.blur());
  assert.equal(await stale(), false); // nothing typed: the new page is taken
});

test('events come again after a proxy answered for a daemon that was restarting', async t => {
  const {d, page, until} = await crew(t);
  d.on['/api/watch'] = () => [502, {error: 'bad gateway'}];
  for (const w of d.watches) w.end();
  await until(() => d.seen.filter(x => x.includes('/api/watch')).length > 1, 'the stream asked again');
  await page.waitForTimeout(300);
  delete d.on['/api/watch'];
  for (let i = 0; i < 200 && !d.watches.size; i++) await page.waitForTimeout(50);
  assert.equal(d.watches.size, 1);
  d.say('one', 'ann', 'msg', {text: 'after the restart'});
  await page.locator('#log').getByText('after the restart').waitFor();
});

test('a stream of events does not hold the page back', async t => {
  const {d, page} = await crew(t);
  let n = 0;
  const stream = setInterval(() => d.say('one', 'ann', 'msg', {text: 'word ' + ++n}), 80);
  t.after(() => clearInterval(stream));
  await page.locator('#log').getByText('word 3').first().waitFor();
});

test('a room whose answer is slower than its events is still drawn', async t => {
  const {d, page} = await crew(t);
  let n = 0;
  d.slow['/api/room'] = 500;
  const stream = setInterval(() => d.say('one', 'ann', 'msg', {text: 'word ' + ++n}), 300);
  t.after(() => clearInterval(stream));
  await page.locator('#log').getByText('word 3').first().waitFor();
});

// Every event in the open room brought its 300 entries again, tens of KB on a phone's line: the page says which reading
// it has, and gets those entries as runs of it, [from, how many].
test('a room read again brings what is new, and the page puts it together', async t => {
  const {d, page, until, go} = await crew(t);
  const given = {}, whole = new Set(), es = () => d.rooms.one;
  let readings = 0; // whole: what came whole, once or twice: two readings may be under way from one had
  d.on['/api/room'] = u => {
    const name = u.searchParams.get('name'), all = d.rooms[name].slice(-+u.searchParams.get('limit')), had = given[u.searchParams.get('had')] || [];
    const entries = [];
    for (const v of all.map(v => JSON.stringify(v))) {
      const i = had.indexOf(v), run = entries.at(-1);
      if (i < 0) { entries.push(JSON.parse(v)); whole.add(JSON.parse(v).body.text); } else if (Array.isArray(run) && run[0] + run[1] === i) run[1]++; else entries.push([i, 1]);
    }
    const reading = 'r' + ++readings;
    given[reading] = all.map(v => JSON.stringify(v));
    return {name, members: d.members, card: {}, leases: [], asks: [], tasks: [], pinned: [], entries, reading};
  };
  const shown = () => until(() => page.evaluate(es => JSON.stringify(lastSt.entries) === es, JSON.stringify(es())), 'the feed as the daemon has it');
  for (let i = 0; i < 5; i++) d.say('one', 'ann', 'msg', {text: 'word ' + i});
  await shown();
  whole.clear();
  d.say('one', 'bob', 'msg', {text: 'new here'});
  await page.locator('#log').getByText('new here').waitFor();
  await shown();
  assert.deepEqual([...whole], ['new here']);
  es()[2] = {...es()[2], from: 'bob'}; // an old one reads otherwise now
  d.say('one', 'ann', 'msg', {text: 'newer'});
  await shown();
  assert.deepEqual([...whole], ['new here', 'word 1', 'newer']);
  await go('two', 'second words'); // left and looked at again, it still has its reading
  d.say('one', 'ann', 'msg', {text: 'meanwhile'});
  await go('one', 'meanwhile');
  await shown();
  assert.deepEqual([...whole].slice(3), ['second words', 'meanwhile']);
  for (const k in given) delete given[k]; // a daemon started again knows none of them
  d.say('one', 'ann', 'msg', {text: 'after it'});
  await shown();
  assert.deepEqual(page.errors, []);
});

// The room left stays on the page till the next one comes: seconds on a slow network. Its × took the agent out of the
// room opened, its pin and its thread went there too.
test('the room left does nothing in the one still on its way', async t => {
  const {d, page, until, go} = await crew(t);
  d.on['/api/leave'] = () => ({});
  const inSight = () => page.evaluate(() => [$('.icon.kick'), $('#log li .copy')].map(b => { const r = b.getBoundingClientRect(); return b.contains(document.elementFromPoint(r.x + r.width / 2, r.y + r.height / 2)); }));
  await page.locator('#log').getByText('first words').hover();
  assert.deepEqual(await inSight(), [true, true]);
  d.hold('/api/room');
  await go('two');
  await until(() => d.seen.some(x => x.startsWith('GET /api/room?') && x.endsWith('two')), 'the next room asked');
  assert.equal(await page.locator('#log').getByText('first words').count(), 1);
  assert.deepEqual(await inSight(), [false, false]);
  d.release('/api/room');
  await page.locator('#log').getByText('second words').hover();
  assert.deepEqual(await inSight(), [true, true]);
});

test("hundreds of rooms counted leave the list's buttons in the column", async t => {
  const {page} = await crew(t, {locale: 'ru-RU'});
  const over = n => page.evaluate(n => {
    $('#roomTabs').hidden = false;
    for (const c of document.querySelectorAll('#roomTabs .count')) c.textContent = n;
    const edge = $('#roomsSec').getBoundingClientRect().right;
    return [...document.querySelectorAll('#roomsSec h3 button')].filter(b => b.getBoundingClientRect().right > edge - 8).map(b => b.ariaLabel);
  }, n);
  await page.locator('nav').getByText('two', {exact: true}).waitFor();
  for (const n of [45, 180, 1003]) assert.deepEqual(await over(n), [], n + ' rooms');
});

test('a room picked again is one step of Back, not two', async t => {
  const {page, go} = await crew(t);
  await go('two', 'second words');
  await go('two', 'second words');
  await page.goBack();
  await page.locator('#log').getByText('first words').waitFor();
});

test('the rooms and the room show what was read last, not what came last', async t => {
  const {d, page, until} = await crew(t);
  const asked = p => d.seen.filter(x => x.startsWith('GET ' + p)).length;
  for (const p of ['/api/rooms', '/api/room']) d.hold(p);
  for (const text of ['old', 'new']) {
    const was = asked('/api/room');
    d.rooms['only-' + text] = [];
    d.rooms.one.push(entry('one', 'ann', 'msg', {text: text + ' words'}, 0));
    await page.evaluate(() => { loadRooms(); loadRoom(); });
    await until(() => asked('/api/room') > was + 1, text + ' asked, the rooms and the room');
    if (text === 'old') delete d.rooms['only-old'];
  }
  for (const p of ['/api/rooms', '/api/room']) d.release(p, true);
  await page.locator('#log').getByText('new words').waitFor();
  await page.waitForTimeout(300);
  assert.equal(await page.locator('nav').getByText('only-new', {exact: true}).count(), 1);
  assert.equal(await page.evaluate(() => lastSt.entries.at(-1).body.text), 'new words'); // the state, not the feed: that one waits for its scroll to end
});

test('a room not read for a moment is read again', async t => {
  const {d, page, until} = await crew(t);
  d.on['/api/room'] = () => [500, {error: 'a hiccup'}];
  d.say('one', 'ann', 'msg', {text: 'missed words'});
  await page.locator('#err').getByText('a hiccup').waitFor();
  delete d.on['/api/room'];
  d.say('two', 'bob', 'msg', {text: 'elsewhere'});
  await page.locator('#log').getByText('missed words').waitFor();
});

// The feed reads a room's newest 300: a question still open and a pin may stand further back.
test('a question and a pin older than the feed are in reach', async t => {
  const {d, page, until, posts, go} = await crew(t);
  const talk = d.rooms.two, q = entry('two', 'ann', 'ask', {text: 'an old question?', to: ['me'], options: ['yes', 'no']}, 90);
  talk.unshift(q, entry('two', 'bob', 'msg', {text: 'a pinned word'}, 89));
  for (let i = 0; i < 310; i++) talk.push(entry('two', 'bob', 'msg', {text: 'talk ' + i}, 60));
  d.pinned.two = [{id: talk[1].id, from: 'bob', kind: 'msg', ts: talk[1].ts, text: 'a pinned word'}];
  await go('two', 'talk 309');
  await page.locator('#pinbar').click();
  await page.locator('#threadLog').getByText('a pinned word').waitFor();
  await page.evaluate(() => closeThread());
  await page.locator('#pins button.who').click();
  await page.locator('#threadLog').getByText('an old question?').waitFor();
  await page.evaluate(() => closeThread());
  await page.locator('#pins').getByText('yes', {exact: true}).click();
  await until(() => posts().length, 'answered');
  assert.deepEqual(posts()[0], {room: 'two', kind: 'answer', body: {ask: q.id, text: 'yes'}});
  await page.locator('#pins').waitFor({state: 'hidden'});
});

test('a question answered by a press is answered once', async t => {
  const {d, page, until, posts} = await crew(t);
  d.say('one', 'ann', 'ask', {text: 'go on?', to: ['me'], options: ['yes', 'no']});
  const yes = page.locator('#pins').getByText('yes', {exact: true});
  await yes.waitFor();
  d.hold('/api/post');
  await yes.dblclick();
  await until(() => d.seen.some(x => x.includes('/api/post')), 'answered');
  await page.waitForTimeout(100);
  d.release('/api/post');
  await until(() => posts().length, 'answered');
  await page.waitForTimeout(150);
  assert.equal(posts().length, 1);
});

test('a message of thousands of > is words, not a page that dies', async t => {
  const {d, page} = await crew(t);
  d.say('one', 'ann', 'msg', {text: '>'.repeat(5000) + ' deep words'});
  await page.locator('#log').getByText('deep words').waitFor();
});

// What was after such a line showed as code to its end, its own first words nowhere; the same in Go, Mentions.
test('a line that only begins with code opens no block, and no word of a block or a table is lost', async t => {
  const {page} = await crew(t);
  const shown = text => page.evaluate(s => { const e = document.createElement('div'); e.append(md(s)); return [e.textContent, e.querySelectorAll('pre').length, e.querySelectorAll('.mention').length]; }, text);
  assert.deepEqual(await shown('```npm test``` passed\n@ann look'), ['npm test passed@ann look', 0, 1]);
  assert.deepEqual(await shown('```SELECT 1\nFROM t\n```\n@ann'), ['SELECT 1\nFROM t@ann', 1, 1]);
  assert.deepEqual((await shown('````md\n```js\nx\n```\n````\n@ann')).slice(1), [1, 1]);
  assert.match((await shown('| cmd | note |\n|---|---|\n| a | b | said |'))[0], /b \| said/);
  const ms = await page.evaluate(() => { const t0 = performance.now(); md('| a |\n|-' + ' '.repeat(64000) + 'x'); return performance.now() - t0; });
  assert.ok(ms < 500, `64 KB of blanks under a table's head took ${Math.round(ms)} ms`);
});

// Such a name every plain object already has: the feed took it for an earlier report and drew nothing at all.
test('a loop named constructor is drawn as any', async t => {
  const {d, page} = await crew(t);
  d.members.push({name: 'constructor', kind: 'loop'});
  for (const text of ['one', 'two']) d.say('one', 'constructor', 'msg', {text: 'report ' + text});
  await page.locator('#log').getByText('report two').first().waitFor();
  assert.deepEqual(page.errors, []);
});

test('a long quote is cut between characters', async t => {
  const {d, page} = await crew(t);
  const v = d.say('one', 'ann', 'msg', {text: 'x'.repeat(999) + '😀😀'});
  await page.locator(`#log li[data-id="${v.id}"]`).waitFor();
  const quote = await page.evaluate(async v => { await replyTo(v, v.body.text); return document.querySelector('.qt').textContent; }, v);
  assert.equal(quote, 'x'.repeat(999) + '…');
});

test('a table keeps the | written as \\| in its cell', async t => {
  const {d, page} = await crew(t);
  d.say('one', 'ann', 'msg', {text: '| cmd | what |\n|---|---|\n| `ls \\| wc` | counts |'});
  await page.locator('#log td').first().waitFor();
  assert.deepEqual(await page.locator('#log td').allTextContents(), ['ls | wc', 'counts']);
});

// «Take ann out?» asked in one room and left open on the way to another: its button would act there.
test('a question asked over a button goes with its room', async t => {
  const {d, page, go} = await crew(t);
  await go('two', 'second words');
  await page.evaluate(() => sure($('#archiveBtn'), 'sure?', null, 'yes', () => post('archive', {})));
  await page.locator('#sure').waitFor();
  await page.goBack();
  await page.locator('#log').getByText('first words').waitFor();
  await page.locator('#sure').waitFor({state: 'hidden'});
});

test('a room that failed to open opens with the next refresh', async t => {
  const {d, page, go} = await crew(t);
  d.on['/api/room'] = () => [500, {error: 'a hiccup'}];
  await go('two');
  await page.locator('#err').getByText('a hiccup').waitFor();
  delete d.on['/api/room'];
  d.say('one', 'ann', 'msg', {text: 'elsewhere'});
  await page.locator('#log').getByText('second words').waitFor();
});

test('another room opens on its newest pin', async t => {
  const {d, page, go} = await crew(t);
  for (const name of ['one', 'two']) {
    const [a, b] = [1, 2].map(i => entry(name, 'bob', 'msg', {text: `${name} pin ${i}`}, 9 - i));
    d.rooms[name].push(a, b);
    d.pinned[name] = [a, b].map(v => ({id: v.id, from: v.from, kind: v.kind, ts: v.ts, text: v.body.text}));
  }
  d.event({room: 'one'});
  await page.locator('#pinbar').getByText('one pin 2').click();
  await page.locator('#pinbar').getByText('one pin 1').waitFor();
  await go('two', 'second words');
  await page.locator('#pinbar').getByText('two pin').waitFor();
  assert.match(await page.locator('#pinbar').innerText(), /two pin 2/);
});

test('a person who is no agent is not called inactive', async t => {
  const {d, page} = await crew(t);
  d.members.push({name: 'carl', kind: 'human'});
  d.say('one', 'carl', 'msg', {text: 'a guest here'});
  await page.locator('#log li.msg[data-from=carl] .av').hover();
  await page.waitForTimeout(600);
  assert.equal(await page.locator('#tip.on').count(), 0);
  await page.locator('#log li.msg[data-from=ann] .av').hover();
  await page.locator('#tip.on').getByText('Inactive', {exact: false}).waitFor();
});

// Each event draws the panel and Home anew: the keyboard stays on what it was on.
test('an event leaves the keyboard where it is', async t => {
  const {d, page, until, go} = await crew(t);
  const on = () => page.evaluate(() => { const a = document.activeElement; return a.getAttribute('aria-label') || a.textContent; });
  const kick = page.locator('#people [aria-label$=": bob"]');
  await kick.focus();
  const was = await on();
  d.say('one', 'ann', 'msg', {text: 'an event'});
  await page.locator('#log').getByText('an event').waitFor();
  await page.waitForTimeout(100);
  assert.equal(await on(), was);
  d.on['/api/loops'] = () => [{name: 'ann', room: 'one', cmd: ['look', 'https://x.test/a'], every: '5m'}];
  await go('');
  const tile = page.locator('#homePage .loopTile'), span = page.locator('#homePage .seg button').last();
  await span.focus();
  await page.keyboard.press('Enter');
  await page.waitForTimeout(100);
  assert.equal(await on(), await span.textContent());
  await tile.focus();
  const n = d.seen.filter(x => x.includes('/api/rooms')).length;
  d.say('two', 'bob', 'msg', {text: 'another event'});
  await until(() => d.seen.filter(x => x.includes('/api/rooms')).length > n, 'read again');
  await page.waitForTimeout(150);
  assert.equal(await tile.evaluate(x => x === document.activeElement), true);
});

test('every button of a room has a name to be read out', async t => {
  const {page} = await crew(t);
  const bare = () => page.evaluate(() => [...document.querySelectorAll('button, [role=button]')].filter(b => b.checkVisibility() && !b.closest('[aria-hidden=true]') && !(b.getAttribute('aria-label') || b.textContent.trim())).map(b => b.id || b.className));
  assert.deepEqual(await bare(), []);
});

// A name people see may begin another's: the longer one is meant.
test('a mention goes to the one named in full', async t => {
  const {d, page, until, posts} = await crew(t);
  Object.assign(d.people.ann, {display: 'Anna'});
  Object.assign(d.people.bob, {display: 'Anna Maria'});
  d.event({kind: 'person'});
  await page.reload();
  await page.locator('#log').getByText('first words').waitFor();
  await page.locator('#text').pressSequentially('@Anna Maria look');
  await page.keyboard.press('Enter');
  await until(() => posts().length, 'sent');
  assert.equal(posts()[0].body.text, '@bob look');
});

// A phone's keyboard writes the name after an @ small: suggested so, it tagged no one, and another read the message.
test('a mention by name reaches its person in small letters too, a handle its own', async t => {
  const {d, page, until, posts} = await crew(t);
  Object.assign(d.people.ann, {display: 'Bob'}); // the name of one is the handle of another
  Object.assign(d.people.bob, {display: 'Вера'});
  await page.reload();
  await page.locator('#log').getByText('first words').waitFor();
  await page.locator('#text').pressSequentially('@вера, ask @bob and @Bob please');
  await page.keyboard.press('Enter');
  await until(() => posts().length, 'sent');
  assert.equal(posts()[0].body.text, '@bob, ask @bob and @ann please');
});

// The room is read again at every event: its name gave way to the room's id each time, and stayed so with the daemon down.
test("an open room's name stays as events come, and while the daemon does not answer", async t => {
  const {d, page, until, go} = await crew(t);
  const id = 'f7ed7c23591b';
  d.rooms[id] = [entry(id, 'ann', 'msg', {text: 'in the third'})];
  d.cards[id] = {topic: 'Landing page'};
  d.event({room: id});
  await page.locator('nav').getByText('Landing page').waitFor();
  await page.evaluate(() => { window.names = []; new MutationObserver(() => names.push($('#title').innerText)).observe($('#title'), {childList: true}); });
  await go(id, 'in the third');
  d.say(id, 'ann', 'msg', {text: 'one more'});
  await page.locator('#log').getByText('one more').waitFor();
  d.on['/api/room'] = () => [500, {error: 'not now'}];
  d.event({room: id});
  await page.locator('#err').getByText('not now').waitFor();
  assert.deepEqual([...new Set(await page.evaluate(() => names))], ['Landing page']);
});

test("the number of a room opened by its title is not shown, a ticket's key is", async t => {
  const {d, page, until, go} = await crew(t), id = 'f7ed7c23591b', nodes = () => page.locator('#docGraph').innerText().then(x => x.split(/\n+/));
  d.rooms[id] = [entry(id, 'ann', 'msg', {text: 'in the third'})];
  d.cards[id] = {topic: 'Landing page'};
  d.cards.two = {topic: 'The second'};
  d.event({room: id});
  await go(id, 'in the third');
  await page.getByRole('tab', {name: 'Docs'}).click();
  await until(async () => (await nodes()).includes('Landing page'), 'its scheme');
  assert.deepEqual(await nodes(), ['Landing page']);
  d.asks = [{id: 'a'.repeat(64), from: 'bob', room: id, ts: Date.now(), to: ['rasa'], text: 'Which one?'}];
  d.event({room: 'two'});
  await go('two', 'second words');
  await page.getByRole('tab', {name: 'Docs'}).click();
  await until(async () => (await nodes()).includes('The second'), "the ticket's");
  assert.deepEqual(await nodes(), ['two', 'The second']);
  await page.locator('#people').getByText('a question in «Landing page»').waitFor();
});

// It was put away and stood in the list as before, with no word why.
test('a room with a question to its human says it is put away once answered', async t => {
  const {d, page, until} = await crew(t), hint = page.locator('#headMode .hint');
  await page.locator('#archiveBtn').click();
  await hint.getByText('It leaves the list on all your devices').waitFor();
  await page.keyboard.press('Escape');
  d.asks = [{id: 'a'.repeat(64), from: 'bob', room: 'one', ts: Date.now(), to: ['rasa'], text: 'Which one?'}];
  d.event({room: 'one'});
  await until(() => page.evaluate(() => inbox.length === 1), 'the question');
  await page.locator('#archiveBtn').click();
  await hint.getByText('it leaves the list once you answer').waitFor();
});

test('the button to reply to picked words stays as other words come', async t => {
  const {d, page, until, go} = await crew(t);
  for (let i = 0; i < 60; i++) d.rooms.one.push(entry('one', 'ann', 'msg', {text: 'line ' + i}));
  await go('two', 'second words');
  await go('one', 'line 59');
  await until(async () => { await page.evaluate(() => { log.scrollTop = 0; }); return page.locator('#down').isVisible(); }, 'reading back: what comes moves nothing'); // over again: the room's drawing may still take the feed to its end
  await page.locator('#log .text p').filter({hasText: 'line 3'}).first().dblclick({position: {x: 10, y: 8}});
  await page.locator('#quoteBtn').waitFor();
  d.say('one', 'ann', 'msg', {text: 'one more'});
  await page.locator('#log').getByText('one more').waitFor({state: 'attached'});
  assert.ok(await page.locator('#quoteBtn').isVisible());
});

// The box of the thread took the keys, and Enter, which goes to the next find, went nowhere from there on.
for (const width of [1300, 390]) test('the search goes on through a thread, its words lit there, ' + width + ' wide', async t => {
  const {d, page, until, go} = await crew(t, {viewport: {width, height: 850}});
  const [root] = d.rooms.one, said = [];
  for (let i = 0; i < 40; i++) said.push(entry('one', 'ann', 'msg', {text: i === 5 ? 'a needle in the thread' : 'line ' + i, thread: root.id}));
  d.rooms.one.push(entry('one', 'bob', 'msg', {text: 'a needle in the feed'}), ...said);
  d.on['/api/search'] = () => [said[5], d.rooms.one[1]].map(({id}) => ({id, at: id, depth: 1}));
  await go('two', 'second words');
  await go('one', 'first words');
  await page.locator('#searchBtn').click();
  await page.keyboard.type('needle');
  const lit = () => page.evaluate(() => { const r = [...CSS.highlights?.get('findOn') || []][0], b = r?.getBoundingClientRect(), p = r?.startContainer.parentElement.closest('ol, ul')?.getBoundingClientRect(); return r ? [r.startContainer.data, b.top >= p.top && b.bottom <= p.bottom] : []; });
  await until(async () => (await lit())[1], 'the thread open at the find');
  assert.deepEqual(await lit(), ['a needle in the thread', true]);
  await page.keyboard.press('Enter');
  await until(async () => (await lit())[0] === 'a needle in the feed', 'on to the feed');
  assert.equal(await page.locator('#threadPane').isVisible(), width > 1100); // on a phone it would lie over the find
});

// It stood in the field as if saved, and Enter once more, with nothing changed, asked for nothing.
test('a name the daemon refused is marked, and Enter tries it again', async t => {
  const {d, page, until, go} = await crew(t), asked = () => d.sent.filter(x => x.path === '/api/people').map(x => x.body.display);
  await go('-/settings');
  const name = page.getByRole('textbox', {name: 'Name', exact: true});
  d.on['/api/people'] = b => b.name ? [500, {error: 'disk is full'}] : d.people;
  await name.fill('Rasul');
  await name.press('Enter');
  await until(() => page.evaluate(() => $('#err').textContent === 'disk is full'), 'refused');
  assert.equal(await name.getAttribute('aria-invalid'), 'true');
  d.on['/api/people'] = () => d.people;
  await name.press('Enter');
  await until(() => asked().length === 2, 'asked again');
  await until(async () => await name.getAttribute('aria-invalid') === null, 'the mark gone');
  assert.deepEqual(asked(), ['Rasul', 'Rasul']);
});

// The page's own copy of the rights kept what was refused, and the next click on any other rule sent it along.
test('a right the daemon refused does not go with the next one', async t => {
  const {d, page, until, go} = await crew(t), got = {card: {}, lease: {stand: ['builder']}, skill: {}}, asked = () => d.sent.filter(x => x.path === '/api/rights').map(x => x.body);
  d.on['/api/flow'] = () => ({track: [{step: 'ai', label: {en: 'Audit'}}], pipeline: [], plugins: [{name: 'p', roles: ['auditor'], words: [], resources: [], skills: [], settings: []}], card: []});
  d.on['/api/rights'] = () => got;
  await page.reload();
  await page.getByText('first words').waitFor();
  await go('-/settings');
  await page.locator('.setTabs button[data-k=rights]').click();
  const add = page.locator('#settingsPage .rrow').filter({has: page.getByPlaceholder('resource')});
  await add.getByPlaceholder('resource').fill('printer');
  await add.locator('.rchip').first().click();
  d.on['/api/rights'] = () => [500, {error: 'disk is full'}];
  await add.locator('.addBtn').click();
  await until(() => page.evaluate(() => $('#err').textContent === 'disk is full'), 'refused');
  await page.locator('#settingsPage .sdrop:not(.none)').first().click();
  await page.locator('button.go').getByText('Remove').click();
  await until(() => asked().length === 2, 'the drop asked');
  d.on['/api/rights'] = () => got;
  await page.locator('#settingsPage .rchip').first().click();
  await until(() => asked().length === 3, 'the next right');
  assert.deepEqual(asked()[2], {card: {ai: ['auditor']}, lease: {stand: ['builder']}, skill: {}});
});

// A message out of sight stands as a guess at its height: the way to a find ran by the guesses and ended off the screen.
test('a jump to a find lands on it', async t => {
  const {d, page, until, go} = await crew(t, {reducedMotion: 'no-preference'});
  for (let i = 0; i < 120; i++) d.rooms.one.push(entry('one', i % 3 ? 'ann' : 'bob', 'msg', {text: (i === 40 || i === 60 ? 'needle ' : '') + 'many words here '.repeat(i % 2 ? 60 : 1)}));
  await go('two', 'second words');
  await go('one', 'many words');
  await page.locator('#searchBtn').click();
  const lands = async n => {
    await until(() => page.evaluate(n => $('#headMode .findN')?.textContent === n, n), 'found ' + n);
    // At rest and in the middle: on a busy machine the feed is at rest before it sets off too.
    const off = () => page.evaluate(() => { const r = CSS.highlights.get('findOn').values().next().value.startContainer.parentElement.getBoundingClientRect(), l = log.getBoundingClientRect(); return Math.abs(r.top + r.height / 2 - l.top - log.clientHeight / 2); });
    await until(async () => await off() < 3 && (await new Promise(ok => setTimeout(ok, 250)), await off() < 3), n + ' in the middle, at rest');
  };
  d.on['/api/search'] = () => [61, 41].map(i => d.rooms.one[i].id).map(id => ({id, at: id, depth: 1}));
  await page.keyboard.type('needle');
  await lands('1 / 2');
  await page.keyboard.press('Enter');
  await lands('2 / 2');
});

test('a handle with a capital is suggested by its letters', async t => {
  const {d, page} = await crew(t);
  d.people.Zed = {gender: 'he', display: 'Boris'};
  await page.reload();
  await page.locator('#log').getByText('first words').waitFor();
  await page.locator('#text').pressSequentially('@Ze');
  await page.locator('#suggest').getByText('@Boris').waitFor();
});

// The phone's own bars are drawn in the theme-color that fits the system's theme: both take the picked one's.
test('the bars of the phone take the theme picked', async t => {
  const {page, go} = await crew(t);
  const bar = () => page.evaluate(() => [...document.querySelectorAll('meta[name=theme-color]')].find(m => matchMedia(m.media).matches).content);
  await page.emulateMedia({colorScheme: 'light'});
  assert.equal(await bar(), '#ffffff');
  await page.evaluate(() => localStorage.setItem('crew.theme', '"dark"'));
  await page.reload();
  await page.locator('#log').getByText('first words').waitFor();
  assert.equal(await bar(), '#151515');
  await go('-/settings');
  await page.locator('.mini.light').click();
  assert.equal(await bar(), '#ffffff');
  await page.emulateMedia({colorScheme: 'dark'});
  assert.equal(await bar(), '#ffffff');
  await page.locator('.mini.auto').click();
  assert.equal(await bar(), '#151515');
});

// The same person writes under another login on their other device: the feed took the edit made there for a line of its own.
test("a message edited on the writer's other device reads as edited", async t => {
  const {d, page, go} = await crew(t);
  d.on['/api/whoami'] = () => ({name: 'me', names: ['me', 'mine-too'], agents: ['ann', 'bob'], ui: d.ui});
  const v = d.say('two', 'me', 'msg', {text: 'with a typo'});
  d.say('two', 'mine-too', 'msg', {text: 'put right', edits: v.id});
  d.say('two', 'ann', 'msg', {text: 'not hers to edit', edits: v.id});
  await page.reload();
  await go('two', 'put right');
  assert.equal(await page.locator('#log li.msg').count(), 3);
  assert.equal(await page.locator('#log').getByText('with a typo').count(), 0);
  assert.equal(await page.locator(`#log li[data-id="${v.id}"]`).getByText('put right').count(), 1);
});

// Reading back, the feed keeps its place by what came above it; left for another room meanwhile, it moved that one instead.
test('a room opened while the last one was being read further back opens at its newest', async t => {
  const {d, page, until, go} = await crew(t);
  d.rooms.one = Array.from({length: 700}, (_, i) => entry('one', i % 2 ? 'ann' : 'bob', 'msg', {text: 'line ' + i + ' of one'}, 900 - i));
  d.rooms.two = Array.from({length: 80}, (_, i) => entry('two', 'me', 'msg', {text: 'line ' + i + ' of two'}, 900 - i)); // no faces: each, as it loaded, put the feed right again
  await page.reload();
  await go('two', 'line 79 of two'); // seen before: it shows at once, from what is here
  await go('one', 'line 699 of one');
  d.hold('/api/room');
  await until(async () => { if (d.seen.some(x => x.includes('limit=600'))) return true; await page.evaluate(() => { log.scrollTop = 0; }); }, 'read further back'); // a feed still settling at its newest takes the reader back there once
  await page.evaluate(() => go('two'));
  await page.getByText('line 79 of two').waitFor();
  await page.waitForTimeout(300);
  assert.ok(await page.evaluate(() => log.scrollHeight - log.scrollTop - log.clientHeight) < 8, 'at its newest');
});

// Each tab kept its own marks and wrote them over the others': a room read in one stood unread in the next, and again
// after a reload in the first; a room pinned in one was let go by the other's next pin.
test('what one tab read and pinned holds in the others', async t => {
  const {d, page, until} = await crew(t);
  d.rooms.three = [entry('three', 'ann', 'msg', {text: 'third words'}, 7)];
  const other = await page.context().newPage(), row = (p, n) => p.locator(`nav li[data-room="${n}"]`);
  await other.goto(d.url + '/two');
  await other.locator('#log').getByText('second words').waitFor();
  d.say('one', 'ann', 'msg', {text: 'more for the first'});
  await page.locator('#log').getByText('more for the first').waitFor();
  await until(() => other.evaluate(() => allRooms.find(r => r.name === 'one')?.entries === 2), 'the other tab heard it');
  await until(async () => !await row(other, 'one').locator('.badge').count(), 'read in the other tab');
  await other.evaluate(() => { const theirs = {...seen, one: 9}; prefs.set('seen', seen); dispatchEvent(new StorageEvent('storage', {key: 'crew.seen', newValue: JSON.stringify(theirs)})); });
  assert.equal(await other.evaluate(() => seen.one), 9, 'read there, though this tab wrote its own marks since');
  const pin = async (p, n) => { await row(p, n).hover(); await row(p, n).locator('.roomActs button').first().click(); };
  await pin(page, 'one');
  await pin(other, 'two');
  await until(() => page.evaluate(() => JSON.stringify(pinned) === '["one","two"]'), 'both pinned');
  await until(() => other.evaluate(() => new Promise(ok => { let n = 0; addEventListener('storage', () => n++); setTimeout(() => ok(!n), 500); })), 'the tabs rest');
});

// The agents' contexts move at every poll while they work: the whole list and the room's panel were drawn anew for each.
test('a context that fills moves its bar and draws nothing anew', async t => {
  const {d, page, quiet} = await crew(t);
  d.members[1].listening = true;
  d.event({room: 'one'});
  await page.locator('#people .person:not(.off)').getByText('ann').first().waitFor();
  await quiet();
  let tokens = 1000;
  d.on['/api/busy'] = () => ({busy: {ann: Date.now()}, doing: {}, ctx: {ann: {tokens, window: 10000}}, listening: ['ann'], seen: {}, asking: null});
  const bar = () => page.evaluate(() => document.querySelector('#people .ctxbar')?.style.getPropertyValue('--p'));
  await page.evaluate(() => showBusy());
  assert.equal(await bar(), '10');
  await quiet(); // ann began to listen with that answer, and the room is read once for it
  await page.evaluate(() => { window.was = [document.querySelector('nav li[data-room]'), document.querySelector('#people li')]; });
  tokens = 5000;
  await page.evaluate(() => showBusy());
  assert.equal(await bar(), '50');
  assert.deepEqual(await page.evaluate(() => window.was.map(x => x.isConnected)), [true, true]);
});

// Neither is told by an event of the room looked at: its people stood as they were for up to half a minute.
test('the room shows at once who asks in another room, and who began to listen', async t => {
  const {d, page, until} = await crew(t);
  const people = () => page.evaluate(() => [...document.querySelectorAll('#people li.person[data-who]')].map(li => li.dataset.who + (li.classList.contains('off') ? ' off' : '')));
  await until(async () => (await people()).length === 3, 'the people drawn');
  assert.deepEqual(await people(), ['me', 'ann off', 'bob off']);
  await page.evaluate(() => showBusy());
  d.members[2].listening = true;
  d.on['/api/busy'] = () => ({busy: {}, doing: {}, ctx: {}, listening: ['bob'], seen: {}, asking: null});
  await page.evaluate(() => showBusy());
  await until(async () => (await people()).join() === 'me,bob,ann off', 'bob listening');
  d.members[1].listening = true;
  d.on['/api/busy'] = () => ({busy: {}, doing: {}, ctx: {}, listening: ['ann', 'bob'], seen: {}, asking: null});
  await page.evaluate(() => showBusy());
  await until(async () => (await people()).join() === 'me,ann,bob', 'ann listening');
  d.members[2].listening = false; // the room read as bob, told a word, was between two waits: who listens is the same before and after
  d.event({room: 'one'});
  await until(async () => (await people()).join() === 'me,ann,bob off', 'bob between two waits');
  d.members[2].listening = true;
  await page.evaluate(() => showBusy());
  await until(async () => (await people()).join() === 'me,ann,bob', 'bob listening again');
  d.members[2].listening = false; // and gone at one look, back at the next: the same name is wrong twice, each way once
  d.on['/api/busy'] = () => ({busy: {}, doing: {}, ctx: {}, listening: ['ann'], seen: {}, asking: null});
  await page.evaluate(() => showBusy());
  await until(async () => (await people()).join() === 'me,ann,bob off', 'bob gone');
  d.members[2].listening = true;
  d.on['/api/busy'] = () => ({busy: {}, doing: {}, ctx: {}, listening: ['ann', 'bob'], seen: {}, asking: null});
  await page.evaluate(() => showBusy());
  await until(async () => (await people()).join() === 'me,ann,bob', 'bob back');
  const ask = entry('two', 'bob', 'ask', {text: 'which way?', to: ['me']}, 0);
  d.asks = [{id: ask.id, from: 'bob', room: 'two', ts: ask.ts, ...ask.body}];
  d.event(ask);
  await until(async () => (await people()).join() === 'me,bob,ann', 'bob asking');
});

// An agent is given its name as it joins, or renamed on another device: a page open by then showed its handle till a reload.
test('a name given while the page is open shows in its feed', async t => {
  const {d, page, until} = await crew(t);
  let people = 1;
  d.on['/api/busy'] = () => ({busy: {}, doing: {}, ctx: {}, listening: [], seen: {}, asking: null, people});
  await page.evaluate(async () => { await showBusy(); await loadPeople(); }); // the read the first answer may ask for is in too: Firefox sends it a moment later
  const reads = () => d.seen.filter(x => x === 'GET /api/people').length, was = reads();
  await page.evaluate(() => showBusy());
  assert.equal(reads(), was); // nothing changed, nothing asked
  d.people.ann = {gender: 'she', display: 'Клементина'};
  people = 2;
  d.on['/api/people'] = () => [500, {error: 'not now'}]; // nor is it given up at a failure
  await page.evaluate(() => showBusy());
  await until(() => reads() > was, 'the people asked for');
  delete d.on['/api/people'];
  await page.evaluate(() => showBusy());
  await page.locator('#log .who').getByText('Клементина').waitFor();
});

// Read far back once, a room brought all of it again with every event for as long as the tab lived.
test('a room read back and left is read from its newest 300 again', async t => {
  const {d, page, until, go} = await crew(t);
  d.rooms.one = Array.from({length: 700}, (_, i) => entry('one', 'ann', 'msg', {text: 'line ' + i + ' of one'}, 900 - i));
  await page.reload();
  await page.getByText('line 699 of one').waitFor();
  await until(() => page.evaluate(() => { if (!loadingOlder && lastSt.entries.length < 600) log.scrollTop = 0; return lastSt.entries.length === 600; }), 'read further back'); // a feed still settling at its newest takes the reader back there once
  await go('two', 'second words');
  await go('one', 'line 699 of one');
  await until(() => page.evaluate(() => lastSt.name === 'one' && lastSt.entries.length === 300), 'read anew');
  assert.match(d.seen.filter(x => x.includes('name=one')).at(-1), /limit=300&/);
});

// The page took the limit it had asked with for what it had, and asked no further back until something was said.
test('older entries that did not come are asked for at the next scroll up', async t => {
  const {d, page, until} = await crew(t);
  d.rooms.one = Array.from({length: 700}, (_, i) => entry('one', 'ann', 'msg', {text: 'line ' + i + ' of one'}, 900 - i));
  await page.reload();
  await page.getByText('line 699 of one').waitFor();
  d.on['/api/room'] = () => [500, {error: 'the disk is slow'}];
  const up = () => page.evaluate(() => { log.scrollTop = log.scrollTop < 40 ? 200 : 0; });
  await until(async () => { await up(); return (await page.locator('#err').textContent()).includes('the disk is slow'); }, 'told of');
  delete d.on['/api/room'];
  await until(async () => { await up(); return page.evaluate(() => lastSt.entries.length > 300); }, 'read further back');
});

// On a slow network each event sent for the list and the room anew beside the readings still on their way.
test('events read the page anew one reading at a time', async t => {
  const {d, page, until} = await crew(t);
  d.hold('/api/rooms');
  const asked = () => d.seen.filter(x => x.startsWith('GET /api/rooms')).length, was = asked();
  for (let i = 0; i < 4; i++) { d.event({room: 'two'}); await page.waitForTimeout(200); }
  assert.equal(asked(), was + 1);
  d.say('one', 'ann', 'msg', {text: 'said meanwhile'});
  d.release('/api/rooms');
  await page.locator('#log').getByText('said meanwhile').waitFor();
  await until(() => asked() === was + 2, 'read once more for all that came');
});

// Rows out of sight are not laid out; drawn anew with every event, they must stand as tall as they were.
test('a long list of rooms stays where it was scrolled as an event draws it anew', async t => {
  const {d, page, still} = await crew(t);
  for (let i = 0; i < 300; i++) d.rooms['TASK-' + i] = [entry('TASK-' + i, 'ann', 'msg', {text: 'x'}, 9)];
  for (let i = 0; i < 300; i += 2) d.cards['TASK-' + i] = {topic: 'a topic so long that its row takes a second line in the list ' + i};
  await page.reload();
  await page.locator('nav li[data-room="TASK-1"]').waitFor();
  for (let y = 600; y <= 4200; y += 600) await still(() => page.evaluate(y => { $('#roomsSec').scrollTop = y; return $('#roomsSec').scrollHeight; }, y));
  const at = () => page.evaluate(() => { const li = [...document.querySelectorAll('nav li[data-room]')].find(x => x.getBoundingClientRect().top > 300); return li.dataset.room + ' ' + Math.round(li.getBoundingClientRect().top); });
  const was = await still(at);
  await page.evaluate(() => { renderRooms(allRooms); renderRooms(allRooms); });
  await page.waitForTimeout(200);
  assert.equal(await still(at), was);
});

// A task at work shone by a background moved under its bar: the page counted its styles anew sixty times a second for
// as long as the task ran, in a window looked at. A band slid by transform is the screen's own work.
test('the shine of a task at work is moved by the screen, not drawn anew by the page', async t => {
  const {d, page} = await crew(t, {reducedMotion: 'no-preference'});
  d.on['/api/room'] = () => ({name: 'one', members: d.members, card: {}, leases: [], asks: [], pinned: [], entries: d.rooms.one,
    tasks: [{id: 't'.repeat(64), from: 'ann', state: 'working', title: 'a job', progress: '2/5', updated: Date.now()}]});
  await page.reload();
  await page.locator('.task.working .bar i').waitFor();
  const moved = await page.evaluate(() => document.getAnimations().filter(a => a.effect.target.matches('.task.working .bar i') && a.effect.getComputedTiming().iterations === Infinity)
    .map(a => Object.keys(a.effect.getKeyframes()[0]).filter(k => !['offset', 'computedOffset', 'easing', 'composite'].includes(k)).join()));
  assert.deepEqual(moved, ['transform']);
  await page.evaluate(() => document.body.classList.add('away')); // a window in the background holds it still
  assert.deepEqual(await page.evaluate(() => document.getAnimations().filter(a => a.effect.target.matches('.task.working .bar i')).map(a => getComputedStyle(a.effect.target, '::after').animationPlayState)), ['paused']);
});

// Its rows just drawn and not yet laid out, a folder slid open to a guess of its height and jumped to its own.
test('a folder slides open to the height it then has', async t => {
  const {d, page} = await crew(t);
  for (let i = 0; i < 6; i++) { d.rooms['TASK-' + i] = [entry('TASK-' + i, 'ann', 'msg', {text: 'x'}, 9)]; d.cards['TASK-' + i] = {topic: 'a topic so long that its row takes a second line in the list ' + i, folder: 'work'}; }
  await page.reload();
  await page.emulateMedia({reducedMotion: 'no-preference'});
  await page.locator('.folder summary').waitFor();
  await page.evaluate(() => { closed.work = true; prefs.set('closed', closed); });
  await page.reload();
  await page.locator('.folder summary').waitFor();
  const to = await page.evaluate(() => { document.querySelector('.folder summary').click(); return document.querySelector('.folder > ul').getAnimations().map(a => parseFloat(a.effect.getKeyframes().at(-1).height)).find(Boolean); });
  await page.waitForFunction(() => !document.querySelector('.folder > ul').getAnimations().length);
  assert.equal(Math.round(to), await page.evaluate(() => Math.round(document.querySelector('.folder > ul').getBoundingClientRect().height)));
});

test('the words searched for are lit after a letter that grows in lower case', async t => {
  const {d, page} = await crew(t);
  const v = d.say('one', 'ann', 'msg', {text: 'İİİ Go'});
  await page.locator('#log').getByText('İİİ Go').waitFor();
  d.on['/api/search'] = () => [{id: v.id, at: v.id, depth: 1}];
  await page.locator('#searchBtn').click();
  await page.evaluate(() => runFind('go'));
  assert.deepEqual(await page.evaluate(() => [...CSS.highlights.get('findOn')].map(String)), ['Go']);
});

// All the agents stopped at once at the usage limit, and the page showed them at rest.
test('an agent the usage limit stopped says so and till when, until that hour', async t => {
  const {d, page, until} = await crew(t);
  const line = () => page.locator('#people .person[data-who=ann] .acting').innerText();
  const till = Date.now() + 90, say = limits => { d.on['/api/busy'] = () => ({busy: {}, doing: {}, ctx: {}, listening: [], seen: {}, asking: null, limits}); };
  const rests = await line();
  say({ann: till + 864e5});
  await page.evaluate(() => showBusy());
  assert.match(await line(), /limit until/);
  say({ann: till});
  await until(async () => (await page.evaluate(() => showBusy()), await line()) === rests, 'the hour past');
});

// At every poll the line under the pointer got its title back, and the browser's own tip came up over Crew's.
test('what an agent does is said by one tip', async t => {
  const {d, page} = await crew(t);
  d.on['/api/busy'] = () => ({busy: {ann: Date.now()}, doing: {}, ctx: {}, listening: [], seen: {}, asking: {ann: {text: 'rm -rf build', at: Date.now()}}});
  await page.evaluate(() => showBusy());
  const line = page.locator('#people .person[data-who=ann] .acting');
  await line.hover();
  await page.evaluate(() => showBusy());
  assert.equal(await line.evaluate(n => n.title), '');
  assert.match(await line.getAttribute('data-tip'), /rm -rf build/);
});

test('a link leads where it says, whatever its words are', async t => {
  const {d, page} = await crew(t);
  d.rooms['SET-1'] = [entry('SET-1', 'ann', 'msg', {text: 'x'}, 9)];
  d.cards['SET-1'] = {topic: 'a task of its own'};
  await page.reload();
  await page.locator('nav').getByText('a task of its own').waitFor();
  d.say('one', 'ann', 'msg', {text: '[https://e.com/a](https://e.com/a?comment=5) and [the merge of SET-1](https://git.e.com/mr/7)'});
  await page.locator('#log').getByText('the merge of').waitFor();
  assert.deepEqual(await page.evaluate(() => [...document.querySelectorAll('#log .bubble a')].map(a => a.href + ' ' + a.textContent)),
    ['https://e.com/a?comment=5 e.com/a', 'https://git.e.com/mr/7 the merge of «a task of its own»']);
});

test('on a phone a ticket\'s key that does not fit ends in dots', async t => {
  const {d, page, go} = await crew(t);
  d.cards.two = {ticket: 'https://e.com/browse/SETTINGS-290'};
  await page.setViewportSize({width: 360, height: 700});
  await go('two', 'second words');
  assert.equal(await page.evaluate(() => getComputedStyle(document.querySelector('#title a')).display), 'inline'); // a box of its own is cut with no dots
});

test('the nodes of a room\'s documents grow with the letters', async t => {
  const {d, page} = await crew(t);
  d.cards.one = {topic: 'a topic so long that it takes two lines of the node it stands in', branch: 'feature/a-branch-with-a-name-so-long-that-it-takes-two-lines-as-well'};
  await page.setViewportSize({width: 360, height: 700});
  await page.evaluate(() => localStorage.setItem('crew.fs', '1.5'));
  await page.reload();
  await page.locator('#viewSeg [data-v=docs]').click();
  await page.locator('.gnode.tie').waitFor();
  // Squeezed into its node, a text ends in the middle of a line.
  assert.deepEqual(await page.evaluate(() => [...document.querySelectorAll('.gnode :is(.gt, .gv)')].filter(n => { const lines = n.clientHeight / parseFloat(getComputedStyle(n).lineHeight); return Math.abs(lines - Math.round(lines)) > .1; }).map(n => n.textContent)), []);
});

test('in half a screen the details of a room stand under its header, over its box', async t => {
  const {d, page} = await crew(t);
  for (let i = 0; i < 12; i++) d.members.push({name: 'agent-' + i, kind: 'agent'});
  d.say('one', 'ann', 'ask', {text: 'go on?', to: ['me'], options: ['yes', 'no']});
  await page.setViewportSize({width: 900, height: 600});
  await page.locator('#pins').getByText('yes', {exact: true}).waitFor();
  await page.locator('#infoBtn').click();
  const covered = await page.evaluate(() => { const a = document.querySelector('aside'); return [...a.querySelectorAll('h3, .person')].filter(x => x.checkVisibility()).map(x => [x, x.getBoundingClientRect()])
    .filter(([, r]) => r.bottom < innerHeight && !a.contains(document.elementFromPoint(r.left + 20, r.top + r.height / 2))).map(([x]) => x.textContent); });
  assert.deepEqual(covered, []);
});

test('what Tab reaches in the feed is in sight, not under the questions', async t => {
  const {d, page} = await crew(t);
  for (let i = 0; i < 30; i++) d.say('one', i % 2 ? 'ann' : 'bob', 'msg', {text: 'words ' + i});
  for (const n of ['ann', 'bob']) d.say('one', n, 'ask', {text: 'go on?', to: ['me'], options: ['yes', 'no']});
  await page.locator('#pins').getByText('yes', {exact: true}).last().waitFor();
  await page.evaluate(() => { log.scrollTop = 300; log.querySelector('li.msg .copy').focus({preventScroll: true}); });
  const covered = [];
  for (let i = 0; i < 90; i++) {
    await page.keyboard.press('Tab');
    const under = await page.evaluate(() => { const e = document.activeElement, r = e.getBoundingClientRect(), t = document.elementFromPoint(r.left + r.width / 2, r.top + r.height / 2); return log.contains(e) && t && !log.contains(t) ? t.id || t.className || t.tagName : ''; });
    if (under) covered.push(under);
  }
  assert.deepEqual(covered, []);
});

test('what Tab reaches at the feed\'s side is not under the folded box, nor under the arrow to the newest', async t => {
  const {d, page} = await crew(t);
  for (let i = 0; i < 30; i++) d.say('one', i % 2 ? 'ann' : 'bob', 'msg', {text: `words ${i} ` + 'and more of them '.repeat(12)});
  await page.locator('#log').getByText('words 29').waitFor();
  await page.evaluate(() => { document.activeElement.blur(); log.scrollTop = 0; log.querySelector('li.msg .copy').focus({preventScroll: true}); });
  const covered = [];
  let seen = 0;
  for (let i = 0; i < 60; i++) {
    await page.keyboard.press(ENGINE === 'webkit' ? 'Alt+Tab' : 'Tab'); // Safari's own Tab stops at fields alone
    const [on, under] = await page.evaluate(() => { const e = document.activeElement, r = e.getBoundingClientRect(), t = document.elementFromPoint(r.left + r.width / 2, r.top + r.height / 2); return [log.contains(e), log.contains(e) && t && !log.contains(t) && (t.closest('[id]').id + ' over ' + e.closest('li').innerText.slice(0, 20))]; });
    seen += on;
    if (under) covered.push(under);
  }
  assert.deepEqual(covered, []);
  assert.ok(seen > 50, 'in the feed ' + seen);
});

// The box, folded, gives the feed its height back and stands in its corner: one's own message, at that side, came to rest
// under it, and at the feed's end there was no scrolling it clear.
test('the folded box stands over no message at the feed\'s end, and a short one beside it takes the room back', async t => {
  const {d, page, until} = await crew(t);
  for (let i = 0; i < 30; i++) d.say('one', 'ann', 'msg', {text: 'line ' + i});
  await page.locator('#log').getByText('line 29').waitFor();
  const at = () => page.evaluate(() => {
    const r = x => x.getBoundingClientRect(), box = r(document.querySelector('#composer .box')), said = [...log.querySelectorAll(':scope > li :is(.bubble, .pill, .card)')].slice(-4).map(r);
    return {over: said.filter(b => b.right > box.left && b.bottom > box.top).length, low: Math.round(r(log).bottom - said.at(-1).bottom), wide: box.width, end: Math.abs(log.scrollHeight - log.clientHeight - log.scrollTop) < 2};
  });
  const rest = async low => { await until(async () => { const g = await at(); return g.wide < 90 && Math.abs(g.low - low) < 3; }, 'the feed at rest ' + low + ' px over its foot'); return at(); };
  await rest(30);
  await page.keyboard.type('only with care');
  await page.keyboard.press('Enter');
  await page.locator('#log .mine').getByText('only with care').waitFor();
  const {over, end} = await rest(78);
  assert.deepEqual([over, end], [0, true], 'sent from the box');
  d.say('one', 'bob', 'pin', {id: d.rooms.one.at(-1).id}); // a short line under it: the message is still beside the box
  await until(async () => (await at()).over === 0 && (await at()).end, 'clear with a line under it');
  d.say('one', 'ann', 'msg', {text: 'I will be'});
  d.say('one', 'ann', 'msg', {text: 'and done'});
  assert.deepEqual((({over, end}) => [over, end])(await rest(30)), [0, true], 'an agent after it');
  await page.evaluate(() => { log.scrollTop = 200; }); // the reader is far up as one's own comes, from another device
  d.say('one', 'me', 'msg', {text: 'from the phone'});
  await until(() => page.evaluate(() => log.lastElementChild.textContent.includes('from the phone')), 'it');
  await page.evaluate(() => { log.scrollTop = log.scrollHeight; });
  assert.deepEqual((({over, end}) => [over, end])(await rest(78)), [0, true], 'scrolled down to');
  assert.deepEqual(page.errors, []);
});

test('on a phone with large letters the switch of a link stands clear of its hours', async t => {
  const {d, page} = await crew(t);
  await page.setViewportSize({width: 360, height: 700});
  await page.evaluate(() => localStorage.setItem('crew.fs', '1.3'));
  await page.reload();
  await page.locator('#shareBtn').click();
  const [hours, chip] = await Promise.all(['#headMode .ttl > :last-child', '#headMode .chip'].map(x => page.locator(x).first().boundingBox()));
  assert.ok(hours.x + hours.width <= chip.x || hours.y + hours.height <= chip.y, JSON.stringify([hours, chip]));
});

test('on a phone on its side a thread and the panel keep clear of the notch', async t => {
  if (ENGINE !== 'chromium') return t.skip('a notch is made by CDP, which is Chromium alone');
  const {d, page} = await crew(t), cdp = await page.context().newCDPSession(page);
  await cdp.send('Emulation.setSafeAreaInsetsOverride', {insets: {left: 47, right: 47, top: 0, bottom: 21}});
  await page.setViewportSize({width: 844, height: 390});
  const q = d.say('one', 'ann', 'msg', {text: 'a question'});
  d.say('one', 'bob', 'msg', {text: 'an answer', thread: q.id});
  await page.locator('#infoBtn').click();
  assert.ok(await page.evaluate(() => $('#people').getBoundingClientRect().right) <= 844 - 47);
  await page.evaluate(() => document.body.classList.remove('info'));
  await page.locator('.threadLink').click();
  assert.ok(await page.evaluate(() => Math.max($('#threadForm').getBoundingClientRect().right, $('#threadLog').getBoundingClientRect().right)) <= 844 - 47);
});

test('on a phone on its side the opened picture and the tools of a role keep their crosses clear of the notch', async t => {
  if (ENGINE !== 'chromium') return t.skip('a notch is made by CDP, which is Chromium alone');
  const {d, page} = await crew(t), cdp = await page.context().newCDPSession(page);
  await cdp.send('Emulation.setSafeAreaInsetsOverride', {insets: {left: 47, right: 47, top: 0, bottom: 21}});
  await page.setViewportSize({width: 844, height: 390});
  const sides = s => page.evaluate(s => { const r = $(s).getBoundingClientRect(); return r.left >= 47 && r.right <= innerWidth - 47; }, s);
  await page.evaluate(() => toolsBox.showPopover());
  assert.ok(await sides('#toolsBox'));
  await page.evaluate(() => toolsBox.hidePopover());
  d.say('one', 'ann', 'msg', {text: 'look', files: [{sha: 'a'.repeat(64), name: 'x.png', size: 9, type: 'image/png'}]});
  await page.route(/\/api\/blob\//, r => r.fulfill({contentType: 'image/svg+xml', body: '<svg xmlns="http://www.w3.org/2000/svg" width="90" height="60"/>'}));
  await page.locator('#log a.pic').click();
  assert.ok(await sides('#viewer .vbar'));
});

// A search the network cut read «nothing found».
test('a search that failed says why, not that nothing is found', async t => {
  const {d, page, until} = await crew(t);
  d.on['/api/search'] = () => [500, {error: 'the daemon is busy'}];
  await page.locator('#searchBtn').click();
  // Read at once: the words go as Crew answers again, and a read of the room may be on its way.
  assert.equal(await page.evaluate(async () => { await runFind('words'); return $('#err').textContent; }), 'the daemon is busy');
  assert.equal(await page.locator('#headMode .findN').textContent(), '');
});

// Signed out elsewhere, the page open here goes to its login: it said the daemon was gone and kept the room in sight.
test('a page whose session was ended shows the login, and what was typed waits for the next one', async t => {
  const {d, page} = await crew(t);
  await page.locator('#text').pressSequentially('half a thought');
  const out = ['whoami', 'rooms', 'room', 'asks', 'busy', 'people', 'watch'].map(p => '/api/' + p);
  for (const p of out) d.on[p] = () => [401, 'This tab is not signed in.'];
  d.on['/api/login'] = () => ({in: false, set: true});
  for (const w of d.watches) w.end();
  await page.locator('#login input[type=password]').waitFor();
  assert.equal(await page.getByText('first words').count(), 0);
  for (const p of out) delete d.on[p];
  await page.reload();
  await page.locator('#text').getByText('half a thought').waitFor();
  assert.equal(await page.locator('#sendBtn').isDisabled(), false);
});

// A wrong password is a 401 as well, and the page took it for its session's end: it opened anew and said nothing.
test('a wrong current password is said in the settings, not by the page opened anew', async t => {
  const {d, page, go} = await crew(t);
  d.on['/api/account'] = body => body?.password ? [401, {error: 'wrong username or password'}] : {set: true, user: 'me', sessions: [], passkeys: []};
  await go('-/settings');
  await page.locator('.setTabs button[data-k=signin]').click();
  const pw = page.locator('.pwForm input[type=password]');
  for (const [i, v] of ['not it', 'new password', 'new password'].entries()) await pw.nth(i).fill(v);
  await page.evaluate(() => { window.same = true; });
  await page.keyboard.press('Enter');
  await page.locator('.pwForm .bad').getByText(/\S/).waitFor();
  assert.equal(await page.evaluate(() => window.same), true);
});

// On a phone the words of the two views took the whole island: the room's name had no width and the last button stood off the screen.
test('a phone shows the name of the room and every button of its island', async t => {
  const {page, go} = await crew(t, {viewport: {width: 390, height: 844}, isMobile: true, hasTouch: true, locale: 'ru-RU'});
  const fit = () => page.evaluate(() => {
    const h = document.querySelector('main header'), r = h.getBoundingClientRect();
    return {name: document.querySelector('.titles').clientWidth, out: [...h.querySelectorAll('button')].filter(b => b.checkVisibility() && b.getBoundingClientRect().right > r.right).map(b => b.id)};
  });
  const {name, out} = await fit();
  assert.deepEqual(out, []);
  assert.ok(name > 80, 'the name has ' + name + ' px');
  await page.getByRole('tab', {name: 'Документация'}).click();
  await page.locator('#docs').waitFor();
  await page.getByRole('tab', {name: 'Чат'}).click();
  await page.locator('#log').getByText('first words').waitFor();
});

test('a question over a button with nothing to add asks its question alone', async t => {
  const {page} = await crew(t);
  await page.locator('#people [aria-label$=": bob"]').click();
  assert.deepEqual(await page.locator('#sure').evaluate(x => [...x.childNodes].map(n => n.nodeName)), ['B', 'DIV']);
});

// An entry just drawn stands 90 px tall till the browser lays it out: a long one then grew under the box, its reader at the newest left above it.
test('a long message that comes is seen to its end by a reader at the newest', async t => {
  const {d, page, until, still} = await crew(t, {viewport: {width: 390, height: 844}, isMobile: true, hasTouch: true});
  for (const n of ['one', 'two', 'three', 'four']) {
    d.say('one', 'ann', 'msg', {text: 'a long message, all of it to be read. '.repeat(30) + n + ' ends'});
    await page.locator('#log').getByText(n + ' ends').waitFor();
    await until(() => page.evaluate(() => { const l = document.querySelector('#log'); return l.scrollHeight - l.clientHeight - l.scrollTop < 8; }), n + ' seen to its end');
  }
  await page.evaluate(() => { document.querySelector('#log').scrollTop -= 300; }); // scrolled back, nothing pulls the reader down
  const top = await still(() => page.evaluate(() => document.querySelector('#log').scrollTop));
  d.say('one', 'ann', 'msg', {text: 'a word. '.repeat(200)});
  await page.locator('#log').getByText('a word.').waitFor({state: 'attached'});
  await page.waitForTimeout(400);
  assert.ok(Math.abs(await page.evaluate(() => document.querySelector('#log').scrollTop) - top) < 2);
});

test('quotes in quotes stay in their bubble on a phone', async t => {
  const {d, page} = await crew(t, {viewport: {width: 390, height: 844}, isMobile: true, hasTouch: true});
  d.say('one', 'ann', 'msg', {text: '>'.repeat(20) + ' deep words'});
  await page.locator('#log').getByText('deep words').waitFor();
  assert.ok(await page.locator('#log .bubble').last().evaluate(b => b.scrollWidth <= b.clientWidth));
});

// A browser gives an address six connections, all its tabs together: a stream in each tab took them all.
// As a message is sent the box folds and the message comes in the same moment, and the feed glides from where it stood.
// It started elsewhere: a message not drawn yet counted as 90px tall, and a second one sent at once did not glide at all.
test('the feed glides from where it stood as a message is sent, and a second one right after', async t => {
  const {d, page, until} = await crew(t, {path: '/', reducedMotion: 'no-preference'});
  for (let i = 0; i < 40; i++) d.rooms.one.push(entry('one', i % 2 ? 'ann' : 'me', 'msg', {text: 'line ' + i}));
  await page.evaluate(() => go('one'));
  await page.getByText('line 39').waitFor();
  d.hold('/api/post'); // both still on their way
  const send = async words => {
    await page.keyboard.type(words);
    await page.evaluate(() => new Promise(ok => requestAnimationFrame(() => requestAnimationFrame(ok)))); // the box is seen open, and the feed glides up for it
    const [was, now] = await page.evaluate(async () => {
      for (const a of log.getAnimations()) { a.pause(); a.currentTime = 100; } // caught on its way: the next goes on from here
      const line = log.lastElementChild, top = () => line.getBoundingClientRect().top, was = top();
      $('#composer').requestSubmit();
      await until(() => !text.textContent && log.lastElementChild !== line);
      for (const a of log.getAnimations()) { a.pause(); a.currentTime = 0; }
      await new Promise(ok => requestAnimationFrame(() => requestAnimationFrame(ok)));
      return [was, top()];
      async function until(f) { while (!f()) await null; }
    });
    assert.ok(Math.abs(now - was) < 2, `«${words}»: the feed stood at ${was}, its glide starts at ${now}`);
  };
  await send('one');
  await send('two');
});

test('eight tabs of a browser open, send and hear what comes on one stream', async t => {
  const {d, page, until} = await crew(t), tabs = [page];
  for (let i = 0; i < 7; i++) {
    const p = await page.context().newPage();
    await p.goto(d.url + '/one');
    await p.locator('#log').getByText('first words').waitFor();
    tabs.push(p);
  }
  await until(() => d.watches.size === 1, 'one stream for all');
  const hears = async (tab, words) => { d.say('one', 'ann', 'msg', {text: words}); await tab.locator('#log').getByText(words).waitFor(); };
  await hears(tabs[0], 'to the first');
  await tabs[3].locator('#log').getByText('to the first').waitFor();
  await tabs[0].locator('#text').pressSequentially('from the first');
  await tabs[0].keyboard.press('Enter');
  await tabs[7].locator('#log').getByText('from the first').waitFor();
  await tabs[7].close(); // it held the stream, the last one opened
  await until(() => d.watches.size === 1, 'another holds the stream');
  await hears(tabs[0], 'after it closed');
  for (const w of d.watches) w.destroy(); // the daemon restarts: the stream comes back, and all of them with it
  await until(() => d.watches.size === 1, 'the stream again');
  await hears(tabs[5], 'after the restart');
});

test('a tab looked at takes the stream, also as its holder closes', async t => {
  const {d, page, until} = await crew(t), at = d.url + '/one';
  const looked = p => p.evaluate(() => { document.dispatchEvent(new Event('visibilitychange')); });
  const held = () => page.evaluate(() => navigator.locks.query().then(q => q.held.map(l => l.clientId).join()));
  const first = await held();
  for (let i = 0; i < 6; i++) {
    const other = await page.context().newPage();
    await other.goto(at);
    await until(async () => { const h = await held(); return h && h !== first; }, 'the new tab holds it');
    if (i % 2) await looked(page); // looked at with the other still there
    else await Promise.all([other.close(), looked(page)]);
    await until(async () => await held() === first, 'back with the first');
    await page.waitForTimeout(150);
    await until(() => d.watches.size === 1, 'one stream, not one more each time');
    d.say('one', 'ann', 'msg', {text: 'heard ' + i + '.'});
    await page.locator('#log').getByText('heard ' + i + '.').waitFor();
    if (i % 2) { await other.locator('#log').getByText('heard ' + i + '.').waitFor(); await other.close(); }
  }
});

// A loop past its pace is not broken: it holds until the host it needs answers, and its tile's tip says so.
test('a tile of a loop that waits for a host names it', async t => {
  const {d, page, go} = await crew(t);
  const lp = {name: 'ann', room: 'one', cmd: ['look', 'https://x.test/a'], every: '5m', checks: [{url: 'https://x.test/a', next: Date.now() - 9e5}]};
  d.on['/api/loops'] = () => [{...lp, offline: 'git.x.test:443'}];
  await go('');
  await page.locator('#homePage .loopTile').hover();
  await page.getByText('waits for git.x.test:443 to answer').waitFor();
  assert.equal(await page.locator('#homePage .loopTile.err').count(), 0);
});

test('a room whose host took this person out of it says so', async t => {
  const {d, page} = await crew(t);
  d.say('one', 'bob', 'member', {pub: 'a'.repeat(64), name: 'me', kind: 'human', left: true});
  await page.locator('#log .sys').getByText('You were taken out of the room').waitFor();
  assert.deepEqual(page.errors, []);
});

test('a clock ten minutes off moves neither who is at work nor what is held', async t => {
  for (const off of [6e5, -6e5, 0]) for (const path of ['/one', '/s/token']) {
    const now = Date.now(), {d, page, until} = await crew(t, {now: now + off});
    d.on['/api/busy'] = () => ({busy: {ann: now + 9e4}, doing: {ann: {kind: 'cmd', text: 'make', at: now - 2e4}}, ctx: {}, listening: ['ann'], seen: {}, asking: null});
    d.on['/api/room'] = () => ({name: 'one', members: d.members, card: {}, leases: [{res: 'main4', holder: 'ann', until: now + 3e5}, {res: 'main9', holder: 'bob', until: now - 6e4}], asks: [], tasks: [], pinned: [], entries: d.rooms.one});
    if (path !== '/one') d.on['/api/whoami'] = () => ({name: 'me', room: 'one', shared: true, ui: '1'});
    await page.goto(d.url + path);
    await until(() => page.locator('.av.face.live[data-who=ann]').count(), `ann at work, the clock ${off / 6e4} min off, at ${path}`);
    await page.locator('.row .ago').getByText(/^(1[89]|2\d) s$/).first().waitFor();
    assert.deepEqual(await page.locator('#leases .lease .title, #leases .lease .right').allTextContents(), ['main4', '5 min'], `${off} ${path}`);
  }
});

// The room hears of a failure once it lasts, and until then nothing here told of it; a long command left the time a letter a line.
test('the tip of a loop that fails says since when, and when it looks next in one line', async t => {
  const {d, page, go} = await crew(t);
  d.on['/api/loops'] = () => [{name: 'ann', room: 'one', cmd: ['bash'], every: '5m', err_at: Date.now(), checks: [{url: 'bash -c cat ' + '/a/long/path'.repeat(12), next: Date.now() + 24e4}]}];
  await go('');
  await page.locator('#homePage .loopTile').hover();
  await page.locator('#tip').getByText('fails since').waitFor();
  assert.ok(await page.locator('#tip .st').last().evaluate(x => { const r = new Range(); r.selectNodeContents(x.lastChild); return r.getBoundingClientRect().height; }) < 24);
});

test('on a phone the line under a room\'s name that does not fit ends in dots, not in half a word', async t => {
  const {page} = await crew(t, {viewport: {width: 320, height: 844}}), sub = page.locator('#sub > span');
  await sub.waitFor();
  const cut = await sub.evaluate(x => [x.scrollWidth > x.clientWidth, getComputedStyle(x).textOverflow, x.getBoundingClientRect().right <= x.parentNode.getBoundingClientRect().right + 1]);
  assert.deepEqual(cut, [true, 'ellipsis', true]);
});

test('a thread opens by a read-only link, with a way out of it and nothing to write in', async t => {
  const {d, page} = await crew(t);
  d.say('one', 'bob', 'msg', {text: 'said under it', thread: d.rooms.one[0].id});
  for (const [tree, viewport] of [[false, {width: 1300, height: 850}], [true, {width: 1300, height: 850}], [false, {width: 390, height: 844}]]) {
    d.on['/api/whoami'] = () => ({name: 'me', room: 'one', shared: true, tree, ui: '1'});
    await page.setViewportSize(viewport);
    await page.goto(d.url + '/s/token');
    await page.getByRole('button', {name: '1 reply'}).click();
    await page.locator('#threadLog').getByText('said under it').waitFor();
    assert.deepEqual(await page.locator('#threadForm :is(button, [contenteditable])').evaluateAll(xs => xs.filter(x => x.checkVisibility()).map(x => x.id)), ['threadClose']);
    if (viewport.width > 1100) await page.locator('#log').getByText('first words').click(); // the room taken in hand leaves the cross where it is
    await page.locator('#threadClose').click();
    await page.locator('#threadPane').waitFor({state: 'hidden'});
  }
  assert.deepEqual(page.errors, []);
});

test('a link stopped while it is read says so, not that Crew is gone', async t => {
  const {d, page} = await crew(t);
  d.on['/api/whoami'] = () => ({name: 'me', room: 'one', shared: true, tree: false, ui: '1'});
  await page.goto(d.url + '/s/token');
  await page.locator('#log').getByText('first words').waitFor();
  for (const p of ['watch', 'busy', 'room']) d.on['/api/' + p] = () => [404, {error: 'over'}];
  for (const w of d.watches) w.destroy();
  await page.waitForFunction(() => document.body.classList.contains('offline') && document.body.dataset.offline.startsWith('This link is over')); // who works is asked every 5 s
});

// A narrow bubble (a picture's, a phone's): the time stands under its full last line, and the button beside the time
// had what was left of the row, its words broken by the letter. The replies are the bubble's foot now, edge to edge under
// the message; who has read it stands right at its time, and the seconds coming in widen nothing.
test('the replies are the foot of their message, in one line, and its readers stand at its time', async t => {
  const {d, page} = await crew(t);
  const sha = 'a'.repeat(64), svg = '<svg xmlns="http://www.w3.org/2000/svg" width="210" height="280"/>';
  await page.route(/\/api\/blob\//, r => r.fulfill({contentType: 'image/svg+xml', body: svg}));
  const root = d.say('one', 'me', 'msg', {text: `![picture 1](${sha}.png)\nare all of these loops needed?`, files: [{sha, name: 'loops.png', size: 9, type: 'image/png'}]});
  d.say('one', 'ann', 'msg', {text: 'not all of them', thread: root.id});
  d.on['/api/busy'] = () => ({busy: {}, doing: {}, ctx: {}, listening: [], seen: {[root.id]: ['ann']}, asking: null}); // who took it in stands by the time and widens it
  const button = page.getByRole('button', {name: '1 reply'});
  await page.reload(); // asked at once, not at the next poll
  await page.locator('.withPic .seen').waitFor();
  await page.waitForFunction(() => document.querySelector('.withPic img')?.naturalWidth);
  for (const viewport of [{width: 1300, height: 850}, {width: 390, height: 844}, {width: 320, height: 640}]) {
    await page.setViewportSize(viewport);
    const got = await button.evaluate(b => {
      const box = x => x.getBoundingClientRect(), bubble = b.closest('.bubble'), f = box(b), o = box(bubble), seen = bubble.querySelector('.seen'), meta = bubble.querySelector('.meta'), sec = meta.querySelector('.sec');
      const words = document.createRange(), wide = box(meta).width;
      words.selectNodeContents(meta.querySelector('.vis')); words.setStartAfter(seen); words.setEndBefore(sec);
      const gap = box(words).left - box(seen).right;
      sec.style.cssText = 'transition: none; max-width: 3ch';
      const grown = box(meta).width - wide;
      sec.style.cssText = '';
      return {
        lines: [...b.querySelectorAll('b, .fresh')].map(x => { const r = document.createRange(); r.selectNodeContents(x); return new Set([...r.getClientRects()].map(q => Math.round(q.top))).size; }),
        edges: [f.left - o.left, o.right - f.right, o.bottom - f.bottom].map(Math.round), under: f.top >= box(seen).bottom,
        out: [...b.children].filter(x => box(x).right > f.right || box(x).left < f.left).length, gap: gap >= 3 && gap <= 7, grown,
      };
    });
    assert.deepEqual(got, {lines: [1, 1], edges: [0, 0, 0], under: true, out: 0, gap: true, grown: 0}, viewport.width + ' px');
  }
});

// Safari on a Mac says a trackpad's pinch in gestures, not as the wheel; the page holds them still for itself, and the
// opened picture did not zoom at all.
test('a pinch in Safari zooms the opened picture, and one the other way fits it again', async t => {
  const {d, page} = await crew(t);
  await page.route(/\/api\/blob\//, r => r.fulfill({contentType: 'image/svg+xml', body: '<svg xmlns="http://www.w3.org/2000/svg" width="900" height="600"/>'}));
  d.say('one', 'ann', 'msg', {text: 'look', files: [{sha: 'a'.repeat(64), name: 'x.png', size: 9, type: 'image/png'}]});
  await page.waitForFunction(() => document.querySelector('#log a.pic img')?.naturalWidth);
  await page.locator('#log a.pic').click();
  await page.waitForFunction(() => document.querySelector('#viewer img').naturalWidth);
  const pinch = scale => page.evaluate(scale => {
    const img = document.querySelector('#viewer img'), was = img.offsetWidth;
    for (const [type, s] of [['gesturestart', 1], ['gesturechange', scale], ['gestureend', scale]]) img.dispatchEvent(Object.assign(new Event(type, {bubbles: true, cancelable: true}), {scale: s, clientX: 600, clientY: 400}));
    return +(img.offsetWidth / was).toFixed(2);
  }, scale);
  assert.equal(await pinch(1.5), 1.5);
  assert.equal(await pinch(.5), .67); // no smaller than it opened
});

// The arrow took the picture's link away, and the keys with it: the second arrow did nothing, and Esc went past the
// viewer to the thread under it. In Safari the link stood ringed from the start, its address told over the picture.
test('the arrows step through every picture, and Esc closes the viewer alone', async t => {
  const {d, page} = await crew(t);
  await page.route(/\/api\/blob\//, r => r.fulfill({contentType: 'image/svg+xml', body: '<svg xmlns="http://www.w3.org/2000/svg" width="90" height="60"/>'}));
  d.say('one', 'ann', 'msg', {text: 'look', files: [1, 2, 3].map(n => ({sha: String(n).repeat(64), name: `x${n}.png`, size: 9, type: 'image/png'}))});
  await page.locator('#log li.msg', {hasText: 'look'}).locator('.thr').click();
  await page.locator('#threadLog a.pic').first().waitFor();
  await page.locator('#log a.pic').first().click();
  const shown = () => page.evaluate(() => [document.querySelector('#viewer .name').textContent, document.activeElement.id]);
  assert.deepEqual(await shown(), ['x1.png', 'viewer']);
  for (const name of ['x2.png', 'x3.png']) { await page.keyboard.press('ArrowRight'); assert.deepEqual(await shown(), [name, 'viewer']); }
  await page.keyboard.press('ArrowLeft');
  assert.deepEqual(await shown(), ['x2.png', 'viewer']);
  await page.keyboard.press('Escape');
  assert.deepEqual(await page.evaluate(() => [document.querySelector('#viewer').open, document.querySelector('#threadPane').hidden]), [false, false]);
});

// Safari alone: it lays out the entries that came into sight a frame after the others do, and the feed, shorter than it
// was guessed and then a line taller, stood a little over its end, read as the reader's own step back.
test('a room opens at its newest words and stays there, however its entries were guessed', async t => {
  const {d, page, until} = await crew(t);
  const msg = n => entry('two', 'bob', 'msg', {text: 'some words of it '.repeat(n)}), q = entry('two', 'ann', 'ask', {text: 'Build it?', to: ['me'], options: ['yes', 'no']});
  d.rooms.two = [...Array.from({length: 30}, () => msg(26)), msg(3), entry('two', 'me', 'card', {fields: {note: 'x'}}), q, entry('two', 'ann', 'task', {state: 'working', text: 'run'}),
    entry('two', 'ann', 'lease', {res: 'stand', op: 'take', ttl: 2400}), entry('two', 'me', 'answer', {ask: q.id, text: 'yes'})];
  const atEnd = () => page.evaluate(() => log.childElementCount > 30 && log.scrollHeight - log.scrollTop - log.clientHeight < 1 && $('#down').hidden);
  await page.setViewportSize({width: 734, height: 290});
  await page.goto(d.url + '/two');
  await until(atEnd, 'the end in sight');
  d.say('two', 'bob', 'msg', {text: 'the newest'});
  await page.locator('#log').getByText('the newest').waitFor();
  await until(atEnd, 'the newest in sight');
});

// Firefox told to block every cookie: a room's link needs none, but its page stopped at the first refusal and never
// heard a word said after it.
test('with the browser\'s storage, locks and channels all refused the page works and hears what is said', async t => {
  for (const kinds of [['storage', 'channel', 'locks'], ['locks']]) {
    const {d, page} = await crew(t);
    await page.addInitScript(kinds => {
      const no = () => { throw new DOMException('The operation is insecure.', 'SecurityError'); };
      if (kinds.includes('storage')) for (const k of ['localStorage', 'sessionStorage', 'indexedDB', 'caches']) Object.defineProperty(window, k, {get: no});
      if (kinds.includes('channel')) window.BroadcastChannel = no;
      navigator.locks.request = async () => no();
    }, kinds);
    await page.reload();
    await page.getByText('first words').waitFor();
    await page.waitForTimeout(300);
    d.say('one', 'ann', 'msg', {text: 'said after'});
    await page.locator('#log').getByText('said after').waitFor();
    assert.deepEqual([await page.locator('#err').textContent(), d.watches.size, page.errors], ['', 1, []], kinds.join());
  }
});

// A phone's keyboard covers the window's foot and leaves the window as tall as it was. The room's box stood over the
// keys; the thread's, fixed to the window, was under them, as was a field low in the settings, and the word of an error.
test('what is typed in a thread or low in the settings stands over a phone\'s keyboard', async t => {
  const {d, page, go} = await crew(t, {hasTouch: true, viewport: {width: 393, height: 659}});
  if (!await page.evaluate(() => matchMedia('(pointer: coarse)').matches)) return t.skip('no touch screen in this engine');
  const keys = h => page.evaluate(h => { Object.defineProperty(visualViewport, 'height', {configurable: true, get: () => innerHeight - h}); visualViewport.dispatchEvent(new Event('resize')); }, h);
  const foot = () => page.evaluate(() => Math.round(document.activeElement.getBoundingClientRect().bottom));
  for (let i = 1; i <= 12; i++) d.say('one', 'bob', 'msg', {text: 'answer ' + i + '.', thread: d.rooms.one[0].id});
  await page.locator('#log li.msg .thr').first().tap();
  await page.locator('#threadLog').getByText('answer 12.').waitFor();
  await page.locator('#threadText').tap();
  await keys(320);
  assert.ok(await foot() <= 339, 'the thread: ' + await foot());
  assert.ok(await page.evaluate(() => $('#threadLog li:last-child').getBoundingClientRect().bottom <= $('#threadForm').getBoundingClientRect().top), 'the last answer');
  await page.evaluate(() => { $('#err').textContent = 'not sent'; });
  assert.ok(await page.evaluate(() => $('#err').getBoundingClientRect().bottom) <= 339);
  await page.evaluate(() => { $('#err').textContent = ''; closeThread(); });
  await keys(0);
  await go('-/settings');
  await page.locator('.setTabs button[data-k=signin]').tap();
  await page.locator('#settingsPage input').last().tap();
  await keys(320);
  assert.ok(await foot() <= 339, 'the settings: ' + await foot());
  await keys(0);
  assert.equal(await page.evaluate(() => document.body.offsetHeight), 659);
});

// Rights that did not come were drawn as «anyone» everywhere, and one press saved them so over every rule there was.
test('settings that did not come are not drawn as empty ones: the error is said, and the next look draws them', async t => {
  const {d, page, go} = await crew(t);
  d.on['/api/flow'] = () => ({track: [{step: 'ai', label: {en: 'Audit'}}], pipeline: [], plugins: [{name: 'p', roles: ['auditor'], words: [], resources: [], skills: [], settings: []}], card: []});
  await page.reload();
  await page.getByText('first words').waitFor();
  d.on['/api/rights'] = () => [500, {error: 'open rights.json: too many open files'}];
  await go('-/settings');
  await page.locator('#err').getByText('too many open files').waitFor();
  assert.equal(await page.locator('.rchip').count(), 0);
  d.on['/api/rights'] = () => ({card: {ai: ['auditor']}});
  d.event({room: 'two'});
  await page.locator('.setTabs button[data-k=rights]').click();
  await page.locator('.rchip.on').getByText('auditor').waitFor();
  assert.equal(await page.locator('#err').textContent(), '');
});

test('a name typed in the settings is saved also when another tab is picked', async t => {
  const {d, page, until, go} = await crew(t);
  await go('-/settings');
  await page.locator('#settingsPage input:not([type=range]):not([type=file])').first().fill('Boris');
  await page.locator('.setTabs button').nth(1).click();
  await until(() => d.sent.some(x => x.path === '/api/people' && x.body.display === 'Boris'), 'the name saved');
});

// A field left was saved and its record drawn anew under the next one: the words typed there went with the old field.
test('the settings drawn anew keep what is typed in them, and the keyboard where it was', async t => {
  const {d, page, until, go} = await crew(t), held = {ann: {login: 'a@b'}};
  const fields = [{key: 'login', label: {en: 'Login'}}, {key: 'stand', label: {en: 'Stand'}}];
  d.people.ann.role = 'tester';
  d.on['/api/flow'] = () => ({track: [], pipeline: [], plugins: [{name: 'p', roles: ['tester'], words: [], resources: [], skills: [], settings: [{key: 's1', role: 'tester', fields}, {key: 's2', role: 'tester', fields}]}], card: []});
  d.on['/api/settings'] = b => b.key ? (Object.assign(held[b.name], b.fields), held) : {s1: held};
  await page.reload();
  await page.getByText('first words').waitFor();
  await go('-/settings');
  await page.locator('.setTabs button[data-k=plugins]').click();
  const field = n => page.getByLabel('ann: ' + n), on = () => page.evaluate(() => document.activeElement.getAttribute('aria-label') || document.activeElement.textContent);
  await field('Login').fill('c@d');
  await field('Stand').focus();
  await page.keyboard.type('ma');
  await until(() => held.ann.login === 'c@d', 'the first field saved');
  await page.waitForTimeout(300);
  await page.keyboard.type('in4');
  assert.equal(await field('Stand').inputValue(), 'main4');
  await page.keyboard.press('Enter');
  await until(() => held.ann.stand === 'main4', 'the second field saved');
  await page.locator('.tile .scomp').first().focus();
  const was = await on();
  d.on['/api/busy'] = () => ({busy: {}, doing: {}, ctx: {}, listening: ['ann'], seen: {}, asking: null});
  d.event({room: 'one'});
  await page.locator('.loadHead.chill').waitFor();
  assert.equal(await on(), was);
  await page.locator('.setTabs button[data-k=general]').click();
  const name = page.locator('.meCard .lbl input');
  await name.focus();
  await page.keyboard.type('Bor');
  await page.evaluate(() => loadPeople()); // an agent came in, or was named
  await page.waitForTimeout(100);
  await page.keyboard.type('is');
  assert.equal(await name.inputValue(), 'Boris');
  await page.locator('.meSex button').first().focus();
  await page.keyboard.press('Enter');
  await until(() => d.seen.filter(x => x === 'GET /api/people').length > 2, 'the people read again');
  await page.waitForTimeout(200);
  assert.equal(await on(), 'He');
});

// A menu opened by a key stood open with the keyboard outside: its choices came after the whole page. A mode of the
// header and a thread, left by Esc, sent it to the page's start.
test('a menu, a question, a mode of the header and a thread take the keyboard in and give it back', async t => {
  const {d, page, until} = await crew(t);
  const on = () => page.evaluate(() => { const a = document.activeElement; return (a.closest('[popover], #headMode, #threadPane')?.id || 'page') + ': ' + (a.getAttribute('aria-label') || a.textContent.trim()); });
  const open = async b => { await b.focus(); await page.keyboard.press('Enter'); await page.waitForTimeout(400); };
  const sort = page.locator('.sortBtn').first();
  await open(sort);
  assert.equal(await on(), 'pickMenu: By time↓');
  await page.keyboard.press('ArrowUp');
  assert.notEqual(await on(), 'pickMenu: By time↓');
  for (const k of ['ArrowDown', 'Shift+Tab', 'Tab']) await page.keyboard.press(k);
  assert.equal(await on(), 'pickMenu: By time↓');
  for (let i = 0; i < 9; i++) { await page.keyboard.press('Tab'); assert.match(await on(), /^pickMenu/); }
  const n = d.seen.length;
  d.say('two', 'bob', 'msg', {text: 'the list is drawn anew'}); // the button with it
  await until(() => d.seen.length > n, 'the rooms read again');
  await page.waitForTimeout(400);
  await page.keyboard.press('Escape');
  await page.waitForTimeout(100);
  assert.equal(await on(), 'page: ' + await sort.getAttribute('aria-label'));
  await open(page.locator('.person .kick').first());
  const asked = await on();
  assert.match(asked, /^sure/);
  await page.keyboard.press('Tab');
  await page.keyboard.press('Tab');
  assert.equal(await on(), asked);
  d.say('one', 'bob', 'msg', {text: 'the panel is drawn anew'});
  await page.locator('#log').getByText('the panel is drawn anew').waitFor();
  await page.keyboard.press('Escape');
  await page.waitForTimeout(100);
  assert.match(await on(), /^page: Take out of the room: ann/);
  for (const b of ['#searchBtn', '#inviteBtn', '#shareBtn', '#archiveBtn']) {
    await open(page.locator(b));
    assert.match(await on(), /^headMode/, b);
    await page.keyboard.press('Escape');
    await page.waitForTimeout(400);
    assert.equal(await on(), 'page: ' + await page.locator(b).getAttribute('aria-label'));
  }
  await open(page.locator('#log .thr').last());
  assert.match(await on(), /^threadPane/);
  await page.keyboard.press('Escape');
  await page.waitForTimeout(300);
  assert.equal(await page.evaluate(() => document.activeElement === [...document.querySelectorAll('#log .thr')].at(-1)), true);
});

test('a menu and a mode opened by the pointer leave no ring behind them', async t => {
  const {page} = await crew(t), rung = () => page.evaluate(() => !!document.querySelector('button:focus-visible'));
  await page.locator('.sortBtn').first().click();
  await page.waitForTimeout(200);
  assert.equal(await rung(), false);
  await page.keyboard.press('Escape');
  await page.locator('#searchBtn').click();
  await page.keyboard.type('word');
  await page.keyboard.press('Escape');
  await page.waitForTimeout(400);
  assert.equal(await page.evaluate(() => !!document.querySelector('main > header button:focus-visible')), false);
});

test('with reduced motion asked nothing goes on moving: a loop, an agent at work, a link being made', async t => {
  const {d, page, go} = await crew(t, {reducedMotion: 'reduce'});
  const endless = () => page.evaluate(() => document.getAnimations().filter(a => a.effect.getComputedTiming().iterations === Infinity).map(a => a.animationName));
  d.people.ann.role = 'tester';
  d.on['/api/busy'] = () => ({busy: {ann: Date.now() + 60000}, doing: {ann: {k: 'bash', t: 'go test', at: Date.now()}}, ctx: {}, listening: ['ann'], seen: {}, asking: null});
  d.on['/api/loops'] = () => [{name: 'ann', room: 'one', cmd: ['look', 'https://x.test/a'], every: '5m'}];
  await go('');
  await page.locator('.loopTile .av.loop.live').waitFor();
  assert.deepEqual(await endless(), []);
  await go('one');
  d.say('one', 'bob', 'ask', {text: 'go on?', to: ['me'], options: ['yes', 'no']});
  await page.locator('#pins').getByText('yes', {exact: true}).waitFor();
  assert.deepEqual(await endless(), []);
  d.slow['/api/share'] = 5000;
  await page.evaluate(() => { linksKnown[linkKey(false)] = null; $('#shareBtn').click(); });
  await page.locator('#headMode .go').click();
  await page.locator('#headMode .go.busy').waitFor();
  assert.deepEqual(await endless(), []);
  await go('-/settings');
  await page.locator('.setTabs button[data-k=roster]').click();
  await page.locator('.loadHead.work').waitFor();
  assert.deepEqual(await endless(), []);
});

// One failed reading of the plugins' flow left the page without the track, the pipeline and the plugins' settings till it was opened anew.
test('the flow that did not come is asked again', async t => {
  const {d, page, until} = await crew(t);
  d.on['/api/flow'] = () => [500, {error: 'too many open files'}];
  await page.reload();
  await page.getByText('first words').waitFor();
  d.on['/api/flow'] = () => ({track: [{step: 'ai'}], pipeline: [], plugins: [], card: []});
  await until(() => page.evaluate(() => STEPS.length === 1), 'the track');
});

// The switch of the notifications says they are on by the browser's own word; that none of them came was in the daemon's log alone.
test('notifications that do not get here say so at their switch', async t => {
  const {d, page, go} = await crew(t);
  await page.evaluate(() => { navigator.serviceWorker.getRegistration = async () => ({pushManager: {getSubscription: async () => ({endpoint: 'https://push.test/1'})}}); });
  d.on['/api/push'] = () => ({key: 'k', failed: {'https://push.test/1': {ts: Date.now(), why: 'push.test: 403 Forbidden'}}});
  await go('-/settings');
  await page.locator('.scard small').getByText('did not get here: push.test: 403 Forbidden').waitFor();
});

// Who saw the person's words is sent once, not with every beat: the marks stay while the daemon has nothing new to say of them.
test('the seen marks stay on a beat that says nothing of them', async t => {
  const {d, page, until, posts} = await crew(t);
  await page.locator('#text').pressSequentially('look here');
  await page.keyboard.press('Enter');
  await until(() => posts().length, 'the message sent');
  const id = d.rooms.one.at(-1).id, asked = [];
  d.on['/api/busy'] = u => { asked.push(u.searchParams.get('seen')); return {busy: {}, listening: [], ...asked.length === 1 && {seen: {[id]: ['ann']}, seen_at: 77}}; };
  await page.evaluate(() => showBusy());
  await page.locator('.msg.mine .seen').waitFor();
  await page.evaluate(() => showBusy());
  assert.deepEqual([asked[0], asked.at(-1)], ['-1', '77']);
  assert.equal(await page.locator('.msg.mine .seen').count(), 1);
});

// The daemon sends the rooms changed since the page last read the list: what came stays, though the reading it came with
// failed; and a room gone from there is gone here.
test('the list is kept by the changes sent', async t => {
  const {d, page, until} = await crew(t);
  const line = (name, topic, last) => ({name, topic, last, entries: 1, leases: 0, asks: 0, tasks: 0});
  let all = [line('one', 'First', 1), line('two', 'Second', 2)], at = 100, sent = all;
  const asked = [];
  d.on['/api/rooms'] = u => { const s = +u.searchParams.get('since'); asked.push(s); return {at, n: all.length, rooms: s ? sent : all}; };
  await page.evaluate(() => { roomsRead.at = 0; return loadRooms(); });
  const names = () => page.evaluate(() => allRooms.map(r => r.topic).join());
  assert.equal(await names(), 'Second,First');
  // The changes come, the questions beside them do not: the reading fails, the change is not lost.
  [all, sent, at] = [[line('one', 'Renamed', 3), all[1]], [line('one', 'Renamed', 3)], 200];
  d.on['/api/asks'] = () => [500, {error: 'broken'}];
  await page.evaluate(() => loadRooms().catch(() => {}));
  await until(() => page.evaluate(() => roomsRead.at === 200), 'the changes in');
  delete d.on['/api/asks'];
  [sent, at] = [[], 300];
  await page.evaluate(() => loadRooms());
  assert.equal(await names(), 'Renamed,Second');
  assert.deepEqual(asked, [0, 100, 200]);
  all = [all[0]];
  await page.evaluate(() => loadRooms());
  assert.equal(await names(), 'Renamed');
  assert.deepEqual(asked.slice(-2), [300, 0]);
  await until(() => page.locator('nav li[data-room]').count().then(n => n === 1), 'one room listed');
});

// What got no answer goes again under the key it had, for the daemon to take it once; the same word said anew has its own.
test('a message sent again after no answer keeps its key', async t => {
  const {d, page, posts} = await crew(t);
  const keys = () => d.sent.filter(x => x.path === '/api/post').map(x => x.body.once);
  d.on['/api/post'] = () => [502, 'gone'];
  const send = () => page.evaluate(() => post('msg', {text: 'yes'}));
  assert.equal(await send(), false);
  delete d.on['/api/post'];
  assert.equal(await send(), true);
  assert.equal(await send(), true);
  const [a, b, c] = keys();
  assert.ok(a && a === b && c && c !== a, keys().join());
  assert.equal(posts().length, 3);
});

// A connection may die without a word: a stream that missed its pings is opened anew, one that pings is not; a reading
// with no answer is let go.
test('a silent stream is opened anew, a reading without an answer let go', async t => {
  const {d, page, until} = await crew(t);
  await page.clock.install();
  await page.reload();
  await page.getByText('first words').waitFor();
  const opened = () => d.seen.filter(x => x.includes('/api/watch')).length, n = opened();
  await page.clock.fastForward(50000);
  for (const w of d.watches) w.write('event: ping\ndata:\n\n');
  await new Promise(r => setTimeout(r, 200));
  await page.clock.fastForward(50000);
  await new Promise(r => setTimeout(r, 200));
  assert.equal(opened(), n);
  await page.clock.fastForward(50000);
  await until(() => opened() === n + 1, 'the stream opened anew');
  d.hold('/api/thread');
  await page.evaluate(() => { window.got = api('/api/thread?name=one').catch(e => e.message); });
  await page.clock.fastForward(31000);
  assert.equal(await page.evaluate(() => got), 'Crew is not answering, reconnecting…');
});

// The day over the feed, as the reader scrolls back. A day before is the calendar's, not 24 hours ago: the night after
// the clocks went an hour ahead, the first hour after midnight called the day before yesterday «Yesterday».
test('yesterday is the day before, also the night after the clocks went ahead', async t => {
  const at = s => new Date(s).getTime(), days = page => page.evaluate(() => [...document.querySelectorAll('#log > li.day')].map(x => x.dataset.day));
  const {d, page, until} = await crew(t, {timezoneId: 'America/New_York', now: at('2026-03-09T00:30:00-04:00')}); // the 8th had 23 hours there
  d.rooms.one = [['2026-03-07T12:00:00-05:00', 'the 7th'], ['2026-03-08T12:00:00-04:00', 'the 8th'], ['2026-03-09T00:10:00-04:00', 'the 9th']].map(([ts, text]) => ({...entry('one', 'ann', 'msg', {text}), ts: at(ts)}));
  d.event({room: 'one'});
  await page.getByText('the 9th').waitFor();
  await until(async () => (await days(page)).length === 3, 'three days drawn');
  assert.deepEqual(await days(page), ['March 7', 'Yesterday', 'Today']);
});

// A date half a year off says its year: «24 декабря» over words of a year ago read as this week's, and a room last
// spoken in then stood in the list with this year's rooms.
test('a date of another year says the year', async t => {
  const at = s => new Date(s).getTime();
  const {d, page, until} = await crew(t, {timezoneId: 'Asia/Tashkent', locale: 'ru-RU', now: at('2026-12-24T12:00:00+05:00')});
  d.rooms.one = [['2025-12-24T10:00:00+05:00', 'a year ago'], ['2026-12-10T10:00:00+05:00', 'two weeks ago'], ['2026-12-24T11:00:00+05:00', 'this morning']].map(([ts, text]) => ({...entry('one', 'ann', 'msg', {text}), ts: at(ts)}));
  d.rooms.two = [{...entry('two', 'bob', 'msg', {text: 'old words'}), ts: at('2025-12-24T10:00:00+05:00')}];
  d.event({room: 'one'});
  await page.getByText('this morning').waitFor();
  await until(() => page.evaluate(() => document.querySelectorAll('#log > li.day').length === 3), 'three days drawn');
  assert.deepEqual(await page.evaluate(() => [...document.querySelectorAll('#log > li.day')].map(x => x.dataset.day)), ['24 декабря 2025 г.', '10 декабря', 'Сегодня']);
  const times = () => page.evaluate(() => Object.fromEntries([...document.querySelectorAll('.rooms li[data-room]')].map(li => [li.dataset.room, li.querySelector('.time .at')?.textContent])));
  await until(async () => (await times()).one === '11:00', 'the list drawn anew');
  assert.deepEqual(await times(), {one: '11:00', two: '24.12.25'});
});

// A page left open over midnight in a room where nothing is said: its days stood as they were drawn, «Today» over the
// words of yesterday, until the next word there.
test('the day over the feed turns at midnight in a page left open', async t => {
  const at = s => new Date(s).getTime(), days = page => page.evaluate(() => [...document.querySelectorAll('#log > li.day')].map(x => x.dataset.day).join());
  const {d, page, until} = await crew(t, {timezoneId: 'Asia/Tashkent', from: at('2026-12-31T23:50:00+05:00')});
  d.rooms.one = [{...entry('one', 'ann', 'msg', {text: 'before midnight'}), ts: at('2026-12-31T23:40:00+05:00')}];
  d.event({room: 'one'});
  await page.getByText('before midnight').waitFor();
  await until(async () => await days(page) === 'Today', 'drawn before midnight');
  await page.clock.fastForward('00:20:00'); // the lid closed and opened, or the night gone by: nothing said meanwhile
  await until(async () => await days(page) === 'Yesterday', 'the day turned');
});

test('a picture of another Crew asks for a file alone, whatever stands in place of its hash', async t => {
  const {d, page} = await crew(t);
  const asked = [];
  d.on['/api/wait'] = u => { asked.push(u.search); return []; };
  d.say('one', 'ann', 'msg', {text: 'look', files: [{name: 'x.png', type: 'image/png', size: 3, sha: '../wait?for=ann&after=99999999&timeout=0&z='}]});
  await page.locator('#log').getByText('x.png: ').waitFor(); // the picture did not come
  assert.deepEqual(asked, []);
});

test('what a room cost is rounded neither to nothing nor to a thousand thousands', async t => {
  const {d, page} = await crew(t);
  const costs = async (usd, read) => {
    d.on['/api/spent'] = () => ({rooms: {one: {work: 6e4, cost: 1, in: 0, write: 0, read, out: 0, usd}}, agents: {}, priced: true});
    await page.evaluate(() => loadSpent());
    return page.evaluate(() => [...document.querySelectorAll('#spent .cRow b')].map(b => b.textContent).slice(1).join(' '));
  };
  assert.equal(await costs(.03, 999940), '<$0.1 999.9k');
  assert.equal(await costs(1.25, 999960), '$1.3 1.0M');
  assert.equal(await costs(1.25, 999960000), '$1.3 1.0B');
  assert.deepEqual(await page.evaluate(() => [700, 1499, 999400, 999600, 999600000].map(kTok)), ['700', '1k', '999k', '1.0M', '1.0B']);
});

// The list is drawn on every event, and of hundreds of rooms one has changed: a room that has not keeps its row, the
// very node, and its folder too. All of them made anew each second held a slow machine for a quarter of a second, and a
// letter typed then waited for it. What is kept is what a list drawn anew would show.
test('a room that has not changed keeps its row in the list', async t => {
  const {d, page, until} = await crew(t);
  const more = {one: {responsible: 'ann', track: {ai: 'run'}}, two: {responsible: 'bob', track: {ai: 'run'}}, three: {folder: 'box', track: {ai: 'ok'}}, four: {folder: 'box', wait: 'a word'}, five: {folder: 'plain'}};
  for (const n of ['box', 'three', 'four', 'five']) d.rooms[n] = [entry(n, 'bob', 'msg', {text: n}, 7)];
  d.on['/api/rooms'] = () => Object.entries(d.rooms).map(([name, es]) => ({name, entries: es.length, last: es.at(-1).ts, leases: 0, asks: 0, tasks: 0, ...more[name]}));
  d.on['/api/flow'] = () => ({track: [{step: 'ai', label: {en: 'Audit'}}], says: {}, together: [], pipeline: [], plugins: [], card: []});
  await page.evaluate(() => loadFlow());
  await until(() => page.locator('nav .folder.epic li[data-room=three] .stage').count(), 'the rooms with their statuses');
  const mark = () => page.evaluate(() => { for (const x of document.querySelectorAll('nav li[data-room], nav .folder, nav .stGroup')) x.was = true; });
  const kept = () => page.evaluate(() => Object.fromEntries([...document.querySelectorAll('nav li[data-room], nav .folder, nav .stGroup')].map(x => [x.dataset.room || x.dataset.f || x.dataset.st.replace('\n', '/'), !!x.was])));
  // What is kept is what would be drawn: the list as it stands, and drawn from nothing.
  const drawn = () => page.evaluate(() => ['#pipeline', '#pinned', '#folders'].map(s => $(s).innerHTML).join('\n').replace(/ style="[^"]*"/g, ''));
  const same = async why => { const now = await drawn(); await page.evaluate(() => { keptRows = new Map(); renderRooms(allRooms, true); }); assert.equal(now, await drawn(), why); await mark(); };
  await mark();
  d.rooms.two.push(entry('two', 'bob', 'msg', {text: 'more'}, 0));
  await page.evaluate(() => loadRooms());
  assert.deepEqual(await kept(), {two: false, box: true, three: true, four: true, plain: true, five: true, one: true});
  await same('a word in a room');
  d.on['/api/busy'] = () => ({busy: {ann: Date.now() + 6e4}, doing: {}, ctx: {}, listening: [], seen: {}, asking: null});
  await page.evaluate(() => showBusy());
  assert.equal(await page.locator('nav li[data-room=one] .dots').count(), 1, 'its agent at work');
  assert.deepEqual(await kept(), {two: true, box: true, three: true, four: true, plain: true, five: true, one: false});
  await same('an agent at work');
  d.people.ann.display = 'Anna';
  await page.evaluate(() => loadPeople());
  await until(() => page.locator('nav li[data-room=one] .av[aria-label=Anna]').count(), 'the new name on its face');
  await same('a name changed');
  await page.evaluate(() => go('two'));
  await until(() => page.locator('nav li[data-room=two].on').count(), 'the room picked');
  await same('another room picked');
  // By status: the rooms of one status under it, the block kept as its rooms are.
  await page.evaluate(() => { folderSort[''] = {by: 'status', up: false}; renderRooms(allRooms, true); });
  await mark();
  d.rooms.five.push(entry('five', 'ann', 'msg', {text: 'more'}, 0));
  await page.evaluate(() => loadRooms());
  assert.deepEqual(await kept(), {five: false, plain: true, '/ai run': true, one: true, two: true, box: true, three: true, four: true});
  await same('sorted by status');
  await page.locator('nav .folder.epic .fold').click();
  await until(() => page.evaluate(() => !document.querySelector('nav .folder.epic.open, nav .sliding')), 'the epic folded');
  await same('an epic folded');
  await page.locator('nav .folder.epic .fold').click();
  await until(() => page.evaluate(() => document.querySelector('nav .folder.epic.open') && !document.querySelector('nav .sliding')), 'and open again');
  assert.equal(await page.locator('nav .folder.epic li[data-room]').count(), 3);
  await same('an epic opened');
  assert.deepEqual(page.errors, []);
});

// What a drawing of the list named, its rows' buttons held, the rows of the drawing before among it: a row drawn anew
// on every event held each row before it, and a page open for a day kept every row there had been, 28 MB an hour.
test('a row drawn anew lets the old one go', async t => {
  if (ENGINE !== 'chromium') return t.skip('garbage is collected by CDP, which is Chromium alone');
  const {d, page} = await crew(t), cdp = await page.context().newCDPSession(page);
  const word = async () => { d.rooms.two.push(entry('two', 'bob', 'msg', {text: 'more'}, 0)); await page.evaluate(() => loadRooms()); };
  await word();
  await page.evaluate(() => { window.old = new WeakRef($('nav li[data-room=two]')); });
  for (let i = 0; i < 3; i++) await word();
  let held = true; // asked for two seconds: a row just gone may be held for a moment by what moved it
  for (let i = 0; held && i < 20; i++) { await cdp.send('HeapProfiler.collectGarbage'); held = await page.evaluate(() => !!old.deref()); if (held) await page.waitForTimeout(100); }
  assert.equal(held, false);
});

// A row kept is the node an earlier drawing made, and its buttons hold all that drawing named: a map of every room
// there was, as it was read then. Two hundred rows kept, each from a drawing of its own, held a hundred such maps of
// a thousand rooms: 4 MB, and more by the square of the rooms.
test('a row kept does not hold the other rooms as they were read with it', async t => {
  if (ENGINE !== 'chromium') return t.skip('garbage is collected by CDP, which is Chromium alone');
  const {d, page} = await crew(t), cdp = await page.context().newCDPSession(page);
  await page.evaluate(() => { window.old = new WeakRef(allRooms.find(r => r.name === 'two')); $('nav li[data-room=one]').was = true; });
  for (let i = 0; i < 3; i++) { d.rooms.two.push(entry('two', 'bob', 'msg', {text: 'more'}, 0)); await page.evaluate(() => loadRooms()); }
  assert.equal(await page.evaluate(() => $('nav li[data-room=one]').was), true); // the row of the first drawing stands
  let held = true;
  for (let i = 0; held && i < 20; i++) { await cdp.send('HeapProfiler.collectGarbage'); held = await page.evaluate(() => !!old.deref()); if (held) await page.waitForTimeout(100); }
  assert.equal(held, false);
});

// A room's readings share one signal while its reader stays in it, to be cut when they leave: each reading left a
// listener on it, three hundred an hour in a busy room, for as long as the page stood open there.
test('a reading of the room leaves nothing on the signal the room is left by', async t => {
  const {d, page, until} = await crew(t);
  await page.evaluate(() => {
    window.onSignal = 0;
    const {addEventListener: add, removeEventListener: rm} = AbortSignal.prototype;
    AbortSignal.prototype.addEventListener = function (...a) { if (this === roomFetch?.signal) onSignal++; return add.apply(this, a); };
    AbortSignal.prototype.removeEventListener = function (...a) { if (this === roomFetch?.signal) onSignal--; return rm.apply(this, a); };
  });
  for (let i = 0; i < 4; i++) { d.say('one', 'ann', 'msg', {text: 'word ' + i}); await page.locator('#log').getByText('word ' + i).waitFor(); } // each read by itself
  await until(() => page.evaluate(() => !reading && !dueSince), 'the page at rest');
  assert.equal(await page.evaluate(() => onSignal), 0);
});

// The open thread adds a reply on its end, as the feed adds a message: what stands in it stays the nodes it was. It
// was drawn anew whole for each reply, a thread of a thousand of them forty thousand nodes at every one. A reply
// that changes what is said before it (an edit) draws it anew, and reads as it would opened then.
test('a reply come to the open thread leaves what stands in it', async t => {
  const {d, page} = await crew(t), root = d.rooms.one[0].id, tl = page.locator('#threadLog');
  d.say('one', 'ann', 'msg', {text: 'under it', thread: root});
  await page.evaluate(id => openThread(id), root);
  await tl.getByText('under it').waitFor();
  await page.evaluate(() => { for (const x of $('#threadLog').children) x.was = true; });
  const more = d.say('one', 'bob', 'msg', {text: 'and more', thread: root});
  await tl.getByText('and more').waitFor();
  const reads = () => page.evaluate(() => $('#threadLog').innerHTML.replace(/--(born|p):[^;"]*;?\s*/g, '')); // a face's own time apart
  const added = await page.evaluate(() => [...$('#threadLog').children].map(x => !!x.was)), as = await reads();
  assert.deepEqual([added.slice(0, -1).every(Boolean), added.at(-1)], [true, false]);
  await page.evaluate(() => { $('#threadLog').dataset.key = ''; return drawThread(true); }); // drawn whole, as opened, it reads the same
  assert.equal(await reads(), as);
  assert.equal(await page.evaluate(() => [...$('#threadLog').children].some(x => x.was)), false);
  await page.evaluate(() => { for (const x of $('#threadLog').children) x.was = true; });
  d.say('one', 'bob', 'msg', {text: 'and less', edits: more.id, thread: root});
  await tl.getByText('and less').waitFor();
  assert.equal(await page.evaluate(() => [...$('#threadLog').children].some(x => x.was)), false);
});

// Agents answer in threads, and a reply is its root's count alone: the feed is not drawn anew for it, each message
// stays the node it was. So is a reply whose root the page does not read: a message on the end. All of the feed made
// again for each reply held a slow machine for most of a tenth of a second, once a second in a busy room.
test('a reply in a thread leaves the feed as it stands', async t => {
  const {d, page, until} = await crew(t);
  const root = d.say('one', 'me', 'msg', {text: 'a task for you'});
  await page.locator('#log').getByText('a task for you').waitFor();
  const mark = () => page.evaluate(() => { for (const x of log.children) x.was = true; });
  const kept = () => page.evaluate(() => [...log.children].map(x => !!x.was));
  // What stands is what a feed drawn from nothing would show.
  const same = () => page.evaluate(() => {
    const bare = () => log.innerHTML.replace(/ style="[^"]*"/g, ''), now = bare();
    feed = null; log.dataset.key = ''; renderFeed(lastSt);
    return [now, bare()];
  });
  const link = () => page.evaluate(id => [...document.querySelectorAll(`#log li[data-id="${id}"] .threadLink`)].map(b => [b.querySelector('b').textContent, b.querySelectorAll('.faces .av').length]), root.id);
  await mark();
  d.say('one', 'ann', 'msg', {text: 'on it', thread: root.id, to: ['me']});
  await until(async () => (await link()).length === 1, 'the reply counted under its root');
  assert.deepEqual(await kept(), [true, true, true], 'a first reply');
  let [was, anew] = await same();
  assert.equal(was, anew);
  await mark();
  d.say('one', 'bob', 'msg', {text: 'me too', thread: root.id, to: ['me']});
  await until(async () => (await link())[0]?.[1] === 2, 'both who replied under the root');
  assert.equal((await link()).length, 1);
  assert.deepEqual(await kept(), [true, true, true], 'a second reply');
  [was, anew] = await same();
  assert.equal(was, anew);
  await mark();
  d.say('one', 'bob', 'msg', {text: 'from afar', thread: 'a'.repeat(64)}); // its root is older than the page reads
  await page.locator('#log').getByText('from afar').waitFor();
  assert.deepEqual(await kept(), [true, true, true, false], 'a reply to what is not read');
  [was, anew] = await same();
  assert.equal(was, anew);
  assert.deepEqual(page.errors, []);
});

// Now and then a face in sight blinks, and to pick one the page asked every face where it stands. A row out of sight is
// not laid out, and asking its face laid it out: two hundred rows every second and a half, and the faces and dots of
// agents at work in them then moved for nobody, on the page's own thread, each frame. The row itself says whether it
// is in sight.
test('a face in a row out of sight is not asked where it stands', async t => {
  const {d, page, until} = await crew(t, {reducedMotion: 'no-preference'}); // no face blinks for one who asked for stillness
  for (let i = 0; i < 80; i++) d.rooms['r' + i] = [entry('r' + i, 'bob', 'msg', {text: 'a word'}, 7)];
  d.on['/api/rooms'] = () => Object.entries(d.rooms).map(([name, es]) => ({name, entries: es.length, last: es.at(-1).ts, leases: 0, asks: 0, tasks: 0, responsible: 'ann'}));
  d.say('one', 'bob', 'msg', {text: 'more rooms'});
  await until(() => page.evaluate(() => document.querySelectorAll('nav li[data-room] .av.face .blinky').length >= 80), 'the rooms with their faces');
  await page.evaluate(() => {
    const rect = Element.prototype.getBoundingClientRect;
    window.asked = {seen: 0, unseen: 0};
    Element.prototype.getBoundingClientRect = function () {
      const row = this.closest('nav li[data-room]');
      if (row && row !== this) { const r = rect.call(row); asked[r.bottom > 0 && r.top < innerHeight ? 'seen' : 'unseen']++; }
      return rect.call(this);
    };
  });
  await until(() => page.evaluate(() => asked.seen > 0), 'a face in sight asked');
  assert.equal(await page.evaluate(() => asked.unseen), 0);
  assert.deepEqual(page.errors, []);
});

// The panel is drawn on every event of its room: a person or a task that reads as it did keeps its row, the very node.
// All of them made anew each second, their faces and bars started over and the panel was laid out again each time.
// Crew's page was drawn whole on every event of any room: its lists, scrolled each on its own, went back to the top
// under the reader, and a press begun on a row ended on none.
test('Crew\'s page stays where it was scrolled as events come, and keeps the rows that read the same', async t => {
  const {d, page, go, until} = await crew(t);
  const more = Object.fromEntries(Array.from({length: 40}, (_, i) => ['r' + i, {responsible: 'ann', track: {ai: i % 2 ? 'run' : 'ok'}}]));
  Object.keys(more).forEach((n, i) => { d.rooms[n] = [entry(n, 'bob', 'msg', {text: n}, 7 + i)]; }); // r0 the newest, on top already
  d.on['/api/rooms'] = () => Object.entries(d.rooms).map(([name, es]) => ({name, entries: es.length, last: es.at(-1).ts, leases: 0, asks: 0, tasks: 0, ...more[name]}));
  d.on['/api/flow'] = () => ({track: [{step: 'ai', label: {en: 'Audit'}}, {step: 'qa', label: {en: 'Tests'}}], says: {}, together: [], pipeline: [], plugins: [], card: []});
  await page.evaluate(() => loadFlow());
  await go('');
  const list = page.locator('.homeTasks'), row = n => page.locator(`.trow[data-fk="trow ${n}"]`);
  await row('r5').waitFor();
  await list.evaluate(x => { x.scrollTop = 200; for (const r of document.querySelectorAll('.trow')) r.was = true; });
  const kept = () => page.evaluate(() => [...document.querySelectorAll('.trow')].filter(x => !x.was).map(x => x.dataset.fk));
  more.r0.topic = 'renamed';
  d.say('r0', 'bob', 'card', {topic: 'renamed'});
  await row('r0').getByText('renamed').waitFor();
  assert.deepEqual(await kept(), ['trow r0']);
  assert.ok(Math.abs(await list.evaluate(x => x.scrollTop) - 200) < 40); // Safari's own anchoring is a row off, once after a scroll
  more.r0.track = {qa: 'run'}; // a step of its own now: the others' count is another, their head a new one in the block that stands
  d.say('r0', 'bob', 'card', {qa: 'run'});
  await page.locator('.stepGroup[data-k=qa] .trow').waitFor();
  const [now, anew] = await page.evaluate(async () => {
    const bare = () => $('#homePage').innerHTML.replace(/ style="[^"]*"/g, ''), now = bare();
    $('#homePage').replaceChildren();
    await renderHome();
    return [now, bare()];
  });
  assert.equal(now, anew);
  await page.locator('.stepGroup[data-k=ai] .stepFold').click(); // folded and unfolded by its head
  await until(async () => !await page.locator('.stepGroup[data-k=ai] .trow').count(), 'the step folded');
  await page.locator('.stepGroup[data-k=ai] .stepFold').click();
  await row('r5').waitFor();
});

// A name in a message is a mention once its owner is in the room. Named there first and let in after, an agent stood
// under its handle, plain words, till the next message.
test('a name in a message and in a thread is a mention as soon as its agent is in the room', async t => {
  const {d, page, until} = await crew(t);
  const bob = d.members.pop();
  d.people.bob.display = 'Robert';
  await page.evaluate(() => loadPeople());
  const root = d.say('one', 'ann', 'msg', {text: '@bob will look'});
  d.say('one', 'ann', 'msg', {text: 'ask @bob here', thread: root.id});
  await page.locator('#log').getByText('@bob will look').waitFor();
  await page.evaluate(id => openThread(id), root.id);
  await page.locator('#threadLog').getByText('ask @bob here').waitFor();
  d.members.push(bob);
  d.event(entry('one', 'me', 'member', {name: 'bob'}, 0));
  await until(() => page.locator('#log .mention').getByText('@Robert').count(), 'the mention in the feed');
  await until(async () => await page.locator('#threadLog .mention').getByText('@Robert').count() === 2, 'the mentions in the thread');
  assert.deepEqual(page.errors, []);
});

// A ticket named in a message says its room's topic. A room opened and named after, or renamed, stood in what was said
// before under its key, or its old name, till the feed was drawn anew.
test('a ticket in a message says the topic its room is given meanwhile', async t => {
  const {d, page, until} = await crew(t);
  d.rooms['AI-7'] = [entry('AI-7', 'bob', 'msg', {text: 'here'})];
  const root = d.say('one', 'ann', 'msg', {text: 'AI-7 is open'});
  d.say('one', 'ann', 'msg', {text: 'see AI-7', thread: root.id});
  await page.locator('#log').getByText('AI-7 is open').waitFor();
  await page.evaluate(id => openThread(id), root.id);
  await page.locator('#threadLog').getByText('see AI-7').waitFor();
  for (const topic of ['Copilot', 'Copilot build']) {
    d.cards['AI-7'] = {topic};
    d.say('AI-7', 'bob', 'card', {fields: {topic}});
    for (const [s, n] of [['#log', 1], ['#threadLog', 2]]) await until(async () => await page.locator(`${s} .roomRef[title="${topic}"]`).count() === n, `${topic} in ${s}`);
  }
  assert.deepEqual(page.errors, []);
});

// Any ticket's room given a topic drew the open feed and thread anew, named there or not: the words picked in them, the
// keyboard and what was unfolded went.
test('a ticket\'s room given its topic leaves a feed that does not name it as it stands, and words picked in one that does', async t => {
  const {d, page, until, quiet} = await crew(t);
  for (const k of ['AI-7', 'AI-71']) d.rooms[k] = [entry(k, 'bob', 'msg', {text: 'here'})];
  const root = d.say('one', 'ann', 'msg', {text: 'AI-71 is open'});
  d.say('one', 'ann', 'msg', {text: 'see AI-71', thread: root.id});
  await page.locator('#log').getByText('AI-71 is open').waitFor();
  await page.evaluate(id => openThread(id), root.id);
  await page.locator('#threadLog').getByText('see AI-71').waitFor();
  await quiet();
  const pick = s => page.evaluate(s => { const n = document.querySelector(s); n.drawnOnce = true; getSelection().selectAllChildren(n.querySelector('.text')); }, s);
  const picked = s => page.evaluate(s => [document.querySelector(s).drawnOnce || false, String(getSelection())], s);
  const topic = async (k, topic) => {
    d.cards[k] = {topic};
    d.say(k, 'bob', 'card', {fields: {topic}});
    await until(() => page.evaluate(t => allRooms.some(r => r.topic === t), topic), 'the topic read');
    await quiet();
  };
  const said = {'#log > li.msg': 'first words', '#threadLog > li.msg:last-child': 'see AI-71'};
  for (const [s, words] of Object.entries(said)) {
    await pick(s);
    await topic('AI-7', 'Other ' + s);
    assert.deepEqual(await picked(s), [true, words], s);
  }
  await page.evaluate(() => getSelection().removeAllRanges());
  await topic('AI-7', 'Another'); // named nowhere here: with nothing picked too, both stand as they were drawn
  for (const s of Object.keys(said)) assert.equal((await picked(s))[0], true, s);
  await pick('#log > li.msg');
  await topic('AI-71', 'Copilot');
  assert.deepEqual(await picked('#log > li.msg'), [true, 'first words']);
  await page.evaluate(() => getSelection().removeAllRanges());
  await page.locator('#log > li.msg').first().evaluate(li => { li.tabIndex = 0; li.focus(); });
  await page.evaluate(() => refresh());
  await quiet();
  assert.equal(await page.evaluate(() => document.activeElement.matches('#log > li.msg')), true, 'the keyboard stays');
  await page.evaluate(() => { document.activeElement.blur(); refresh(); });
  for (const s of ['#log', '#threadLog']) await page.locator(`${s} .roomRef[title="Copilot"]`).first().waitFor();
  assert.deepEqual(page.errors, []);
});

test('the panel keeps the rows of people and tasks that read the same', async t => {
  const {d, page, until} = await crew(t);
  const tasks = [{id: 't1', from: 'ann', title: 'a job', state: 'working', progress: '1/5'}, {id: 't2', from: 'bob', title: 'a job done', state: 'completed'}];
  d.on['/api/room'] = u => ({name: 'one', members: d.members, card: d.cards.one || {}, leases: [], asks: [], tasks, pinned: [], entries: d.rooms.one.slice(-u.searchParams.get('limit'))});
  const rows = '#people > li, #tasks > li, #done li';
  const said = async text => { d.say('one', 'bob', 'msg', {text}); await page.locator('#log').getByText(text).waitFor(); };
  const mark = () => page.evaluate(rows => { for (const x of document.querySelectorAll(rows)) x.was = true; }, rows);
  const kept = () => page.evaluate(rows => Object.fromEntries([...document.querySelectorAll(rows)].map(x => [x.dataset.who || x.querySelector('.title')?.textContent || x.className, !!x.was])), rows);
  // What stands is what a panel drawn from nothing would show.
  const same = () => page.evaluate(() => {
    const bare = () => ['#people', '#tasks', '#done ul'].map(q => $(q).innerHTML.replace(/ style="[^"]*"/g, '')).join('\n'), now = bare();
    for (const q of ['#people', '#tasks', '#done ul']) $(q).replaceChildren();
    renderInfo(lastSt);
    return [now, bare()];
  });
  await said('the tasks are read');
  await until(() => page.evaluate(() => document.querySelectorAll('#tasks > li').length === 1 && document.querySelectorAll('#done li').length === 1), 'the tasks in the panel');
  await mark();
  await said('a word');
  assert.deepEqual(await kept(), {me: true, awayHead: true, ann: true, bob: true, 'a job': true, 'a job done': true}, 'a word in the room');
  tasks[0].progress = '2/5';
  await said('a step on');
  await until(() => page.evaluate(() => $('#tasks .count').textContent === '2/5'), 'the task a step on');
  assert.deepEqual(await kept(), {me: true, awayHead: true, ann: true, bob: true, 'a job': false, 'a job done': true}, 'a task a step on');
  let [was, anew] = await same();
  assert.equal(was, anew);
  await mark();
  d.cards.one = {responsible: 'ann'}; // the crown on bob asks «instead of ann?»: its row reads the same and is not the same
  await said('a lead');
  await until(() => page.evaluate(() => !!$('#people .lead.on')), 'the crown on the lead');
  assert.deepEqual(await kept(), {me: false, awayHead: false, ann: false, bob: false, 'a job': true, 'a job done': true}, 'a lead named');
  [was, anew] = await same();
  assert.equal(was, anew);
  assert.deepEqual(page.errors, []);
});

// Each try to make a scheme's drawing better lays a section out anew or wires all the links again, and there were two
// for every box: a plugin of thirty roles with a skill each held the page for minutes, a hundred agent files for five
// seconds, at every look.
test('a scheme of many agents is drawn in a bounded number of tries', async t => {
  const {page} = await crew(t);
  const tries = (nodes, edges, links) => page.evaluate(([nodes, edges, links]) => {
    schemeData = {sections: [{id: 'a', title: 'A', tier: 1, nodes: [{id: 'md', title: 'md', type: 'file'}], edges: []}, {id: 'b', title: 'B', tier: 2, nodes, edges}], links: links.map(id => ({from: {sec: 'a', id: 'md'}, to: {sec: 'b', id}}))};
    $('#scheme').hidden = false;
    const n = {drawn: 0, wired: 0}, was = [drawSection, wires];
    drawSection = (...a) => { n.drawn++; return was[0](...a); };
    wires = (...a) => { n.wired++; return was[1](...a); };
    drawTree(true);
    [drawSection, wires] = was;
    return [document.querySelectorAll('.sBox').length, n.drawn, n.wired];
  }, [nodes, edges, links]);
  const some = (n, id, type) => [...Array(n).keys()].map(i => ({id: id + i, title: id + i, type}));
  const [boxes, drawn] = await tries([...some(40, 's', 'skill'), ...some(40, 'r', 'agent')], some(40, 's').map((s, i) => ({from: s.id, to: 'r' + i})), some(40, 's').map(s => s.id));
  assert.equal(boxes, 81);
  assert.ok(drawn < 30, `the sections laid out ${drawn} times`);
  const [lone, , wired] = await tries(some(100, 'r', 'agent'), [], some(100, 'r').map(r => r.id));
  assert.equal(lone, 101);
  assert.ok(wired < 40, `the links wired ${wired} times`);
  assert.deepEqual(page.errors, []);
});

// The legend has four kinds of line, and a file named by @ in another is read with it: drawn as a link, the scheme said
// CLAUDE.md is a symlink to the AGENTS.md it takes in.
test('a file another takes in is drawn as in the context, not as a symlink', async t => {
  const {page} = await crew(t);
  const kinds = await page.evaluate(() => {
    schemeData = {sections: [{id: 'a', title: 'A', legend: {loads: 'read', link: 'symlink'}, nodes: ['AGENTS.md', 'CLAUDE.md', 'agent'].map(id => ({id, title: id, type: 'file'})), edges: [{from: 'AGENTS.md', to: 'CLAUDE.md', kind: 'import'}, {from: 'CLAUDE.md', to: 'agent'}]}]};
    $('#scheme').hidden = false;
    drawTree(true);
    return [...document.querySelectorAll('.schPlane .e')].map(e => e.getAttribute('class'));
  });
  assert.equal(kinds.length, 2);
  assert.ok(kinds.every(k => k.includes('e-loads')), kinds.join(' | '));
});

// A tab out of sight: hide(page, true) and back.
const hide = (page, yes) => page.evaluate(yes => { Object.defineProperty(document, 'hidden', {configurable: true, get: () => yes}); document.dispatchEvent(new Event('visibilitychange')); }, yes);

test('a tab out of sight counts a permission prompt that comes, and one answered, and is not taken for a look', async t => {
  const {d, page, until, quiet} = await crew(t, {from: Date.now()});
  const asks = [];
  let asking = {};
  d.on['/api/busy'] = u => { asks.push(u.search); return {busy: {}, doing: {}, ctx: {}, listening: [], seen: {}, asking}; };
  await hide(page, true);
  await quiet();
  asks.length = 0;
  asking = {ann: {text: '$ make', at: Date.now()}};
  await page.clock.fastForward(20000);
  await until(async () => await page.title() === 'Crew (1)', 'the prompt in the title');
  assert.ok(asks.length && asks.every(q => q.includes('away=1')), 'the daemon is told nobody looks: ' + asks);
  assert.ok(decodeURIComponent(await page.locator('link[rel=icon]').getAttribute('href')).includes('>1<'), 'on the icon too');
  asking = {};
  await page.clock.fastForward(20000);
  await until(async () => await page.title() === 'Crew', 'the prompt answered elsewhere');
  await hide(page, false);
  await until(() => asks.some(q => !q.includes('away')), 'looked at, it says so');
});

test('the tab of a read-only link is called by its room', async t => {
  const {d, page, until} = await crew(t);
  d.on['/api/whoami'] = () => ({name: 'me', room: 'ae6d99562ec3', shared: true, ui: '1'});
  d.rooms = {ae6d99562ec3: d.rooms.one};
  d.cards = {ae6d99562ec3: {topic: 'Landing'}};
  await page.goto(d.url + '/s/token');
  await page.locator('#log').getByText('first words').waitFor();
  await until(() => d.seen.some(x => x.includes('/s/token/api/busy')), 'who works, read');
  await until(async () => await page.title() === 'Landing · Crew', 'the room in the title');
});

// phone: a browser that takes notifications, played: its one subscription (key: the daemon's it is made for), the
// permission it was given. No push service is asked, and nothing is shown on this machine's screen.
async function phone(c, {key = '', may = 'granted'} = {}) {
  await c.page.addInitScript(({key, may}) => {
    if (!sessionStorage.phone) Object.assign(sessionStorage, {phone: 1, sub: key, may, n: 1});
    const bytes = k => Uint8Array.from(atob(k.replace(/-/g, '+').replace(/_/g, '/')), c => c.charCodeAt(0)).buffer;
    const text = b => btoa(String.fromCharCode(...new Uint8Array(b))).replace(/\+/g, '-').replace(/\//g, '_').replace(/=+$/, '');
    const sub = () => sessionStorage.sub ? {
      endpoint: 'https://push.test/' + sessionStorage.n, options: {applicationServerKey: bytes(sessionStorage.sub)},
      toJSON() { return {endpoint: this.endpoint, keys: {p256dh: 'p', auth: 'a'}}; },
      async unsubscribe() { sessionStorage.sub = ''; return true; },
    } : null;
    const pushManager = {
      getSubscription: async () => sub(),
      subscribe: async ({applicationServerKey: k}) => {
        k = typeof k === 'string' ? k : text(k);
        if (sessionStorage.may !== 'granted') throw new Error('no permission');
        if (sessionStorage.sub && sessionStorage.sub !== k) throw new Error('subscribed with another key');
        if (!sessionStorage.sub) sessionStorage.n = +sessionStorage.n + 1;
        sessionStorage.sub = k;
        return sub();
      },
    }, shown = () => JSON.parse(sessionStorage.shown || '[]'), reg = {pushManager, getNotifications: async () => shown().map(tag => ({tag, close() { sessionStorage.shown = JSON.stringify(shown().filter(x => x !== tag)); }}))};
    Object.defineProperty(navigator, 'serviceWorker', {value: {getRegistration: async () => reg, register: async () => reg, ready: Promise.resolve(reg), addEventListener() {}}});
    Object.defineProperty(window, 'PushManager', {value: function () {}, configurable: true});
    Object.defineProperty(window, 'Notification', {value: {get permission() { return sessionStorage.may; }, requestPermission: async () => sessionStorage.may}});
  }, {key, may});
  c.d.key = 'BOne_Key';
  c.d.on['/api/push'] = q => !q.endpoint ? {key: c.d.key, failed: {}} : c.d.no ? [502, {error: 'the push service said no'}] : {ok: true};
  return {told: () => c.d.sent.filter(x => x.path === '/api/push').map(x => x.body), sub: () => c.page.evaluate(() => sessionStorage.sub), bell: c.page.getByRole('switch', {name: 'Notifications on this device'}),
    settings: async () => { await c.page.goto(c.d.url + '/-/settings'); await c.page.getByRole('switch', {name: 'Notifications on this device'}).waitFor(); }};
}

test('notifications that did not turn on are off, and stay off as the page opens again', async t => {
  const c = await crew(t), {d, page, until, quiet} = c, ph = await phone(c);
  d.no = true;
  await ph.settings();
  await ph.bell.click();
  await page.getByText('the push service said no').waitFor();
  assert.equal(await ph.sub(), '', 'the browser keeps no subscription');
  d.sent.length = 0;
  await ph.settings();
  await quiet();
  assert.deepEqual([await ph.bell.getAttribute('aria-checked'), ph.told()], ['false', []]);
});

test('a subscription the daemon can no longer use, or the browser lost, is made anew as the page opens', async t => {
  const c = await crew(t), {d, page, until} = c, ph = await phone(c, {key: 'BOld_Key'});
  const again = async () => { d.sent.length = 0; await page.reload(); await page.getByText('first words').waitFor(); };
  await again(); // the daemon's push.json is new, its key too: what it signs now this subscription refuses
  await until(() => ph.told().length, 'the new one told');
  assert.deepEqual([await ph.sub(), ph.told().map(b => [b.endpoint, b.old])], ['BOne_Key', [['https://push.test/2', 'https://push.test/1']]]);
  await again();
  await until(() => ph.told().length, 'as it opens');
  assert.deepEqual(ph.told().map(b => [b.endpoint, b.old]), [['https://push.test/2', 'https://push.test/2']], 'one that stands is left alone');
  await page.evaluate(() => { sessionStorage.sub = ''; }); // the browser dropped it and told nobody
  await again();
  await until(() => ph.told().length, 'made anew');
  assert.deepEqual([await ph.sub(), ph.told()[0].endpoint], ['BOne_Key', 'https://push.test/3']);
  await ph.settings();
  await ph.bell.click(); // off is off
  await until(async () => await ph.sub() === '', 'off');
  await page.goto(d.url + '/one');
  await again();
  await page.waitForTimeout(300);
  assert.deepEqual(ph.told(), []);
  await page.evaluate(() => { localStorage.setItem('crew.push', 'true'); sessionStorage.may = 'denied'; }); // the permission taken back in the browser
  await again();
  await page.waitForTimeout(300);
  assert.deepEqual([ph.told(), await page.locator('#err').textContent(), page.errors], [[], '', []]);
});

test('a notification opens its very message: in the page that is open, what is typed kept, or in a new one', async t => {
  if (ENGINE !== 'chromium') return t.skip('only Chromium lets a test into its worker');
  const {d, page, until} = await crew(t);
  for (let i = 0; i < 60; i++) d.rooms.two.push(entry('two', 'bob', 'msg', {text: `line ${i}`}, 7));
  const [far, root] = [d.rooms.two[3], d.rooms.two[40]], reply = entry('two', 'bob', 'msg', {text: '@me said in the thread', thread: root.id}, 1);
  d.rooms.two.push(reply);
  await page.evaluate(async () => { await navigator.serviceWorker.register('/sw.js'); await navigator.serviceWorker.ready; });
  await until(() => page.context().serviceWorkers().length, 'the worker');
  const [sw] = page.context().serviceWorkers();
  const tap = to => sw.evaluate(to => { // no notification is shown for it, and no window comes up on this machine
    WindowClient.prototype.focus = async function () { return this; };
    self.dispatchEvent(Object.assign(new ExtendableEvent('notificationclick'), {notification: {close() {}, data: to}}));
  }, to);
  const inSight = ({id}) => page.evaluate(id => { const r = document.querySelector(`#log li[data-id="${id}"]`)?.getBoundingClientRect(), l = document.querySelector('#log').getBoundingClientRect(); return !!r && r.top >= l.top && r.bottom <= l.bottom; }, id);
  await page.locator('#text').pressSequentially('half a thought');
  await page.evaluate(() => { window.same = true; });
  await tap('/two?at=' + far.id);
  await until(() => inSight(far), 'the message far up');
  assert.deepEqual(await page.evaluate(() => [window.same, location.pathname + location.search, document.querySelector('#text').textContent]), [true, '/two', 'half a thought']);
  await tap('/one');
  await page.locator('#log').getByText('first words').waitFor();
  await tap('/two?at=' + reply.id);
  await page.locator('#threadLog').getByText('said in the thread').waitFor();
  // No page open: the browser opens the address.
  await page.goto(d.url + '/two?at=' + far.id);
  await until(() => inSight(far), 'the message, as the page opens');
  await page.goto(d.url + '/two?at=' + reply.id);
  await page.locator('#threadLog').getByText('said in the thread').waitFor();
  assert.deepEqual([await page.evaluate(() => location.search), page.errors], ['', []]);
});

test('what was answered elsewhere is gone from this device\'s notifications once Crew is open here', async t => {
  const c = await crew(t), {d, page, until} = c;
  await phone(c);
  const ask = d.say('two', 'bob', 'ask', {text: 'go?', to: ['me']});
  d.asks = [{id: ask.id, room: 'two', from: 'bob', to: ['me'], text: 'go?', ts: ask.ts}];
  const busy = asking => { d.on['/api/busy'] = () => ({busy: {}, doing: {}, ctx: {}, listening: [], seen: {}, asking}); }, shown = () => page.evaluate(() => JSON.parse(sessionStorage.shown));
  busy({ann: {text: '$ make', at: 1}});
  await page.evaluate(id => { sessionStorage.shown = JSON.stringify(['ask:' + id, 'ask:gone', 'perm:ann:1', 'perm:bob:1', 'msg:1', 'on']); }, ask.id);
  await page.reload();
  await until(async () => (await shown()).length < 5, 'the answered ones gone');
  assert.deepEqual(await shown(), ['ask:' + ask.id, 'perm:ann:1', 'msg:1', 'on']);
  d.asks = [];
  busy({});
  d.say('two', 'me', 'answer', {ask: ask.id, text: 'yes'}); // answered on another device while this page stands
  await until(async () => (await shown()).length < 3, 'the rest');
  assert.deepEqual(await shown(), ['msg:1', 'on']);
  await page.evaluate(() => { sessionStorage.shown = JSON.stringify(['ask:last', 'msg:1']); });
  await page.reload(); // nothing at all waits by the time the page opens
  await until(async () => (await shown()).length < 2, 'the last one answered');
  assert.deepEqual(await shown(), ['msg:1']);
});

test('the human\'s island answers whole: it rises to the pointer, gives under a press, and a press at its very edge still opens the settings', async t => {
  const {page} = await crew(t, {reducedMotion: 'no-preference'});
  const isle = page.locator('#prefs'), scale = () => isle.evaluate(n => +getComputedStyle(n).scale || 1);
  const until = (at, why) => page.waitForFunction(v => Math.abs((+getComputedStyle(document.querySelector('#prefs')).scale || 1) - v) < .001, at, {timeout: 3000}).catch(async () => assert.fail(why + ': ' + await scale()));
  const b = await isle.boundingBox();
  await page.mouse.move(b.x + 2, b.y + b.height / 2);
  await until(1.02, 'under the pointer');
  assert.equal(await page.locator('#prefsBtn').evaluate(n => getComputedStyle(n).backgroundColor), 'rgba(0, 0, 0, 0)', 'nothing lights up inside it');
  await page.mouse.down();
  await until(.96, 'under a press');
  await page.mouse.up();
  await page.waitForFunction(() => document.body.classList.contains('settings'), null, {timeout: 3000});
  await until(1.02, 'let go');
  await page.mouse.move(b.x + 400, 20);
  await until(1, 'the pointer gone');
});

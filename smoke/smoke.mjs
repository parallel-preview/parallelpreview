// Walks one piece of work on a running ParallelPreview (run.sh starts it): what the AI does over MCP, what the person
// does in the app, and what the clone and the AI testers do in between. Stops at the first thing that is not so.
import assert from 'node:assert/strict';
import { execFileSync } from 'node:child_process';
import { mkdirSync, readFileSync, writeFileSync } from 'node:fs';
import { join } from 'node:path';
import { Client } from '@modelcontextprotocol/sdk/client/index.js';
import { StdioClientTransport } from '@modelcontextprotocol/sdk/client/stdio.js';
import { chromium } from 'playwright';

const { TOKEN, URL: ORIGIN, OUT } = process.env;
const started = Date.now();
const ok = (what) => console.log(`${((Date.now() - started) / 1000).toFixed(0).padStart(4)}s  ${what}`);
const sleep = (ms) => new Promise((resolve) => setTimeout(resolve, ms));
async function until(what, seconds, check) {
  for (const end = Date.now() + seconds * 1000; ; await sleep(500)) {
    const found = await check();
    if (found) return found;
    if (Date.now() > end) throw new Error(`${what}: not within ${seconds}s`);
  }
}

// ---- the person's app ----
mkdirSync(OUT, { recursive: true });
execFileSync('python3', ['-c', `
import math, random, struct, sys, wave
w = wave.open(sys.argv[1], 'wb'); w.setparams((1, 2, 48000, 0, 'NONE', ''))
for second, loud in enumerate([0, 1, 1, 0, 0, 0, 0, 0]):
    w.writeframes(b''.join(struct.pack('<h', int((9000 * math.sin(i / 20) if loud else 0) + random.randint(-20, 20))) for i in range(48000)))
`, join(OUT, 'speech.wav')]);
const browser = await chromium.launch({ args: ['--no-sandbox', '--use-fake-ui-for-media-stream', '--use-fake-device-for-media-stream', `--use-file-for-fake-audio-capture=${join(OUT, 'speech.wav')}`] });
async function signedIn(options) {
  const page = await (await browser.newContext({ locale: 'en-US', ...options })).newPage();
  page.on('pageerror', (err) => { throw err; });
  await page.goto(`${ORIGIN}/#token=${TOKEN}`);
  await page.waitForURL((url) => !url.hash.includes('token='));
  return page;
}
const computer = await signedIn({ viewport: { width: 1280, height: 800 } });
let picturesTaken = 2;
const see = (name, page = p) => page.screenshot({ path: join(OUT, `${++picturesTaken}-${name}.png`) });

// ---- the AI: a client that runs the adapter, on a computer with one past conversation ----
const home = join(OUT, 'home'), site = join(home, 'yoga');
mkdirSync(site, { recursive: true });
mkdirSync(join(home, '.claude', 'projects', 'yoga'), { recursive: true });
writeFileSync(join(home, '.claude', 'projects', 'yoga', 'past.jsonl'), [
  { type: 'assistant', cwd: site, message: { id: 'm1', content: [{ type: 'text', text: 'Here is the class list.' }] } },
  { type: 'user', cwd: site, message: { content: 'make the buttons bigger' }, timestamp: new Date().toISOString() },
].map((line) => JSON.stringify(line)).join('\n') + '\n');
const ai = new Client({ name: 'claude-code', version: '1.0.0' });
const adapter = new StdioClientTransport({ command: process.execPath, args: [new URL('../adapter/index.mjs', import.meta.url).pathname], cwd: site, stderr: 'pipe',
  env: { PATH: process.env.PATH, HOME: home, PARALLELPREVIEW_URL: ORIGIN, PARALLELSANDBOX_NO_BROWSER: '1' } });
let adapterSaid = '';
adapter.stderr.on('data', (chunk) => { adapterSaid += chunk; writeFileSync(join(OUT, 'adapter.log'), adapterSaid); });
await ai.connect(adapter);
const signIn = await until('the adapter asks to sign in', 30, () => adapterSaid.match(/Sign in to ParallelPreview: (\S+)/)?.[1]);
await computer.goto(signIn);
await computer.getByRole('heading', { name: 'Connected' }).waitFor();
await until('the adapter connects', 30, () => adapterSaid.includes('connected to'));
ok('the adapter signed in to this server');
const last = {};
async function call(name, args) {
  const result = last[name] = await ai.callTool({ name, arguments: args }, undefined, { timeout: 900_000, resetTimeoutOnProgress: true });
  const texts = result.content.filter((c) => c.type === 'text').map((c) => c.text);
  assert(!result.isError, `${name}: ${texts.join('\n')}`);
  for (const text of texts) { try { return JSON.parse(text); } catch { /* the next one */ } }
  return { text: texts.join('\n') };
}
// ---- the app's API, signed in as the owner ----
async function api(path, method = 'GET', body) {
  const res = await fetch(`${ORIGIN}/v1${path}`, { method, headers: { Authorization: `Bearer ${TOKEN}`, 'Content-Type': 'application/json' }, body: body && JSON.stringify(body) });
  const text = await res.text();
  assert(res.ok, `${method} ${path}: ${res.status} ${text}`);
  return text ? JSON.parse(text) : {};
}
const calls = async () => JSON.parse(execFileSync('docker', ['compose', '-p', 'parallelpreview-smoke', 'exec', '-T', 'model', 'python3', '-c',
  "import urllib.request;print(urllib.request.urlopen('http://127.0.0.1:8000/calls').read().decode())"], { encoding: 'utf8' }));

// ---- a draft ----
const draft = await call('sandbox_draft', { topic: 'Class booking', note: 'One class, one button', boards: [{ title: 'Book a class', phones: [{ html: '<h1>Morning yoga</h1><p>Tuesday 8:00</p><button>Book</button>', notes: [{ text: 'One tap books it', new: true }] }] }] });
const picture = last.sandbox_draft.content.find((c) => c.type === 'image');
assert(picture, 'the draft comes back as a picture');
writeFileSync(join(OUT, '1-draft.png'), Buffer.from(picture.data, 'base64'));
ok(`draft drawn (${draft.designId})`);

// ---- a box, and the version built in it ----
const box = await call('sandbox_start', { name: 'Yoga class booking', goal: 'A page to book a yoga class', services: [{ name: 'web', port: 3000, web: true }] });
ok(`box ${box.id}`);
const page = '<!doctype html><meta name=viewport content="width=device-width"><title>Yoga</title><body style="font-family:sans-serif;padding:24px"><h1>Morning yoga</h1><p>Tuesday 8:00, 12 spots</p><button id=b style="font-size:12px" onclick="this.textContent=\'Booked!\'">Book</button><p><input id=n placeholder="Your name" oninput="document.title=this.value"></p></body>';
writeFileSync(join(site, 'index.html'), page);
await call('sandbox_sync', { id: box.id, localPath: site, dest: 'site' });
await call('sandbox_exec', { id: box.id, note: 'Serve the booking page', cwd: 'site', cmd: 'python3 -m http.server 3000', background: true, readyPort: 3000 });
await call('sandbox_procs', { id: box.id, action: 'wait', until: 'ready', readyPort: 3000, bgId: last.sandbox_exec.content.map((c) => c.text?.match(/"bgId": ?"([^"]+)"/)?.[1]).find(Boolean) });
await call('sandbox_exec', { id: box.id, note: 'Note what was built', cwd: 'site', cmd: 'wc -c < index.html > size.txt' });
await call('sandbox_pull', { id: box.id, path: 'site/size.txt', localPath: join(site, 'size.txt') });
assert.equal(Number(readFileSync(join(site, 'size.txt'), 'utf8')), Buffer.byteLength(page));
ok('the page went from this computer to the box, and a file came back');
const shot = await call('sandbox_shot', { id: box.id, target: 'url', url: 'http://localhost:3000/' });
const shotFile = Buffer.from(await (await fetch(shot.url)).arrayBuffer());
assert.equal(shotFile.subarray(1, 4).toString(), 'PNG');
writeFileSync(join(OUT, '2-shot.png'), shotFile);
ok('page served and shot');

// ---- what the clone learned from the past conversation: the adapter reads it once, a minute after it starts ----
await until('the clone learns a line', 150, async () => (await api('/twin')).rules.find((rule) => rule.text === 'wants every button large enough to tap'));
ok('the clone learned how the person reviews from what they said before');

// ---- hand over: the clone uses the version ----
const review = await call('sandbox_review', { id: box.id, what: 'Tap Book on the Tuesday class: the button turns to Booked!', open: 'web', port: 3000, waitSec: 0 });
const twin = await until('the clone finishes', 120, async () => { const run = await api(`/boxes/${box.id}/twin`); assert.notEqual(run.status, 'failed', run.error); return run.status === 'ready' && run; });
assert.deepEqual(twin.findings.map((f) => f.text), ['Make the Book button bigger.', 'Show which class was booked.']);
ok('the clone used the version and marked 2 things');

// ---- AI testers ----
await api(`/boxes/${box.id}/publish`, 'PUT', { humans: 1, rewardKind: 'none', rewardAmount: 0, ais: 2, aiAuto: false, reportMode: 'pick' });
const sent = await until('the AI testers finish', 180, async () => { const state = await api(`/boxes/${box.id}/publish`); return state.publish.aisDone === 2 && state; });
const testers = sent.testers.filter((t) => t.kind === 'ai');
assert.equal(testers.length, 2);
for (const tester of testers) { assert(tester.findings.length > 0, tester.error || 'a tester found nothing'); assert(tester.steps.every((s) => s.imageUrl), 'every step has its picture'); }
ok('2 AI testers used it');
const asked = await calls();
assert(asked.filter((c) => ['clone', 'tester'].includes(c.kind)).every((c) => c.images === 1 && c.readable), 'the model gets every screen as a picture it can read');
assert(asked.filter((c) => ['clone', 'verdict'].includes(c.kind)).every((c) => c.knows), 'the clone goes by what it learned');
assert(asked.some((c) => c.kind === 'verdict' && c.images === 2 && c.readable), 'the clone looks at every screen again before it says what to change');
assert(asked.filter((c) => c.kind !== 'speech').every((c) => c.shaped), 'every answer the server reads as JSON is written to a schema');

// ---- the person: use it, circle, talk ----
const p = await signedIn({ viewport: { width: 390, height: 844 }, deviceScaleFactor: 2, isMobile: true, hasTouch: true, permissions: ['microphone'] });
await p.getByText('Yoga class booking').first().waitFor();
await see('list');
await p.goto(`${ORIGIN}/design/${draft.designId}`);
await p.getByTestId('draft-canvas-heading').click(); // a phone keeps the page's own actions in the menu its title opens
await p.getByTestId('design-final-toggle').waitFor();
await see('draft');
ok("the draft's own link opens in the app: the owner can make it final");
const framed = await computer.context().newPage();
await framed.setContent(`<iframe style="width:390px;height:800px" src="${ORIGIN}/box/${box.id}#token=${TOKEN}"></iframe>`);
await framed.frameLocator('iframe').getByTestId('box-page-use').waitFor();
await framed.close();
ok('the app is the same inside another page');
await p.goto(review.shareUrl);
await p.getByTestId('box-page-use').click();
const consent = p.getByTestId('voice-consent-allow').or(p.getByTestId('review-consent-allow'));
const controls = p.getByTestId('review-use-controls');
await consent.or(controls).first().waitFor();
if (await consent.count()) { await see('consent'); await consent.first().click(); }
await controls.waitFor();
const frame = await until('the version opens', 30, () => p.frames().find((f) => new RegExp(`^http://${box.id}-`).test(f.url())));
await frame.getByText('Book', { exact: true }).click();
await frame.getByText('Booked!').waitFor();
await p.getByTestId('review-live-transcript').getByText('Please make the button bigger.').waitFor({ timeout: 30_000 });
await see('using-and-talking');
ok('the person used the version; what they said was turned into text');
await p.getByTestId('review-laser').click();
const at = await p.locator('iframe').boundingBox();
const circle = async (x, y, points) => { await p.mouse.move(x + points[0][0], y + points[0][1]); await p.mouse.down(); for (const [dx, dy] of points) await p.mouse.move(x + dx, y + dy, { steps: 5 }); await p.mouse.up(); };
await circle(at.x, at.y, [[20, 120], [90, 110], [120, 140], [80, 165], [30, 150], [22, 122]]);
await p.getByTestId('review-screenshot').click();
const stage = await p.getByTestId('report-draw-stage').boundingBox();
await circle(stage.x, stage.y, [[20, 140], [110, 135], [115, 175], [60, 180], [22, 175], [20, 138]]);
await p.getByTestId('report-explain').fill('This button is too small to tap');
await see('circled');
await p.getByTestId('report-editor-save').click();
await p.getByTestId('review-finish-recording').click();
await p.getByTestId('review-send').first().waitFor({ timeout: 30_000 });
await see('report');
await p.getByTestId('review-send').first().click();
ok('the person circled the button and sent it');

// ---- back with the AI ----
const heard = await call('sandbox_review', { id: box.id, reviewId: review.reviewId, waitSec: 60 });
const text = JSON.stringify(last.sandbox_review.content.filter((c) => c.type === 'text'));
for (const said of ['This button is too small to tap', 'Please make the button bigger.']) assert(text.includes(said), `the AI gets "${said}": ${text.slice(0, 2000)}`);
assert(heard.status !== 'waiting');
ok('the AI got the report');
await see('sent');

// ---- the person takes over the box's screen ----
await call('sandbox_exec', { id: box.id, background: true, note: 'Open the page on the box screen', cmd: 'chromium --no-sandbox --kiosk --window-size=1280,800 --user-data-dir=/tmp/chrome-smoke http://localhost:3000/' });
const windowTitle = async () => { await call('sandbox_exec', { id: box.id, note: 'Read the window title', readOnly: true, cmd: "DISPLAY=:99 xdotool search --onlyvisible --class chromium getwindowname %@" }); return JSON.stringify(last.sandbox_exec.content); };
await until('the page opens on the box screen', 30, async () => (await windowTitle()).includes('Yoga'));
const takeover = call('sandbox_takeover', { id: box.id, reason: 'Type your name' });
takeover.catch(() => {}); // awaited below; a failure before then stops the walk at the step that sees it
await until('the takeover is waiting for the person', 30, async () => (await api('/boxes')).boxes.find((b) => b.id === box.id && b.waiting?.kind === 'takeover'));
await computer.goto(`${ORIGIN}/box/${box.id}`);
await computer.getByTestId('box-main-takeover').click();
const screen = computer.getByTestId('takeover-stage');
await computer.getByTestId('return-button').waitFor();
await sleep(1500); // the box's screen takes the shape of the window it is seen in
await call('sandbox_exec', { id: box.id, note: 'Read the screen size', readOnly: true, cmd: 'DISPLAY=:99 xdotool getdisplaygeometry' });
const [, wide, high] = JSON.stringify(last.sandbox_exec.content).match(/(\d+) (\d+)\\+n/).map(Number);
const stageBox = await screen.boundingBox(), scale = Math.min(stageBox.width / wide, stageBox.height / high);
await computer.mouse.click(stageBox.x + (stageBox.width - wide * scale) / 2 + 120 * scale, stageBox.y + (stageBox.height - high * scale) / 2 + 192 * scale); // the name field
await computer.keyboard.type('Mina');
await see('takeover', computer);
await until('the name typed in the app arrives on the box screen', 15, async () => (await windowTitle()).includes('Mina'));
await computer.getByTestId('return-button').click();
await takeover;
ok('the person took over the screen, typed, and handed it back');
await browser.close();

// ---- done ----
await call('sandbox_stop', { id: box.id });
await until('the box is gone', 60, () => !execFileSync('docker', ['ps', '-q', '--filter', `name=ppbox-${box.id}`], { encoding: 'utf8' }).trim());
ok('the box is closed');
await ai.close();
console.log(`\nAll of it works. Pictures: ${OUT}`);
process.exit(0);

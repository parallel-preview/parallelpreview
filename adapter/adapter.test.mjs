// When the sync file-selection rules are wrong, the box is missing files or gigabytes get uploaded; both are hard to track down, so these pure functions are tested.
import { strict as assert } from "node:assert";
import { execFileSync, spawn, spawnSync } from "node:child_process";
import { createReadStream, lstatSync, mkdirSync, mkdtempSync, readdirSync, rmSync, statSync, symlinkSync, writeFileSync, readFileSync, existsSync } from "node:fs";
import { createServer } from "node:http";
import { tmpdir } from "node:os";
import { join } from "node:path";
import test from "node:test";
import { fileURLToPath } from "node:url";
import { mkdtempSync as mkdtempFeedback, rmSync as rmFeedback } from "node:fs";
import { tmpdir as feedbackTmp } from "node:os";
import { after as afterAllFeedback } from "node:test";
// Adapter runs write feedback tickets and start a relay; keep both out of the real home directory.
const feedbackDir = mkdtempFeedback(`${feedbackTmp()}/psbx-adapter-feedback-`);
afterAllFeedback(() => rmFeedback(feedbackDir, { recursive: true, force: true }));

// Fake server: records the requests the adapter makes (heartbeat, leave, the tar.gz uploaded by sync).
// The sync upload is unpacked into a fake /work the way boxd does it (fakeWork/<dest>, merged over what is there) and answers changed;
// a dest in failDests answers 409, like a frozen box; one in failOnce answers that status code the first time; one in slowAnswer answers long after the whole upload arrived.
// fullOutputs are fake full exec output URLs (outputUrl); downloads are fake presigned download URLs, whose values are the { status, body } answered in order.
const seen = [];
const fakeWork = mkdtempSync(join(tmpdir(), "psbx-fakework-"));
const failDests = new Set();
const failOnce = new Map();
const slowAnswer = new Set();
const fullOutputs = new Map();
const downloads = new Map();
const api = createServer((req, res) => {
  const chunks = [];
  req.on("data", (c) => chunks.push(c));
  req.on("end", () => {
    const raw = Buffer.concat(chunks);
    seen.push({ method: req.method, url: req.url, headers: req.headers, body: raw.toString(), raw });
    if (fullOutputs.has(req.url)) {
      res.writeHead(200, { "Content-Type": "text/plain" });
      res.end(fullOutputs.get(req.url));
      return;
    }
    if (downloads.has(req.url)) {
      const queue = downloads.get(req.url);
      const next = queue.length > 1 ? queue.shift() : queue[0];
      res.writeHead(next.status, { "Content-Type": "application/octet-stream" });
      res.end(next.body || "");
      return;
    }
    const sync = req.url.match(/^\/v1\/boxes\/[^/]+\/sync\?dest=([^&]*)/);
    if (sync) {
      const dest = decodeURIComponent(sync[1]);
      if (failDests.has(dest)) {
        res.writeHead(409, { "Content-Type": "application/json" });
        res.end('{"error":"box frozen"}');
        return;
      }
      if (failOnce.has(dest)) {
        const status = failOnce.get(dest);
        failOnce.delete(dest);
        res.writeHead(status, { "Content-Type": "application/json" });
        res.end('{"error":"bad gateway"}');
        return;
      }
      if (slowAnswer.has(dest)) {
        setTimeout(() => {
          res.writeHead(200, { "Content-Type": "application/json" });
          res.end('{"ok":true}');
        }, 5_000).unref();
        return;
      }
      const into = join(fakeWork, dest);
      mkdirSync(into, { recursive: true });
      const names = execFileSync("tar", ["-tzf", "-"], { input: raw, encoding: "utf8" }).split("\n").filter((n) => n && !n.endsWith("/"));
      execFileSync("tar", ["-xzf", "-", "-C", into], { input: raw });
      res.writeHead(200, { "Content-Type": "application/json" });
      res.end(JSON.stringify({ ok: true, dest, changed: names.length }));
      return;
    }
    res.writeHead(200, { "Content-Type": "application/json" });
    res.end('{"ok":true}');
  });
});
await new Promise((r) => api.listen(0, "127.0.0.1", r));
api.unref();

// Imports run before the assignments at the top of the file, so env vars must be set before the dynamic import.
process.env.PSBX_ADAPTER_NO_CONNECT = "1";
// Progress is reported every 200 ms (SILENCE_MS / 3) and the wait for an answer after the upload is capped at 1.5 s, so tests do not wait the real 10 s and 10 min.
process.env.PSBX_ADAPTER_SILENCE_MS = "600";
process.env.PSBX_ADAPTER_ANSWER_MS = "1500";
process.env.PARALLELSANDBOX_API_KEY = process.env.PARALLELSANDBOX_API_KEY || "test-key";
process.env.PARALLELSANDBOX_API_URL = `http://127.0.0.1:${api.address().port}`;
const { AGENT_ID, archiveCommit, baselineDest, boxRel, copyInto, gitFileList, globMatcher, ignoredTopLevel, localTool, matchStartedBox, networkCode, networkFailure, presence, pullTool, repoName, reviewWaitBudget, setBoxExecForTest, setBoxGetForTest, staleEntries, staleSyncWarning, syncTool, toolsHash, unpackDirectory, workRel } = await import("./index.mjs");

// Fake sandbox_exec: runs the command locally with /work replaced by fakeWork. Comparing, deleting and checking whether dest is a directory all go through here.
const execs = [];
function localExec({ cmd }) {
  execs.push(cmd);
  const r = spawnSync("bash", ["-c", cmd.replaceAll("/work/", `${fakeWork}/`)], { encoding: "utf8" });
  return { exitCode: r.status, stdout: r.stdout, stderr: r.stderr, truncated: false };
}
setBoxExecForTest(async (args) => ({ content: [{ type: "text", text: JSON.stringify(localExec(args)) }] }));

function repo() {
  const dir = mkdtempSync(join(tmpdir(), "psbx-adapter-test-"));
  const git = (...args) => execFileSync("git", ["-C", dir, ...args], { encoding: "utf8" });
  git("init", "-q");
  git("config", "user.email", "t@example.com");
  git("config", "user.name", "t");
  writeFileSync(join(dir, ".gitignore"), "dist\nnode_modules\n");
  writeFileSync(join(dir, "main.go"), "package main\n");
  mkdirSync(join(dir, "dist"));
  writeFileSync(join(dir, "dist", "bundle.js"), "built\n");
  git("add", "-A");
  git("commit", "-qm", "first");
  return { dir, git };
}

test("ignored top-level names that were not sent are reported, not skipped silently", () => {
  const { dir } = repo();
  try {
    assert.deepEqual(ignoredTopLevel(dir), { skipped: ["dist"], partiallyIgnored: [], configs: [] });
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

test("commit mode sends that commit's tree, without uncommitted changes in the working tree", () => {
  const { dir, git } = repo();
  let made;
  try {
    writeFileSync(join(dir, "main.go"), "package main // 別人還沒提交的半成品\n");
    writeFileSync(join(dir, "broken.go"), "這個編不過\n");
    const head = git("rev-parse", "HEAD").trim();
    made = archiveCommit(dir, head);
    assert.equal(made.error, undefined);
    assert.equal(readFileSync(join(made.dir, "main.go"), "utf8"), "package main\n");
    assert.equal(existsSync(join(made.dir, "broken.go")), false);
  } finally {
    if (made?.dir) rmSync(made.dir, { recursive: true, force: true });
    rmSync(dir, { recursive: true, force: true });
  }
});

test("alsoPaths lays the files being edited back over the clean tree", () => {
  const { dir, git } = repo();
  let made;
  try {
    writeFileSync(join(dir, "main.go"), "package main // 我的改動\n");
    made = archiveCommit(dir, git("rev-parse", "HEAD").trim());
    assert.equal(copyInto(dir, made.dir, ["main.go"]).error, undefined);
    assert.equal(readFileSync(join(made.dir, "main.go"), "utf8"), "package main // 我的改動\n");
    assert.match(copyInto(dir, made.dir, ["nope.go"]).error, /not found/);
  } finally {
    if (made?.dir) rmSync(made.dir, { recursive: true, force: true });
    rmSync(dir, { recursive: true, force: true });
  }
});

// alsoPaths given a folder (renderer/src/components/plugins/foo) must not leave an extra foo/foo/ level in the box:
// vite would fail resolving imports from that stale copy, and tsc would check it too.
test("alsoPaths with a folder: replaced wholesale by the working-tree copy, no extra level, locally deleted files gone, ignored files not brought", () => {
  const { dir, git } = repo();
  let made;
  try {
    const ui = join(dir, "web", "ui");
    mkdirSync(join(ui, "pages"), { recursive: true });
    writeFileSync(join(ui, "a.ts"), "export const a = 1;\n");
    writeFileSync(join(ui, "old.ts"), "import '../gone';\n");
    writeFileSync(join(ui, "pages", "p.ts"), "p\n");
    git("add", "-A");
    git("commit", "-qm", "ui");
    writeFileSync(join(ui, "a.ts"), "export const a = 2; // 我的改動\n");
    rmSync(join(ui, "old.ts"));
    writeFileSync(join(ui, "new.ts"), "還沒 add 的新檔\n");
    mkdirSync(join(ui, "node_modules", "x"), { recursive: true });
    writeFileSync(join(ui, "node_modules", "x", "index.js"), "本機裝的\n");
    made = archiveCommit(dir, git("rev-parse", "HEAD").trim());
    const got = join(made.dir, "web", "ui");

    assert.equal(copyInto(dir, made.dir, ["web/ui"]).error, undefined);
    assert.ok(!existsSync(join(got, "ui")), "no extra web/ui/ui level");
    assert.equal(readFileSync(join(got, "a.ts"), "utf8"), "export const a = 2; // 我的改動\n");
    assert.equal(readFileSync(join(got, "new.ts"), "utf8"), "還沒 add 的新檔\n");
    assert.equal(readFileSync(join(got, "pages", "p.ts"), "utf8"), "p\n");
    assert.ok(!existsSync(join(got, "old.ts")), "a locally deleted file must not come back from the commit's copy");
    assert.ok(!existsSync(join(got, "node_modules")), "files ignored by .gitignore are not sent, so they do not overwrite what the box installed itself");

    assert.equal(copyInto(dir, made.dir, ["web/ui/"], true).error, undefined);
    assert.ok(existsSync(join(got, "node_modules", "x", "index.js")), "includeIgnored copies the whole folder as it is on disk");
    assert.ok(!existsSync(join(got, "ui")));

    assert.match(copyInto(dir, made.dir, ["dist"]).error, /includeIgnored/, "a wholly ignored folder must not be sent silently as an empty one");
  } finally {
    if (made?.dir) rmSync(made.dir, { recursive: true, force: true });
    rmSync(dir, { recursive: true, force: true });
  }
});

// copyInto first deletes the existing copy in the tree: once a path escapes the temp tree, it would delete real files elsewhere.
test("alsoPaths cannot delete or write outside the tree: ../, absolute paths and escaping links are refused", () => {
  const { dir, git } = repo();
  const outside = mkdtempSync(join(tmpdir(), "psbx-outside-"));
  let made;
  try {
    writeFileSync(join(outside, "keep.txt"), "別刪我\n");
    symlinkSync(outside, join(dir, "linked"));
    git("add", "-A");
    git("commit", "-qm", "link");
    made = archiveCommit(dir, "HEAD");
    for (const rel of ["../x", outside, ".", "linked/keep.txt"]) {
      assert.ok(copyInto(dir, made.dir, [rel]).error, `${rel} must be refused`);
    }
    assert.equal(copyInto(dir, made.dir, ["linked"]).error, undefined, "the link itself is still copied");
    assert.equal(readFileSync(join(outside, "keep.txt"), "utf8"), "別刪我\n");
  } finally {
    if (made?.dir) rmSync(made.dir, { recursive: true, force: true });
    rmSync(dir, { recursive: true, force: true });
    rmSync(outside, { recursive: true, force: true });
  }
});

test("commit + alsoPaths folder: the upload carries the working-tree copy, with no nested folder of the same name", async () => {
  const { dir, git } = repo();
  const box = mkdtempSync(join(tmpdir(), "psbx-box-"));
  try {
    mkdirSync(join(dir, "ui"));
    writeFileSync(join(dir, "ui", "a.ts"), "1\n");
    git("add", "-A");
    git("commit", "-qm", "ui");
    writeFileSync(join(dir, "ui", "a.ts"), "2\n");
    const res = await syncTool({ id: "bx", localPath: dir, dest: "app", commit: "HEAD", alsoPaths: ["ui"] });
    assert.equal(res.isError, false, res.content[0].text);
    const upload = seen.findLast((r) => r.url.startsWith("/v1/boxes/bx/sync?dest=app"));
    execFileSync("tar", ["-xzf", "-", "-C", box], { input: upload.raw });
    assert.equal(readFileSync(join(box, "ui", "a.ts"), "utf8"), "2\n");
    assert.ok(!existsSync(join(box, "ui", "ui")), "no extra ui/ui level in the box");
    assert.equal(readFileSync(join(box, "main.go"), "utf8"), "package main\n");
  } finally {
    rmSync(dir, { recursive: true, force: true });
    rmSync(box, { recursive: true, force: true });
  }
});

test("repo name comes from the working tree root; outside git it is an empty string", () => {
  const { dir } = repo();
  const plain = mkdtempSync(join(tmpdir(), "psbx-plain-"));
  try {
    assert.equal(repoName(join(dir)), dir.split("/").pop());
    assert.equal(repoName(plain), "");
  } finally {
    rmSync(dir, { recursive: true, force: true });
    rmSync(plain, { recursive: true, force: true });
  }
});

test("a tracked file deleted locally must not stay in the file list", () => {
  const { dir, git } = repo();
  rmSync(join(dir, "main.go"));
  const list = gitFileList(dir).toString("utf8").split("\0").filter(Boolean);
  assert.ok(!list.includes("main.go"), `deleted file still listed; tar fails with Cannot stat and the whole sync dies: ${list.join(",")}`);
  assert.ok(list.includes(".gitignore"), "the other files are still sent");
  git("status");
});

test("a directory with only some files ignored is not reported as unsent", () => {
  const { dir, git } = repo();
  try {
    mkdirSync(join(dir, "config"));
    writeFileSync(join(dir, "config", "app.json"), "{}\n");
    writeFileSync(join(dir, "config", "secrets.json"), "{}\n");
    writeFileSync(join(dir, ".gitignore"), "dist\nnode_modules\nconfig/secrets.json\n");
    git("add", "-A");
    git("commit", "-qm", "config");
    const r = ignoredTopLevel(dir);
    assert.deepEqual(r.skipped, ["dist"], "only dist is wholly unsent");
    assert.deepEqual(r.partiallyIgnored, ["config"], "config is sent, just missing a few files");
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

test("sandbox_pull of a folder: its contents go straight into localPath, without an extra folder level", async () => {
  const dir = mkdtempSync(join(tmpdir(), "psbx-pull-"));
  try {
    // Packed the way the box does it: tar -czf <file> -C <parent> <folder name>
    mkdirSync(join(dir, "box", "app", "dist", "assets"), { recursive: true });
    writeFileSync(join(dir, "box", "app", "dist", "index.html"), "<html></html>\n");
    writeFileSync(join(dir, "box", "app", "dist", "assets", "a.js"), "x\n");
    const archive = join(dir, "dist.tar.gz");
    execFileSync("tar", ["-czf", archive, "-C", join(dir, "box", "app"), "dist"]);
    const target = join(dir, "local", "dist");
    await unpackDirectory(createReadStream(archive), target);
    assert.equal(readFileSync(join(target, "index.html"), "utf8"), "<html></html>\n");
    assert.equal(readFileSync(join(target, "assets", "a.js"), "utf8"), "x\n");
    assert.ok(!existsSync(join(target, "dist")), "no extra dist/dist level");
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

test("localPath of a single file does not say 'directory not found'", async () => {
  const dir = mkdtempSync(join(tmpdir(), "psbx-onefile-"));
  try {
    const file = join(dir, "patch.diff");
    writeFileSync(file, "--- a\n+++ b\n");
    const res = await syncTool({ id: "bx", localPath: file, dest: "d", commit: "HEAD" });
    const text = res.content[0].text;
    assert.ok(!text.includes("local directory not found"), `the file exists, so it must not say directory not found: ${text}`);
    assert.ok(text.includes("single file"), `commit with a single file must explain why it is not allowed: ${text}`);
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

// A baseline is only worth anything if both sides pick the same files. If commit mode went through the blocklist path
// it would drop git-tracked directories like dist, so the same test would have dist in the working-tree copy
// but not in the baseline, the results would differ, and the comparison would be wasted.
test("commit mode skips the blocklist: a git-tracked dist is sent just like the working-tree copy", () => {
  const { dir, git } = repo();
  try {
    // dist starts in .gitignore and is then tracked: git archive includes it, but the blocklist would drop it.
    writeFileSync(join(dir, ".gitignore"), "node_modules\n");
    git("add", "-A");
    git("commit", "-qm", "track dist");

    const out = execFileSync("git", ["-C", dir, "ls-tree", "-r", "--name-only", "HEAD"], { encoding: "utf8" });
    assert.ok(out.includes("dist/bundle.js"), `this commit must really track dist: ${out}`);

    const made = archiveCommit(dir, "HEAD");
    assert.ok(!made.error, made.error);
    try {
      assert.ok(existsSync(join(made.dir, "dist", "bundle.js")),
        "the git archive tree contains dist; the blocklist would only drop it at upload");
    } finally {
      rmSync(made.dir, { recursive: true, force: true });
    }
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

test("the baseline copy goes to <dest>-baseline", () => {
  assert.equal(baselineDest("api"), "api-baseline");
  assert.equal(baselineDest("repo/sub"), "repo/sub-baseline");
});

test("agent id has the format the server accepts (alphanumerics, -, _, up to 64 characters)", () => {
  assert.match(AGENT_ID, /^[A-Za-z0-9_-]{1,64}$/);
});

test("heartbeat and leave go to this conversation's own id, with the API key and X-Psbx-Agent", async () => {
  seen.length = 0;
  assert.equal(await presence("heartbeat", 2000), true);
  assert.equal(await presence("leave", 2000), true);
  assert.deepEqual(seen.map((r) => `${r.method} ${r.url}`), [`POST /v1/agents/${AGENT_ID}/heartbeat`, `POST /v1/agents/${AGENT_ID}/leave`]);
  for (const r of seen) {
    assert.equal(r.headers.authorization, `Bearer ${process.env.PARALLELSANDBOX_API_KEY}`);
    assert.equal(r.headers["x-psbx-agent"], AGENT_ID);
  }
});

// Two ways a conversation gets closed: the client closes stdin, or sends a termination signal. Both must call leave before exiting, so the box shows "AI stopped".
async function childLeaves(howToClose, wantCode) {
  const index = fileURLToPath(new URL("./index.mjs", import.meta.url));
  const script = `process.env.PSBX_ADAPTER_NO_CONNECT = "1";
    const m = await import(${JSON.stringify(index)});
    m.watchForExit(); m.startPresence(); process.stdin.resume();
    console.log(m.AGENT_ID);`;
  const child = spawn(process.execPath, ["--input-type=module", "-e", script], {
    env: { ...process.env, PSBX_ADAPTER_NO_CONNECT: "1" },
    stdio: ["pipe", "pipe", "inherit"],
  });
  const id = await new Promise((r) => child.stdout.once("data", (d) => r(d.toString().trim())));
  const deadline = Date.now() + 5000;
  while (!seen.some((r) => r.url === `/v1/agents/${id}/heartbeat`) && Date.now() < deadline) await new Promise((r) => setTimeout(r, 50));
  assert.ok(seen.some((r) => r.url === `/v1/agents/${id}/heartbeat`), "a heartbeat is sent after the first tool call");
  const exited = new Promise((r) => child.once("exit", (code) => r(code)));
  howToClose(child);
  assert.equal(await exited, wantCode);
  assert.ok(seen.some((r) => r.url === `/v1/agents/${id}/leave`), "leave is called before exiting");
}

test("client closes stdin: leave is called, then exit", () => childLeaves((c) => c.stdin.end(), 0));
test("SIGTERM: leave is called, then exit", () => childLeaves((c) => c.kill("SIGTERM"), 143));

// Fake server MCP endpoint: tools/call acts out, by tool name, the ways a response stream can die.
// The SDK in the adapter can lose a result the server finished sending (e.g. at second 363), leaving the call hanging until Claude Code kills it at 30 minutes.
const mcpCalls = [];
const hanging = new Set();
// fakeTools is the fake server's tool list; tests change it to simulate a server deploy that changes the schema.
let fakeTools = [{ name: "sandbox_start", description: "start", inputSchema: { type: "object", properties: {} } }];
const mcp = createServer((req, res) => {
  if (req.method !== "POST") {
    res.writeHead(405).end();
    return;
  }
  let body = "";
  req.on("data", (c) => (body += c));
  req.on("end", () => {
    const msg = JSON.parse(body);
    if (msg.id === undefined) {
      res.writeHead(202).end();
      return;
    }
    const reply = (result) => ({ jsonrpc: "2.0", id: msg.id, result });
    if (msg.method === "initialize") {
      res.writeHead(200, { "Content-Type": "application/json" });
      res.end(JSON.stringify(reply({ protocolVersion: msg.params.protocolVersion, capabilities: { tools: {} }, serverInfo: { name: "fake-server", version: "1" } })));
      return;
    }
    if (msg.method === "tools/list") {
      res.writeHead(200, { "Content-Type": "application/json" });
      res.end(JSON.stringify(reply({ tools: fakeTools })));
      return;
    }
    const name = msg.params?.name;
    const call = { name, closed: false, reviewBudget: req.headers["x-psbx-review-wait-sec"], toolBudget: req.headers["x-psbx-tool-wait-sec"], args: msg.params?.arguments };
    mcpCalls.push(call);
    req.socket.on("close", () => (call.closed = true));
    // The server's sign-in check is down: 503 before reaching the tool (auth_blip the first two times, auth_down always, lb_down is the load balancer's HTML).
    const seenTimes = mcpCalls.filter((c) => c.name === name).length;
    if ((name === "auth_blip" && seenTimes <= 2) || name === "auth_down" || name === "lb_down") {
      if (name === "lb_down") {
        res.writeHead(503, { "Content-Type": "text/html" });
        res.end("<html><body><h1>503 Service Temporarily Unavailable</h1></body></html>");
        return;
      }
      const body = name === "auth_down"
        ? { error: "auth unavailable: the sign-in service, which verifies ParallelPreview sign-ins and API keys, is under maintenance. This call did not run and your boxes keep running; retry after 1s.", reason: "maintenance", retryAfterSec: 1 }
        : { error: "auth unavailable: ParallelPreview could not verify this token right now (the sign-in service answered HTTP 404). This call did not run and your boxes keep running; retry after 15s.", reason: "upstream_auth", retryAfterSec: 0 };
      res.writeHead(503, { "Content-Type": "application/json", "Retry-After": String(body.retryAfterSec) });
      res.end(JSON.stringify(body));
      return;
    }
    // For short calls the server answers with plain JSON: when the connection is cut midway, Node's fetch throws "terminated" while reading the body.
    // sandbox_shot is cut the first time and fine the second; cuts_json is cut every time.
    if ((name === "sandbox_shot" && seenTimes === 1) || name === "cuts_json") {
      res.writeHead(200, { "Content-Type": "application/json", "Content-Length": "5000" });
      res.write(`{"jsonrpc":"2.0","id":${JSON.stringify(msg.id)},"result":{"content":[{"type":"text","text":"`);
      setTimeout(() => res.destroy(), 50);
      return;
    }
    if (name === "sandbox_shot") {
      res.writeHead(200, { "Content-Type": "application/json" });
      res.end(JSON.stringify(reply({ content: [{ type: "text", text: "sandbox_shot done" }] })));
      return;
    }
    // The server's keepAlive: after 20 s the response is upgraded to SSE, then a "still running" message is sent periodically.
    res.writeHead(200, { "Content-Type": "text/event-stream", "Cache-Control": "no-cache" });
    const event = (m) => res.write(`event: message\ndata: ${JSON.stringify(m)}\n\n`);
    const ping = () => event({ jsonrpc: "2.0", method: "notifications/message", params: { level: "info", data: `${name} still running` } });
    const done = () => event(reply({ content: [{ type: "text", text: `${name} done` }] }));
    ping();
    const tries = mcpCalls.filter((c) => c.name === name).length;
    if (name === "ends_early" || (name === "sandbox_report" && tries === 1) || name === "sandbox_status") {
      res.end(); // stream ended, no result
    } else if (name === "goes_silent" || (name === "sandbox_exec" && msg.params.arguments?.cmd === "silent")) {
      hanging.add(res); // connection stays open, not another byte arrives
    } else {
      if (name === "sandbox_review" && msg.params._meta?.progressToken !== undefined) {
        event({ jsonrpc: "2.0", method: "notifications/progress", params: { progressToken: msg.params._meta.progressToken, progress: 0, total: 1800, message: "Review round-1 is available now: https://app.example.test/box/box-1; waiting for feedback" } });
      }
      let n = 0;
      const t = setInterval(() => {
        if (name === "sandbox_review" && msg.params.arguments.reviewId === "cancel-round") return ping();
        if (++n < 6) return ping();
        clearInterval(t);
        done();
        res.end();
      }, 200);
      res.on("close", () => clearInterval(t));
    }
  });
});
await new Promise((r) => mcp.listen(0, "127.0.0.1", r));
mcp.unref();

async function adapterClient(env = {}) {
  const { Client } = await import("@modelcontextprotocol/sdk/client/index.js");
  const { StdioClientTransport } = await import("@modelcontextprotocol/sdk/client/stdio.js");
  const client = new Client({ name: "adapter-test", version: "1" });
  await client.connect(new StdioClientTransport({
    command: process.execPath,
    args: [fileURLToPath(new URL("./index.mjs", import.meta.url))],
    env: {
      PARALLELSANDBOX_API_KEY: "test-key",
      PARALLELSANDBOX_API_URL: process.env.PARALLELSANDBOX_API_URL,
      PARALLELSANDBOX_MCP_URL: `http://127.0.0.1:${mcp.address().port}/mcp`,
      PSBX_ADAPTER_SILENCE_MS: "1500",
      PSBX_FEEDBACK_DIR: feedbackDir,
      ...env,
    },
    stderr: "ignore",
  }));
  return client;
}

async function timed(p) {
  const start = Date.now();
  const out = await p;
  return { out, sec: (Date.now() - start) / 1000 };
}

test("response stream ends without a result: error within seconds, pointing to sandbox_status first, no hanging", async () => {
  const client = await adapterClient();
  try {
    const { out, sec } = await timed(client.callTool({ name: "ends_early", arguments: {} }));
    assert.equal(out.isError, true);
    assert.match(out.content[0].text, /never came back.*ended without the result.*sandbox_status/s);
    assert.ok(sec < 5, `must answer within seconds, took ${sec}s`);
    assert.equal(mcpCalls.filter((c) => c.name === "ends_early").length, 1, "a tool that changes things is not re-run automatically");
  } finally {
    await client.close();
  }
});

test("connection open with no bytes: after the silence limit the connection is cut and an error returned", async () => {
  const client = await adapterClient();
  try {
    const { out, sec } = await timed(client.callTool({ name: "goes_silent", arguments: {} }));
    assert.equal(out.isError, true);
    assert.match(out.content[0].text, /never came back.*no data from ParallelPreview for \d+s.*sandbox_status/s);
    assert.ok(sec >= 1.4 && sec < 5, `silence limit is 1.5 s, took ${sec}s`);
    const call = mcpCalls.findLast((c) => c.name === "goes_silent");
    const deadline = Date.now() + 2000;
    while (!call.closed && Date.now() < deadline) await new Promise((r) => setTimeout(r, 50));
    assert.ok(call.closed, "the connection to the server is cut, not left open");
  } finally {
    for (const res of hanging) res.destroy();
    await client.close();
  }
});

test("foreground exec result lost in transit: returns the execId given up front and tells the agent to fetch the result with sandbox_procs wait instead of re-running", async () => {
  const client = await adapterClient();
  try {
    const out = await client.callTool({ name: "sandbox_exec", arguments: { id: "box-1", cmd: "silent", note: "n" } });
    assert.equal(out.isError, true);
    const call = mcpCalls.findLast((c) => c.name === "sandbox_exec" && c.args?.cmd === "silent");
    assert.match(call.args.execId, /^[0-9a-f]{16}$/, "a foreground exec sends an execId to the server up front");
    const text = out.content[0].text;
    assert.ok(text.includes(`"action": "wait", "bgId": "${call.args.execId}"`), text);
    assert.match(text, /keeps running on the box.*Do not run it again/s);
  } finally {
    for (const res of hanging) res.destroy();
    await client.close();
  }
});

test("background exec sends no execId (it has its own bgId)", async () => {
  const client = await adapterClient();
  try {
    await client.callTool({ name: "sandbox_exec", arguments: { id: "box-1", cmd: "sleep 1", note: "n", background: true } });
    const call = mcpCalls.findLast((c) => c.name === "sandbox_exec" && c.args?.background);
    assert.equal(call.args.execId, undefined);
  } finally {
    await client.close();
  }
});

test("server tool list changes: send tools/list_changed so the client refetches", async () => {
  const { ToolListChangedNotificationSchema } = await import("@modelcontextprotocol/sdk/types.js");
  const client = await adapterClient({ PSBX_ADAPTER_TOOLS_CHECK_MS: "200" });
  try {
    let changed = 0;
    client.setNotificationHandler(ToolListChangedNotificationSchema, () => { changed++; });
    const first = await client.listTools();
    assert.ok(first.tools.some((t) => t.name === "sandbox_start"));
    await new Promise((r) => setTimeout(r, 600));
    assert.equal(changed, 0, "no notification without a change");
    fakeTools = [{ name: "sandbox_start", description: "start", inputSchema: { type: "object", required: ["goal"], properties: { goal: { type: "string" } } } }];
    const deadline = Date.now() + 3000;
    while (changed === 0 && Date.now() < deadline) await new Promise((r) => setTimeout(r, 50));
    assert.equal(changed, 1, "a change is notified once");
    await new Promise((r) => setTimeout(r, 600));
    assert.equal(changed, 1, "the same change is not notified twice");
  } finally {
    await client.close();
  }
});

test("connection errors say which leg failed and why (err.cause)", () => {
  const err = new TypeError("fetch failed", { cause: Object.assign(new Error("getaddrinfo ENOTFOUND mcp.parallelpreview.com"), { code: "ENOTFOUND" }) });
  const text = networkFailure(err);
  assert.match(text, /^connection from this computer to ParallelPreview \(.+\) failed: fetch failed \(ENOTFOUND: getaddrinfo ENOTFOUND mcp\.parallelpreview\.com\)$/);
  assert.match(networkFailure(new Error("socket hang up")), /failed: socket hang up$/);
  assert.notEqual(toolsHash([{ name: "a" }]), toolsHash([{ name: "a", inputSchema: { required: ["goal"] } }]));
});

test("a long call where the server keeps talking gets its result, with progress passed to the client", async () => {
  const client = await adapterClient();
  try {
    const progress = [];
    const { out, sec } = await timed(client.callTool({ name: "sandbox_exec", arguments: {} }, undefined, { onprogress: (p) => progress.push(p) }));
    assert.equal(out.isError, undefined);
    assert.equal(out.content[0].text, "sandbox_exec done");
    assert.ok(sec > 1, `the fake server runs 1.2 s, took ${sec}s`);
    assert.ok(progress.length >= 1, "progress is passed to the client when the server talks");
    assert.match(progress[0].message, /sandbox_exec still running/);
  } finally {
    await client.close();
  }
});

test("a lost result of a durable report re-read is retried once automatically", async () => {
  const client = await adapterClient();
  try {
    const out = await client.callTool({ name: "sandbox_report", arguments: { id: "box-1", reportId: "report-1" } });
    assert.equal(out.content[0].text, "sandbox_report done");
    assert.equal(mcpCalls.filter((c) => c.name === "sandbox_report").length, 2);
  } finally {
    await client.close();
  }
});

test("response cut midway (terminated): the read-only screenshot retries once; a tool that changes things says it may already have run", async () => {
  const client = await adapterClient();
  try {
    const shot = await client.callTool({ name: "sandbox_shot", arguments: { id: "box-1" } });
    assert.equal(shot.isError, undefined, JSON.stringify(shot));
    assert.equal(shot.content[0].text, "sandbox_shot done");
    assert.equal(mcpCalls.filter((c) => c.name === "sandbox_shot").length, 2, "cut once, retried once");

    const cut = await client.callTool({ name: "cuts_json", arguments: {} });
    assert.equal(cut.isError, true);
    assert.match(cut.content[0].text, /never came back \(connection from this computer to ParallelPreview .* failed: terminated.*sandbox_status/s);
    assert.equal(mcpCalls.filter((c) => c.name === "cuts_json").length, 1, "a tool that cannot be retried is not re-run");
  } finally {
    await client.close();
  }
});

test("status may have claimed the one-time fromHuman: a lost result is not retried automatically, which would hide the feedback", async () => {
  const client = await adapterClient();
  try {
    const out = await client.callTool({ name: "sandbox_status", arguments: { id: "box-1" } });
    assert.equal(out.isError, true);
    assert.equal(mcpCalls.filter((c) => c.name === "sandbox_status").length, 1);
  } finally {
    await client.close();
  }
});

test("review wait progress keeps the original round and the URL to open", async () => {
  const client = await adapterClient();
  try {
    const progress = [];
    const out = await client.callTool({ name: "sandbox_review", arguments: { id: "box-1", reviewId: "round-1" } }, undefined, { onprogress: (p) => progress.push(p) });
    assert.equal(out.content[0].text, "sandbox_review done");
    assert.ok(progress.some((p) => /round-1.*https:\/\/app\.example\.test/.test(p.message)), "meaningful progress is not overwritten by still running");
    assert.ok(progress.every((p, i) => i === 0 || p.progress >= progress[i - 1].progress), "progress does not go backwards when byte heartbeats and remote progress interleave");
  } finally {
    await client.close();
  }
});

test("client cancelling a review wait closes the server connection, leaving no background wait", async () => {
  const client = await adapterClient();
  const cancel = new AbortController();
  try {
    const waiting = client.callTool({ name: "sandbox_review", arguments: { id: "box-1", reviewId: "cancel-round" } }, undefined, { signal: cancel.signal, onprogress: () => {} });
    const rejected = assert.rejects(waiting);
    const deadline = Date.now() + 3000;
    while (!mcpCalls.findLast((c) => c.name === "sandbox_review" && !c.closed) && Date.now() < deadline) await new Promise((r) => setTimeout(r, 20));
    const call = mcpCalls.findLast((c) => c.name === "sandbox_review");
    assert.ok(call && !call.closed, "the server is still waiting before the cancel");
    cancel.abort(new Error("new user input"));
    await rejected;
    const closedBy = Date.now() + 2000;
    while (!call.closed && Date.now() < closedBy) await new Promise((r) => setTimeout(r, 20));
    assert.ok(call.closed, "the cancel reaches HTTP instead of only dropping the local result");
  } finally {
    await client.close();
  }
});


test("review budget reflects the configured host deadline, not the adapter SDK timer", () => {
 for (const [configured,want] of [[undefined,25],["bad",25],["60",25],["10",0],["1920",1800],["3600",1800]]) {
  assert.equal(reviewWaitBudget(configured),want,String(configured));
 }
});

test("review transport declares the real host budget for both default and configured clients", async () => {
 for (const [env,want] of [[{},"25"],[{PSBX_TOOL_TIMEOUT_SEC:"1920"},"1800"]]) {
  const client = await adapterClient(env);
  try {
   const out = await client.callTool({name:"sandbox_review",arguments:{reviewId:"budget-round"}});
   assert.equal(out.isError,undefined);
   assert.equal(mcpCalls.findLast(c=>c.name==="sandbox_review").reviewBudget,want);
   assert.equal(mcpCalls.findLast(c=>c.name==="sandbox_review").toolBudget,want);
  } finally {await client.close();}
 }
});

// When the server's sign-in check is down it answers 503; without retries the agent would only get one line, "auth unavailable". A 503 is refused before reaching the tool,
// so even tools that change things back off and retry; when retries run out, say how long it has been down and why.
const unavailableEnv = { PSBX_ADAPTER_UNAVAILABLE_FIRST_MS: "50", PSBX_ADAPTER_UNAVAILABLE_BUDGET_MS: "1500" };

test("503 is refused before reaching the tool: a brief upstream blip is retried with backoff, even for tools like exec", async () => {
  const client = await adapterClient(unavailableEnv);
  try {
    const progress = [];
    const out = await client.callTool({ name: "auth_blip", arguments: {} }, undefined, { onprogress: (p) => progress.push(p) });
    assert.equal(out.isError, undefined);
    assert.equal(out.content[0].text, "auth_blip done");
    assert.equal(mcpCalls.filter((c) => c.name === "auth_blip").length, 3);
    assert.ok(progress.some((p) => /answered 503 \(upstream_auth\), retrying/.test(p.message)), "progress is passed to the client while retrying");
  } finally {
    await client.close();
  }
});

test("503 that persists: gives up within the budget, saying how long it has been down and the reason the server gave", async () => {
  const client = await adapterClient(unavailableEnv);
  try {
    const { out, sec } = await timed(client.callTool({ name: "auth_down", arguments: {} }));
    assert.equal(out.isError, true);
    const text = out.content[0].text;
    assert.match(text, /answered HTTP 503 for \d+s \(since \d{4}-\d\d-\d\dT.*tries in this call, reason: maintenance\)/);
    assert.match(text, /under maintenance/);
    assert.match(text, /safe to call this again later/);
    assert.ok(sec < 4, `retry budget is 1.5 s, took ${sec}s`);
    assert.ok(mcpCalls.filter((c) => c.name === "auth_down").length >= 2);

    // A load balancer 503 (HTML) is handled the same way; when there is no reason, say so plainly
    const lb = await client.callTool({ name: "lb_down", arguments: {} });
    assert.equal(lb.isError, true);
    assert.match(lb.content[0].text, /reason: unavailable\).*load balancer/s);
  } finally {
    await client.close();
  }
});

afterAllFeedback(() => rmSync(fakeWork, { recursive: true, force: true }));

const parsed = (res) => JSON.parse(res.content[0].text);
const boxFile = (rel) => join(fakeWork, rel);
const uploadsTo = (dest) => seen.filter((r) => r.url.startsWith(`/v1/boxes/bx/sync?dest=${encodeURIComponent(dest)}`));
const tarNames = (raw) => execFileSync("tar", ["-tzf", "-"], { input: raw, encoding: "utf8" }).split("\n").filter((n) => n && !n.endsWith("/")).map((n) => n.replace(/^\.\//, "")).sort();

// Agents often copy the absolute path they used in exec into dest; syncing a whole directory then gets stuck halfway through the upload.
test("dest written as /work/... is accepted; other absolute paths and paths escaping /work are refused before upload", async () => {
  assert.deepEqual(boxRel("/work/app"), { rel: "app", dir: false });
  assert.deepEqual(boxRel("/work/app/src/"), { rel: "app/src", dir: true });
  assert.deepEqual(boxRel("/work"), { rel: ".", dir: false });
  assert.deepEqual(boxRel("a/./b//c"), { rel: "a/b/c", dir: false });
  for (const bad of ["/tmp/x", "/Users/me/app", "../x", "a/../../x", "~/x"]) assert.ok(boxRel(bad).error, `${bad} must be refused`);
  assert.equal(workRel("/work/shots/a.png"), "shots/a.png");
  assert.equal(workRel("/tmp/e2e/a.png"), "/tmp/e2e/a.png", "other absolute paths are left for the box to judge");
  assert.equal(workRel("shots"), "shots");

  const { dir } = repo();
  try {
    const before = seen.length;
    const res = await syncTool({ id: "bx", localPath: dir, dest: "/var/app" });
    assert.equal(res.isError, true);
    assert.match(res.content[0].text, /not \/work\/app/);
    assert.equal(seen.length, before, "an invalid dest does not start an upload");
    const ok = await syncTool({ id: "bx", localPath: dir, dest: "/work/abs-dest" });
    assert.equal(ok.isError, false, ok.content[0].text);
    assert.equal(parsed(ok).remotePath, "/work/abs-dest");
    assert.ok(existsSync(boxFile("abs-dest/main.go")));
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

// dest renderer/.env must not produce a renderer/.env/ folder in the box with the file inside.
test("single file: dest is its path in the box; it goes inside only with a trailing / or when the box already has a folder there", async () => {
  const dir = mkdtempSync(join(tmpdir(), "psbx-onefile-"));
  try {
    const file = join(dir, "local.env");
    writeFileSync(file, "API=1\n");
    let out = parsed(await syncTool({ id: "bx", localPath: file, dest: "one/renderer/.env" }));
    assert.equal(out.remotePath, "/work/one/renderer/.env");
    assert.ok(statSync(boxFile("one/renderer/.env")).isFile(), "dest is a file, not a folder");
    assert.equal(readFileSync(boxFile("one/renderer/.env"), "utf8"), "API=1\n");

    writeFileSync(file, "API=2\n");
    out = parsed(await syncTool({ id: "bx", localPath: file, dest: "one/renderer/.env" }));
    assert.equal(readFileSync(boxFile("one/renderer/.env"), "utf8"), "API=2\n", "an existing file in the box is overwritten");

    out = parsed(await syncTool({ id: "bx", localPath: file, dest: "one/tools/" }));
    assert.equal(out.remotePath, "/work/one/tools/local.env");
    assert.ok(existsSync(boxFile("one/tools/local.env")));

    mkdirSync(boxFile("one/existing"), { recursive: true });
    out = parsed(await syncTool({ id: "bx", localPath: file, dest: "one/existing" }));
    assert.equal(out.remotePath, "/work/one/existing/local.env", "an existing folder in the box receives the file");

    const prune = await syncTool({ id: "bx", localPath: file, dest: "one/x", prune: true });
    assert.equal(prune.isError, true);
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

// Files deleted locally stay in the box, and tsc and go build report extra errors for them.
test("extra files in dest are listed in staleInDest, ignored files and node_modules excluded; only prune deletes", async () => {
  const { dir, git } = repo();
  try {
    writeFileSync(join(dir, ".gitignore"), "dist\nnode_modules\n*.log\n");
    writeFileSync(join(dir, "old.go"), "package main\n");
    git("add", "-A");
    git("commit", "-qm", "old");
    assert.equal(parsed(await syncTool({ id: "bx", localPath: dir, dest: "stale" })).ok, true);
    rmSync(join(dir, "old.go"));
    mkdirSync(boxFile("stale/node_modules/x"), { recursive: true });
    writeFileSync(boxFile("stale/node_modules/x/index.js"), "box installed\n");
    writeFileSync(boxFile("stale/run.log"), "box log\n");
    mkdirSync(boxFile("stale/legacy/deep"), { recursive: true });
    writeFileSync(boxFile("stale/legacy/a.go"), "a\n");
    writeFileSync(boxFile("stale/legacy/deep/b.go"), "b\n");

    let out = parsed(await syncTool({ id: "bx", localPath: dir, dest: "stale" }));
    assert.equal(out.sentFiles, 0, "nothing is sent without changes");
    assert.deepEqual(out.sentPaths, []);
    assert.equal(out.changedOnBox, 0);
    assert.deepEqual(out.staleInDest.paths.sort(), ["legacy/a.go", "legacy/deep/b.go", "old.go"]);
    assert.equal(out.staleInDest.count, 3);
    assert.ok(out.notes.some((n) => /prune: true/.test(n)));
    assert.ok(existsSync(boxFile("stale/old.go")), "nothing is deleted without prune");

    out = parsed(await syncTool({ id: "bx", localPath: dir, dest: "stale", prune: true }));
    assert.equal(out.pruned, 3);
    assert.ok(!existsSync(boxFile("stale/old.go")));
    assert.ok(!existsSync(boxFile("stale/legacy")), "folders emptied by deletion are removed too");
    assert.ok(existsSync(boxFile("stale/node_modules/x/index.js")), "node_modules is left alone");
    assert.ok(existsSync(boxFile("stale/run.log")), "ignored files are left alone");
    assert.ok(existsSync(boxFile("stale/main.go")));

    assert.match((await syncTool({ id: "bx", localPath: dir, dest: "/work", prune: true })).content[0].text, /not \/work itself/);
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

test("outside a git working tree prune does nothing and nothing is sent", async () => {
  const plain = mkdtempSync(join(tmpdir(), "psbx-plain-prune-"));
  try {
    writeFileSync(join(plain, "a.txt"), "a\n");
    const before = seen.length;
    const res = await syncTool({ id: "bx", localPath: plain, dest: "plain", prune: true });
    assert.equal(res.isError, true);
    assert.match(res.content[0].text, /git working tree/);
    assert.equal(seen.length, before);
  } finally {
    rmSync(plain, { recursive: true, force: true });
  }
});

test("a large folder the box generated itself counts as one entry and does not flood the list", () => {
  const base = mkdtempSync(join(tmpdir(), "psbx-stale-"));
  try {
    mkdirSync(join(base, "src"));
    writeFileSync(join(base, "src", "a.ts"), "a\n");
    writeFileSync(join(base, "src", "gone.ts"), "x\n");
    mkdirSync(join(base, "out"));
    for (let i = 0; i < 5; i++) writeFileSync(join(base, "out", `${i}.js`), "x\n");
    mkdirSync(join(base, "node_modules", "y"), { recursive: true });
    writeFileSync(join(base, "node_modules", "y", "i.js"), "x\n");
    const hex = (s) => Buffer.from(s).toString("hex");
    const got = staleEntries(Buffer.from(base), new Set([hex("src/a.ts")]), [""], new Set(["node_modules"]), 100, 3);
    assert.deepEqual(got.stale.map((h) => Buffer.from(h, "hex").toString()).sort(), ["out/", "src/gone.ts"]);
    assert.equal(got.staleTotal, 2);
  } finally {
    rmSync(base, { recursive: true, force: true });
  }
});

// A bare file count does not tell which version the box is testing when work runs in parallel, and a package.json change makes vite reload the page without anyone noticing.
test("sync lists the files sent and how many changed in the box; a package.json change adds a dev server note", async () => {
  const { dir, git } = repo();
  try {
    writeFileSync(join(dir, "package.json"), "{}\n");
    git("add", "-A");
    git("commit", "-qm", "pkg");
    let out = parsed(await syncTool({ id: "bx", localPath: dir, dest: "sent" }));
    assert.deepEqual(out.sentPaths.sort(), [".gitignore", "main.go", "package.json"]);
    assert.equal(out.changedOnBox, 3);
    assert.ok(!(out.notes || []).some((n) => /dev server/.test(n)), "a new dest has no running dev server, so no note");

    writeFileSync(join(dir, "package.json"), '{"name":"x"}\n');
    out = parsed(await syncTool({ id: "bx", localPath: dir, dest: "sent" }));
    assert.deepEqual(out.sentPaths, ["package.json"]);
    assert.ok(out.notes.some((n) => /package\.json changed: a running dev server/.test(n)), JSON.stringify(out));
    assert.deepEqual(out.uncommitted.paths, ["M package.json"]);
    assert.ok(out.notes.some((n) => /commit: "HEAD"/.test(n)), "uncommitted files bring a suggestion to use commit");
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

test("without commit, alsoPaths sends only those paths, to the same place under dest", async () => {
  const { dir } = repo();
  try {
    mkdirSync(join(dir, "web", "ui"), { recursive: true });
    writeFileSync(join(dir, "web", "ui", "a.ts"), "a\n");
    mkdirSync(join(dir, "web", "ui", "node_modules"));
    writeFileSync(join(dir, "web", "ui", "node_modules", "n.js"), "n\n");
    writeFileSync(join(dir, "other.go"), "package main\n");
    const res = await syncTool({ id: "bx", localPath: dir, dest: "only", alsoPaths: ["main.go", "web/ui"] });
    assert.equal(res.isError, false, res.content[0].text);
    const out = parsed(res);
    assert.equal(out.uncommitted, undefined);
    assert.deepEqual(tarNames(uploadsTo("only").at(-1).raw), ["main.go", "web/ui/a.ts"]);
    assert.ok(existsSync(boxFile("only/web/ui/a.ts")));
    assert.ok(!existsSync(boxFile("only/other.go")), "unlisted paths are not sent");
    assert.match((await syncTool({ id: "bx", localPath: dir, dest: "only", alsoPaths: ["nope"] })).content[0].text, /not found/);
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

// A mistyped revision must not return ok (with 10240 bytes uploaded) while dest is actually empty, or the tests run for nothing.
test("commit with a nonexistent revision returns an error and sends nothing", async () => {
  const { dir } = repo();
  try {
    const before = seen.length;
    const res = await syncTool({ id: "bx", localPath: dir, dest: "badrev", commit: "no-such-branch" });
    assert.equal(res.isError, true);
    assert.match(res.content[0].text, /no-such-branch is not a commit/);
    assert.equal(seen.length, before);
    assert.match(archiveCommit(dir, "--output=/tmp/x").error, /not a commit/);
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

test("commit mode also sends only changed files and returns the resolved commit; baseline is sent too", async () => {
  const { dir, git } = repo();
  try {
    const head = git("rev-parse", "HEAD").trim();
    let out = parsed(await syncTool({ id: "bx", localPath: dir, dest: "cm", commit: "HEAD", baseline: "HEAD" }));
    assert.equal(out.commitSha, head);
    assert.ok(existsSync(boxFile("cm/main.go")));
    assert.ok(existsSync(boxFile("cm/dist/bundle.js")) === false, "the commit does not track dist");
    assert.equal(out.baseline.dest, "cm-baseline");
    assert.equal(out.baseline.commitSha, head);
    assert.ok(existsSync(boxFile("cm-baseline/main.go")));
    out = parsed(await syncTool({ id: "bx", localPath: dir, dest: "cm", commit: "HEAD" }));
    assert.equal(out.sentFiles, 0, "the second time nothing changed, so nothing is sent");
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

// After sync returns 409, a following exec still runs; cp fails because files were not synced, and that is easily taken for a test failure.
test("sync failure: says the box still has the old files, lists the files meant to be sent, and the next exec carries a warning", async () => {
  const { dir } = repo();
  try {
    failDests.add("frozen");
    const res = await syncTool({ id: "bx-frozen", localPath: dir, dest: "frozen", alsoPaths: ["main.go"] });
    assert.equal(res.isError, true);
    assert.match(res.content[0].text, /box frozen/);
    assert.match(res.content[0].text, /NOT SYNCED: \/work\/frozen still has its old files/);
    assert.match(res.content[0].text, /sending 1 files: main.go/);
    assert.match(staleSyncWarning("bx-frozen"), /last sandbox_sync to \/work\/frozen on this box failed/);
    assert.equal(staleSyncWarning("bx-frozen"), "", "warned only once");

    await syncTool({ id: "bx-frozen", localPath: dir, dest: "frozen", alsoPaths: ["main.go"] });
    failDests.delete("frozen");
    assert.equal(parsed(await syncTool({ id: "bx-frozen", localPath: dir, dest: "frozen", alsoPaths: ["main.go"] })).ok, true);
    assert.equal(staleSyncWarning("bx-frozen"), "", "no warning after a successful resend");
  } finally {
    failDests.delete("frozen");
    rmSync(dir, { recursive: true, force: true });
  }
});

// exec returns only the last 16 KB; a long comparison list must be read in full from outputUrl, otherwise the JSON loses its start and the whole sync fails.
test("comparison output over the exec output limit is read from the full output", async () => {
  const { dir } = repo();
  let n = 0;
  setBoxExecForTest(async (args) => {
    const run = localExec(args);
    if (args.cmd.includes("compare.mjs")) {
      const url = `/full-output-${++n}`;
      fullOutputs.set(url, run.stdout);
      Object.assign(run, { stdout: run.stdout.slice(-10), truncated: true, outputUrl: `${process.env.PARALLELSANDBOX_API_URL}${url}` });
    }
    return { content: [{ type: "text", text: JSON.stringify(run) }] };
  });
  try {
    const out = parsed(await syncTool({ id: "bx", localPath: dir, dest: "trunc" }));
    assert.equal(out.ok, true);
    assert.ok(existsSync(boxFile("trunc/main.go")));
  } finally {
    setBoxExecForTest(async (args) => ({ content: [{ type: "text", text: JSON.stringify(localExec(args)) }] }));
    rmSync(dir, { recursive: true, force: true });
  }
});

test("submodules: commit mode puts submodules in the tree at their gitlink version; uninitialised ones are listed", () => {
  const sub = mkdtempSync(join(tmpdir(), "psbx-sub-"));
  const { dir, git } = repo();
  let made;
  try {
    const sg = (...args) => execFileSync("git", ["-C", sub, ...args], { encoding: "utf8" });
    sg("init", "-q");
    sg("config", "user.email", "t@example.com");
    sg("config", "user.name", "t");
    writeFileSync(join(sub, "lib.go"), "package lib // v1\n");
    sg("add", "-A");
    sg("commit", "-qm", "v1");
    git("-c", "protocol.file.allow=always", "submodule", "add", "-q", sub, "vendor/lib");
    git("commit", "-qm", "sub");
    writeFileSync(join(dir, "vendor", "lib", "lib.go"), "package lib // 沒提交的\n");

    made = archiveCommit(dir, "HEAD");
    assert.ok(!existsSync(join(made.dir, "vendor", "lib", "lib.go")), "without submodules, git archive does not expand them");
    rmSync(made.dir, { recursive: true, force: true });

    made = archiveCommit(dir, "HEAD", { submodules: true });
    assert.equal(made.error, undefined);
    assert.equal(readFileSync(join(made.dir, "vendor", "lib", "lib.go"), "utf8"), "package lib // v1\n", "uses the version the gitlink records, not the working tree");
    assert.deepEqual(made.submodules.map((s) => s.path), ["vendor/lib"]);
    assert.deepEqual(made.submodulesMissing, []);
    rmSync(made.dir, { recursive: true, force: true });

    rmSync(join(dir, "vendor", "lib"), { recursive: true, force: true });
    mkdirSync(join(dir, "vendor", "lib"));
    made = archiveCommit(dir, "HEAD", { submodules: true });
    assert.deepEqual(made.submodulesMissing.map((s) => s.path), ["vendor/lib"]);
    assert.match(made.submodulesMissing[0].why, /not initialized/);
  } finally {
    if (made?.dir) rmSync(made.dir, { recursive: true, force: true });
    rmSync(dir, { recursive: true, force: true });
    rmSync(sub, { recursive: true, force: true });
  }
});

test("sandbox_pull of a folder returns which files it wrote", async () => {
  const dir = mkdtempSync(join(tmpdir(), "psbx-pull-list-"));
  try {
    mkdirSync(join(dir, "box", "dist", "assets"), { recursive: true });
    writeFileSync(join(dir, "box", "dist", "index.html"), "<html></html>\n");
    writeFileSync(join(dir, "box", "dist", "assets", "a.js"), "x\n");
    const archive = join(dir, "dist.tar.gz");
    execFileSync("tar", ["-czf", archive, "-C", join(dir, "box"), "dist"]);
    const files = await unpackDirectory(createReadStream(archive), join(dir, "local"));
    assert.deepEqual(files.sort(), ["assets/a.js", "index.html"]);
    assert.ok(lstatSync(join(dir, "local", "assets", "a.js")).isFile());
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});


// sandbox_start's result never came back (or the host cut it off): find, via sandbox_list, the box this conversation just opened with the same name and goal.
test("a lost sandbox_start is matched to the box this conversation just created", () => {
  const since = Date.parse("2026-10-06T01:00:00Z");
  const list = { boxes: [
    { id: "old", name: "退款流程", goal: "驗退款", agent: { thisConversation: true }, createdAt: "2026-10-06T00:30:00Z", status: "ready" },
    { id: "other", name: "退款流程", goal: "驗退款", agent: { thisConversation: false }, createdAt: "2026-10-06T01:00:05Z", status: "ready" },
    { id: "mine", name: "退款流程", goal: "驗退款", agent: { thisConversation: true }, createdAt: "2026-10-06T01:00:04Z", status: "claimed" },
    { id: "diffgoal", name: "退款流程", goal: "別的", agent: { thisConversation: true }, createdAt: "2026-10-06T01:00:06Z", status: "ready" },
  ] };
  assert.equal(matchStartedBox(list, { name: " 退款流程\n", goal: "驗退款 " }, since)?.id, "mine");
  assert.equal(matchStartedBox(list, { name: "退款流程", goal: "驗退款" }, since).id, "mine");
  assert.equal(matchStartedBox(list, { name: "沒有這個", goal: "驗退款" }, since), null);
  assert.equal(matchStartedBox({}, { name: "x", goal: "y" }, since), null);
});

// Failing before the connection is made (DNS, connection refused): the code is in the fetch error's cause; such a request was never sent, so it is safe to retry.
test("network errors before the request is sent are recognised from the cause chain", () => {
  const dns = new TypeError("fetch failed", { cause: Object.assign(new Error("getaddrinfo ENOTFOUND mcp.parallelpreview.com"), { code: "ENOTFOUND" }) });
  assert.equal(networkCode(dns), "ENOTFOUND");
  const reset = new TypeError("fetch failed", { cause: Object.assign(new Error("socket hang up"), { code: "ECONNRESET" }) });
  assert.equal(networkCode(reset), "");
  const portal = new TypeError("fetch failed", { cause: Object.assign(new Error("self-signed certificate"), { code: "DEPTH_ZERO_SELF_SIGNED_CERT" }) });
  assert.equal(networkCode(portal), "DEPTH_ZERO_SELF_SIGNED_CERT");
  assert.match(networkFailure(portal), /public Wi-Fi/);
  assert.doesNotMatch(networkFailure(dns), /Wi-Fi/);
  assert.equal(networkCode(new Error("boom")), "");
});

const restoreExec = () => setBoxExecForTest(async (args) => ({ content: [{ type: "text", text: JSON.stringify(localExec(args)) }] }));
const apiURL = (path) => `${process.env.PARALLELSANDBOX_API_URL}${path}`;

// Changing a single .mjs and syncing again must not re-send the whole folder (15.9 MB in one case), even outside git.
test("a folder outside git also sends only changed files, and lists the blocklisted names it skipped", async () => {
  const plain = mkdtempSync(join(tmpdir(), "psbx-plain-sync-"));
  try {
    writeFileSync(join(plain, "a.mjs"), "a\n");
    writeFileSync(join(plain, "b.mjs"), "b\n");
    mkdirSync(join(plain, "node_modules", "x"), { recursive: true });
    writeFileSync(join(plain, "node_modules", "x", "i.js"), "x\n");
    let out = parsed(await syncTool({ id: "bx", localPath: plain, dest: "plain-delta" }));
    assert.equal(out.sentFiles, 2);
    assert.deepEqual(out.skipped, ["node_modules"]);
    assert.ok(existsSync(boxFile("plain-delta/a.mjs")));
    writeFileSync(join(plain, "b.mjs"), "b2\n");
    out = parsed(await syncTool({ id: "bx", localPath: plain, dest: "plain-delta" }));
    assert.deepEqual(out.sentPaths, ["b.mjs"]);
    assert.deepEqual(tarNames(uploadsTo("plain-delta").at(-1).raw), ["b.mjs"]);
    assert.equal(readFileSync(boxFile("plain-delta/b.mjs"), "utf8"), "b2\n");
  } finally {
    rmSync(plain, { recursive: true, force: true });
  }
});

test("exclude globs: without / they match a name at any depth, with / they count from localPath, and matching a folder excludes all of it", () => {
  const m = globMatcher(["*.log", "android/app/build.gradle", "/dist", "renderer/dist-win/**", "a?c", "cache/"]);
  assert.ok(m("x/y/z.log"));
  assert.ok(m("android/app/build.gradle"));
  assert.ok(!m("x/android/app/build.gradle"), "a pattern with / counts from localPath");
  assert.ok(m("dist/a.js"));
  assert.ok(!m("src/dist/a.js"));
  assert.ok(m("renderer/dist-win/x/setup.exe"));
  assert.ok(m("abc") && !m("abbc"));
  assert.ok(m("deep/cache/x.bin"), "a folder name without / is excluded at any depth");
  assert.ok(!m("src/main.ts"));
  assert.equal(globMatcher([]), null);
});

// Without exclude, sync copies the local capacitor.config.ts back over the box's copy, overwriting the url changed for a debug APK, so it has to be edited again after every sync.
test("exclude: matched files are neither sent nor compared, the box's copy is not counted as extra, and prune does not delete it", async () => {
  const { dir, git } = repo();
  try {
    writeFileSync(join(dir, "capacitor.config.ts"), "url: prod\n");
    mkdirSync(join(dir, "big"));
    writeFileSync(join(dir, "big", "x.bin"), "x\n");
    git("add", "-A");
    git("commit", "-qm", "cap");
    assert.equal(parsed(await syncTool({ id: "bx", localPath: dir, dest: "excl" })).ok, true);
    writeFileSync(boxFile("excl/capacitor.config.ts"), "url: http://localhost:5173/\n");
    writeFileSync(join(dir, "capacitor.config.ts"), "url: prod2\n");
    rmSync(join(dir, "big"), { recursive: true });
    git("add", "-A");
    git("commit", "-qm", "rm big");
    const out = parsed(await syncTool({ id: "bx", localPath: dir, dest: "excl", exclude: ["capacitor.config.ts", "big/"], prune: true }));
    assert.equal(readFileSync(boxFile("excl/capacitor.config.ts"), "utf8"), "url: http://localhost:5173/\n", "the box's edited copy is kept");
    assert.ok(existsSync(boxFile("excl/big/x.bin")), "excluded files are not deleted");
    assert.deepEqual(out.excluded, { count: 1, paths: ["capacitor.config.ts"] });
    assert.equal(out.staleInDest, undefined);
    assert.ok(!out.sentPaths.includes("capacitor.config.ts"));
    const bad = await syncTool({ id: "bx", localPath: dir, dest: "excl", exclude: "capacitor.config.ts" });
    assert.equal(bad.isError, true);
    assert.match(bad.content[0].text, /exclude takes an array/);
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

// A build folder not covered by .gitignore (e.g. a 191.6 MB dist-win) would be sent whole, and the only way out would be to abort and narrow the scope.
test("over maxMB nothing is sent and the largest folders are named; dryRun only lists what would be sent", async () => {
  const { dir } = repo();
  try {
    mkdirSync(join(dir, "app", "dist-win"), { recursive: true });
    writeFileSync(join(dir, "app", "dist-win", "setup.exe"), Buffer.alloc(3 * 1024 * 1024, 1));
    writeFileSync(join(dir, "app", "main.ts"), "x\n");
    const before = uploadsTo("big").length;
    let res = await syncTool({ id: "bx", localPath: dir, dest: "big", maxMB: 2 });
    assert.equal(res.isError, true);
    assert.match(res.content[0].text, /over the 2\.0 MB limit/);
    assert.match(res.content[0].text, /app\/ 3\.0 MB in 2 files \(app\/dist-win\/ 3\.0 MB\)/);
    assert.match(res.content[0].text, /maxMB: 4/);
    assert.match(res.content[0].text, /NOT SYNCED/);
    assert.equal(uploadsTo("big").length, before, "nothing is sent over the limit");

    res = await syncTool({ id: "bx", localPath: dir, dest: "big", maxMB: 2, dryRun: true });
    assert.equal(res.isError, false, res.content[0].text);
    const out = parsed(res);
    assert.equal(out.dryRun, true);
    assert.equal(out.sentFiles, 4);
    assert.equal(out.sendMB, 3);
    assert.equal(out.largest[0].path, "app/");
    assert.ok(out.notes.some((n) => /dryRun: nothing was sent.*refused unless you pass maxMB/.test(n)));
    assert.equal(uploadsTo("big").length, before, "dryRun sends nothing");
    assert.ok(!existsSync(boxFile("big")));

    assert.equal(parsed(await syncTool({ id: "bx", localPath: dir, dest: "big", maxMB: 4 })).ok, true);
    assert.equal(statSync(boxFile("big/app/dist-win/setup.exe")).size, 3 * 1024 * 1024);
    assert.equal((await syncTool({ id: "bx", localPath: dir, dest: "big", maxMB: 0 })).isError, true);
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

// An sdk/ subproject with no node_modules installed makes integration tests report Cannot find module 'express';
// after an incremental sync the box's node_modules can be stale and tsc drowns in missing-module errors.
test("a lockfile folder with no node_modules, or with installs that do not match the lockfile, gets a reinstall note", async () => {
  const { dir, git } = repo();
  try {
    const lock = (pkgs) => JSON.stringify({ name: "x", version: "1.0.0", lockfileVersion: 3, packages: { "": { name: "x", version: "1.0.0" }, ...pkgs } });
    writeFileSync(join(dir, "package-lock.json"), lock({
      "node_modules/express": { version: "4.19.2" },
      "node_modules/fsevents": { version: "2.3.3", optional: true },
    }));
    mkdirSync(join(dir, "sdk"));
    writeFileSync(join(dir, "sdk", "package-lock.json"), lock({ "node_modules/@modelcontextprotocol/sdk": { version: "1.30.0", dev: true } }));
    git("add", "-A");
    git("commit", "-qm", "locks");
    let out = parsed(await syncTool({ id: "bx", localPath: dir, dest: "deps" }));
    assert.deepEqual(out.deps.map((d) => [d.dir, d.state]).sort(), [[".", "missing"], ["sdk", "missing"]]);
    assert.ok(out.notes.some((n) => /\/work\/deps \(package-lock\.json\), \/work\/deps\/sdk \(package-lock\.json\) have lockfiles but no node_modules/.test(n) && /"dir": "deps", "cmd": "npm ci"/.test(n)), JSON.stringify(out.notes));

    const install = (at, version) => {
      mkdirSync(boxFile(at), { recursive: true });
      writeFileSync(boxFile(`${at}/package.json`), JSON.stringify({ version }));
    };
    install("deps/node_modules/express", "4.19.2");
    install("deps/sdk/node_modules/@modelcontextprotocol/sdk", "1.20.0");
    out = parsed(await syncTool({ id: "bx", localPath: dir, dest: "deps" }));
    assert.deepEqual(out.deps, [{ dir: "sdk", lock: "package-lock.json", state: "stale", differ: 1, wanted: 1 }], "a missing optional fsevents does not count");
    assert.ok(out.notes.some((n) => /node_modules in \/work\/deps\/sdk does not match its package-lock\.json: 1 of 1 packages.*@modelcontextprotocol\/sdk 1\.20\.0 \(lockfile: 1\.30\.0\).*npm ci/.test(n)), JSON.stringify(out.notes));

    install("deps/sdk/node_modules/@modelcontextprotocol/sdk", "1.30.0");
    out = parsed(await syncTool({ id: "bx", localPath: dir, dest: "deps" }));
    assert.equal(out.deps, undefined);
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

// The baseline tree has no node_modules of its own; a symlink to the main one makes both vites share and overwrite one .vite cache, and the screen sticks on the startup overlay.
test("baseline gets its own node_modules through hard links, without sharing the Vite cache", async () => {
  const { dir } = repo();
  try {
    assert.equal(parsed(await syncTool({ id: "bx", localPath: dir, dest: "bl" })).ok, true);
    mkdirSync(boxFile("bl/node_modules/x"), { recursive: true });
    writeFileSync(boxFile("bl/node_modules/x/index.js"), "x\n");
    mkdirSync(boxFile("bl/node_modules/.vite/deps"), { recursive: true });
    writeFileSync(boxFile("bl/node_modules/.vite/deps/chunk.js"), "c\n");
    mkdirSync(boxFile("bl/web/node_modules/y"), { recursive: true });
    writeFileSync(boxFile("bl/web/node_modules/y/i.js"), "y\n");
    const out = parsed(await syncTool({ id: "bx", localPath: dir, dest: "bl", baseline: "HEAD" }));
    assert.deepEqual(out.baseline.depsCopied.sort(), ["node_modules", "web/node_modules"]);
    assert.equal(statSync(boxFile("bl-baseline/node_modules/x/index.js")).ino, statSync(boxFile("bl/node_modules/x/index.js")).ino, "hard links take no extra space");
    assert.ok(!existsSync(boxFile("bl-baseline/node_modules/.vite")), "each side has its own Vite cache");
    assert.ok(existsSync(boxFile("bl/node_modules/.vite/deps/chunk.js")), "the original copy is left alone");
    assert.ok(existsSync(boxFile("bl-baseline/web/node_modules/y/i.js")));
    assert.ok(existsSync(boxFile("bl-baseline/main.go")));

    const again = parsed(await syncTool({ id: "bx", localPath: dir, dest: "bl", baseline: "HEAD" }));
    assert.equal(again.baseline.depsCopied, undefined, "what baseline already has is not copied again");
    rmSync(boxFile("bl-baseline"), { recursive: true, force: true });
    const off = parsed(await syncTool({ id: "bx", localPath: dir, dest: "bl", baseline: "HEAD", baselineDeps: false }));
    assert.equal(off.baseline.depsCopied, undefined);
    assert.ok(!existsSync(boxFile("bl-baseline/node_modules")));
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

test("first sync into a dest: mentions config files skipped by ignore rules and the missing .git; says how to run gradlew when it is not executable", async () => {
  const { dir, git } = repo();
  try {
    writeFileSync(join(dir, ".gitignore"), "dist\nnode_modules\ntsconfig.json\n.env.local\n");
    writeFileSync(join(dir, "tsconfig.json"), "{}\n");
    writeFileSync(join(dir, ".env.local"), "A=1\n");
    writeFileSync(join(dir, "gradlew"), "#!/bin/sh\n", { mode: 0o644 });
    writeFileSync(join(dir, "run.sh"), "#!/bin/sh\n", { mode: 0o755 });
    writeFileSync(join(dir, "lib.sh"), "x=1\n", { mode: 0o644 });
    git("add", "-A");
    git("commit", "-qm", "scripts");
    const out = parsed(await syncTool({ id: "bx", localPath: dir, dest: "fresh-notes" }));
    const all = out.notes.join("\n");
    assert.match(all, /\.env\.local, tsconfig\.json were not sent: the ignore rules skip them/);
    assert.match(all, /alsoPaths: \[".env.local","tsconfig.json"\]/);
    assert.match(all, /No \.git is sent, so git commands in \/work\/fresh-notes fail/);
    const mode = out.notes.find((n) => /not executable/.test(n));
    assert.match(mode, /^gradlew is not executable here.*bash gradlew.*git update-index --chmod=\+x gradlew/);
    assert.ok(!/run\.sh|lib\.sh/.test(mode), "executable scripts and .sh files without #! are not mentioned");

    const again = parsed(await syncTool({ id: "bx", localPath: dir, dest: "fresh-notes" }));
    assert.ok(!(again.notes || []).some((n) => /No \.git|were not sent|not executable/.test(n)), "said only the first time, or when that file is sent");
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

// The server can append a credits note and the person's message (with an image) after the exec result; parsing them all joined
// together fails with Unexpected non-whitespace character after JSON at position 8.
test("a credits note and a person's message appended after the exec result do not break the comparison, and the message is passed to the agent", async () => {
  const { dir } = repo();
  let first = true;
  setBoxExecForTest(async (args) => {
    const run = localExec(args);
    const content = [{ type: "text", text: JSON.stringify(first ? { ...run, fromHuman: ["請順便看一下登入頁"] } : run) }];
    if (first) content.push({ type: "image", data: "aGk=", mimeType: "image/png" });
    first = false;
    content.push({ type: "text", text: "credits: 12 left, about 30m at the current rate." });
    return { content };
  });
  try {
    const res = await localTool("sandbox_sync", { id: "bx", localPath: dir, dest: "extras" });
    assert.equal(res.isError, false, res.content[0].text);
    assert.equal(parsed(res).ok, true);
    const texts = res.content.filter((c) => c.type === "text").map((c) => c.text);
    assert.ok(texts.some((t) => t.includes("請順便看一下登入頁")), "the person's message reaches the agent");
    assert.equal(texts.filter((t) => t.startsWith("credits:")).length, 1, "a repeated note is kept once");
    assert.ok(res.content.some((c) => c.type === "image"));
  } finally {
    restoreExec();
    rmSync(dir, { recursive: true, force: true });
  }
});

// The first upload after a box becomes ready can get 502 or fetch failed; retrying as-is succeeds.
test("an upload that gets 502 is retried once automatically, and the result says so", async () => {
  const { dir } = repo();
  try {
    failOnce.set("retry502", 502);
    const res = await syncTool({ id: "bx", localPath: dir, dest: "retry502" });
    assert.equal(res.isError, false, res.content[0].text);
    const out = parsed(res);
    assert.ok(out.notes.some((n) => /first upload failed \(sync failed \(HTTP 502\).*sent again once/.test(n)), JSON.stringify(out.notes));
    assert.ok(existsSync(boxFile("retry502/main.go")));
  } finally {
    failOnce.delete("retry502");
    rmSync(dir, { recursive: true, force: true });
  }
});

// A sync must not hang until the client kills it after 1800 s.
test("box never answers after the whole upload: errors after the limit, no hanging, no resend", async () => {
  const { dir } = repo();
  try {
    slowAnswer.add("slow");
    const { out, sec } = await timed(syncTool({ id: "bx", localPath: dir, dest: "slow" }));
    assert.equal(out.isError, true);
    assert.match(out.content[0].text, /stalled after uploading: the box did not answer within 2s/);
    assert.match(out.content[0].text, /NOT SYNCED/);
    assert.ok(sec < 5, `limit is 1.5 s, took ${sec}s`);
    assert.equal(uploadsTo("slow").length, 1, "a stuck upload is not resent");
  } finally {
    slowAnswer.delete("slow");
    rmSync(dir, { recursive: true, force: true });
  }
});

// A long sync (several minutes) that prints nothing along the way cannot be told apart from a stuck one.
test("sync reports its current step periodically while running", async () => {
  const { dir } = repo();
  setBoxExecForTest(async (args) => {
    await new Promise((r) => setTimeout(r, 700));
    return { content: [{ type: "text", text: JSON.stringify(localExec(args)) }] };
  });
  try {
    const progress = [];
    const res = await syncTool({ id: "bx", localPath: dir, dest: "prog" }, (p) => progress.push(p.message));
    assert.equal(res.isError, false, res.content[0].text);
    assert.ok(progress.some((m) => /^sandbox_sync to \/work\/prog: asking the box which of 2 files differ$/.test(m)), progress.join("\n"));
  } finally {
    restoreExec();
    rmSync(dir, { recursive: true, force: true });
  }
});

test("sandbox_pull: clean replaces localPath with the box's copy; dest is accepted in its place; a refused download link is fetched again once", async () => {
  const dir = mkdtempSync(join(tmpdir(), "psbx-pull-clean-"));
  try {
    mkdirSync(join(dir, "box", "shots"), { recursive: true });
    writeFileSync(join(dir, "box", "shots", "a.png"), "a");
    writeFileSync(join(dir, "box", "shots", "b.png"), "b");
    const archive = execFileSync("tar", ["-czf", "-", "-C", join(dir, "box"), "shots"]);
    downloads.set("/files/shots.tgz", [{ status: 403 }, { status: 200, body: archive }]);
    let gets = 0;
    setBoxGetForTest(async (args) => {
      gets++;
      assert.equal(args.path, "shots");
      return { content: [{ type: "text", text: JSON.stringify({ url: apiURL("/files/shots.tgz"), archive: true, bytes: archive.length, ...(gets === 2 ? { changedWhileReading: ["shots/b.png"] } : {}) }) }] };
    });
    const local = join(dir, "local");
    mkdirSync(local);
    writeFileSync(join(local, "old.png"), "old");
    const out = parsed(await pullTool({ id: "bx", path: "/work/shots", dest: local, clean: true }));
    assert.equal(gets, 2, "a new link is fetched after a refusal");
    assert.deepEqual(readdirSync(local).sort(), ["a.png", "b.png"]);
    assert.equal(out.removed, 1);
    assert.deepEqual(out.removedPaths, ["old.png"]);
    assert.deepEqual(out.changedWhileReading, ["shots/b.png"]);
    assert.ok(out.notes.some((n) => /first download link was refused \(HTTP 403\)/.test(n)));
    assert.ok(out.notes.some((n) => /changed on the box while it was being packed/.test(n)));
    assert.deepEqual(readdirSync(dir).filter((n) => n.includes("psbx-pull")), [], "the temp folder is cleaned up");

    mkdirSync(join(dir, "repo", ".git"), { recursive: true });
    const bad = await pullTool({ id: "bx", path: "shots", localPath: join(dir, "repo"), clean: true });
    assert.equal(bad.isError, true);
    assert.match(bad.content[0].text, /git checkout/);
    assert.equal(gets, 2, "nothing is fetched when clean is refused");
    assert.match((await pullTool({ id: "bx", path: "shots" })).content[0].text, /localPath .*not dest/);

    downloads.set("/files/empty.log", [{ status: 200, body: "" }]);
    setBoxGetForTest(async () => ({ content: [{ type: "text", text: JSON.stringify({ url: apiURL("/files/empty.log"), archive: false, bytes: 0 }) }] }));
    const file = parsed(await pullTool({ id: "bx", path: "build.log", localPath: join(dir, "logs", "build.log") }));
    assert.equal(file.files, 1);
    assert.equal(readFileSync(join(dir, "logs", "build.log"), "utf8"), "");
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

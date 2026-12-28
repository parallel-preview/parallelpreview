import { strict as assert } from "node:assert";
import { execFileSync, spawn } from "node:child_process";
import { createHash } from "node:crypto";
import { mkdtempSync, readFileSync, rmSync, statSync, writeFileSync, mkdirSync } from "node:fs";
import { createServer } from "node:http";
import { createServer as createTlsServer } from "node:https";
import { connect, createServer as createTcpServer } from "node:net";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { setTimeout as delay } from "node:timers/promises";
import { fileURLToPath } from "node:url";
import test from "node:test";
import { Client } from "@modelcontextprotocol/sdk/client/index.js";
import { StdioClientTransport } from "@modelcontextprotocol/sdk/client/stdio.js";
import { ToolListChangedNotificationSchema } from "@modelcontextprotocol/sdk/types.js";
import { LoginRequired, NotRenewed, OAuthSession } from "./oauth.mjs";

const listening = (server) => new Promise((resolve) => server.listen(0, "127.0.0.1", () => resolve(server.address().port)));

function certificate(directory, name) {
  const key = join(directory, `${name}.key`), cert = join(directory, `${name}.crt`);
  execFileSync("openssl", ["req", "-x509", "-newkey", "rsa:2048", "-nodes", "-days", "2", "-subj", `/CN=${name}`, "-addext", "subjectAltName=IP:127.0.0.1", "-keyout", key, "-out", cert], { stdio: "ignore" });
  return { key: readFileSync(key), cert: readFileSync(cert), file: cert };
}

// The server's rules for refresh tokens (server/oauth/token.go): a token is spent once the pair it was exchanged for is used, and a
// spent one ends the whole sign-in.
async function fixture() {
  const directory = mkdtempSync(join(tmpdir(), "psbx-oauth-test-"));
  let base;
  let client;
  let challenge;
  let access = "access-1";
  let refresh = "refresh-1";
  let rejectAccess = false;
  let exchanged = "";
  let pairUsed = false;
  let refreshRefused = false;
  let trouble = { kind: "", times: 0 }; // What happens to the next renewals.
  let rotates = 0;
  let registrations = 0;
  const seen = [];
  const server = createServer(async (req, res) => {
    const chunks = [];
    for await (const chunk of req) chunks.push(chunk);
    const body = Buffer.concat(chunks);
    seen.push({ url: req.url, auth: req.headers.authorization, body });
    const json = (status, data) => res.writeHead(status, { "Content-Type": "application/json" }).end(JSON.stringify(data));
    if (req.url.startsWith("/.well-known/oauth-protected-resource")) return json(200, { resource: `${base}/mcp`, authorization_servers: [base] });
    if (req.url === "/.well-known/oauth-authorization-server") return json(200, { issuer: base, authorization_endpoint: `${base}/authorize`, token_endpoint: `${base}/token`, registration_endpoint: `${base}/register`, response_types_supported: ["code"], code_challenge_methods_supported: ["S256"], token_endpoint_auth_methods_supported: ["none"] });
    if (req.url === "/register") {
      registrations++;
      client = JSON.parse(body);
      return json(201, { ...client, client_id: "client-1" });
    }
    if (req.url.startsWith("/authorize")) {
      const url = new URL(req.url, base);
      assert.equal(url.searchParams.get("resource"), `${base}/mcp`);
      assert.equal(url.searchParams.get("code_challenge_method"), "S256");
      challenge = url.searchParams.get("code_challenge");
      const callback = new URL(url.searchParams.get("redirect_uri"));
      assert.equal(callback.href, client.redirect_uris[0]);
      callback.searchParams.set("state", url.searchParams.get("state"));
      callback.searchParams.set("code", "code-1");
      return res.writeHead(302, { Location: callback.href }).end();
    }
    if (req.url === "/token") {
      const form = new URLSearchParams(body.toString());
      assert.equal(form.get("client_id"), "client-1");
      assert.equal(form.get("resource"), `${base}/mcp`);
      if (form.get("grant_type") === "authorization_code") {
        assert.equal(form.get("code"), "code-1");
        assert.equal(form.get("redirect_uri"), client.redirect_uris[0]);
        assert.equal(createHash("sha256").update(form.get("code_verifier")).digest("base64url"), challenge);
      } else {
        assert.equal(form.get("grant_type"), "refresh_token");
        const kind = trouble.times-- > 0 ? trouble.kind : "";
        if (kind === "server error") return json(500, { error: "server_error", error_description: "try again" });
        if (kind === "bad gateway") return res.writeHead(502, { "Content-Type": "text/html" }).end("<h1>502</h1>");
        const again = form.get("refresh_token") === exchanged && !pairUsed;
        if (refreshRefused || (form.get("refresh_token") !== refresh && !again)) {
          refreshRefused = true;
          return json(400, { error: "invalid_grant", error_description: "refresh replayed" });
        }
        exchanged = form.get("refresh_token");
        pairUsed = false;
        rotates++;
        access = `access-${rotates + 1}`;
        refresh = `refresh-${rotates + 1}`;
        rejectAccess = false;
        await delay(150); // Other processes observe a refresh in progress.
        if (kind === "answer lost") return req.socket.destroy();
        if (kind === "no answer") return;
      }
      return json(200, { access_token: access, refresh_token: refresh, token_type: "Bearer", expires_in: 3600 });
    }
    if (req.headers.authorization !== `Bearer ${access}` || rejectAccess) return json(401, { error: "invalid_token" });
    pairUsed = true;
    if (req.url === "/mcp") {
      if (req.method !== "POST") return res.writeHead(405).end();
      const msg = JSON.parse(body);
      if (msg.id === undefined) return res.writeHead(202).end();
      const reply = (result) => json(200, { jsonrpc: "2.0", id: msg.id, result });
      if (msg.method === "initialize") return reply({ protocolVersion: msg.params.protocolVersion, capabilities: { tools: {} }, serverInfo: { name: "fake-server", version: "1" }, instructions: "Give boxes a goal." });
      if (msg.method === "tools/list") return reply({ tools: [{ name: "sandbox_list", description: "List boxes", inputSchema: { type: "object", properties: {} } }] });
      // sandbox_sync compares in the box first (the adapter calls sandbox_exec itself): the box has no such dest yet, so all of it is sent.
      if (msg.method === "tools/call" && msg.params?.name === "sandbox_exec") {
        return reply({ content: [{ type: "text", text: JSON.stringify({ exitCode: 0, stdout: '{"all":true,"fresh":true,"deps":[]}\n', stderr: "" }) }] });
      }
      if (msg.method === "tools/call") return reply({ content: [{ type: "text", text: "boxes listed" }] });
    }
    return json(200, { ok: true });
  });
  await new Promise((resolve) => server.listen(0, "127.0.0.1", resolve));
  base = `http://127.0.0.1:${server.address().port}`;
  const session = new OAuthSession({ mcpUrl: `${base}/mcp`, directory, open: (url) => { fetch(url).catch(() => {}); }, timeoutMs: 1_000 });
  const cleanups = [];
  return {
    get base() { return base; }, set base(url) { base = url; },
    directory, session, seen, server, after(work) { cleanups.push(work); },
    get rotates() { return rotates; }, get registrations() { return registrations; },
    reject() { rejectAccess = true; }, refuseRefresh() { refreshRefused = true; }, renewals(kind, times = 1) { trouble = { kind, times }; },
    signIns() { return seen.filter((r) => r.url.startsWith("/authorize")).length; },
    tokenEndpoint(url) { const state = session.read(); state.server.authorizationServerMetadata.token_endpoint = url; session.write(state); },
    expire() { const state = session.read(); state.expiresAt = 0; session.write(state); },
    async close() { for (const work of cleanups) await work(); server.closeAllConnections(); await new Promise((resolve) => server.close(resolve)); rmSync(directory, { recursive: true, force: true }); },
  };
}

test("OAuth login uses PKCE, resource, state, a loopback callback and a private token file", async () => {
  const f = await fixture();
  try {
    await f.session.ensureLogin();
    assert.equal(await f.session.accessToken(), "access-1");
    assert.equal(statSync(f.session.file).mode & 0o777, 0o600);
    assert.equal(f.session.status(), undefined);
    assert.equal((await f.session.fetch(`${f.base}/api`)).status, 200);
    const other = new OAuthSession({ mcpUrl: `${f.base}/other`, directory: f.directory });
    assert.notEqual(other.file, f.session.file);
    await assert.rejects(other.accessToken(), LoginRequired);
  } finally { await f.close(); }
});

test("401 refreshes once, retries with the new token, and presence uses that token", async () => {
  const f = await fixture();
  try {
    await f.session.ensureLogin();
    f.reject();
    assert.equal((await f.session.fetch(`${f.base}/mcp`, { method: "POST", body: JSON.stringify({ jsonrpc: "2.0", method: "notifications/initialized" }) })).status, 202);
    assert.equal(f.rotates, 1);
    assert.equal((await f.session.fetch(`${f.base}/v1/agents/a/heartbeat`, { method: "POST" })).status, 200);
    assert.equal(f.seen.at(-1).auth, "Bearer access-2");
  } finally { await f.close(); }
});

test("two adapters starting together open only one sign-in", async () => {
  const f = await fixture();
  try {
    const second = new OAuthSession({ mcpUrl: `${f.base}/mcp`, directory: f.directory, open: () => { throw new Error("A second browser must not open"); } });
    await Promise.all([f.session.ensureLogin(), second.ensureLogin()]);
    assert.equal(f.registrations, 1);
    assert.equal(await second.accessToken(), "access-1");
  } finally { await f.close(); }
});

test("concurrent processes share one sign-in and rotate a refresh token only once", async () => {
  const f = await fixture();
  try {
    await f.session.ensureLogin();
    f.expire();
    const code = `import { OAuthSession } from ${JSON.stringify(new URL("./oauth.mjs", import.meta.url).href)}; const s = new OAuthSession({mcpUrl: process.argv[1], directory: process.argv[2]}); console.log(await s.accessToken());`;
    const run = () => new Promise((resolve, reject) => {
      const child = spawn(process.execPath, ["--input-type=module", "-e", code, `${f.base}/mcp`, f.directory], { stdio: ["ignore", "pipe", "pipe"] });
      let out = ""; let error = "";
      child.stdout.on("data", (d) => { out += d; });
      child.stderr.on("data", (d) => { error += d; });
      child.on("error", reject);
      child.on("exit", (status) => status === 0 ? resolve(out.trim()) : reject(new Error(error)));
    });
    assert.deepEqual(await Promise.all([run(), run(), run()]), ["access-2", "access-2", "access-2"]);
    assert.equal(f.rotates, 1);
    assert.equal(f.registrations, 1);
  } finally { await f.close(); }
});

// Every way a renewal can end without the server's word on the sign-in. Whatever happened, the saved sign-in is what it was, nobody
// is asked to sign in, and the first request after it is over renews it.
for (const [what, begin] of [
  ["the name does not resolve", (f) => f.tokenEndpoint("https://parallelpreview.invalid/token")],
  ["the connection is refused", async (f) => { const closed = createTcpServer(); const port = await listening(closed); await new Promise((r) => closed.close(r)); f.tokenEndpoint(`http://127.0.0.1:${port}/token`); }],
  ["another certificate answers", async (f) => {
    const portal = createTlsServer(certificate(f.directory, "portal"), (req, res) => res.end("<h1>Free Wi-Fi</h1>"));
    f.after(() => { portal.closeAllConnections(); portal.close(); });
    f.tokenEndpoint(`https://127.0.0.1:${await listening(portal)}/token`);
  }],
  ["a page that is not the server's answers", async (f) => {
    const portal = createServer((req, res) => res.writeHead(200, { "Content-Type": "text/html" }).end("<h1>Free Wi-Fi</h1>"));
    f.after(() => { portal.closeAllConnections(); portal.close(); });
    f.tokenEndpoint(`http://127.0.0.1:${await listening(portal)}/token`);
  }],
  ["the server fails", (f) => f.renewals("server error")],
  ["no server is behind the load balancer", (f) => f.renewals("bad gateway")],
  ["the answer is lost after the server renewed", (f) => f.renewals("answer lost")],
  ["no answer comes in time after the server renewed", (f) => f.renewals("no answer")],
  ["the answer is lost twice", async (f) => { f.renewals("answer lost", 2); await assert.rejects(f.session.accessToken(), NotRenewed); }],
]) {
  test(`the sign-in survives when ${what}`, async () => {
    const f = await fixture();
    try {
      await f.session.ensureLogin();
      await f.session.fetch(`${f.base}/api`);
      f.expire();
      const saved = f.session.read().tokens;
      await begin(f);
      await assert.rejects(f.session.accessToken(), (err) => err instanceof NotRenewed && /still saved/.test(err.message) && !!err.cause);
      assert.deepEqual(f.session.read().tokens, saved);
      await f.session.ensureLogin(); // Nothing to sign in to.
      f.tokenEndpoint(`${f.base}/token`);
      assert.equal((await f.session.fetch(`${f.base}/api`)).status, 200);
      f.expire();
      assert.equal((await f.session.fetch(`${f.base}/api`)).status, 200, "and it keeps renewing after that");
      assert.equal(f.signIns(), 1);
    } finally { await f.close(); }
  });
}

const renewInProcess = (f) => spawn(process.execPath, ["--input-type=module", "-e",
  `import { OAuthSession } from ${JSON.stringify(new URL("./oauth.mjs", import.meta.url).href)}; const s = new OAuthSession({mcpUrl: process.argv[1], directory: process.argv[2]}); try { console.log(await s.accessToken()); } catch (err) { console.log(err.constructor.name); }`,
  `${f.base}/mcp`, f.directory], { stdio: ["ignore", "pipe", "inherit"] });

test("a renewal cut off with its process goes on in the next one", async () => {
  const f = await fixture();
  try {
    await f.session.ensureLogin();
    await f.session.fetch(`${f.base}/api`);
    f.expire();
    f.renewals("no answer");
    const child = renewInProcess(f);
    await until(() => f.rotates === 1);
    child.kill("SIGKILL");
    await new Promise((resolve) => child.on("exit", resolve));
    assert.equal(await f.session.accessToken(), "access-3");
    assert.equal(f.signIns(), 1);
  } finally { await f.close(); }
});

test("a renewal an adapter up to 0.9.16 left unfinished goes on, and its mark is gone", async () => {
  const f = await fixture();
  try {
    await f.session.ensureLogin();
    const state = f.session.read();
    f.session.write({ ...state, expiresAt: 0, refreshing: true });
    assert.equal(await f.session.accessToken(), "access-2");
    assert.equal(f.session.read().refreshing, undefined);
  } finally { await f.close(); }
});

test("processes renewing together while an answer is lost all keep the sign-in", async () => {
  const f = await fixture();
  try {
    await f.session.ensureLogin();
    await f.session.fetch(`${f.base}/api`);
    f.expire();
    f.renewals("answer lost");
    const run = () => new Promise((resolve) => { let out = ""; renewInProcess(f).on("close", () => resolve(out.trim())).stdout.on("data", (d) => { out += d; }); });
    assert.deepEqual((await Promise.all([run(), run(), run()])).sort(), ["NotRenewed", "access-3", "access-3"]);
    assert.equal(f.rotates, 2);
    assert.equal((await f.session.fetch(`${f.base}/api`)).status, 200);
    assert.equal(f.signIns(), 1);
  } finally { await f.close(); }
});

test("the sign-in page opens once on this computer; a later try hands out its link", async () => {
  const f = await fixture();
  try {
    let opened = 0;
    const decline = async (link) => { opened++; const back = new URL(new URL(link).searchParams.get("redirect_uri")); back.searchParams.set("state", new URL(link).searchParams.get("state")); back.searchParams.set("error", "access_denied"); await fetch(back); };
    const conversations = [1, 2, 3].map(() => new OAuthSession({ mcpUrl: `${f.base}/mcp`, directory: f.directory, open: decline }));
    const tries = conversations.map((s) => s.ensureLogin().then(() => "signed in", (err) => err.message));
    assert.match(await Promise.race(tries), /declined/);
    assert.equal(opened, 1);
    await fetch(await until(() => f.session.status()));
    assert.deepEqual((await Promise.all(tries)).filter((t) => t === "signed in").length, 2);
    assert.equal(opened, 1);
    // Signed out by the server: a new reason to ask, once more.
    f.expire(); f.refuseRefresh();
    await assert.rejects(conversations[0].accessToken(), LoginRequired);
    await assert.rejects(conversations[0].ensureLogin(), /declined/);
    assert.equal(opened, 2);
  } finally { await f.close(); }
});

test("a sign-in the server refuses is over", async () => {
  const f = await fixture();
  try {
    await f.session.ensureLogin();
    f.expire();
    f.refuseRefresh();
    await assert.rejects(f.session.accessToken(), LoginRequired);
    assert.equal(f.session.hasTokens(), false);
  } finally { await f.close(); }
});

test("a wrong callback state cannot complete sign-in", async () => {
  const f = await fixture();
  try {
    let sentWrong = false;
    f.session.open = async (link) => {
      const url = new URL(link);
      const wrong = new URL(url.searchParams.get("redirect_uri"));
      wrong.searchParams.set("state", "wrong"); wrong.searchParams.set("code", "wrong");
      assert.equal((await fetch(wrong)).status, 400);
      sentWrong = true;
      await fetch(link);
    };
    await f.session.ensureLogin();
    assert.ok(sentWrong);
    assert.equal(await f.session.accessToken(), "access-1");
  } finally { await f.close(); }
});

test("a crashed lock owner is recovered without replaying credentials", async () => {
  const f = await fixture();
  try {
    await f.session.ensureLogin(); f.expire();
    mkdirSync(f.session.lock);
    writeFileSync(join(f.session.lock, "2147483647"), "");
    assert.equal(await f.session.accessToken(), "access-2");
    assert.equal(f.rotates, 1);
  } finally { await f.close(); }
});

async function adapter(f, env = {}) {
  const client = new Client({ name: "oauth-adapter-test", version: "1" });
  const transport = new StdioClientTransport({ command: process.execPath, args: [fileURLToPath(new URL("./index.mjs", import.meta.url))], env: {
    PARALLELSANDBOX_API_KEY: "", PARALLELSANDBOX_AUTH_DIR: f.directory,
    PARALLELSANDBOX_NO_BROWSER: "1",
    PARALLELSANDBOX_MCP_URL: `${f.base}/mcp`, PARALLELSANDBOX_API_URL: f.base, ...env,
  }, stderr: "pipe" });
  transport.stderr?.on("data", () => {});
  await client.connect(transport);
  return client;
}

async function until(check, timeout = 5_000) {
  const deadline = Date.now() + timeout;
  for (;;) { const value = await check(); if (value) return value; if (Date.now() > deadline) throw new Error("Test timed out"); await delay(50); }
}

// Codex reads the tool list once, when the conversation starts (a conversation started before sign-in finished would otherwise have
// only parallelpreview_connect all day). Every tool is listed from the start; a call before sign-in hands out the link,
// and after sign-in the same client, without listing again, calls the tools.
const catalogueNames = JSON.parse(readFileSync(new URL("./tools.json", import.meta.url), "utf8")).tools.map((t) => t.name);

test("before sign-in every tool is listed and a call returns the sign-in link; after sign-in the same client uses them", async () => {
  const f = await fixture();
  let client;
  try {
    const started = Date.now();
    client = await adapter(f);
    assert.ok(Date.now() - started < 3_000, "no saved sign-in: nothing to wait for");
    assert.match(client.getInstructions(), /not signed in on this computer yet/);
    let changed = false;
    client.setNotificationHandler(ToolListChangedNotificationSchema, () => { changed = true; });
    const before = (await client.listTools()).tools.map((t) => t.name);
    assert.ok(["sandbox_start", "sandbox_review", "sandbox_report", "sandbox_sync"].every((n) => before.includes(n)), before.join(" "));
    assert.deepEqual(before, [...catalogueNames, "parallelpreview_connect", "parallelpreview_read_feedback"]);
    const url = await until(() => f.session.status());
    const early = await client.callTool({ name: "sandbox_list", arguments: {} });
    assert.equal(early.isError, true);
    assert.ok(early.content[0].text.includes(url), early.content[0].text);
    assert.match(early.content[0].text, /call sandbox_list again/);
    const pending = await client.callTool({ name: "parallelpreview_connect", arguments: {} });
    assert.ok(pending.content[0].text.includes(url));
    await fetch(url);
    assert.equal((await client.callTool({ name: "sandbox_list", arguments: {} })).content[0].text, "boxes listed", "the tool listed before sign-in works without listing again");
    await until(() => changed);
    assert.ok((await client.listTools()).tools.some((t) => t.name === "sandbox_list"));
    f.reject();
    assert.equal((await client.callTool({ name: "sandbox_list", arguments: {} })).content[0].text, "boxes listed");
    assert.equal(f.rotates, 1);
  } finally { await client?.close(); await f.close(); }
});

test("with a saved sign-in the adapter connects before it answers, and lists and describes the live connection", async () => {
  const f = await fixture();
  let client;
  try {
    await f.session.ensureLogin();
    client = await adapter(f);
    assert.match(client.getInstructions(), /^Give boxes a goal\.\n/, "the live instructions, then the setup this computer still needs");
    assert.deepEqual((await client.listTools()).tools.map((t) => t.name), ["sandbox_list", "parallelpreview_connect", "parallelpreview_read_feedback"]);
  } finally { await client?.close(); await f.close(); }
});

test("OAuth adapter presence and streamed upload use the current token", async () => {
  const f = await fixture();
  let client;
  try {
    await f.session.ensureLogin();
    client = await adapter(f);
    await until(async () => (await client.listTools()).tools.some((t) => t.name === "sandbox_list"));
    const state = f.session.read(); state.expiresAt = Date.now() + 120_000; f.session.write(state);
    const src = join(f.directory, "source"); mkdirSync(src); writeFileSync(join(src, "hello.txt"), "hello");
    const out = await client.callTool({ name: "sandbox_sync", arguments: { id: "test-box", localPath: src, dest: "source" } });
    assert.equal(out.isError, false, JSON.stringify(out));
    assert.equal(f.rotates, 1);
    const uploaded = f.seen.findLast((r) => r.url.includes("/sync?"));
    assert.equal(uploaded.auth, "Bearer access-2");
    assert.ok(uploaded.body.length > 0);
    await client.callTool({ name: "sandbox_list", arguments: {} });
    await client.close(); client = null;
    assert.equal(f.seen.findLast((r) => r.url.endsWith("/leave")).auth, "Bearer access-2");
  } finally { await client?.close(); await f.close(); }
});

test("a rejected saved refresh opens sign-in while stdio stays available", async () => {
  const f = await fixture();
  let client;
  try {
    await f.session.ensureLogin(); f.expire(); f.refuseRefresh();
    client = await adapter(f);
    const url = await until(() => f.session.status());
    assert.equal(f.rotates, 0);
    assert.deepEqual((await client.listTools()).tools.map((t) => t.name), [...catalogueNames, "parallelpreview_connect", "parallelpreview_read_feedback"]);
    await fetch(url);
    await until(async () => (await client.listTools()).tools.some((t) => t.name === "sandbox_list"));
    assert.equal((await client.callTool({ name: "sandbox_list", arguments: {} })).content[0].text, "boxes listed");
  } finally { await client?.close(); await f.close(); }
});

// A computer that joins a public Wi-Fi: every HTTPS connection meets the Wi-Fi's own certificate until someone accepts its login page.
test("behind a Wi-Fi login page tools say so and nobody signs in; after it the same conversation goes on", async () => {
  const f = await fixture();
  let client, signedOut;
  try {
    const ours = certificate(f.directory, "server"), portal = createTlsServer(certificate(f.directory, "wifi"), (req, res) => res.end("<h1>Free Wi-Fi</h1>"));
    const server = createTlsServer(ours, (req, res) => f.server.emit("request", req, res));
    const ports = { server: await listening(server), portal: await listening(portal) };
    const sockets = new Set();
    let network = "server";
    const wifi = createTcpServer((socket) => {
      const out = connect(ports[network], "127.0.0.1");
      for (const s of [socket, out]) { sockets.add(s); s.on("error", () => {}); s.on("close", () => { sockets.delete(s); socket.destroy(); out.destroy(); }); }
      socket.pipe(out).pipe(socket);
    });
    const joinNetwork = (which) => { network = which; for (const s of sockets) s.destroy(); };
    f.after(() => { for (const s of [server, portal]) { s.closeAllConnections(); s.close(); } wifi.close(); for (const s of sockets) s.destroy(); });
    // The sign-in this computer saved, for the server's HTTPS address.
    await f.session.ensureLogin();
    const http = f.base;
    f.base = `https://127.0.0.1:${await listening(wifi)}`;
    const state = JSON.parse(readFileSync(f.session.file, "utf8").replaceAll(http, f.base));
    const session = new OAuthSession({ mcpUrl: `${f.base}/mcp`, directory: f.directory });
    session.write(state);
    const opened = f.signIns(), env = { NODE_EXTRA_CA_CERTS: ours.file, PSBX_ADAPTER_NOT_SENT_DELAY_MS: "50", PSBX_ADAPTER_CONNECT_WAIT_MS: "3000" };
    const list = async (c) => { const out = await c.callTool({ name: "sandbox_list", arguments: {} }); return out.content.map((x) => x.text).join("\n"); };

    client = await adapter(f, env);
    assert.equal(await list(client), "boxes listed");
    joinNetwork("portal");
    const withToken = await list(client);
    assert.match(withToken, /never sent.*nothing ran/s);
    assert.match(withToken, /public Wi-Fi/);
    session.write({ ...session.read(), expiresAt: 0 });
    const toRenew = await list(client);
    assert.match(toRenew, /still saved on this computer/);
    assert.match(toRenew, /public Wi-Fi/);
    // Another conversation that starts meanwhile.
    signedOut = await adapter(f, env);
    assert.match(await list(signedOut), /not connected yet.*still saved on this computer/s);
    assert.ok(session.hasTokens());

    joinNetwork("server");
    assert.equal(await list(client), "boxes listed");
    assert.equal(await list(signedOut), "boxes listed");
    assert.equal(f.signIns(), opened);
    assert.equal(session.status(), undefined);
  } finally { await client?.close(); await signedOut?.close(); await f.close(); }
});

test("connection page follows the browser language", async () => {
  const { connectionPage } = await import("./oauth.mjs");
  for (const [header, lang, title] of [
    ["ko-KR,ko;q=0.9,en;q=0.8", "ko", "연결됐어요"],
    ["ko_KR", "ko", "연결됐어요"],
    ["vi-VN,vi;q=0.9,en;q=0.8", "vi", "Đã kết nối"],
    ["vi_VN", "vi", "Đã kết nối"],
    ["ja,en;q=0.9", "ja", "接続しました"],
    ["zh-TW,zh;q=0.9", "zh-Hant", "已連線"],
    ["fr-FR", "en", "Connected"],
    ["", "en", "Connected"],
  ]) {
    const page = connectionPage(header, true);
    assert.ok(page.includes(`<html lang="${lang}">`) && page.includes(`<h1>${title}</h1>`), `${header}: ${page}`);
  }
  assert.ok(connectionPage("ko-KR", false).includes("<h1>연결하지 못했어요</h1>"));
  assert.ok(connectionPage("vi", false).includes("<h1>Kết nối không thành công</h1>"));
});

test("signing in sends the browser to the app's connected page, named after the AI tool", async () => {
  const { clientDisplayName, connectedPageUrl } = await import("./oauth.mjs");
  assert.equal(clientDisplayName({ name: "claude-code" }), "Claude Code");
  assert.equal(clientDisplayName({ name: "codex-mcp-client" }), "Codex");
  assert.equal(clientDisplayName({ name: "cursor-vscode" }), "Cursor");
  assert.equal(clientDisplayName({ name: "gemini-cli-mcp-client" }), "Gemini CLI");
  assert.equal(clientDisplayName({ name: "some-client", title: "Some Client\n" }), "Some Client");
  assert.equal(clientDisplayName(undefined), "");
  assert.equal(connectedPageUrl("https://mcp.parallelpreview.com/mcp", "Claude Code"), "https://app.parallelpreview.com/connected?client=Claude+Code");
  assert.equal(connectedPageUrl("https://mcp.parallelsandbox.com/mcp", ""), "https://app.parallelpreview.com/connected");
  // A self-hosted endpoint has no known app domain: the adapter keeps its own connection page.
  assert.equal(connectedPageUrl("http://127.0.0.1:8080/mcp", "Codex"), null);
});

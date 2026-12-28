#!/usr/bin/env node
// parallelpreview-mcp: stdio in, ParallelPreview Streamable HTTP out.
// Every tool call is forwarded to https://mcp.parallelpreview.com/mcp (or your own server, server-url.mjs) with OAuth (or an optional API key), except sandbox_sync,
// which compares the local directory with the box, tars only the files that differ and uploads them through
// POST /v1/boxes/{id}/sync.

import { AsyncLocalStorage } from "node:async_hooks";
import { spawn, spawnSync } from "node:child_process";
import { createHash, randomBytes } from "node:crypto";
import { copyFileSync, createWriteStream, existsSync, lstatSync, mkdirSync, mkdtempSync, readdirSync, readFileSync, readlinkSync, realpathSync, renameSync, rmdirSync, rmSync, statSync, writeFileSync } from "node:fs";
import { homedir, tmpdir } from "node:os";
import { basename, dirname, isAbsolute, join, parse as parsePath, posix, relative, resolve, sep } from "node:path";
import { Readable, Transform } from "node:stream";
import { pipeline } from "node:stream/promises";
import { Server } from "@modelcontextprotocol/sdk/server/index.js";
import { StdioServerTransport } from "@modelcontextprotocol/sdk/server/stdio.js";
import { Client } from "@modelcontextprotocol/sdk/client/index.js";
import { StreamableHTTPClientTransport } from "@modelcontextprotocol/sdk/client/streamableHttp.js";
import { ListToolsRequestSchema, CallToolRequestSchema } from "@modelcontextprotocol/sdk/types.js";
import { clientDisplayName, LoginRequired, OAuthSession } from "./oauth.mjs";
import { createClaudeChannel, CLAUDE_CHANNEL_CAPABILITIES, CLAUDE_CHANNEL_INSTRUCTIONS } from "./claude-channel.mjs";
import { createFeedbackRoute, isDesignVersion, READ_TOOL, reportArgs, reviewBox, VERSION } from "./feedback-relay.mjs";
import { hostFromClient, reviewInstallNote, setupInstructions } from "./feedback-install.mjs";
import { bootstrap as twinBootstrap, captureHandOver } from "./twin-capture.mjs";
import { upgradeService } from "./feedback-service.mjs";
import { apiUrlOf, mcpUrlOf } from "./server-url.mjs";
import { sessionBridge } from "./session-bridge.mjs";

// Tools that hand something over and wait for the person to answer: a hand-over, and each version of a draft. Whatever the person reports in the app comes back to this conversation the same way.
// A hand-over is tied to a box; a draft version (dsn_) belongs to no box, so with or without a box id on the tool, no box is bound or read for it.
const HANDOFF_TOOLS = new Set(["sandbox_review", "sandbox_draft"]);

// Subcommands share this bin: host hooks, the one-step setup of a client and its undo, and the background service.
const subcommand = process.argv[2];
if (subcommand === "hook") process.exit(await (await import("./feedback-hook.mjs")).hookMain(process.argv.slice(2)));
if (subcommand === "install" || subcommand === "uninstall") process.exit(await (await import("./feedback-install.mjs")).installMain(process.argv.slice(2)));
if (subcommand === "service") process.exit(await (await import("./feedback-service.mjs")).serviceMain());

const API_KEY = process.env.PARALLELSANDBOX_API_KEY || "";
const MCP_URL = mcpUrlOf();
const API_URL = apiUrlOf();
const TAKEOVER_TIMEOUT_MS = 31 * 60 * 1000;
const DEFAULT_TIMEOUT_MS = 65 * 60 * 1000;
// The host's absolute tool deadline is independent of this adapter's SDK timer.
function reviewWaitBudget(hostTimeoutSec = process.env.PSBX_TOOL_TIMEOUT_SEC) {
 const parsed = Number(hostTimeoutSec);
 const hostSec = Number.isFinite(parsed) && parsed > 0 ? parsed : 60;
 return Math.min(1800, Math.max(0, Math.floor(hostSec) - 35));
}
const SYNC_EXCLUDES = ["node_modules", ".git", "dist", "dist-web", "build", ".cache", "coverage", ".venv", "venv", "__pycache__", "target", ".next", ".turbo"];
// Beyond this many files for the box to report back, send everything: comparing a list longer than the whole package is pointless, and exec output has a limit too.
const COMPARE_LIMIT = 400;
// The box lists at most this many extra files in dest (files the current selection rules would send but that don't exist locally). When a folder holds no file to send,
// its files are listed one by one if there are at most STALE_DIR_FILES of them; beyond that the whole folder counts as one entry (dir/), so big directories the box generated itself don't flood the list.
const STALE_LIMIT = 1000;
const STALE_DIR_FILES = 200;
// Path lists in the result show only this many entries; the total is given separately.
const SHOW_PATHS = 50;
const SHOW_FEW = 20;
// Changing any of these files makes a running dev server (vite, webpack, Metro) reload the whole page or restart, and the page's state is lost with it.
const RELOADS_DEV_SERVER = /^(package\.json|vite\.config\..+|tsconfig.*|\.env.*)$/;
// If one sync would send more than this many MB (size on disk), it sends nothing yet and returns the largest folders; maxMB adjusts the limit.
// Without a cap, a build output folder not covered by .gitignore or an oversized work directory is sent whole, and the only way out is to abort and narrow the scope.
const DEFAULT_MAX_MB = 100;
const MB = 1024 * 1024;
// Config files a build needs: when ignore rules skip them, the result says how to send them anyway (a project's own .gitignore may exclude tsconfig.json, and then tsc -p can't find it).
const BUILD_CONFIG = /^(package\.json|tsconfig.*\.json|jsconfig\.json|.+\.config\.[^.]+|\.env.*)$/;
// The folder holding any of these lockfiles needs node_modules; sync never sends node_modules, so it has to be installed in the box.
const LOCKFILES = { "package-lock.json": "npm ci", "npm-shrinkwrap.json": "npm ci", "pnpm-lock.yaml": "pnpm install --frozen-lockfile", "yarn.lock": "yarn install --frozen-lockfile" };
// Scripts often run directly as ./: when git records them as 100644 they arrive without execute permission (./gradlew then answers Permission denied).
const RUN_DIRECTLY = /^(gradlew|mvnw)$|\.sh$/;

// entryHash: for a regular file, its content plus the executable bits (boxd also looks at these two to decide a file is the same); for a link, the path it points to.
// Anything else (directories, deleted files) returns null and is always sent, left to tar and boxd to handle as usual.
// The comparison program in the box embeds this function's source, so the two sides' algorithms cannot drift apart.
function entryHash(p) {
  let st;
  try {
    st = lstatSync(p);
  } catch {
    return null;
  }
  if (st.isSymbolicLink()) return createHash("sha1").update("l:").update(readlinkSync(p, { encoding: "buffer" })).digest("hex");
  if (st.isFile()) return createHash("sha1").update("f:" + (st.mode & 0o111).toString(8) + ":").update(readFileSync(p)).digest("hex");
  return null;
}

// staleEntries runs in the box (its source is embedded in the comparison program): walks base (dest's absolute path, a Buffer) and finds what is not in keep (the paths sent this time, hex).
// Files deleted or renamed locally stay behind in the box, giving tsc and go build extra errors that are easily mistaken for new ones.
// Walks only roots (folders relative to dest, hex; "" is all of dest). Names in skip (node_modules and the like) are skipped entirely when nothing to send lies under them.
// A link always counts as one file and is not followed: a link with files to send under it (pointing at a folder elsewhere) is neither walked into nor counted as extra.
// Returns { stale: [hex; ending in / means a whole folder], staleTotal }.
function staleEntries(base, keep, roots, skip, limit, dirFiles) {
  const slash = Buffer.from("/");
  const at = (rel) => (rel.length ? Buffer.concat([base, slash, rel]) : base);
  const child = (rel, name) => (rel.length ? Buffer.concat([rel, slash, name]) : name);
  const list = (rel) => {
    try {
      return readdirSync(at(rel), { withFileTypes: true, encoding: "buffer" });
    } catch {
      return [];
    }
  };
  // holds: folders with files to send under them, which have to be walked and compared entry by entry.
  const holds = new Set();
  for (const hex of keep) {
    const p = Buffer.from(hex, "hex");
    for (let i = 0; i < p.length; i++) if (p[i] === 47) holds.add(p.subarray(0, i).toString("hex"));
  }
  const stale = [];
  let staleTotal = 0;
  const add = (rel) => {
    staleTotal++;
    if (stale.length < limit) stale.push(rel.toString("hex"));
  };
  // everything: the whole folder is outside keep; lists the files under it, or returns null beyond dirFiles files.
  const everything = (rel, out) => {
    for (const d of list(rel)) {
      if (skip.has(d.name.toString())) continue;
      const c = child(rel, d.name);
      if (d.isDirectory()) {
        if (!everything(c, out)) return null;
      } else {
        out.push(c);
        if (out.length > dirFiles) return null;
      }
    }
    return out;
  };
  const walk = (rel) => {
    for (const d of list(rel)) {
      const c = child(rel, d.name);
      const hex = c.toString("hex");
      if (keep.has(hex)) continue;
      if (holds.has(hex)) {
        if (d.isDirectory()) walk(c);
        continue;
      }
      if (skip.has(d.name.toString())) continue;
      if (!d.isDirectory()) {
        add(c);
        continue;
      }
      const files = everything(c, []);
      if (files) files.forEach(add);
      else add(Buffer.concat([c, slash]));
    }
  };
  for (const r of roots) walk(Buffer.from(r, "hex"));
  return { stale, staleTotal };
}

// pruneEntries runs in the box (its source is embedded in the delete program): deletes these paths under dest (hex; ending in / means a whole folder),
// then removes the parent folders that leaves empty. The paths were all listed from dest itself by the comparison step; this still rejects .., absolute paths and anything that escapes dest through a link.
function pruneEntries(dest, hexes) {
  const root = realpathSync(Buffer.from(dest), { encoding: "buffer" });
  const parentOf = (p) => p.subarray(0, p.lastIndexOf(47));
  const inside = (p) => p.equals(root) || (p.length > root.length && p[root.length] === 47 && p.subarray(0, root.length).equals(root));
  let deleted = 0;
  const failed = [];
  for (const hex of hexes) {
    let rel = Buffer.from(hex, "hex");
    while (rel.length && rel[rel.length - 1] === 47) rel = rel.subarray(0, rel.length - 1);
    if (!rel.length || rel[0] === 47 || rel.toString("latin1").split("/").some((s) => s === "" || s === "." || s === "..")) {
      failed.push(hex);
      continue;
    }
    const target = Buffer.concat([root, Buffer.from("/"), rel]);
    try {
      if (!inside(realpathSync(parentOf(target), { encoding: "buffer" }))) {
        failed.push(hex);
        continue;
      }
      const st = lstatSync(target);
      rmSync(target, { recursive: st.isDirectory(), force: true });
      deleted++;
      for (let up = parentOf(target); up.length > root.length; up = parentOf(up)) {
        try {
          rmdirSync(up);
        } catch {
          break;
        }
      }
    } catch {
      failed.push(hex);
    }
  }
  return { deleted, failed };
}

// depsState runs in the box (its source is embedded in the comparison program): plan is the folder of each lockfile in the tree being sent (relative to dest, "." is dest itself);
// it checks whether node_modules exists there; an npm lockfile also carries want ([package path, version]), and each installed package.json is read to compare versions.
// Returns the problem ones: state missing (no node_modules) or stale (differ packages missing or at another version, examples being the first few).
// After an incremental sync node_modules may still be old (packages missing), and tsc drowns in missing-module errors;
// an sdk/ subproject inside a Go project may have no dependencies installed, and its integration tests report Cannot find module 'express'.
function depsState(base, plan) {
  const out = [];
  for (const d of plan) {
    const at = d.dir === "." ? base : base + "/" + d.dir;
    if (!existsSync(at + "/node_modules")) {
      out.push({ dir: d.dir, lock: d.lock, state: "missing" });
      continue;
    }
    if (!d.want) continue;
    let differ = 0;
    const examples = [];
    for (const [key, version] of d.want) {
      let have = null;
      try {
        have = JSON.parse(readFileSync(at + "/" + key + "/package.json", "utf8")).version || null;
      } catch {}
      if (have === version) continue;
      differ++;
      if (examples.length < 5) {
        const name = key.slice(key.lastIndexOf("node_modules/") + "node_modules/".length);
        examples.push(have ? name + " " + have + " (lockfile: " + version + ")" : name + " (not installed)");
      }
    }
    if (differ) out.push({ dir: d.dir, lock: d.lock, state: "stale", differ, wanted: d.want.length, examples });
  }
  return out;
}

// The comparison program run in the box: each line of <dir>/manifest is "hash, space, hex of the path bytes" (file names aren't necessarily valid UTF-8);
// it compares them one by one with the files in dest and prints the paths that differ or don't exist. A hash of "-" marks a path sent as is without comparing (folders like submodules),
// and "=" a file blocked by exclude, neither sent nor compared; both are used only to recognise that the path is not extra.
// <dir>/opts.json: limit (beyond this many differences, return all), stale (when given, staleEntries lists the extra things in dest),
// deps (depsState's plan). It deletes its own package as soon as it has read it.
const COMPARE_SCRIPT = `import { createHash } from "node:crypto";
import { existsSync, lstatSync, readdirSync, readFileSync, readlinkSync, rmSync } from "node:fs";
${entryHash.toString()}
${staleEntries.toString()}
${depsState.toString()}
const [dir, dest] = process.argv.slice(2);
const lines = readFileSync(dir + "/manifest", "utf8").split("\\n").filter(Boolean);
const opts = JSON.parse(readFileSync(dir + "/opts.json", "utf8"));
rmSync(dir, { recursive: true, force: true });
const base = dest.replace(/\\/+$/, "");
const deps = opts.deps && opts.deps.length ? depsState(base, opts.deps) : [];
if (!existsSync(dest)) {
  console.log(JSON.stringify({ all: true, fresh: true, deps }));
  process.exit(0);
}
const prefix = Buffer.from(base + "/");
const keep = new Set();
let changed = [];
let all = false;
for (const line of lines) {
  const space = line.indexOf(" ");
  const hash = line.slice(0, space);
  const hex = line.slice(space + 1);
  keep.add(hex);
  if (all || hash === "-" || hash === "=") continue;
  if (entryHash(Buffer.concat([prefix, Buffer.from(hex, "hex")])) !== hash) {
    changed.push(hex);
    if (changed.length > Number(opts.limit)) {
      all = true;
      changed = [];
    }
  }
}
const out = all ? { all: true, deps } : { changed, deps };
if (opts.stale) {
  const o = opts.stale;
  Object.assign(out, staleEntries(Buffer.from(base), keep, o.roots, new Set(o.skip), o.limit, o.dirFiles));
}
console.log(JSON.stringify(out));
`;

// The delete program run in the box (when sandbox_sync has prune): each line of the list is one path in hex.
const PRUNE_SCRIPT = `import { lstatSync, readFileSync, realpathSync, rmdirSync, rmSync } from "node:fs";
import { dirname } from "node:path";

${pruneEntries.toString()}
const [list, dest] = process.argv.slice(2);
const hexes = readFileSync(list, "utf8").split("\\n").filter(Boolean);
rmSync(dirname(list), { recursive: true, force: true });
console.log(JSON.stringify(pruneEntries(dest, hexes)));
`;

const log = (...args) => console.error("[parallelpreview-mcp]", ...args);

// The "connected" page shown after sign-in names the AI tool: the clientInfo reported by initialize (sign-in always comes after the handshake).
const oauth = API_KEY ? null : new OAuthSession({ mcpUrl: MCP_URL, log, clientName: () => clientDisplayName(server.getClientVersion?.() ?? { name: process.env.PSBX_FEEDBACK_HOST }) });
const authorizedFetch = (url, init) => oauth ? oauth.fetch(url, init) : fetch(url, init);

const remote = new Client({ name: "parallelpreview-mcp", version: VERSION });
// The same headers object is read on every request, so once the handshake says who the client is, it goes straight in.
// Without it the server only knows "some API key opened a box", and the person can't tell in the app whether Claude or Codex is using it.
const managedSession = sessionBridge();
// X-Psbx-Tool-Wait-Sec is how long the host can wait for one tool call: sandbox_start caps waitForCapacitySec at it.
// A managed conversation's hand-over always returns at once (Review-Wait 0), but opening a box can still wait for a slot, so the two are sent separately.
const remoteHeaders = { ...(API_KEY ? { Authorization: `Bearer ${API_KEY}` } : {}), "X-Psbx-Review-Wait-Sec": managedSession ? "0" : String(reviewWaitBudget()),
  "X-Psbx-Tool-Wait-Sec": String(reviewWaitBudget()) };
let connected = false;
let connecting = null;
// By default the SDK keeps no trace of its errors (response stream broken, unparseable); write them to stderr so the client's MCP log has them.
remote.onerror = (err) => log("remote:", err?.message || err);

// Every call forwarded to the server has a watchdog. For tools running over 20 seconds the server sends a "still running" on the connection every 20 seconds
// (sandbox_takeover every 15 seconds), so a normal call always has bytes moving on its connection. The SDK's Streamable HTTP client does nothing when the response stream breaks,
// or ends without a result (it doesn't reconnect when the server gave no event id), so that call would wait until the 65-minute timeout,
// and Claude Code kills it first after 30 minutes without activity. A 10 KB result the server finished sending after a few minutes can be lost this way, and the call hangs for the full 30 minutes.
// The watchdog covers two cases: the stream ended and ENDED_GRACE_MS passed without a result; the connection carried no bytes for SILENCE_MS (it is then cut). Both return an error at once.
const SILENCE_MS = Number(process.env.PSBX_ADAPTER_SILENCE_MS) || 75_000;
const ENDED_GRACE_MS = Math.min(5_000, SILENCE_MS / 3);
const WATCH_TICK_MS = Math.min(5_000, SILENCE_MS / 5);
// Progress is forwarded to the client at least this often (the client uses it to know the call is alive; Claude Code kills a call after 30 minutes without it).
const PROGRESS_EVERY_MS = Math.min(10_000, SILENCE_MS / 3);
const callScope = new AsyncLocalStorage();

class CallWatch {
  constructor(onAlive) {
    this.onAlive = onAlive;
    this.fetches = 0;
    this.bytes = 0;
    this.lastByte = Date.now();
    this.lastTick = Date.now();
    this.ended = null;
    this.lost = null;
    this.conn = new AbortController(); // cuts the connection to the server
    this.call = new AbortController(); // ends the call waiting for its result inside the SDK
  }
  alive(n) {
    this.lastByte = Date.now();
    this.bytes += n;
    if (n > 0) this.onAlive?.();
  }
  end(why) {
    if (!this.ended) this.ended = { at: Date.now(), why };
  }
  check() {
    const now = Date.now();
    // Timers don't run while the computer sleeps: a gap seen on waking doesn't count as a silent connection, so give it a fresh period.
    if (now - this.lastTick > WATCH_TICK_MS * 3) this.lastByte = now;
    this.lastTick = now;
    if (this.ended && now - this.ended.at > ENDED_GRACE_MS) {
      this.lose(`the response stream ${this.ended.why} without the result (${this.bytes} bytes received)`);
    } else if (!this.ended && this.fetches > 0 && now - this.lastByte > SILENCE_MS) {
      const why = `no data from ParallelPreview for ${Math.round((now - this.lastByte) / 1000)}s (${this.bytes} bytes received)`;
      this.conn.abort(new Error(why));
      this.lose(why);
    }
  }
  lose(why) {
    if (this.lost) return;
    this.lost = why;
    this.call.abort(new Error(why));
  }
}

// watchedFetch is the fetch given to the SDK: for requests made within a call's scope (callScope), every chunk of the response stream is recorded on that call's watchdog.
async function watchedFetch(url, init = {}) {
  const w = callScope.getStore();
  if (!w) return authorizedFetch(url, init);
  w.fetches++;
  w.ended = null;
  w.lastByte = Date.now();
  const signal = init.signal ? anySignal(init.signal, w.conn.signal) : w.conn.signal;
  const res = await authorizedFetch(url, { ...init, signal });
  w.alive(0);
  if (!res.body || [101, 204, 205, 304].includes(res.status)) {
    w.end("closed");
    return res;
  }
  const reader = res.body.getReader();
  const body = new ReadableStream({
    async pull(controller) {
      let chunk;
      try {
        chunk = await reader.read();
      } catch (err) {
        w.end(`broke (${err?.message || err})`);
        controller.error(err);
        return;
      }
      if (chunk.done) {
        w.end("ended");
        controller.close();
        return;
      }
      w.alive(chunk.value.byteLength);
      controller.enqueue(chunk.value);
    },
    cancel(reason) {
      w.end("was cancelled");
      return reader.cancel(reason);
    },
  });
  return new Response(body, { status: res.status, statusText: res.statusText, headers: res.headers });
}

// anySignal: aborts when either of two signals aborts (AbortSignal.any needs Node 20.3 or later).
function anySignal(a, b) {
  if (AbortSignal.any) return AbortSignal.any([a, b]);
  const both = new AbortController();
  for (const s of [a, b]) {
    if (s.aborted) both.abort(s.reason);
    else s.addEventListener("abort", () => both.abort(s.reason), { once: true });
  }
  return both.signal;
}

// callWatched calls one remote tool once; when no result came back because the watchdog decided the connection was lost, it returns { lost }.
async function callWatched(name, args, timeout, onAlive, signal) {
  const w = new CallWatch(onAlive);
  const cancel = () => {
    w.conn.abort(signal.reason);
    w.call.abort(signal.reason);
  };
  if (signal?.aborted) cancel();
  else signal?.addEventListener("abort", cancel, { once: true });
  const timer = setInterval(() => w.check(), WATCH_TICK_MS);
  try {
    const result = await callScope.run(w, () =>
      remote.callTool({ name, arguments: args || {} }, undefined, {
        timeout, resetTimeoutOnProgress: true, signal: w.call.signal,
        onprogress: onAlive ? (progress) => onAlive(progress) : undefined,
      }));
    return { result };
  } catch (err) {
    if (w.lost) return { lost: w.lost };
    throw err;
  } finally {
    clearInterval(timer);
    signal?.removeEventListener("abort", cancel);
  }
}

// Whether this conversation is still around (the server's agents table). One adapter process is one conversation: at start it picks a random id and sends it in X-Psbx-Agent,
// and the server records which conversation last worked on each box. After the first tool call there is a heartbeat every minute (when there is a feedback relay, it sends them for the whole machine,
// see refreshPresence); when the conversation is closed (stdin ends, an exit signal arrives)
// it sends leave, and boxes this conversation touched but neither handed over nor closed show as "AI stopped" in the app, so the person sees at a glance whether to carry on or close them.
// kill -9 leaves no time to send leave; the server also treats it as gone after three minutes without a heartbeat.
const AGENT_ID = managedSession?.agentId || randomBytes(9).toString("base64url");
remoteHeaders["X-Psbx-Agent"] = AGENT_ID;
const HEARTBEAT_MS = 60_000;
let heartbeat = null;

// presence sends heartbeat or leave; a failure affects no tool, it just returns false.
async function presence(what, timeoutMs) {
  try {
    const res = await authorizedFetch(`${API_URL}/v1/agents/${AGENT_ID}/${what}`, {
      method: "POST",
      headers: { ...remoteHeaders, "Content-Type": "application/json" },
      body: JSON.stringify(what === "heartbeat" ? { client: remoteHeaders["X-Psbx-Client"] || "" } : {}),
      signal: AbortSignal.timeout(timeoutMs),
    });
    return res.ok;
  } catch {
    return false;
  }
}

// postTwin uploads material for the review twin (twin-capture.mjs); the server answers {added, off}.
async function postTwin(items) {
  const res = await authorizedFetch(`${API_URL}/v1/twin/corpus`, {
    method: "POST",
    headers: { ...remoteHeaders, "Content-Type": "application/json" },
    body: JSON.stringify({ items }),
    signal: AbortSignal.timeout(60_000),
  });
  if (!res.ok) throw new Error(`review twin upload: HTTP ${res.status}`);
  return res.json();
}

// startPresence starts the heartbeat only at the first tool call: a conversation that merely has the MCP configured and never used a box needn't call every minute.
let presenceStarted = false;
function startPresence() {
  // A managed native turn is a temporary writer; its supervisor owns the
  // original conversation's presence while waiting between these processes.
  if (managedSession) return;
  if (presenceStarted) return;
  presenceStarted = true;
  presence("heartbeat", 10_000);
  refreshPresence();
}

// refreshPresence: when there is a feedback relay (feedbackRoute), register this conversation with it, and the machine's relay sends heartbeats once a minute for every live adapter
// together (earlier, each adapter sent its own); when the relay is an old version, can't start, or there is no feedbackRoute, send them ourselves every minute.
// Redone every minute (feedbackRoute's resume), so a relay upgraded to a new version or restarted after a crash is picked up.
async function refreshPresence() {
  let viaRelay = false;
  if (feedbackRoute) {
    try {
      viaRelay = await feedbackRoute.trackPresence({ client: remoteHeaders["X-Psbx-Client"] || "" });
    } catch (err) {
      log("presence via the feedback relay:", err?.message || err);
    }
  }
  if (viaRelay && heartbeat) {
    clearInterval(heartbeat);
    heartbeat = null;
  }
  if (!viaRelay && !heartbeat) {
    heartbeat = setInterval(() => presence("heartbeat", 10_000), HEARTBEAT_MS);
    heartbeat.unref();
  }
}

let leaving = false;
let claudeChannel = null;
async function leaveAndExit(code) {
  if (leaving) return;
  leaving = true;
  await claudeChannel?.shutdown();
  if (presenceStarted) {
    clearInterval(heartbeat);
    try { feedbackRoute?.dropPresence(); } catch {}
    await presence("leave", 2_000);
  }
  process.exit(code);
}

// watchForExit: a client closing the conversation usually closes stdin or sends SIGTERM/SIGINT/SIGHUP; on each of them, say so before leaving.
function watchForExit() {
  process.stdin.on("end", () => leaveAndExit(0));
  for (const [sig, code] of [["SIGTERM", 143], ["SIGINT", 130], ["SIGHUP", 129]]) {
    process.on(sig, () => leaveAndExit(code));
  }
}

async function connectRemote() {
  if (connected) return;
  if (connecting) return connecting;
  connecting = (async () => {
    const transport = new StreamableHTTPClientTransport(new URL(MCP_URL), { requestInit: { headers: remoteHeaders }, fetch: watchedFetch });
    try {
      await remote.connect(transport);
      connected = true;
      log("connected to", MCP_URL);
    } catch (err) { await transport.close(); throw err; }
  })().finally(() => { connecting = null; });
  return connecting;
}

function textResult(text, isError = false) {
  return { content: [{ type: "text", text }], isError };
}

// gitFileList asks the repo itself: tracked files plus new files not ignored by .gitignore, NUL-separated.
// This is far more accurate than a fixed denylist, since developers have already declared in .gitignore what is build output. Measured on a large Electron app's renderer:
// the denylist selection came to about 4.4 GB (iOS DerivedData and build folders, Android .gradle, extra web build output all went along),
// the git selection to 18 MB. When it isn't a git work tree it returns null and falls back to the denylist.
function gitFileList(src) {
  const inRepo = spawnSync("git", ["-C", src, "rev-parse", "--is-inside-work-tree"], { encoding: "utf8" });
  if (inRepo.status !== 0 || inRepo.stdout.trim() !== "true") return null;
  const ls = spawnSync("git", ["-C", src, "ls-files", "-co", "--exclude-standard", "-z"], { maxBuffer: 512 * 1024 * 1024 });
  if (ls.status !== 0) return null;
  // ls-files also lists files that are still tracked but already deleted locally; tar says Cannot stat for those and the whole run exits 1,
  // failing the entire sync. Deleting a tracked file is a perfectly normal state during development, so they are filtered out here first.
  const gone = spawnSync("git", ["-C", src, "ls-files", "-d", "-z"], { maxBuffer: 512 * 1024 * 1024 });
  if (gone.status !== 0 || gone.stdout.length === 0) return ls.stdout;
  const deleted = new Set(splitNul(gone.stdout).map((p) => p.toString("binary")));
  const kept = splitNul(ls.stdout).filter((p) => !deleted.has(p.toString("binary")));
  return kept.length === 0 ? Buffer.alloc(0) : Buffer.concat(kept.flatMap((p) => [p, Buffer.from([0])]));
}

// repoName returns the name of the git repo this directory belongs to (the folder name of the work tree root), or an empty string when it isn't a git work tree.
// The label on the box card lists only this: scratch directories synced in (tools, deps, temporary copies) aren't repos and shouldn't be shown as one.
function repoName(src) {
  const top = spawnSync("git", ["-C", src, "rev-parse", "--show-toplevel"], { encoding: "utf8" });
  if (top.status !== 0) return "";
  return basename(top.stdout.trim());
}

// upload tars src (only the NUL-separated paths in list when given, otherwise the whole directory minus
// SYNC_EXCLUDES) and streams it to the box through the server. Returns { bytes } or { error }.
// STALL_MS: how long an upload may go without any byte moving before it counts as stuck. While really sending, a chunk moves every few milliseconds;
// two minutes without movement means the other end isn't receiving, and it's better to say clearly which step got stuck and how far it got than to make the caller wait out a 30-minute timeout.
const STALL_MS = Number(process.env.PSBX_ADAPTER_STALL_MS) || 120_000;
// After the server's response arrives, tar gets at most this long to exit: the other end only answers success after reading the whole package, so tar should be long done;
// waiting for tar's close without a limit means one hang leaves the whole tool call unanswered.
const TAR_EXIT_GRACE_MS = 10_000;
// How long to wait for the box's answer once the whole package is sent: the box has to unpack it and compare and write each file into dest, tens of seconds even for a big tree.
const ANSWER_MS = Number(process.env.PSBX_ADAPTER_ANSWER_MS) || 10 * 60_000;

// meter (optional): meter.bytes is kept up to date during the upload (compressed bytes sent so far), for progress reports to read.
async function upload(id, dest, src, list, repo = "", noDenylist = false, meter = null) {
  // A tar stream cannot be replayed after a 401. Refresh before starting it.
  const headers = oauth ? await oauth.headers(remoteHeaders, { minValidityMs: 5 * 60_000 }) : remoteHeaders;
  // Stream the upload instead of reading the whole tar into memory: real projects easily exceed a few GB, and buffering them would simply OOM.
  // COPYFILE_DISABLE=1: macOS's bsdtar by default stores each file's extended attributes as a separate AppleDouble member (._foo);
  // listing files on a Mac merges them back so they go unnoticed, but in a Linux box they are a pile of real junk files.
  // Measured syncing a large app: about half of the tar's members were of this kind, and globs like *.json picked up binary files.
  const tarEnv = { ...process.env, COPYFILE_DISABLE: "1" };
  const tar = list
    ? spawn("tar", ["-czf", "-", "-C", src, "--null", "-T", "-"], { env: tarEnv })
    : spawn("tar", ["-czf", "-", "-C", src, ...(noDenylist ? [] : SYNC_EXCLUDES.map((e) => `--exclude=${e}`)), "."], { env: tarEnv });
  if (list) {
    tar.stdin.on("error", () => {});
    tar.stdin.end(list);
  }
  let bytes = 0;
  let movedAt = Date.now();
  const counter = new Transform({
    transform(chunk, _enc, cb) {
      bytes += chunk.length;
      movedAt = Date.now();
      if (meter) meter.bytes = bytes;
      cb(null, chunk);
    },
  });
  // The watchdog covers two cases: tar is still sending but no byte has moved for STALL_MS (the other end isn't receiving); the whole package was sent but the box hasn't answered within ANSWER_MS.
  // Either one cuts this request, and the message says which step got stuck and how much was sent, so the caller doesn't wait out the client's 30 minutes.
  const ac = new AbortController();
  let stalled = "";
  let sentAt = 0;
  tar.on("close", () => (sentAt = Date.now()));
  const watchdog = setInterval(() => {
    const now = Date.now();
    if (!sentAt && now - movedAt >= STALL_MS) stalled = "upload";
    else if (sentAt && now - sentAt >= ANSWER_MS) stalled = "answer";
    else return;
    clearInterval(watchdog);
    tar.kill("SIGKILL");
    ac.abort(new Error(`stalled (${stalled})`));
  }, Math.min(5_000, STALL_MS / 4, ANSWER_MS / 4));
  const stallNote = () => stalled === "answer"
    ? `stalled after uploading: the box did not answer within ${Math.round(ANSWER_MS / 1000)}s of receiving all ${(bytes / MB).toFixed(1)} MB`
    : `stalled while uploading: nothing moved for ${Math.round(STALL_MS / 1000)}s after ${(bytes / MB).toFixed(1)} MB`;
  let tarErr = "";
  tar.stderr.on("data", (d) => {
    if (tarErr.length < 4096) tarErr += d.toString();
  });
  const exited = new Promise((res) => tar.on("close", res));

  let response;
  let body;
  try {
    const query = `dest=${encodeURIComponent(dest)}${repo ? `&repo=${encodeURIComponent(repo)}` : ""}`;
    response = await fetch(`${API_URL}/v1/boxes/${encodeURIComponent(id)}/sync?${query}`, {
      method: "POST",
      headers: { ...Object.fromEntries(new Headers(headers)), "Content-Type": "application/gzip" },
      body: Readable.toWeb(tar.stdout.pipe(counter)),
      duplex: "half",
      signal: ac.signal,
    });
    // The response body is read under the watchdog too: the server sending headers but never the content counts as stuck as well.
    body = await response.text();
  } catch (err) {
    clearInterval(watchdog);
    tar.kill("SIGKILL");
    if (stalled) return { error: stallNote(), stalled: true };
    return { error: `sync failed while uploading: ${err?.message || err}${tarErr ? ` (tar: ${tarErr.trim()})` : ""}` };
  }
  clearInterval(watchdog);
  if (stalled) return { error: stallNote(), stalled: true };
  // When the other end answers with an error before reading everything (invalid dest, frozen box), tar is still stuck on a pipe it can't write to, and waiting for it to end would wait forever:
  // a whole-directory sync with a wrong dest would hang for the full 1800 seconds. On an error, kill tar at once; on success, wait only a short while more.
  if (!response.ok) tar.kill("SIGKILL");
  let late = null;
  const code = await Promise.race([exited, new Promise((res) => {
    late = setTimeout(() => {
      tar.kill("SIGKILL");
      res("late");
    }, TAR_EXIT_GRACE_MS);
  })]);
  clearTimeout(late);
  if (!response.ok) {
    let message = body;
    try {
      message = JSON.parse(body).error || body;
    } catch {}
    return { error: `sync failed (HTTP ${response.status}): ${message}`, status: response.status };
  }
  if (code === "late") {
    return { error: `tar did not exit within ${TAR_EXIT_GRACE_MS / 1000}s after the box answered, so whether every file went over is unknown` };
  }
  if (code !== 0) {
    return { error: `tar failed (exit ${code}): ${tarErr.trim() || "no output"}` };
  }
  // changed is the number of files boxd actually wrote into dest (files with unchanged content are left alone); older servers don't pass this field on.
  let changed;
  try {
    const n = JSON.parse(body).changed;
    if (Number.isInteger(n)) changed = n;
  } catch {}
  return { bytes, changed };
}

// The connection dropping mid-upload (fetch failed, ECONNRESET) or the server answering 502/504: sync merges, so sending again gives the same result, and it is retried once automatically.
// The first upload after a box becomes ready can answer "sync failed while uploading: fetch failed" or 502; retrying unchanged succeeds.
// A stall is not retried: what didn't move for two minutes will most likely not move for two more. On success the result carries retried (the first error).
const TRANSIENT_UPLOAD = /fetch failed|ECONNRESET|socket hang up|EPIPE|ETIMEDOUT|other side closed|terminated|HTTP 50[24]\b/i;

async function uploadWithRetry(id, dest, src, list, repo = "", noDenylist = false, meter = null) {
  const first = await upload(id, dest, src, list, repo, noDenylist, meter);
  if (!first.error || first.stalled || !TRANSIENT_UPLOAD.test(first.error)) return first;
  log(`sync to ${dest}: ${first.error}; retrying once`);
  if (meter) meter.bytes = 0;
  const again = await upload(id, dest, src, list, repo, noDenylist, meter);
  if (again.error) return { ...again, error: `${again.error} (retried once; the first try failed with: ${first.error})` };
  return { ...again, retried: first.error };
}

// splitNul splits the raw bytes of git ls-files -z (not a string: file names aren't necessarily valid UTF-8, and converting to a string would mangle them).
function splitNul(buf) {
  const out = [];
  let start = 0;
  for (let i = 0; i < buf.length; i++) {
    if (buf[i] !== 0) continue;
    if (i > start) out.push(buf.subarray(start, i));
    start = i + 1;
  }
  if (start < buf.length) out.push(buf.subarray(start));
  return out;
}

const shellQuote = (s) => `'${s.replace(/'/g, `'\\''`)}'`;

// boxExec runs one command in the box (sandbox_exec) and returns the server's result. Tests replace it with a box simulated locally.
// Like tools forwarded to the server it goes through callWithRetry: it has the watchdog (a broken response stream doesn't hang until the client's 30-minute timeout), retries 503 with backoff,
// and when no result comes back it returns an explanation with isError. Calling remote.callTool directly would let a hang in the comparison step leave the whole sandbox_sync unanswered for 1800 seconds.
let boxExec = (args, timeout) => callWithRetry("sandbox_exec", args, timeout);
const setBoxExecForTest = (fn) => {
  boxExec = fn;
};

// relayScope: within one sandbox_sync/sandbox_pull call, the extra content brought back by the adapter's own sandbox_exec calls
// (fromHuman notes and pictures the person left for this conversation in the app, credit and box-closing reminders). The server delivers them only once, and if the adapter swallowed them they'd be lost,
// so they are collected here and finally appended to the tool result for the agent.
const relayScope = new AsyncLocalStorage();

function relayExtras(content, parsed) {
  const box = relayScope.getStore();
  if (!box) return;
  if (Array.isArray(parsed?.fromHuman) && parsed.fromHuman.length) box.fromHuman.push(...parsed.fromHuman);
  for (const c of content) {
    if (c.type === "text") box.texts.add(c.text);
    else box.items.push(c);
  }
}

// withRelayed appends the collected extra content to the result: fromHuman as one JSON block, pictures, other text (duplicates kept once).
function withRelayed(result, box) {
  const extra = [];
  if (box.fromHuman.length) extra.push({ type: "text", text: JSON.stringify({ fromHuman: box.fromHuman }) });
  extra.push(...box.items);
  for (const text of box.texts) extra.push({ type: "text", text });
  if (extra.length) result.content = [...(result.content || []), ...extra];
  return result;
}

// localTool runs sandbox_sync/sandbox_pull, which the adapter implements itself, and finally appends the extra content they received from their sandbox_exec calls.
async function localTool(name, args, onProgress, signal) {
  const relayed = { fromHuman: [], items: [], texts: new Set() };
  const result = await relayScope.run(relayed, () => (name === "sandbox_sync" ? sync(args, onProgress) : pull(args, onProgress, signal)));
  return withRelayed(result, relayed);
}

// execOnBox runs one command and returns the parsed result (stdout, exitCode...); throws when the tool itself returns an error.
// note is required by the server (the "what's happening now" the person sees in the app).
// Only the first text block of the result is exec's JSON: the server may append credits, box-closing reminders and the person's notes (pictures), and parsing it all joined together breaks
// (with several hundred files compared it fails with Unexpected non-whitespace character after JSON at position 8).
async function execOnBox(id, cmd, note, timeoutSec = 300) {
  const res = await boxExec({ id, cmd, timeoutSec, note: note.slice(0, 200) }, (timeoutSec + 30) * 1000);
  const content = res?.content || [];
  if (res?.isError) throw new Error(content.filter((c) => c.type === "text").map((c) => c.text).join("\n") || "sandbox_exec failed");
  const first = content.findIndex((c) => c.type === "text");
  const text = first < 0 ? "" : content[first].text;
  let parsed;
  try {
    parsed = JSON.parse(text);
  } catch (err) {
    throw new Error(`unreadable sandbox_exec result (${err?.message || err}): ${text.slice(0, 500)}`);
  }
  relayExtras(content.filter((_, i) => i !== first), parsed);
  return parsed;
}

// runOnBox sends files (name -> content) into the box's /work/.psbx-sync/<random>, runs command(that folder), and returns the last JSON line it printed.
// The program deletes that folder itself.
async function runOnBox(id, files, command, note) {
  const nonce = randomBytes(6).toString("hex");
  const stage = mkdtempSync(join(tmpdir(), "psbx-sync-"));
  let sent;
  try {
    for (const [name, body] of Object.entries(files)) writeFileSync(join(stage, name), body);
    sent = await uploadWithRetry(id, `.psbx-sync/${nonce}`, stage, null);
  } finally {
    rmSync(stage, { recursive: true, force: true });
  }
  if (sent.error) throw new Error(sent.error);
  const run = await execOnBox(id, command(`/work/.psbx-sync/${nonce}`), note);
  if (run.exitCode !== 0) throw new Error(`exited ${run.exitCode}: ${(run.stderr || run.stdout || "").trim()}`);
  let stdout = run.stdout || "";
  // exec output keeps only its last 16 KB, so a long list (hundreds of paths in hex) loses its beginning and the JSON breaks; the full output is at outputUrl.
  if (run.truncated && run.outputUrl) {
    const full = await fetch(run.outputUrl);
    if (!full.ok) throw new Error(`reading its full output failed (HTTP ${full.status})`);
    stdout = await full.text();
  }
  const last = stdout.trim().split("\n").filter((l) => l.startsWith("{")).pop();
  if (!last) throw new Error(`no result in its output: ${stdout.trim().slice(-300)}`);
  return JSON.parse(last);
}

// compareOnBox sends the local hash list into the box, compares it with dest there, and returns { all: true } or { changed: [path hex] }, both with deps (depsState's result);
// plus fresh when dest doesn't exist yet. When opts.stale is given it also returns { stale: [path hex], staleTotal }.
function compareOnBox(id, dest, manifest, opts) {
  return runOnBox(id, { manifest: manifest.join("\n"), "opts.json": JSON.stringify({ limit: COMPARE_LIMIT, ...opts }), "compare.mjs": COMPARE_SCRIPT },
    (dir) => `node ${dir}/compare.mjs ${dir} ${shellQuote(`/work/${dest}`)}`,
    `Compare local files with ${dest} before syncing`);
}

// pruneOnBox deletes these extra paths (hex) in dest and returns { deleted, failed: [hex] }.
function pruneOnBox(id, dest, hexes) {
  return runOnBox(id, { list: hexes.join("\n"), "prune.mjs": PRUNE_SCRIPT },
    (dir) => `node ${dir}/prune.mjs ${dir}/list ${shellQuote(`/work/${dest}`)}`,
    `Delete ${hexes.length} files from ${dest} that no longer exist locally`);
}

// dropIgnored uses the local repo's ignore rules to drop the ignored ones from rels (path Buffers relative to src): .env files and build output in the box never came from here,
// so they aren't extra files. When git can't be asked (not a git work tree, a path through a link) it returns null, and the caller must not delete from an unfiltered list.
function dropIgnored(src, rels) {
  if (!rels.length) return rels;
  const input = Buffer.concat(rels.flatMap((p) => [p, Buffer.from([0])]));
  const r = spawnSync("git", ["-C", src, "check-ignore", "--stdin", "-z"], { input, maxBuffer: 64 * 1024 * 1024 });
  // check-ignore: 0 some are ignored, 1 none are, anything else is an error.
  if (r.status !== 0 && r.status !== 1) return null;
  const ignored = new Set(splitNul(r.stdout).map((p) => p.toString("hex")));
  return rels.filter((p) => !ignored.has(p.toString("hex")));
}

// uncommittedPaths lists the paths under src that differ from HEAD (git status, relative to src, prefixed with the status code).
// Without commit, what is sent is the state on disk, so with a shared checkout another session's half-edited files go into the box too;
// listing them shows what in the box isn't committed.
function uncommittedPaths(src) {
  const st = spawnSync("git", ["-C", src, "status", "--porcelain=v1", "-z", "--", "."], { maxBuffer: 64 * 1024 * 1024 });
  if (st.status !== 0) return [];
  const prefix = spawnSync("git", ["-C", src, "rev-parse", "--show-prefix"], { encoding: "utf8" }).stdout?.trim() || "";
  const entries = splitNul(st.stdout).map((b) => b.toString("utf8"));
  const out = [];
  for (let i = 0; i < entries.length; i++) {
    const code = entries[i].slice(0, 2);
    let p = entries[i].slice(3);
    // For a rename or copy, the next entry is the original path.
    if (code[0] === "R" || code[0] === "C") i++;
    if (prefix && p.startsWith(prefix)) p = p.slice(prefix.length);
    out.push(`${code.trim()} ${p}`);
  }
  return out;
}

// isDirOnBox: whether /work/<rel> in the box is a folder (a link to a folder counts too).
async function isDirOnBox(id, rel) {
  const run = await execOnBox(id, `if [ -d ${shellQuote(`/work/${rel}`)} ]; then echo dir; else echo other; fi`,
    `Check whether ${rel} is a folder before syncing one file`, 60);
  if (run.exitCode !== 0) throw new Error(`exited ${run.exitCode}: ${(run.stderr || run.stdout || "").trim()}`);
  return (run.stdout || "").trim() === "dir";
}

// boxRel turns sandbox_sync's dest into a path relative to /work: /work/app -> app. Agents write absolute paths everywhere in sandbox_exec,
// and copying one into dest is a common mistake; a whole-directory sync would also get stuck halfway through the upload. Other absolute paths and paths leaving /work are rejected before uploading.
// Returns { rel, dir }: dir means it ended in / (explicitly a folder).
function boxRel(p) {
  let s = String(p ?? "").trim();
  if (s === "/work" || s.startsWith("/work/")) s = s.slice(5).replace(/^\/+/, "");
  else if (s.startsWith("/") || s.startsWith("~")) {
    return { error: `dest ${p} is not under /work. dest is relative to /work: app, not /work/app. Nothing was sent.` };
  }
  const dir = s.endsWith("/");
  const clean = posix.normalize(s || ".").replace(/\/+$/, "") || ".";
  if (clean === ".." || clean.startsWith("../")) return { error: `dest ${p} leaves /work. dest is relative to /work, such as app or app/src. Nothing was sent.` };
  return { rel: clean, dir };
}

// workRel only turns paths starting with /work into paths relative to /work (/work/shots -> shots), for sandbox_get's and sandbox_pull's path;
// anything else is passed to the box as is to judge (it may accept paths like /tmp too).
function workRel(p) {
  if (typeof p !== "string") return p;
  const s = p.trim();
  if (s === "/work" || s === "/work/") return ".";
  return s.startsWith("/work/") ? s.slice(6).replace(/^\/+/, "") || "." : p;
}

// treeFileList lists every file and link under dir (NUL-separated, relative to dir, the same format as gitFileList), skipping names in skip entirely
// and recording which names were skipped in skipped (when given). Things that aren't files, like sockets and FIFOs, are not listed.
// The tree in commit mode (unpacked by git archive) is already a selection of files; a folder outside git is selected by the denylist. With a list it can be compared with the box, send only what changed, and list the extras in dest.
function treeFileList(dir, skip = new Set(), skipped = null) {
  const out = [];
  const walk = (abs, rel) => {
    for (const d of readdirSync(abs, { withFileTypes: true, encoding: "buffer" })) {
      const name = d.name.toString();
      if (skip.has(name)) {
        skipped?.add(name);
        continue;
      }
      const r = rel ? Buffer.concat([rel, Buffer.from("/"), d.name]) : d.name;
      if (d.isDirectory()) walk(Buffer.concat([abs, Buffer.from("/"), d.name]), r);
      else if (d.isFile() || d.isSymbolicLink()) out.push(r, Buffer.from([0]));
    }
  };
  walk(Buffer.from(dir), null);
  return Buffer.concat(out);
}

// onlyList: without commit, alsoPaths means "send only these paths" (a git diff --name-only list, one check script),
// sent to the same relative place under dest, with the same merge rules as sending everything. Folders are selected the same way too: git-tracked files plus new files not ignored,
// or as on disk with includeIgnored. Returns { list, roots }: roots are the folders among them, and extra files in dest are looked for only inside those folders.
function onlyList(src, paths, includeIgnored) {
  const seen = new Set();
  const parts = [];
  const roots = [];
  const push = (p) => {
    const key = p.toString("hex");
    if (seen.has(key)) return;
    seen.add(key);
    parts.push(p, Buffer.from([0]));
  };
  for (const rel of paths) {
    const sub = relative(src, resolve(src, rel));
    if (!sub || sub === ".." || sub.startsWith(`..${sep}`) || isAbsolute(sub)) return { error: `alsoPaths: ${rel} is not a path under ${src}` };
    let st;
    try {
      st = lstatSync(join(src, sub));
    } catch {
      return { error: `alsoPaths: ${rel} not found under ${src}` };
    }
    const at = sub.split(sep).join("/");
    if (!st.isDirectory()) {
      push(Buffer.from(at));
      continue;
    }
    const list = (!includeIgnored && gitFileList(join(src, sub))) || treeFileList(join(src, sub), new Set(includeIgnored ? [".git"] : SYNC_EXCLUDES));
    const inside = splitNul(list);
    if (!inside.length) return { error: `alsoPaths: nothing to send under ${rel} (empty, or all of it ignored); pass includeIgnored: true to send it as it is on disk` };
    for (const p of inside) push(Buffer.concat([Buffer.from(`${at}/`), p]));
    roots.push(Buffer.from(at).toString("hex"));
  }
  return { list: Buffer.concat(parts), roots };
}

// sandbox_sync runs here. In a git working tree it hashes the selected files, asks the box which of them differ
// from what is already in dest (files edited inside the box count as different, so they get the local version back),
// and uploads only those. Outside git it does the same with every file except SYNC_EXCLUDES.
// ignoredTopLevel returns two things separately: skipped is the top-level names not sent at all (ignored by .gitignore, or blocked by the denylist),
// partiallyIgnored the top-level directories that were sent but are missing a few ignored files inside.
// Without skipped, things like dist and build are silently left out, and it takes a long search to notice something is missing in the box;
// but counting directories that "only lack a few files" as skipped would be misreporting: it reads as if the whole directory wasn't sent, and has to be checked separately.
// --directory makes git print a single "dir/" line for a wholly ignored directory, so a printed path means that directory is only partly ignored.
// configs are the ignored files that look like build config (package.json, tsconfig*.json, *.config.*, .env*), not counting those in wholly ignored folders.
function ignoredTopLevel(src) {
  const out = spawnSync("git", ["-C", src, "ls-files", "-o", "-i", "--exclude-standard", "--directory", "-z"], { maxBuffer: 64 * 1024 * 1024 });
  if (out.status !== 0) return { skipped: [], partiallyIgnored: [], configs: [] };
  const skipped = new Set();
  const partial = new Set();
  const configs = [];
  for (const buf of splitNul(out.stdout)) {
    const rel = buf.toString("utf8");
    const first = rel.split("/")[0];
    if (!first) continue;
    if (!rel.endsWith("/") && BUILD_CONFIG.test(posix.basename(rel))) configs.push(rel);
    if (rel === first || rel === first + "/") skipped.add(first);
    else partial.add(first);
  }
  for (const name of skipped) partial.delete(name);
  return { skipped: [...skipped].sort(), partiallyIgnored: [...partial].sort(), configs: configs.sort() };
}

// archiveCommit unpacks a commit's clean tree into a temporary directory and returns { dir, sha }; returns { error } when it isn't git or the commit doesn't exist.
// A shared work tree often holds someone else's uncommitted changes at the same time, and syncing all of it fails to build.
// rev-parse confirms the commit exists first: piping git archive | tar directly would only look at tar's exit code, and a mistyped revision would return success with an empty dest.
// With submodules it also unpacks the submodule versions the commit records into the tree (see addSubmodules), and the result carries submodules and submodulesMissing.
function archiveCommit(src, commit, { submodules = false } = {}) {
  const rev = String(commit ?? "").trim();
  const found = rev && !rev.startsWith("-")
    ? spawnSync("git", ["-C", src, "rev-parse", "--verify", "--quiet", `${rev}^{commit}`], { encoding: "utf8" })
    : { status: 1 };
  if (found.status !== 0) {
    return { error: `${rev || "(empty)"} is not a commit in ${src} (git rev-parse --verify found nothing), so nothing was sent. Check the name with git log --oneline or git branch -a, or git fetch first.` };
  }
  const sha = found.stdout.trim();
  const dir = mkdtempSync(join(tmpdir(), "psbx-archive-"));
  const ar = spawnSync("bash", ["-c", 'set -o pipefail; git -C "$0" archive "$1" | tar -x -C "$2"', src, sha, dir], { encoding: "utf8" });
  if (ar.status !== 0) {
    rmSync(dir, { recursive: true, force: true });
    return { error: `git archive ${rev} failed: ${(ar.stderr || "").trim() || `exit ${ar.status}`}` };
  }
  if (!submodules) return { dir, sha };
  const subs = addSubmodules(src, sha, dir);
  if (subs.error) {
    rmSync(dir, { recursive: true, force: true });
    return { error: subs.error };
  }
  return { dir, sha, submodules: subs.added, submodulesMissing: subs.missing };
}

// addSubmodules: git archive doesn't expand submodules (the tree only has an empty folder), so following the gitlinks the commit records,
// this unpacks that commit from each locally initialised submodule's own repo into the matching folder, nested ones included.
// Submodules not initialised, or whose local repo lacks that commit, are listed in missing (with the reason) without blocking the whole sync.
function addSubmodules(src, sha, dir, shown = "") {
  const ls = spawnSync("git", ["-C", src, "ls-tree", "-r", "-z", sha], { maxBuffer: 512 * 1024 * 1024 });
  if (ls.status !== 0) return { error: `git ls-tree ${sha} failed: ${ls.stderr.toString().trim()}` };
  const added = [];
  const missing = [];
  for (const entry of splitNul(ls.stdout)) {
    const line = entry.toString("utf8");
    // "160000 commit <sha>\t<path>" is a submodule.
    if (!line.startsWith("160000 commit ")) continue;
    const tab = line.indexOf("\t");
    const subSha = line.slice("160000 commit ".length, tab);
    const path = line.slice(tab + 1);
    const from = join(src, path);
    const name = shown + path;
    if (!existsSync(join(from, ".git"))) {
      missing.push({ path: name, commit: subSha, why: "not initialized locally: git submodule update --init" });
      continue;
    }
    const to = join(dir, path);
    mkdirSync(to, { recursive: true });
    const ar = spawnSync("bash", ["-c", 'set -o pipefail; git -C "$0" archive "$1" | tar -x -C "$2"', from, subSha, to], { encoding: "utf8" });
    if (ar.status !== 0) {
      missing.push({ path: name, commit: subSha, why: `that commit is not in the local submodule (git -C ${path} fetch): ${(ar.stderr || "").trim().split("\n")[0]}` });
      continue;
    }
    added.push({ path: name, commit: subSha });
    const nested = addSubmodules(from, subSha, to, `${name}/`);
    if (nested.error) return nested;
    added.push(...nested.added);
    missing.push(...nested.missing);
  }
  return { added, missing };
}

// copyInto lays some paths of the work tree over the clean tree (the commit plus the files being edited), replacing each path with how it is in the work tree.
// Files are copied as they are. A folder is replaced whole, holding the files a sync without commit would send from there (tracked files plus new files not ignored by .gitignore):
// files deleted or renamed locally don't come back from the commit's copy, and node_modules and build output don't go up to overwrite what the box installed itself;
// with includeIgnored the folder is copied whole as it is on disk.
// cp -a of a folder onto a same-named folder already in the tree puts it "inside": the box would get an extra <name>/<name>/ level,
// vite would fail resolving imports from the old copy, and tsc would check the old copy too.
function copyInto(src, dir, paths, includeIgnored = false) {
  try {
    const root = realpathSync(dir);
    for (const rel of paths) {
      const sub = relative(src, resolve(src, rel));
      if (!sub || sub === ".." || sub.startsWith(`..${sep}`) || isAbsolute(sub)) return { error: `alsoPaths: ${rel} is not a path under ${src}` };
      const from = join(src, sub);
      let st;
      try {
        st = lstatSync(from);
      } catch {
        return { error: `alsoPaths: ${rel} not found under ${src}` };
      }
      const to = join(dir, sub);
      // The tree's original copy is deleted below first. If there's a link in the middle of the path, both the delete and the write would escape this temporary tree to wherever the link points (possibly the work tree itself).
      let up = dirname(to);
      while (!existsSync(up)) up = dirname(up);
      const real = realpathSync(up);
      if (real !== root && !real.startsWith(root + sep)) return { error: `alsoPaths: ${rel} goes through a symlink that leads out of the tree` };
      const list = st.isDirectory() && !includeIgnored ? gitFileList(from) : null;
      if (list && !list.length) return { error: `alsoPaths: git sends nothing under ${rel} (empty, or all of it ignored); pass includeIgnored: true to copy it as it is on disk` };
      rmSync(to, { recursive: true, force: true });
      mkdirSync(dirname(to), { recursive: true });
      let cp;
      if (!st.isDirectory()) {
        cp = spawnSync("cp", ["-a", from, to], { encoding: "utf8" });
      } else {
        mkdirSync(to);
        cp = list
          ? spawnSync("bash", ["-c", 'set -o pipefail; tar -cf - -C "$0" --null -T - | tar -xf - -C "$1"', from, to], { input: list, env: { ...process.env, COPYFILE_DISABLE: "1" }, encoding: "utf8" })
          : spawnSync("cp", ["-a", `${from}/.`, to], { encoding: "utf8" });
      }
      if (cp.status !== 0) return { error: `alsoPaths: copy ${rel}: ${(cp.stderr || "").trim()}` };
    }
  } catch (err) {
    return { error: `alsoPaths: ${err?.message || err}` };
  }
  return {};
}

// unpackDirectory unpacks the folder tar.gz returned by sandbox_get into target. The box packs it with the folder's own level
// (tar -C <parent> <folder name>); that level is stripped here so the folder's contents go straight into target:
// path /work/app/dist with localPath ./dist gives ./dist/<contents>, the reverse of sandbox_sync, not ./dist/dist/...
// Returns the files written into target (relative to target, folders excluded): the same stream also feeds a tar -t that lists them, so nothing is saved to a file and read twice.
async function unpackDirectory(stream, target) {
  mkdirSync(target, { recursive: true });
  const tar = spawn("tar", ["-xzf", "-", "-C", target, "--strip-components=1"]);
  const lister = spawn("tar", ["-tzf", "-"]);
  const errs = [];
  let names = "";
  tar.stderr.on("data", (d) => errs.push(d.toString()));
  lister.stdout.on("data", (d) => (names += d.toString()));
  tar.stdin.on("error", () => {});
  lister.stdin.on("error", () => {});
  const listed = new Promise((res2) => {
    lister.on("close", res2);
    lister.on("error", res2);
  });
  await new Promise((res2, rej) => {
    stream.on("error", rej);
    stream.pipe(tar.stdin);
    stream.pipe(lister.stdin);
    tar.on("close", (code) => (code === 0 ? res2() : rej(new Error(errs.join("").trim() || `tar exit ${code}`))));
    tar.on("error", rej);
  });
  await listed;
  return names.split("\n")
    .map((n) => n.replace(/^\.\//, "").split("/").slice(1).join("/"))
    .filter((n) => n && !n.endsWith("/"));
}

// progressTicker: while sync/pull work locally (scanning, comparing, uploading, downloading), report progress to the client every PROGRESS_EVERY_MS.
// A sync of several minutes or a pull of one minute with no output at all gives no way to tell whether it is sending or stuck. Nothing is reported when the client gave no progressToken.
function progressTicker(onProgress, describe) {
  if (!onProgress) return { stop() {} };
  const timer = setInterval(() => {
    try {
      onProgress({ message: describe() });
    } catch {}
  }, PROGRESS_EVERY_MS);
  return { stop: () => clearInterval(timer) };
}

const mb = (n) => (n / MB).toFixed(1);

// boxGet calls the server's sandbox_get (RETRY_SAFE: retries once by itself when the connection drops). Tests replace it with a local fake box.
let boxGet = (args, onProgress, signal) => callWithRetry("sandbox_get", args, DEFAULT_TIMEOUT_MS, onProgress, signal);
const setBoxGetForTest = (fn) => {
  boxGet = fn;
};

// download fetches a presigned URL and returns { status } or { stream }; reading the stream updates meter.got.
// It is cut when no byte arrives for STALL_MS, and the stream ends with a "stalled" error instead of hanging.
async function download(url, meter, signal) {
  const ac = new AbortController();
  const stop = () => ac.abort(signal.reason);
  signal?.addEventListener("abort", stop, { once: true });
  let movedAt = Date.now();
  const watchdog = setInterval(() => {
    if (Date.now() - movedAt < STALL_MS) return;
    ac.abort(new Error(`stalled while downloading: nothing arrived for ${Math.round(STALL_MS / 1000)}s after ${mb(meter.got)} MB`));
  }, Math.min(5_000, STALL_MS / 4));
  const done = () => {
    clearInterval(watchdog);
    signal?.removeEventListener("abort", stop);
  };
  let res;
  try {
    res = await fetch(url, { signal: ac.signal });
  } catch (err) {
    done();
    throw ac.signal.aborted && ac.signal.reason instanceof Error ? ac.signal.reason : err;
  }
  if (!res.ok || !res.body) {
    done();
    await res.body?.cancel().catch(() => {});
    return { status: res.status };
  }
  const counter = new Transform({
    transform(chunk, _enc, cb) {
      meter.got += chunk.length;
      movedAt = Date.now();
      cb(null, chunk);
    },
    flush(cb) {
      done();
      cb();
    },
  });
  const body = Readable.fromWeb(res.body);
  body.on("error", (err) => {
    done();
    counter.destroy(ac.signal.aborted && ac.signal.reason instanceof Error ? ac.signal.reason : err);
  });
  return { stream: body.pipe(counter) };
}

// cleanRefusal: clean replaces localPath wholesale with the box's copy, which is not allowed in these places: a filesystem root, the home directory (and its parents),
// the adapter's working directory (and its parents), a git checkout (has .git), anything that isn't a folder. Returns an empty string when allowed.
function cleanRefusal(target) {
  const refuse = (why) => `clean refused for ${target}: ${why}. Nothing was pulled. Pull into a folder of its own, or leave clean out to merge into it.`;
  const within = (inner, outer) => inner === outer || inner.startsWith(outer.endsWith(sep) ? outer : outer + sep);
  if (target === parsePath(target).root) return refuse("it is a filesystem root");
  if (within(homedir(), target)) return refuse("it is your home directory or holds it");
  if (within(process.cwd(), target)) return refuse("it is the adapter's working directory or holds it");
  let st;
  try {
    st = lstatSync(target);
  } catch {
    return "";
  }
  if (!st.isDirectory()) return refuse("it is not a directory");
  if (existsSync(join(target, ".git"))) return refuse("it is a git checkout (it has .git)");
  return "";
}

// replaceDirectory: with clean, unpack into a temporary folder next to target first, and replace target only once that succeeded, so a failed unpack leaves target untouched.
// Returns the files written, and the files removed because they were in the old target but not in the box's copy (relative to target).
async function replaceDirectory(stream, target) {
  const parent = dirname(target);
  mkdirSync(parent, { recursive: true });
  const fresh = mkdtempSync(join(parent, `.${basename(target)}.psbx-pull-`));
  let files;
  try {
    files = await unpackDirectory(stream, fresh);
  } catch (err) {
    rmSync(fresh, { recursive: true, force: true });
    throw err;
  }
  let removed = [];
  if (existsSync(target)) {
    const now = new Set(files);
    removed = splitNul(treeFileList(target)).map((p) => p.toString("utf8")).filter((p) => !now.has(p));
    const old = `${fresh}.old`;
    renameSync(target, old);
    renameSync(fresh, target);
    rmSync(old, { recursive: true, force: true });
  } else {
    renameSync(fresh, target);
  }
  return { files, removed };
}

// pull writes a file or folder from the box back to a local path: sandbox_get only gives a presigned URL, which otherwise means curl or pasting base64 back by hand.
// The result says how many files were written and which the first few are: with parallel development you need to see which version was pulled back, and it can be checked against find | wc -l in the box.
// When the download URL is refused (403: the temporary credentials used for signing expired early), ask for a new one and download once more.
async function pull(args, onProgress, signal) {
  const { id, path: rawPath, extract = true, clean = false } = args || {};
  // The local path parameter is called localPath; dest, as sync names it, is accepted too, since agents try that name first.
  const localPath = args?.localPath ?? args?.dest;
  if (!id || !rawPath || !localPath) {
    return textResult("sandbox_pull needs id, path (the file or directory on the box, relative to /work) and localPath (where to write it on this machine; the parameter is localPath, not dest)", true);
  }
  const boxPath = workRel(rawPath);
  const target = resolve(process.cwd(), localPath);
  if (clean && extract) {
    const why = cleanRefusal(target);
    if (why) return textResult(why, true);
  }
  const meter = { phase: "packing it on the box", got: 0, total: 0 };
  const ticker = progressTicker(onProgress, () => meter.phase === "downloading"
    ? `sandbox_pull ${boxPath}: downloaded ${mb(meter.got)} of ${mb(meter.total)} MB`
    : `sandbox_pull ${boxPath}: ${meter.phase}`);
  const notes = [];
  try {
    for (let attempt = 1; ; attempt++) {
      meter.phase = "packing it on the box";
      const res = await boxGet({ id, path: boxPath }, onProgress, signal);
      const text = res?.content?.find?.((c) => c.type === "text")?.text || "";
      let meta;
      try {
        meta = JSON.parse(text);
      } catch {
        return res;
      }
      if (!meta?.url) return res;
      meter.phase = "downloading";
      meter.got = 0;
      meter.total = meta.bytes || 0;
      const dl = await download(meta.url, meter, signal);
      if (dl.status) {
        if (attempt === 1 && (dl.status === 403 || dl.status === 400)) {
          notes.push(`the first download link was refused (HTTP ${dl.status}), so a fresh one was fetched`);
          continue;
        }
        return textResult(`sandbox_pull: download failed (HTTP ${dl.status})${attempt > 1 ? " with a fresh link too" : ""}. Call sandbox_pull again.`, true);
      }
      const out = { ok: true, localPath: target, bytes: meta.bytes };
      if (meta.archive && extract) {
        if (clean) {
          const done = await replaceDirectory(dl.stream, target);
          Object.assign(out, { extracted: true, files: done.files.length, paths: done.files.slice(0, SHOW_PATHS), removed: done.removed.length });
          if (done.removed.length) out.removedPaths = done.removed.slice(0, SHOW_FEW);
        } else {
          const files = await unpackDirectory(dl.stream, target);
          Object.assign(out, { extracted: true, files: files.length, paths: files.slice(0, SHOW_PATHS) });
        }
      } else {
        mkdirSync(dirname(target), { recursive: true });
        await pipeline(dl.stream, createWriteStream(target));
        Object.assign(out, { extracted: false, files: 1 });
        if (clean && meta.archive) notes.push("clean applies only when a directory is unpacked (extract), so it was ignored");
        else if (clean) notes.push("clean applies to directories only, so it was ignored");
      }
      if (Array.isArray(meta.changedWhileReading) && meta.changedWhileReading.length) {
        out.changedWhileReading = meta.changedWhileReading;
        notes.push(`these files changed on the box while it was being packed (something was still writing them), so their copies may be partial: ${meta.changedWhileReading.slice(0, 5).join(", ")}. Pull again once the writer is done.`);
      }
      if (notes.length) out.notes = notes;
      return textResult(JSON.stringify(out, null, 2));
    }
  } catch (err) {
    if (signal?.aborted) throw err;
    return textResult(`sandbox_pull: ${err?.message || err}. Nothing more will arrive from this call; call sandbox_pull again.`, true);
  } finally {
    ticker.stop();
  }
}

// baselineDest is where the baseline goes. It is a fixed suffix so the agent needn't guess, and the result states it too.
function baselineDest(dest) {
  return `${dest}-baseline`;
}

// syncFailures: dests in this conversation whose sync failed and haven't been resent successfully (box id -> dest -> reason).
// After sync answers 409 the next exec still runs, cp exits 1 because the files weren't synced, and that is easily taken for a test failure. The next sandbox_exec result carries a reminder.
const syncFailures = new Map();

function syncFailed(id, dest, why) {
  if (!syncFailures.has(id)) syncFailures.set(id, new Map());
  syncFailures.get(id).set(dest, why);
}

function syncSucceeded(id, dest) {
  syncFailures.get(id)?.delete(dest);
}

// staleSyncWarning is for sandbox_exec results: when a dest on this box failed its last sync, it returns a reminder (only once).
function staleSyncWarning(id) {
  const failed = syncFailures.get(id);
  if (!failed?.size) return "";
  const dests = [...failed.keys()].map((d) => `/work/${d}`).join(", ");
  syncFailures.delete(id);
  return `Warning: the last sandbox_sync to ${dests} on this box failed, so those files are the old ones (or only partly updated). A failure here may come from that, not from your change: sync again and rerun.`;
}

// notSynced: the response when a sync didn't finish. It always says plainly that the box still has the old files, and lists the files this sync was going to send.
function notSynced(id, dest, why, attempted = []) {
  syncFailed(id, dest, why);
  let text = `${why}\nNOT SYNCED: /work/${dest} still has its old files (or only part of this sync), so commands you run there next see the old code. Fix the cause and run sandbox_sync again before sandbox_exec.`;
  if (attempted.length) {
    const shown = attempted.slice(0, SHOW_PATHS).join(", ");
    text += `\nThis sync was sending ${attempted.length} files: ${shown}${attempted.length > SHOW_PATHS ? `, and ${attempted.length - SHOW_PATHS} more` : ""}`;
  }
  return textResult(text, true);
}

// devServerNote: when the files sent include package.json, vite.config.*, tsconfig* or .env*, remind that a running dev server will reload the whole page or restart.
// Sometimes a full reload wipes the language, the route and injected test data, sometimes it is only HMR, and there is no telling which in advance.
function devServerNote(paths) {
  const hit = [...new Set(paths.filter((p) => RELOADS_DEV_SERVER.test(posix.basename(p))))];
  if (!hit.length) return "";
  return `${hit.slice(0, 5).join(", ")} changed: a running dev server (vite, webpack, Metro) reloads the whole page or restarts on these, so page state such as language, route and injected data is lost; if the page stays blank or stale, restart the dev server. Edits to other source files are normally hot-updated in place.`;
}

// syncOneFile: when localPath is a file, dest is its path in the box (app/.env lands at /work/app/.env).
// dest is the file's own path: treating it as a folder always would land the file at dest/<name>, followed by "Is a directory" or missing env variables.
// Only when dest ends in / or is already a folder in the box does the file go inside it.
async function syncOneFile({ id, file, target, dryRun = false, maxBytes = DEFAULT_MAX_MB * MB }) {
  const name = basename(file);
  const size = statSync(file).size;
  let intoDir = target.dir || target.rel === ".";
  if (!intoDir) {
    try {
      intoDir = await isDirOnBox(id, target.rel);
    } catch (err) {
      return notSynced(id, target.rel, `sync failed while checking dest on the box: ${err?.message || err}`, [name]);
    }
  }
  const remoteRel = intoDir ? posix.join(target.rel, name) : target.rel;
  if (dryRun) {
    return textResult(JSON.stringify({ ok: true, dryRun: true, dest: target.rel, remotePath: `/work/${remoteRel}`, files: 1, sentFiles: 1, sendMB: Number(mb(size)),
      notes: ["dryRun: nothing was sent"] }, null, 2));
  }
  if (size > maxBytes) {
    return notSynced(id, target.rel, `not sent: ${name} is ${mb(size)} MB, over the ${mb(maxBytes)} MB limit. To send it anyway, pass maxMB: ${Math.ceil(size / MB)}.`);
  }
  const parent = posix.dirname(remoteRel);
  const only = mkdtempSync(join(tmpdir(), "psbx-one-"));
  try {
    copyFileSync(file, join(only, posix.basename(remoteRel)));
    const sent = await uploadWithRetry(id, parent, only, null, "", true);
    if (sent.error) return notSynced(id, target.rel, sent.error, [name]);
    syncSucceeded(id, target.rel);
    const out = { ok: true, dest: target.rel, remotePath: `/work/${remoteRel}`, uploadedBytes: sent.bytes, files: 1, sentFiles: 1,
      sentPaths: [posix.basename(remoteRel)], selected: `one file: ${name}` };
    if (sent.changed !== undefined) out.changedOnBox = sent.changed;
    const notes = [];
    if (sent.retried) notes.push(retriedNote(sent.retried));
    if (intoDir && !target.dir && target.rel !== "." && posix.basename(target.rel) === name) {
      notes.push(`/work/${target.rel} is already a folder in the box, so the file went inside it. If an older adapter made that folder by mistake, remove it (rm -r /work/${target.rel}) and sync again.`);
    }
    const reload = sent.changed === 0 ? "" : devServerNote([name]);
    if (reload) notes.push(reload);
    if (notes.length) out.notes = notes;
    return textResult(JSON.stringify(out, null, 2));
  } finally {
    rmSync(only, { recursive: true, force: true });
  }
}

const retriedNote = (why) => `the first upload failed (${why}) and was sent again once; this result is from the second try`;

// globMatcher turns exclude's globs into a predicate (path relative to localPath -> whether to block it). The rules follow the usual way of writing .gitignore:
// patterns without / (capacitor.config.ts, *.log) match a name at any level; those with / count from localPath (android/app/build.gradle, /dist);
// * doesn't cross /, ** crosses several levels, ? is one character. When a folder matches, everything inside it is blocked too.
function globMatcher(patterns) {
  const rules = [];
  for (const raw of patterns) {
    let p = raw.trim().replace(/^\.\//, "").replace(/\/+$/, "");
    if (!p) continue;
    const anchored = p.includes("/");
    p = p.replace(/^\/+/, "");
    let re = "";
    for (let i = 0; i < p.length; i++) {
      const c = p[i];
      if (c === "*" && p[i + 1] === "*") {
        i++;
        if (p[i + 1] === "/") {
          i++;
          re += "(?:.*/)?";
        } else {
          re += ".*";
        }
      } else if (c === "*") {
        re += "[^/]*";
      } else if (c === "?") {
        re += "[^/]";
      } else {
        re += c.replace(/[.+^${}()|[\]\\]/g, "\\$&");
      }
    }
    rules.push({ anchored, re: new RegExp(`^${re}$`) });
  }
  if (!rules.length) return null;
  return (rel) => {
    const segs = rel.replace(/\/+$/, "").split("/");
    for (const r of rules) {
      if (!r.anchored) {
        if (segs.some((s) => r.re.test(s))) return true;
        continue;
      }
      for (let i = 1; i <= segs.length; i++) if (r.re.test(segs.slice(0, i).join("/"))) return true;
    }
    return false;
  };
}

// depsPlan: the folder of every lockfile among the files sent (not counting those inside node_modules), for the box's depsState to check whether it's installed there and installed right.
// An npm lockfile carries want: the packages and versions the lockfile says should be installed. optional (platform-specific), bundled and workspace links don't count.
// Only one lockfile per folder is looked at (package-lock first), at most 20 folders.
function depsPlan(src, paths) {
  const byDir = new Map();
  for (const rel of paths) {
    const s = rel.toString("utf8");
    const lock = posix.basename(s);
    if (!LOCKFILES[lock] || s.split("/").includes("node_modules")) continue;
    const dir = posix.dirname(s);
    const npm = lock === "package-lock.json" || lock === "npm-shrinkwrap.json";
    if (byDir.has(dir) && !npm) continue;
    if (!byDir.has(dir) && byDir.size >= 20) continue;
    const entry = { dir, lock };
    if (npm) {
      try {
        const parsed = JSON.parse(readFileSync(join(src, s), "utf8"));
        entry.want = Object.entries(parsed.packages || {})
          .filter(([key, v]) => (key.startsWith("node_modules/") || key.includes("/node_modules/")) && v && v.version && !v.optional && !v.devOptional && !v.inBundle && !v.link)
          .map(([key, v]) => [key, v.version]);
      } catch {}
    }
    byDir.set(dir, entry);
  }
  return [...byDir.values()];
}

// depsNotes turns the deps the box reported into reminders for the agent: what isn't installed, it is told to install (with how to do it with sandbox_build); what doesn't match the lockfile, to reinstall.
function depsNotes(dest, deps) {
  const notes = [];
  const boxDir = (d) => posix.normalize(posix.join(dest, d.dir));
  const where = (d) => posix.join("/work", boxDir(d));
  const missing = deps.filter((d) => d.state === "missing");
  if (missing.length) {
    const first = missing[0];
    const shown = missing.slice(0, 5).map((d) => `${where(d)} (${d.lock})`).join(", ");
    notes.push(`${shown}${missing.length > 5 ? `, and ${missing.length - 5} more` : ""} ${missing.length > 1 ? "have lockfiles" : "has a lockfile"} but no node_modules in the box: sync never sends node_modules, so install there before building or testing, e.g. sandbox_build { "dir": "${boxDir(first)}", "cmd": "${LOCKFILES[first.lock]}", "out": ["node_modules"] } (later boxes reuse it), or the same command in sandbox_exec.`);
  }
  for (const d of deps.filter((d) => d.state === "stale").slice(0, 5)) {
    notes.push(`node_modules in ${where(d)} does not match its ${d.lock}: ${d.differ} of ${d.wanted} packages are missing or at another version (${d.examples.join(", ")}). "Cannot find module" and type errors about them come from that, not from your change: run ${LOCKFILES[d.lock]} there (or sandbox_build with that cmd).`);
  }
  return notes;
}

// largestDirs: the files to send summed per top-level folder, the largest few; a subfolder taking more than half is mentioned too (app/dist/ inside app/).
function largestDirs(rels, sizeOf, n = 5) {
  const tops = new Map();
  for (const rel of rels) {
    const parts = rel.toString("utf8").split("/");
    const size = sizeOf(rel);
    const top = parts.length > 1 ? `${parts[0]}/` : parts[0];
    const t = tops.get(top) || { path: top, bytes: 0, files: 0, children: new Map() };
    t.bytes += size;
    t.files++;
    if (parts.length > 2) {
      const child = `${parts[0]}/${parts[1]}/`;
      t.children.set(child, (t.children.get(child) || 0) + size);
    }
    tops.set(top, t);
  }
  return [...tops.values()].sort((a, b) => b.bytes - a.bytes).slice(0, n).map((t) => {
    const o = { path: t.path, MB: Number(mb(t.bytes)), files: t.files };
    const [child, bytes] = [...t.children].sort((a, b) => b[1] - a[1])[0] || [];
    if (child && bytes * 2 > t.bytes) o.mostly = { path: child, MB: Number(mb(bytes)) };
    return o;
  });
}

const describeLargest = (list) => list.map((d) => `${d.path} ${d.MB.toFixed(1)} MB in ${d.files} files${d.mostly ? ` (${d.mostly.path} ${d.mostly.MB.toFixed(1)} MB)` : ""}`).join(", ");

// scriptModeNote: when the files to send include gradlew, mvnw or a *.sh with #! that lacks execute permission (git records 100644), say how to run it.
function scriptModeNote(src, rels) {
  const plain = [];
  for (const rel of rels) {
    const s = rel.toString("utf8");
    if (!RUN_DIRECTLY.test(posix.basename(s))) continue;
    const p = join(src, s);
    let st;
    try {
      st = lstatSync(p);
    } catch {
      continue;
    }
    if (!st.isFile() || st.mode & 0o111) continue;
    if (s.endsWith(".sh") && readFileSync(p).subarray(0, 2).toString() !== "#!") continue;
    plain.push(s);
  }
  if (!plain.length) return "";
  const first = plain[0];
  return `${plain.slice(0, 5).join(", ")} ${plain.length > 1 ? "are" : "is"} not executable here (git records mode 100644), so ./${first} fails with Permission denied in the box: run bash ${first}, or chmod +x it there. To fix it in the repo: git update-index --chmod=+x ${first}.`;
}

// inGitWorkTree: whether dir is inside a git work tree.
function inGitWorkTree(dir) {
  const r = spawnSync("git", ["-C", dir, "rev-parse", "--is-inside-work-tree"], { encoding: "utf8" });
  return r.status === 0 && r.stdout.trim() === "true";
}

// copyDepsOnBox: the baseline tree has no dependencies (only the files the commit tracks); linking node_modules over by hand makes both vite instances share
// node_modules/.vite and overwrite each other's cache (chunks then come from two different builds and the screen hangs on the splash). This copies every node_modules in dest
// to the same place in the baseline as hard links (leaving any the baseline already has): no extra space, done in seconds, and each tree has its own folders and cache
// (.vite and .cache aren't copied). Returns which were copied (relative to dest).
async function copyDepsOnBox(id, dest, baseDest) {
  const script = 'src="$1"; dst="$2"; [ -d "$src" ] || exit 0; cd "$src" || exit 1; ' +
    'find . -name node_modules -type d -prune -print | while IFS= read -r p; do rel="${p#./}"; ' +
    '[ -e "$dst/$rel" ] && continue; mkdir -p "$dst/$(dirname "$rel")" && cp -al "$src/$rel" "$dst/$rel" && ' +
    'rm -rf "$dst/$rel/.vite" "$dst/$rel/.vite-temp" "$dst/$rel/.cache" && printf "%s\\n" "$rel"; done';
  const run = await execOnBox(id, `bash -c ${shellQuote(script)} _ ${shellQuote(`/work/${dest}`)} ${shellQuote(`/work/${baseDest}`)}`,
    `Give ${baseDest} its own copy of the node_modules in ${dest} (hard links)`);
  if (run.exitCode !== 0) throw new Error(`exited ${run.exitCode}: ${(run.stderr || run.stdout || "").trim()}`);
  return (run.stdout || "").split("\n").filter(Boolean);
}

// describeSync is the sentence for sync progress reports.
function describeSync(state) {
  const at = `sandbox_sync to /work/${state.dest || "?"}`;
  switch (state.phase) {
    case "hashing":
      return `${at}: hashing ${state.files} local files`;
    case "comparing":
      return `${at}: asking the box which of ${state.files} files differ`;
    case "uploading":
      return `${at}: uploading ${state.sendFiles} files (${mb(state.sendBytes)} MB on disk), ${mb(state.meter?.bytes || 0)} MB of compressed data sent so far`;
    case "pruning":
      return `${at}: deleting stale files`;
    case "deps":
      return `${at}: copying node_modules into the baseline tree`;
    default:
      return `${at}: picking files`;
  }
}

async function sync(args, onProgress) {
  const state = { phase: "picking", dest: "" };
  const ticker = progressTicker(onProgress, () => describeSync(state));
  try {
    return await syncWith(args || {}, state);
  } finally {
    ticker.stop();
  }
}

async function syncWith(args, state) {
  const { id, localPath, dest: rawDest, commit, alsoPaths, includeIgnored = false, baseline, prune = false, submodules = false,
    exclude, dryRun = false, maxMB, baselineDeps = true } = args;
  if (!id || !localPath || !rawDest) {
    return textResult("sandbox_sync needs id, localPath and dest", true);
  }
  // Check dest first: /work/app becomes app, and other absolute paths return an error before any scanning or uploading starts.
  const target = boxRel(rawDest);
  if (target.error) return textResult(target.error, true);
  const dest = target.rel;
  state.dest = dest;
  const given = resolve(process.cwd(), localPath);
  if (!existsSync(given)) {
    return textResult(`localPath not found: ${given}`, true);
  }
  if (exclude !== undefined && (!Array.isArray(exclude) || exclude.some((p) => typeof p !== "string"))) {
    return textResult('exclude takes an array of globs relative to localPath, such as ["capacitor.config.ts", "renderer/dist-win"]. Nothing was sent.', true);
  }
  const skip = globMatcher(exclude || []);
  if (maxMB !== undefined && !(Number(maxMB) > 0)) return textResult("maxMB must be a positive number of megabytes. Nothing was sent.", true);
  const maxBytes = (maxMB !== undefined ? Number(maxMB) : DEFAULT_MAX_MB) * MB;
  const extra = Array.isArray(alsoPaths) ? alsoPaths.filter((p) => typeof p === "string" && p.trim()) : [];

  // A single file: sending its directory would send all its neighbours along, so it is copied into a temporary directory and sent alone.
  // Answering "local directory not found" when the file is clearly there only makes people think they mistyped the path.
  if (!statSync(given).isDirectory()) {
    if (commit || extra.length) {
      return textResult("commit and alsoPaths need a directory in localPath, not a single file", true);
    }
    if (prune) return textResult("prune needs a directory in localPath, not a single file", true);
    return syncOneFile({ id, file: given, target, dryRun, maxBytes });
  }

  if (prune) {
    if (dest === ".") return textResult("prune needs a dest below /work, not /work itself: everything else in /work would count as stale. Nothing was sent.", true);
    if (includeIgnored) return textResult("prune cannot be combined with includeIgnored: without the ignore rules the box cannot tell your deleted files from what it built itself. Nothing was sent.", true);
    if (!commit && !inGitWorkTree(given)) {
      return textResult("prune needs localPath in a git working tree (or commit): outside git the box cannot tell your deleted files from what it built itself. Delete them with sandbox_exec, or sync to a fresh dest. Nothing was sent.", true);
    }
  }

  // commit: send that commit's clean tree (optionally with alsoPaths laid over it), without other sessions' uncommitted changes.
  // Without commit, alsoPaths means "send only these paths".
  let src = given;
  let temp = "";
  let made = null;
  let only = null;
  const repo = repoName(given);
  if (commit) {
    made = archiveCommit(given, commit, { submodules });
    if (made.error) return textResult(made.error, true);
    temp = made.dir;
    src = made.dir;
    if (extra.length) {
      const copied = copyInto(given, temp, extra, includeIgnored);
      if (copied.error) {
        rmSync(temp, { recursive: true, force: true });
        return textResult(copied.error, true);
      }
    }
  } else if (extra.length) {
    only = onlyList(given, extra, includeIgnored);
    if (only.error) return textResult(only.error, true);
  }
  const pick = { includeIgnored, skip, dryRun, maxBytes, state };
  let main;
  try {
    main = await syncFrom({ id, dest, src, given, repo, commit: commit || "", sha: made?.sha || "", only, prune, ...pick });
  } finally {
    if (temp) rmSync(temp, { recursive: true, force: true });
  }
  if (main.error) return notSynced(id, dest, main.error, main.attempted);
  if (!dryRun) syncSucceeded(id, dest);
  if (made?.submodules) {
    main.submodules = made.submodules;
    if (made.submodulesMissing.length) main.submodulesMissing = made.submodulesMissing;
  }
  // Work tree mode: list the files that differ from HEAD. With a shared checkout they may include someone else's half-done work.
  if (!commit && !only) {
    const dirty = uncommittedPaths(given);
    if (dirty.length) {
      main.uncommitted = { count: dirty.length, paths: dirty.slice(0, SHOW_FEW) };
      main.notes = [...(main.notes || []), `${dirty.length} paths under localPath differ from HEAD and went over as they are on disk. If other sessions share this checkout, some may be their unfinished work: sync commit: "HEAD" with alsoPaths listing your own files instead.`];
    }
  }
  if (!baseline) return textResult(JSON.stringify(main, null, 2));

  // Baseline: in the same call, also send some commit's tree to a dest alongside.
  // "Run the same test before and after the change and compare the failure lists" is a common need,
  // and by hand it easily goes wrong: with two calls the work tree may change in between, and sending the baseline in commit mode
  // may use different file selection rules from the work tree sync. Doing it all at once here, both sides come from the same repo at the same moment.
  const baseDest = baselineDest(dest);
  const base = archiveCommit(given, baseline, { submodules });
  if (base.error) {
    main.baseline = { dest: baseDest, commit: baseline, error: `${base.error} (baseline)` };
    return textResult(JSON.stringify(main, null, 2), true);
  }
  // Bring the dependencies over first, so the comparison step sees them and still warns when they don't match the baseline's lockfile.
  let depsCopied = [];
  let depsError = "";
  if (baselineDeps && !dryRun) {
    state.phase = "deps";
    try {
      depsCopied = await copyDepsOnBox(id, dest, baseDest);
    } catch (err) {
      depsError = `${err?.message || err}`;
    }
  }
  let baseOut;
  try {
    baseOut = await syncFrom({ id, dest: baseDest, src: base.dir, given, repo, commit: baseline, sha: base.sha, prune, ...pick });
  } finally {
    rmSync(base.dir, { recursive: true, force: true });
  }
  if (baseOut.error) {
    if (!dryRun) syncFailed(id, baseDest, baseOut.error);
    main.baseline = { dest: baseDest, commit: baseline, error: `${baseOut.error}\nNOT SYNCED: /work/${baseDest} still has its old files.` };
  } else {
    if (!dryRun) syncSucceeded(id, baseDest);
    main.baseline = { ...baseOut, dest: baseDest, commit: baseline };
  }
  if (depsCopied.length) {
    main.baseline.depsCopied = depsCopied;
    main.baseline.notes = [...(main.baseline.notes || []), `node_modules copied from /work/${dest} as hard links: ${depsCopied.join(", ")}. Each tree has its own folders and Vite cache, so both can run at once; to reinstall in /work/${baseDest}, run npm ci there (it replaces the copy).`];
  }
  if (depsError) main.baseline.depsError = `copying node_modules into ${baseDest} failed, so install its dependencies there yourself: ${depsError}`;
  main.note = `run the same command in ${dest} and ${baseDest} and compare: anything that fails in both was already failing before your change`;
  return textResult(JSON.stringify(main, null, 2), !!baseOut.error);
}

// syncFrom sends one tree to dest and returns the result object, or { error, attempted } (attempted being the files it was going to send).
// skip is exclude's predicate; dryRun only compares and lists what would be sent, sending and deleting nothing; when the amount to send exceeds maxBytes nothing is sent. state is for progress reports to read.
async function syncFrom({ id, dest, src, given, repo, includeIgnored, commit, sha = "", only = null, prune = false, skip = null, dryRun = false,
  maxBytes = DEFAULT_MAX_MB * MB, state = {} }) {
  // Keep track of how long scanning takes: when it gets stuck, the message has to be able to say whether it was stuck scanning, comparing or uploading.
  const startedAt = Date.now();
  const remotePath = `/work/${dest}`;
  state.dest = dest;
  state.phase = "picking";
  // The file selection: the paths alsoPaths names; with includeIgnored, as on disk (except .git); in commit mode, the tree the archive produced;
  // in a work tree, ask git; outside a git work tree, the denylist. Every one of them yields a list, compared with the box first so that only what changed is sent
  // (otherwise commit mode and non-git folders would resend everything each time: changing one .mjs would mean resending about 16 MB).
  let fileList;
  let selected;
  let fromGit = false;
  const denied = new Set();
  if (only) {
    fileList = only.list;
    selected = "only alsoPaths: git tracked + untracked files under them, honouring .gitignore";
  } else if (includeIgnored) {
    fileList = treeFileList(src, new Set([".git"]));
    selected = commit ? `git archive ${commit}, with alsoPaths as they are on disk` : "everything under localPath except .git, ignore rules not applied";
  } else if (commit) {
    fileList = treeFileList(src);
    selected = `git archive ${commit}`;
  } else if ((fileList = gitFileList(src))) {
    fromGit = true;
    selected = "git tracked + untracked files, honouring .gitignore";
  } else {
    fileList = treeFileList(src, new Set(SYNC_EXCLUDES), denied);
    selected = `not a git working tree: everything except ${SYNC_EXCLUDES.join(", ")}`;
  }
  const ignored = fromGit ? ignoredTopLevel(given) : { skipped: [...denied].sort(), partiallyIgnored: [], configs: [] };

  const srcPrefix = Buffer.from(src.endsWith("/") ? src : `${src}/`);
  const at = (rel) => Buffer.concat([srcPrefix, rel]);
  // Files git still tracks but that are deleted locally aren't sent: tar would say Cannot stat and the whole sync would fail.
  // lstat rather than existsSync: a symlink pointing at a missing target must still be sent.
  const paths = [];
  const excluded = [];
  for (const rel of splitNul(fileList)) {
    try {
      lstatSync(at(rel));
    } catch {
      continue;
    }
    if (skip?.(rel.toString("utf8"))) excluded.push(rel);
    else paths.push(rel);
  }
  state.phase = "hashing";
  state.files = paths.length;
  const manifest = [];
  const always = [];
  for (const rel of paths) {
    const hash = entryHash(at(rel));
    if (hash) manifest.push(`${hash} ${rel.toString("hex")}`);
    else {
      always.push(rel);
      manifest.push(`- ${rel.toString("hex")}`);
    }
  }
  // Files blocked by exclude are neither sent nor compared, but the box's copy doesn't count as extra (not listed in staleInDest, not deleted by prune).
  for (const rel of excluded) manifest.push(`= ${rel.toString("hex")}`);
  // Extra files in dest: searched across all of dest (only in those folders when just a few paths are sent); not searched when dest is /work itself.
  const roots = only ? only.roots : [""];
  const stale = dest !== "." && roots.length ? { roots, skip: SYNC_EXCLUDES, limit: STALE_LIMIT, dirFiles: STALE_DIR_FILES } : null;
  // With includeIgnored, node_modules is sent along, so there's nothing to check.
  const deps = includeIgnored ? [] : depsPlan(src, paths);
  let verdict;
  const scanMs = Date.now() - startedAt;
  state.phase = "comparing";
  try {
    verdict = await compareOnBox(id, dest, manifest, { stale, deps });
  } catch (err) {
    return { error: `sync failed while comparing with the box (scanned ${paths.length} files in ${Math.round(scanMs / 1000)}s): ${err?.message || err}` };
  }
  const send = verdict.all ? paths : [...verdict.changed.map((hex) => Buffer.from(hex, "hex")), ...always];
  const sentPaths = send.map((p) => p.toString("utf8"));
  const sizeOf = (rel) => {
    try {
      const st = lstatSync(at(rel));
      return st.isFile() ? st.size : 0;
    } catch {
      return 0;
    }
  };
  const sendBytes = send.reduce((n, rel) => n + sizeOf(rel), 0);

  // uploadedMB is always 0 for small projects, which looks like nothing was sent; bytes and file counts show that it worked.
  // sentPaths lists which files this sync really sent (the first SHOW_PATHS): with parallel development that shows which version the box is testing.
  const out = {
    ok: true, dest, remotePath, uploadedBytes: 0, uploadedMB: 0, selected,
    files: paths.length, sentFiles: send.length, sentPaths: sentPaths.slice(0, SHOW_PATHS),
  };
  if (sha) out.commitSha = sha;
  if (ignored.skipped.length) out.skipped = ignored.skipped;
  if (ignored.partiallyIgnored.length) out.partiallyIgnored = ignored.partiallyIgnored;
  if (excluded.length) out.excluded = { count: excluded.length, paths: excluded.slice(0, SHOW_FEW).map((p) => p.toString("utf8")) };
  const notes = [];
  if (dryRun) {
    Object.assign(out, { dryRun: true, totalMB: Number(mb(paths.reduce((n, rel) => n + sizeOf(rel), 0))), sendMB: Number(mb(sendBytes)), largest: largestDirs(send, sizeOf) });
    notes.push(`dryRun: nothing was sent or deleted. A sync now would send the ${send.length} files in sentPaths (${mb(sendBytes)} MB on disk)${sendBytes > maxBytes ? `, which is over the ${mb(maxBytes)} MB limit, so it would be refused unless you pass maxMB` : ""}.`);
  } else if (sendBytes > maxBytes) {
    return {
      error: `not sent: this sync would upload ${send.length} files, ${mb(sendBytes)} MB on disk, over the ${mb(maxBytes)} MB limit. Largest: ${describeLargest(largestDirs(send, sizeOf))}. ` +
        `If those are build output or downloads, add them to .gitignore or pass exclude (such as ["${largestDirs(send, sizeOf, 1)[0]?.mostly?.path || largestDirs(send, sizeOf, 1)[0]?.path || "dist"}"]), or send just your files with commit: "HEAD" plus alsoPaths. ` +
        `To send all of it anyway, pass maxMB: ${Math.ceil(sendBytes / MB)}. dryRun: true lists what would go without sending anything.`,
    };
  } else if (send.length) {
    state.phase = "uploading";
    state.sendFiles = send.length;
    state.sendBytes = sendBytes;
    state.meter = { bytes: 0 };
    const sent = await uploadWithRetry(id, dest, src, Buffer.concat(send.flatMap((p) => [p, Buffer.from([0])])), repo, false, state.meter);
    if (sent.error) return { error: sent.error, attempted: sentPaths };
    out.uploadedBytes = sent.bytes;
    out.uploadedMB = Number(mb(sent.bytes));
    if (sent.changed !== undefined) out.changedOnBox = sent.changed;
    if (sent.retried) notes.push(retriedNote(sent.retried));
  } else {
    out.changedOnBox = 0;
  }
  if (verdict.deps?.length) {
    out.deps = verdict.deps.map(({ examples, ...d }) => d);
    notes.push(...depsNotes(dest, verdict.deps));
  }
  // A newly created dest has no running dev server watching it; when sending everything (all) the box only changes files whose content changed, but this looks at the list sent, preferring to warn too often.
  const reload = dryRun || verdict.fresh || out.changedOnBox === 0 ? "" : devServerNote(sentPaths);
  if (reload) notes.push(reload);

  // Extras in dest: first the local ignore rules filter out what the box generated itself, and what remains was deleted or renamed locally and is still in the box. Those blocked by exclude don't count either.
  if (verdict.stale?.length) {
    const candidates = verdict.stale.map((hex) => Buffer.from(hex, "hex")).filter((p) => !skip?.(p.toString("utf8")));
    const kept = dropIgnored(given, candidates);
    const staleFound = kept ?? candidates;
    const capped = verdict.staleTotal > verdict.stale.length;
    if (staleFound.length) {
      out.staleInDest = { count: staleFound.length, paths: staleFound.slice(0, SHOW_FEW).map((p) => p.toString("utf8")) };
      if (capped) out.staleInDest.countIsPartial = true;
      const what = `staleInDest: ${staleFound.length}${capped ? "+" : ""} files in ${remotePath} that localPath does not have (deleted or renamed locally, or created in the box)`;
      if (dryRun) {
        notes.push(`${what}; a sync with prune: true would delete them.`);
      } else if (!prune) {
        notes.push(commit || inGitWorkTree(given)
          ? `${what} were left in place. Pass prune: true to delete them, or ignore them if the box made them.`
          : `${what} were left in place. localPath is not a git working tree, so prune cannot tell them from what the box built: delete the ones that should go with sandbox_exec.`);
      } else if (!kept) {
        notes.push("prune skipped: the local ignore rules could not be read (git check-ignore failed), so nothing was deleted.");
      } else {
        state.phase = "pruning";
        try {
          const done = await pruneOnBox(id, dest, staleFound.map((p) => p.toString("hex")));
          out.pruned = done.deleted;
          if (done.failed.length) out.pruneFailed = done.failed.slice(0, SHOW_FEW).map((hex) => Buffer.from(hex, "hex").toString("utf8"));
          if (capped) notes.push(`prune looked at the first ${STALE_LIMIT} stale entries only; sync again with prune to delete the rest.`);
        } catch (err) {
          out.pruneError = `${err?.message || err}`;
          notes.push(`prune failed, so the stale files listed in staleInDest are still in ${remotePath}.`);
        }
      }
    }
  }
  const plain = scriptModeNote(src, send);
  if (plain) notes.push(plain);
  // Said once, the first time this dest is synced: config files blocked by the ignore rules, and no .git in the box.
  if (verdict.fresh) {
    const configs = ignored.configs || [];
    if (configs.length) {
      const shown = configs.slice(0, 5);
      notes.push(`${shown.join(", ")}${configs.length > 5 ? `, and ${configs.length - 5} more` : ""} ${configs.length > 1 ? "were" : "was"} not sent: the ignore rules skip ${configs.length > 1 ? "them" : "it"}. If a build in the box needs ${configs.length > 1 ? "them" : "it"}, sync again with alsoPaths: ${JSON.stringify(shown)} (that sends only those) or with includeIgnored: true.`);
    }
    notes.push(`No .git is sent, so git commands in ${remotePath} fail with "not a git repository".${sha ? ` This tree is commit ${sha.slice(0, 12)} (commitSha).` : ""} When you need git there (git diff, git log, git describe), git clone in the box instead.`);
  }
  if (notes.length) out.notes = notes;
  return out;
}

// PSBX_ADAPTER_NO_CONNECT is for tests: load this module only for its pure functions, without connecting to the remote or attaching stdio.
const connect = !process.env.PSBX_ADAPTER_NO_CONNECT;

// Starting up has one way in. With credentials (an API key, or a sign-in this computer saved) the adapter connects
// before it answers the client, for at most CONNECT_WAIT_MS, so the instructions and the tool list it gives describe
// the connection it has. Without them, or when that takes longer (no network), it answers anyway and keeps
// connecting in the background. The tool list is always complete: the live list once connected, otherwise the one
// this release ships (tools.json, catalogue.mjs). A client that reads the list only once (Codex) then has every tool
// from the start, and when the person signs in during the conversation, the same conversation can use them; a call
// before that returns the sign-in link. The wait stays under the clients' startup timeouts (Codex: 10 s by default).
const CATALOGUE = JSON.parse(readFileSync(new URL("./tools.json", import.meta.url), "utf8"));
const CONNECT_WAIT_MS = Number(process.env.PSBX_ADAPTER_CONNECT_WAIT_MS) || 8_000;
const RECONNECT_MAX_MS = 60_000;
let stdioReady = false;
let connectingLoop = null;
let retryConnecting = () => {};
let lastConnectError = "";
const pause = (ms) => new Promise((resolve) => setTimeout(resolve, ms).unref?.());
const hasCredentials = () => !!API_KEY || !!oauth?.hasTokens();
function startConnecting() {
  if (connected) return Promise.resolve();
  connectingLoop ??= (async () => {
    const backOff = (ms) => Promise.race([pause(ms), new Promise((resolve) => { retryConnecting = resolve; })]);
    for (let wait = 2_000; !connected; wait = Math.min(wait * 2, RECONNECT_MAX_MS)) {
      if (oauth) {
        const needsPerson = !oauth.hasTokens();
        // Without a saved sign-in this waits for the person (the link is in oauth.status() meanwhile); when that
        // fails or times out, the next tool call starts it again.
        try { await oauth.ensureLogin(); }
        catch (err) { lastConnectError = err.message; log(err.message); if (needsPerson) return; await backOff(wait); continue; }
      }
      try {
        await remote.close().catch(() => {});
        await connectRemote();
        lastConnectError = "";
      } catch (err) {
        // A saved sign-in that was revoked or expired: the next round signs in again.
        if (err instanceof LoginRequired) { await pause(1_000); continue; }
        lastConnectError = networkFailure(err);
        log(`Connection failed: ${lastConnectError}; retrying in ${Math.round(wait / 1000)}s`);
        await backOff(wait);
      }
    }
    if (stdioReady) checkToolsChanged();
  })().catch((err) => log(`Connection failed: ${err?.message || err}`)).finally(() => { connectingLoop = null; });
  return connectingLoop;
}
// Resolves once connected, once a sign-in waits for the person (its link is out: waiting longer brings nothing), or after ms.
// Someone is waiting now, so an attempt that is backing off (up to RECONNECT_MAX_MS) goes on at once: the network may be back.
async function connectionSettled(ms) {
  const attempt = startConnecting();
  retryConnecting();
  let done = false;
  attempt.finally(() => { done = true; });
  // A held timer: before stdio starts nothing else keeps the process running while the first attempt is under way.
  for (const end = Date.now() + ms; !done && !connected && !oauth?.status() && Date.now() < end;) await new Promise((r) => setTimeout(r, 50));
}
if (connect && hasCredentials()) await connectionSettled(CONNECT_WAIT_MS);

// instructions are passed on as the server gives them: the client puts them in the agent's system prompt (for example, to fill in sandbox_feedback when done).
const feedbackHost = process.env.PSBX_FEEDBACK_HOST || "";
if (managedSession && feedbackHost) throw new Error("A managed session must have one feedback owner; remove PSBX_FEEDBACK_HOST");
// Codex needs no host of its own: every tool call names its thread (feedback-relay.mjs).
if (feedbackHost && feedbackHost !== "claude-code") throw new Error("PSBX_FEEDBACK_HOST must be claude-code");
const server = new Server({ name: "parallelpreview", title: "ParallelPreview", version: VERSION }, {
  capabilities: { tools: { listChanged: true }, ...(feedbackHost === "claude-code" ? CLAUDE_CHANNEL_CAPABILITIES : {}) },
  instructions: [connected ? remote.getInstructions() : [CATALOGUE.instructions, notConnectedInstructions()].filter(Boolean).join("\n\n"), feedbackHost === "claude-code" ? CLAUDE_CHANNEL_INSTRUCTIONS : "", !managedSession && !feedbackHost ? setupInstructions() : ""].filter(Boolean).join("\n\n"),
});
claudeChannel = feedbackHost === "claude-code" ? createClaudeChannel({server, authorizedFetch, apiUrl: API_URL, headers: remoteHeaders, consumerId: AGENT_ID}) : null;
// App feedback back to the conversation that asked for the review (see feedback-relay.mjs).
const feedbackRoute = connect && !managedSession && !feedbackHost ? createFeedbackRoute({
  apiUrl: API_URL, mcpUrl: MCP_URL, agentId: AGENT_ID, authorizedFetch, headers: remoteHeaders, log,
}) : null;
// Directory review (Claude, OpenAI) wants a title and all three hints on every tool: sign-in changes only this adapter's own token store.
const connectTool = { name: "parallelpreview_connect", description: "Start ParallelPreview sign-in, or report its status. While sign-in is pending the result has a link for the person to sign in and allow their AI tool; once they finish, the next call completes the connection.", inputSchema: { type: "object", properties: {} }, annotations: { title: "Connect ParallelPreview", readOnlyHint: false, destructiveHint: false, openWorldHint: false } };
// Reads the report a ParallelPreview follow-up names by its notice, through this adapter's own connection, the same
// read and receipt as sandbox_report (and the same hints).
const readFeedbackTool = { name: READ_TOOL, description: "Read the complete report (text, annotated images, recordings and timed transcripts) that a ParallelPreview follow-up message names, by the notice in that message. Only the ParallelPreview connection that opened the review resolves the notice; the read is the same as sandbox_report's and marks the report read in the App.", inputSchema: { type: "object", properties: { notice: { type: "string", description: "The notice from the follow-up message, exactly as given (pn_…)." } }, required: ["notice"] }, annotations: { title: "Read ParallelPreview feedback", readOnlyHint: true, destructiveHint: false, openWorldHint: false } };
// What the instructions say while not connected: the tools are listed, and how a call gets through.
function notConnectedInstructions() {
  if (oauth && !oauth.hasTokens()) return "ParallelPreview is not signed in on this computer yet. Its tools are listed; the first call returns a sign-in link for the person (parallelpreview_connect returns it too). After they sign in, call the tool again: this conversation keeps working with them.";
  return "ParallelPreview is connecting. Its tools are listed; a call made before the connection is up waits for it briefly, and otherwise says why it could not connect.";
}
// The sign-in link of a sign-in in progress; it takes a moment to appear after the sign-in starts.
async function signInLink(waitMs = 10_000) {
  for (const end = Date.now() + waitMs; ; await pause(100)) {
    const url = oauth?.status();
    if (url || Date.now() >= end || (oauth?.hasTokens() && connected)) return url || "";
  }
}
// A tool call that arrives before the connection: wait for it with saved credentials, otherwise hand out the link.
async function awaitConnection(tool) {
  if (connected) return null;
  if (hasCredentials()) await connectionSettled(CONNECT_WAIT_MS);
  else startConnecting();
  if (connected) return null;
  const url = oauth ? await signInLink() : "";
  if (connected) return null;
  if (url) return `ParallelPreview is not signed in yet. Ask the person to open this link, sign in and allow access: ${url}\nThen call ${tool} again; this conversation keeps its ParallelPreview tools after sign-in.`;
  return `ParallelPreview is not connected yet${lastConnectError ? ` (${lastConnectError})` : ""}. It keeps trying; call ${tool} again shortly.`;
}
// Tool list changes: a client fetches the list only once at connection, and a long conversation keeps using the old one (when sandbox_start gained a required goal, an old list lacked that field,
// and first calls were rejected repeatedly). Periodically ask the server for the current list, and when it differs from what was last given to the client send notifications/tools/list_changed
// so the client fetches it again; also check at once when a tool returns an error like "... is required" that looks like a stale list.
const TOOLS_CHECK_MS = Number(process.env.PSBX_ADAPTER_TOOLS_CHECK_MS) || 10 * 60_000;
let servedToolsHash = null;
let checkingTools = null;
function toolsHash(tools) {
  return createHash("sha256").update(JSON.stringify(tools)).digest("hex");
}
function checkToolsChanged() {
  if (!connected || servedToolsHash === null) return Promise.resolve(false);
  checkingTools ??= (async () => {
    try {
      const { tools } = await remote.listTools();
      const hash = toolsHash(tools);
      if (hash === servedToolsHash) return false;
      servedToolsHash = hash; // notify once per change: if the client doesn't refetch, don't nag it every ten minutes
      await server.sendToolListChanged();
      log("the ParallelPreview tool list changed; asked the client to fetch it again");
      return true;
    } catch (err) {
      log("tool list check:", err?.message || err);
      return false;
    }
  })().finally(() => { checkingTools = null; });
  return checkingTools;
}
const STALE_SCHEMA_ERROR = /\b(is|are) required\b/;

server.oninitialized = () => {
  if (connect) setInterval(() => { checkToolsChanged(); }, TOOLS_CHECK_MS).unref();
  if (connect) {
    claudeChannel?.startHandshake().catch((err) => log("channel:", err?.message || err));
    if (feedbackRoute) {
      // A relay that crashed while this host stays open comes back within a minute, and this conversation's
      // presence file is rewritten for it (the relay drops one that went quiet).
      const resume = () => {
        feedbackRoute.resumeRelay().catch((err) => log("feedback relay:", err?.message || err));
        if (presenceStarted) refreshPresence();
      };
      resume();
      setInterval(resume, 60_000).unref();
    }
  }
};

server.setRequestHandler(ListToolsRequestSchema, async () => {
  // Native activation can arrive before ParallelPreview OAuth finishes. Its
  // local ready tool must already be discoverable to answer that exact nonce.
  const localTools = [...(oauth ? [connectTool] : []), ...(feedbackRoute ? [readFeedbackTool] : []), ...(claudeChannel?.readyToolDefs || [])];
  if (connected) {
    try {
      const { tools } = await remote.listTools();
      servedToolsHash = toolsHash(tools);
      return { tools: [...tools, ...localTools] };
    } catch (err) {
      log("tool list:", err?.message || err);
      if (err instanceof LoginRequired) { connected = false; startConnecting(); }
    }
  }
  // Not connected (yet): this release's list. Once connected, a live list that differs is announced (list_changed).
  servedToolsHash = toolsHash(CATALOGUE.tools);
  return { tools: [...CATALOGUE.tools, ...localTools] };
});

// tellRemoteWhoIsCalling: passes the name the caller reported at initialize on to the server (X-Psbx-Client).
// When there is none, nothing is sent and the server shows nothing, rather than guessing.
function tellRemoteWhoIsCalling() {
  const who = server.getClientVersion?.();
  if (!who?.name) return;
  remoteHeaders["X-Psbx-Client"] = who.version ? `${who.name}/${who.version}` : who.name;
}

// Tools that can simply be retried when the connection drops: read-only, or the same result when done again.
// Tools that change things (exec, sync, start, stop...) are never retried: a failed connection doesn't mean the command didn't run, and rerunning means doing the build twice.
const RETRY_SAFE = new Set([
  "sandbox_report", "sandbox_list", "sandbox_waiting", "sandbox_get", "sandbox_versions", "sandbox_secrets", "sandbox_environments",
  "logs_search", "logs_errors", "logs_tail",
]);

// When the server's sign-in check is down, all of /mcp answers HTTP 503, and so it does when no healthy server instance is available:
// in both cases the request hasn't reached the tool and nothing has run, so any tool (exec and start included) can be retried with backoff. Such 503s have gone on for over an hour,
// with the agent getting only a single line "auth unavailable". The total backoff fits the host's tool deadline (PSBX_TOOL_TIMEOUT_SEC, the same one reviewWaitBudget uses),
// and when it is still 503 after that, say clearly how long it has been down and why.
const UNAVAILABLE_FIRST_MS = Number(process.env.PSBX_ADAPTER_UNAVAILABLE_FIRST_MS) || 2_000;
const UNAVAILABLE_MAX_DELAY_MS = 30_000;
const UNAVAILABLE_BUDGET_MS = Number(process.env.PSBX_ADAPTER_UNAVAILABLE_BUDGET_MS) || unavailableBudgetMs();
let unavailableSince = null; // the first of this run of 503s (across calls), cleared once any call gets a response

function unavailableBudgetMs(hostTimeoutSec = process.env.PSBX_TOOL_TIMEOUT_SEC) {
  const parsed = Number(hostTimeoutSec);
  const hostSec = Number.isFinite(parsed) && parsed > 0 ? parsed : 60;
  return Math.min(180, Math.max(20, Math.floor(hostSec) - 15)) * 1000;
}

// unavailable recognises the HTTP 503 the SDK throws (StreamableHTTPError: code is the status code, the end of message is the response body).
// The server's body is {error, reason: maintenance|upstream_auth, retryAfterSec}; a proxy in front of it answers HTML, and then all that's known is 503.
function unavailable(err) {
  if (err?.code !== 503) return null;
  const text = String(err.message || "");
  let body = null;
  try { body = JSON.parse(text.slice(text.indexOf("{"))); } catch { body = null; }
  return {
    reason: typeof body?.reason === "string" ? body.reason : "",
    retryAfterMs: Number(body?.retryAfterSec) > 0 ? Number(body.retryAfterSec) * 1000 : 0,
    message: typeof body?.error === "string" ? body.error : "",
  };
}

function seconds(ms) {
  const s = Math.max(0, Math.round(ms / 1000));
  return s < 60 ? `${s}s` : s < 3600 ? `${Math.floor(s / 60)}m${s % 60}s` : `${Math.floor(s / 3600)}h${Math.floor((s % 3600) / 60)}m`;
}

function sleepUnlessAborted(ms, signal) {
  return new Promise((resolve, reject) => {
    if (signal?.aborted) return reject(signal.reason);
    const stop = () => { clearTimeout(timer); reject(signal.reason); };
    const timer = setTimeout(() => { signal?.removeEventListener("abort", stop); resolve(); }, ms);
    signal?.addEventListener("abort", stop, { once: true });
  });
}

function unavailableResult(name, down, tries) {
  const since = unavailableSince ?? Date.now();
  const why = down.message || "no ParallelPreview server answered (HTTP 503 from the load balancer). This call did not run and your boxes keep running.";
  return textResult(`${name}: ParallelPreview has answered HTTP 503 for ${seconds(Date.now() - since)} (since ${new Date(since).toISOString()}; ${tries} tries in this call, reason: ${down.reason || "unavailable"}). ${why} ` +
    "Nothing reached the box, so it is safe to call this again later. While this lasts every sandbox_* tool fails the same way: tell the person ParallelPreview is unavailable instead of working around it.", true);
}

// LOST_CONNECTION recognises errors meaning "the connection to the server dropped". terminated is what Node (undici) throws when the connection is cut while reading a response body
// (its cause is other side closed or a timeout, which networkFailure includes): for short calls the server answers with plain JSON, not SSE, so the watchdog doesn't see it and the error comes straight up from the SDK.
// sandbox_shot can answer "error: terminated" where a retry works, so it counts as a dropped connection, and read-only tools still retry once by themselves.
// Only the start (or "...: terminated") counts: the server's errors may also contain "box ... is terminated", which isn't a dropped connection.
const LOST_CONNECTION = /fetch failed|(?:^|: )terminated\b|other side closed|socket hang up|ECONNRESET|ETIMEDOUT|EPIPE|UND_ERR_SOCKET|network/i;

// A certificate that isn't ParallelPreview's: something on the way answers in its place, as a public Wi-Fi does until its own login page is accepted.
const CERTIFICATE_CODES = new Set(["DEPTH_ZERO_SELF_SIGNED_CERT", "SELF_SIGNED_CERT_IN_CHAIN", "UNABLE_TO_GET_ISSUER_CERT", "UNABLE_TO_GET_ISSUER_CERT_LOCALLY",
  "UNABLE_TO_VERIFY_LEAF_SIGNATURE", "CERT_UNTRUSTED", "CERT_HAS_EXPIRED", "CERT_NOT_YET_VALID", "ERR_TLS_CERT_ALTNAME_INVALID"]);
// Error codes for failing before the request was sent (DNS lookup failed, couldn't connect, another certificate, no sign-in to send it with): any tool can safely be retried.
// During a DNS outage of a few minutes every tool answered just one line, fetch failed, and the agent couldn't tell whether the box or this machine's network was at fault.
const NOT_SENT_CODES = new Set(["ENOTFOUND", "EAI_AGAIN", "ECONNREFUSED", "ENETUNREACH", "EHOSTUNREACH", "UND_ERR_CONNECT_TIMEOUT", "SIGN_IN_NOT_RENEWED", "SIGN_IN_BUSY", ...CERTIFICATE_CODES]);
const NOT_SENT_RETRIES = 2;
const NOT_SENT_DELAY_MS = Number(process.env.PSBX_ADAPTER_NOT_SENT_DELAY_MS) || 5_000;

// networkCode finds Node's network error code in an error (and its cause chain); fetch's TypeError has none itself, the code is in cause.
function networkCode(err) {
  for (let e = err, i = 0; e && i < 5; e = e.cause, i++) {
    if (typeof e.code === "string" && NOT_SENT_CODES.has(e.code)) return e.code;
  }
  return "";
}

// Normalise name and goal by the server's rules (cleanBoxName, cleanGoal), so it can tell whether a box was opened by the same sandbox_start.
function startKey(args) {
  const name = [...String(args?.name || "").trim().replace(/[\n\r\t]/g, " ")].slice(0, 60).join("");
  const goal = [...String(args?.goal || "").trim()].slice(0, 500).join("");
  return { name, goal };
}

// matchStartedBox looks in sandbox_list's result for a box this conversation just opened with the same name and goal (created after since, the newest one).
// sandbox_start's result may never come back (or the host cuts the call first, showing "interrupted") although the box was in fact opened; this finds it without searching the list by hand.
function matchStartedBox(listPayload, args, since) {
  const want = startKey(args);
  const boxes = Array.isArray(listPayload?.boxes) ? listPayload.boxes : [];
  return boxes
    .filter((b) => b?.agent?.thisConversation && (b.name || "") === want.name && (b.goal || "") === want.goal && Date.parse(b.createdAt) >= since - 60_000)
    .sort((a, b) => Date.parse(b.createdAt) - Date.parse(a.createdAt))[0] || null;
}

// findStartedBox asks the server's sandbox_list and returns matchStartedBox's result; returns undefined when it can't ask (unknown whether one was opened).
async function findStartedBox(args, since) {
  try {
    const out = await callWatched("sandbox_list", {}, 30_000);
    if (out.lost || out.result?.isError) return undefined;
    const text = out.result?.content?.find((c) => c.type === "text")?.text;
    return matchStartedBox(JSON.parse(text), args, since);
  } catch {
    return undefined;
  }
}

function startedBoxText(box) {
  return `It did create box ${box.id} (status ${box.status}, created ${box.createdAt}). Use that box: sandbox_status {"id": "${box.id}"} gives its URLs and state. Do not start another one for the same work.`;
}

// interruptedStarts: sandbox_start calls in this conversation that the host cut off (interrupted, timed out), whose result never reached the agent.
// The next call checks once whether it opened a box: starting again with the same name and goal returns that box directly, and other tools' results get a sentence appended.
const interruptedStarts = [];

async function interruptedStartNote(nextName, nextArgs) {
  if (!interruptedStarts.length) return { note: "" };
  const pending = interruptedStarts.splice(0);
  const notes = [];
  let reuse = null;
  for (const p of pending) {
    const box = await findStartedBox(p.args, p.since);
    if (!box) continue;
    const same = nextName === "sandbox_start" && JSON.stringify(startKey(nextArgs)) === JSON.stringify(startKey(p.args)) && !nextArgs?.restore;
    if (same && !reuse) reuse = box;
    else notes.push(`An earlier sandbox_start in this conversation was interrupted before its result came back. ${startedBoxText(box)}`);
  }
  return { note: notes.join("\n"), reuse };
}

// callWithRetry: when the connection is lost (fetch failed, or the watchdog decided the result won't come back), tools that can be retried are tried once more; for the others it says so plainly,
// rather than letting anyone believe "the command certainly didn't run". HTTP 503 is blocked before reaching the tool, so any tool is retried with backoff (see UNAVAILABLE_BUDGET_MS).
async function callWithRetry(name, args, timeout, onAlive, signal) {
  const shotIsReadOnly = name === "sandbox_shot" && !(args || {}).record;
  const canRetry = RETRY_SAFE.has(name) || shotIsReadOnly;
  const startedAt = Date.now();
  let retriedLost = false;
  let unavailableTries = 0;
  let notSentTries = 0;
  let retryUntil = 0;
  for (;;) {
    let out;
    try {
      out = await callWatched(name, args, timeout, onAlive, signal);
    } catch (err) {
      if (signal?.aborted) throw err;
      const down = unavailable(err);
      if (down) {
        const now = Date.now();
        unavailableSince ??= now;
        retryUntil ||= now + UNAVAILABLE_BUDGET_MS;
        const delay = Math.min(UNAVAILABLE_MAX_DELAY_MS, Math.max(down.retryAfterMs, UNAVAILABLE_FIRST_MS * 2 ** unavailableTries));
        unavailableTries++;
        if (now + delay > retryUntil) return unavailableResult(name, down, unavailableTries);
        log(`${name}: HTTP 503 (${down.reason || "unavailable"}), retrying in ${seconds(delay)}`);
        onAlive?.({ message: `${name}: ParallelPreview answered 503 (${down.reason || "unavailable"}), retrying in ${seconds(delay)}` });
        await sleepUnlessAborted(delay, signal);
        continue;
      }
      const msg = err?.message || String(err);
      const code = networkCode(err);
      if (code) {
        // The connection was never established: the request wasn't sent, so any tool can be retried; wait a moment and try again
        if (notSentTries < NOT_SENT_RETRIES) {
          notSentTries++;
          const delay = NOT_SENT_DELAY_MS * notSentTries;
          log(`${name}: could not reach ParallelPreview (${code}), retrying in ${seconds(delay)}`);
          onAlive?.({ message: `${name}: could not reach ParallelPreview (${code}), retrying in ${seconds(delay)}` });
          await sleepUnlessAborted(delay, signal);
          continue;
        }
        return textResult(`${name}: ${networkFailure(err)}. A temporary network or DNS problem between this computer and ParallelPreview, not a problem with the box. ` +
          `The request was never sent, so nothing ran; ${notSentTries + 1} tries in this call. Call it again in a minute; if it keeps failing, check this machine's network.`, true);
      }
      if (!LOST_CONNECTION.test(msg)) throw err;
      out = { lost: networkFailure(err), network: true };
    }
    if (!out.lost) {
      unavailableSince = null;
      return out.result;
    }
    log(`${name}: ${out.lost}`);
    if (signal?.aborted) throw signal.reason;
    if (canRetry && !retriedLost) {
      retriedLost = true;
      continue;
    }
    if (name === "sandbox_review") {
      return textResult(`${name}: the result never came back (${out.lost}). The review and feedback may still exist. Resume with the reviewId shown in progress instead of creating a new card with what. To recover a submitted report, use sandbox_report with the box id and the reportId from the app.`, true);
    }
    if (HANDOFF_TOOLS.has(name)) {
      return textResult(`${name}: the result never came back (${out.lost}). This version may already exist: call ${name} again with the same topic only if the design should change, since every call adds a version. To recover a submitted report on a design, use sandbox_report with just the reportId from the app.`, true);
    }
    if (name === "sandbox_status") {
      return textResult(`${name}: the result never came back (${out.lost}). This call may already have prepared pending human feedback, so it was not retried. Recover the report with sandbox_report using the box id and the reportId from the app; a repeated status call cannot replay a report already handed off.`, true);
    }
    const where = out.network ? " This broke between this computer and ParallelPreview, not inside the box: the box's own connections to your environment are in sandbox_status environment.connections[]." : "";
    if (name === "sandbox_exec" && args?.execId) {
      return textResult(`${name}: the result never came back (${out.lost}).${where} The command keeps running on the box until it ends or its timeoutSec runs out. ` +
        `Get its result with sandbox_procs {"id": ${JSON.stringify(args.id ?? "")}, "action": "wait", "bgId": "${args.execId}"}: it returns the exitCode and the end of the output once the command ends. ` +
        "Do not run it again before that. If that answers bgId not found, the command never reached the box (or the box runs an older image): check sandbox_status steps[] instead.", true);
    }
    if (name === "sandbox_start" && !(args || {}).restore) {
      const box = await findStartedBox(args, startedAt);
      if (box) return textResult(`${name}: the result never came back (${out.lost}). ${startedBoxText(box)}`, true);
      if (box === null) return textResult(`${name}: the result never came back (${out.lost}). No box with this name and goal from this conversation is in sandbox_list, so it did not start: call sandbox_start again.`, true);
      return textResult(`${name}: the result never came back (${out.lost}). It may have started a box: look in sandbox_list for one with this name and goal (agent.thisConversation true) before starting another.`, true);
    }
    return textResult(`${name}: the result never came back (${out.lost}).${where} It may have started or even finished on the box: check sandbox_status (steps[] lists what was run there) and what it should have produced before running it again.`, true);
  }
}

// networkFailure says which leg of the connection broke and why: a bare fetch failed does not tell whether this computer couldn't reach ParallelPreview
// or the box couldn't reach the user's environment. undici puts the real reason (ENOTFOUND, ECONNREFUSED, ENETUNREACH...) in err.cause.
function networkFailure(err) {
  const msg = err?.message || String(err);
  const cause = err?.cause;
  const code = cause?.code || "";
  const detail = cause?.message && cause.message !== msg && !String(cause.message).startsWith(code + " ") ? cause.message : "";
  const why = [code, detail].filter(Boolean).join(": ");
  let host = MCP_URL;
  try { host = new URL(MCP_URL).host; } catch {}
  const portal = CERTIFICATE_CODES.has(code) ? " Something on this network answers in ParallelPreview's place, as a public Wi-Fi does until its login page is accepted: ask the person to open any web page and get through it." : "";
  return `connection from this computer to ParallelPreview (${host}) failed: ${msg}${why ? ` (${why})` : ""}${portal}`;
}

server.setRequestHandler(CallToolRequestSchema, async (req, extra) => {
  tellRemoteWhoIsCalling();
  let { name, arguments: args } = req.params;
  if (claudeChannel?.handlesTool(name)) return await claudeChannel.handleTool(name, args || {});
  if (oauth && name === "parallelpreview_connect") {
    const waiting = await awaitConnection(name);
    return textResult(waiting || "ParallelPreview is connected. Its sandbox_* and logs_* tools are ready.");
  }
  const waiting = await awaitConnection(name);
  if (waiting) return textResult(waiting, true);
  // A follow-up's notice is this adapter's sandbox_report of the report it names: the same call, read and receipt.
  if (feedbackRoute && name === READ_TOOL) {
    const report = feedbackRoute.feedbackFor({notice: args?.notice, clientName: server.getClientVersion?.()?.name, meta: req.params._meta});
    if (!report) return textResult(`${READ_TOOL}: this notice is not one this ParallelPreview connection delivered to this conversation. Pass the notice exactly as the follow-up message gave it, in the conversation that received it.`, true);
    name = "sandbox_report";
    args = reportArgs(report);
  }
  startPresence();
  try {
    if (name === "sandbox_sync" || name === "sandbox_pull") {
      return await localTool(name, args, progressRelay(name, req.params._meta?.progressToken, extra), extra.signal);
    }
    // The previous sandbox_start was cut off by the host: check first whether it opened a box. Starting again with the same name and goal returns that box instead of opening a second one.
    const earlier = await interruptedStartNote(name, args);
    if (earlier.reuse) {
      return textResult(`sandbox_start: an earlier sandbox_start with this name and goal was interrupted before its result came back. ${startedBoxText(earlier.reuse)} To start a second box anyway, call sandbox_start again.`);
    }
    const timeout = name === "sandbox_takeover" || name === "sandbox_review" ? TAKEOVER_TIMEOUT_MS : DEFAULT_TIMEOUT_MS;
    let remoteArgs = managedSession && name === "sandbox_review" ? {...args, waitSec: 0} : args;
    // A foreground sandbox_exec gets an id in advance: when its result is lost on the way (watchdog, client timeout), the agent is told to fetch it with sandbox_procs.
    if (name === "sandbox_exec" && args && !args.background && !args.execId) {
      remoteArgs = {...args, execId: randomBytes(8).toString("hex")};
    }
    // sandbox_get's path is often copied from /work/... in sandbox_exec: make it relative to /work, so boxes on older images accept it too.
    if (name === "sandbox_get" && args) {
      remoteArgs = {...args, ...(typeof args.path === "string" ? {path: workRel(args.path)} : {}), ...(Array.isArray(args.paths) ? {paths: args.paths.map(workRel)} : {})};
    }
    const callStarted = Date.now();
    let result;
    try {
      result = await callWithRetry(name, remoteArgs, timeout, progressRelay(name, req.params._meta?.progressToken, extra), extra.signal);
    } catch (err) {
      if (name === "sandbox_start" && extra.signal?.aborted && !args?.restore) interruptedStarts.push({ args: args || {}, since: callStarted });
      throw err;
    }
    if (result?.isError && STALE_SCHEMA_ERROR.test(result.content?.find?.((c) => c.type === "text")?.text || "")) checkToolsChanged();
    if (earlier.note) result.content = [...(result.content || []), {type: "text", text: earlier.note}];
    if (name === "sandbox_exec" && typeof args?.id === "string") {
      const warning = staleSyncWarning(args.id);
      if (warning) result.content = [...(result.content || []), {type: "text", text: warning}];
    }
    if (HANDOFF_TOOLS.has(name) && !result?.isError) {
      const payload = result?.structuredContent || result?.content?.filter((item) => item.type === "text").map((item) => {
        try { return JSON.parse(item.text); } catch { return null; }
      }).find((item) => item?.ok === true && typeof item.reviewId === "string");
      // A hand-over needs a box id; a design version has no box and is still bound and woken.
      const boxId = reviewBox(args?.id, payload?.reviewId);
      if (payload?.ok === true && payload.reviewId && !managedSession) {
        // Review twin: upload what the person typed in this conversation, filed under this box or this draft. Wait a few seconds, so the client has written this result to the conversation file before it is read.
        const designId = typeof payload.designId === "string" ? payload.designId : "";
        const host = hostFromClient(server.getClientVersion?.()?.name);
        const meta = req.params._meta;
        setTimeout(() => captureHandOver({ host, meta, boxId: designId ? "" : boxId || "", designId, post: postTwin, log })
          .catch((err) => log("review twin:", err?.message || err)), 3000).unref?.();
      }
      if (payload?.ok === true && payload.reviewId && (typeof boxId === "string" || isDesignVersion(payload.reviewId))) {
        try {
          if (managedSession) {
            const registered = await managedSession.bindReview({boxId, reviewId: payload.reviewId});
            result.content = [...(result.content || []), {type: "text", text: JSON.stringify({automaticFeedback: registered,
              note: "The original native session's supervisor owns feedback delivery. This tool hands off immediately; App feedback will resume this same session after its current turn finishes."})}];
          }
          const claudeBinding = await claudeChannel?.onReviewResult(args?.id, result);
          if (claudeBinding && !claudeBinding.bound) {
            result.content = [...(result.content || []), {type: "text", text: JSON.stringify({automaticFeedback: {host: "claude-code", registered: false, reason: claudeBinding.reason || "unavailable"}, note: "The review card was created. Native event activation alone does not verify routing to the original session. The saved report remains available through sandbox_report."})}];
          }
          if (feedbackRoute) {
            const route = await feedbackRoute.trackReview({boxId, reviewId: payload.reviewId, clientName: server.getClientVersion?.()?.name, meta: req.params._meta});
            const missing = reviewInstallNote(server.getClientVersion?.()?.name, {id: boxId, reviewId: payload.reviewId});
            const automatic = route.automatic === true || (route.automatic && !missing);
            // A reviewId resumed from another conversation (or after this adapter restarted) keeps its original route.
            result.content = [...(result.content || []), {type: "text", text: route.reason === "opened_by_another_agent" ? route.note : automatic
              ? "App feedback for this review returns to this same conversation as a follow-up message. You may finish your turn; the follow-up names the report and how to read it."
              : missing || "Automatic delivery to this conversation is not available; read a submitted report with sandbox_report."}];
          }
        } catch (err) {
          log("feedback binding:", err?.message || err);
          result.content = [...(result.content || []), {type: "text", text: "The review card was created, but its automatic feedback route could not be registered. This result does not mean that a stopped conversation will restart. Keep this reviewId; the saved report can still be recovered with sandbox_report."}];
        }
      }
    }
    try {
      await claudeChannel?.onToolResult(name, args || {}, result);
      if (feedbackRoute && name === "sandbox_report" && !result?.isError && args?.reportId && !args.recordingId && args.at == null) {
        await feedbackRoute.onReportRead({boxId: args?.id, reportId: args.reportId, clientName: server.getClientVersion?.()?.name, meta: req.params._meta}).catch((error) => log("feedback read:", error.message));
      }
      if (feedbackRoute && !result?.isError) {
        const pending = feedbackRoute.pendingCodex({clientName: server.getClientVersion?.()?.name, meta: req.params._meta, exclude: name === "sandbox_report" ? args?.reportId : undefined});
        if (pending.length) result.content = [...(result.content || []), ...pending.map(text => ({type: "text", text}))];
      }
      if (managedSession && name === "sandbox_report" && !result?.isError) {
        // Only the complete successful native tool result acknowledges this read.
        // Ordinary report replay outside a dispatched turn need not register one.
        await managedSession.reportRead({boxId: args?.id, reportId: args?.reportId}).catch((error) => log("session report:", error.message));
      }
    } catch (err) {
      log("feedback receipt:", err?.message || err);
    }
    return result;
  } catch (err) {
    if (!(err instanceof LoginRequired)) throw err;
    connected = false;
    return textResult(await awaitConnection(name) || err.message, true);
  }
});

// progressRelay: when the server speaks up on the connection (still running), forward one progress notification to the client. Only when the client gave a progressToken.
// Without this, Claude Code sees only "30 minutes without activity" and kills builds running over 30 minutes.
function progressRelay(name, token, extra) {
  if (token === undefined) return undefined;
  const started = Date.now();
  let sent = 0;
  let progressValue = 0;
  return (progress) => {
    const now = Date.now();
    // Preserve semantic progress, especially the review URL, after a byte heartbeat.
    if (!progress && now - sent < PROGRESS_EVERY_MS) return;
    sent = now;
    progressValue = Math.max(progressValue, progress?.progress ?? 0, (now - started) / 1000);
    extra.sendNotification({
      method: "notifications/progress",
      params: { ...progress, progressToken: token, progress: progressValue, message: progress?.message ?? `${name} still running (${Math.round((now - started) / 1000)}s)` },
    }).catch(() => {});
  };
}

if (connect) {
  watchForExit();
  await server.connect(new StdioServerTransport());
  stdioReady = true;
  // Without a connection yet: keep connecting, or start the sign-in (it opens the browser) while the client works.
  if (!connected) startConnecting();
  upgradeService().then((r) => r && log(`background service restarting on ${r.to} (was ${r.from})`), (err) => log(`background service not upgraded: ${err.message}`));
  // Review twin: the first time on this computer, scan the local history once in the background (once per account URL; if not signed in, try again next start)
  if (!managedSession) setTimeout(() => twinBootstrap({ apiUrl: API_URL, post: postTwin, log }).catch((err) => log("review twin bootstrap:", err?.message || err)), 60_000).unref?.();
}

export { AGENT_ID, archiveCommit, baselineDest, boxRel, cleanRefusal, copyInto, depsPlan, dropIgnored, gitFileList, globMatcher, ignoredTopLevel, largestDirs, localTool, matchStartedBox, networkCode, networkFailure, onlyList, presence, pruneEntries, pull as pullTool, repoName, reviewWaitBudget, setBoxExecForTest, setBoxGetForTest, staleEntries, staleSyncWarning, startPresence, sync as syncTool, toolsHash, treeFileList, uncommittedPaths, unpackDirectory, watchForExit, workRel };

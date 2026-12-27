// twin-capture.mjs — the material the review twin learns its persona from, read on this computer (the server side
// is twin/learn.go in this repository).
//
//   - On a hand-over (sandbox_review) or a draft (sandbox_draft): what the person typed to the AI in that
//     conversation, each with the AI message it replied to (the last AI text before they typed; for a multiple-choice
//     question, the question and its options), filed under that box or draft. The twin reads it when it reviews that
//     line of work. Claude Code from its transcripts in ~/.claude/projects, Codex from its rollouts in
//     $CODEX_HOME/sessions; only what was written since the last read.
//   - The first time on a computer: one scan of the local history for two things: the review reports the person sent
//     that came back into Claude Code conversations (the server keeps reports for a few days only), each with the
//     hand-over it answers, and what the person typed.
// Rules files (CLAUDE.md, AGENTS.md, memory) are left alone: they say how an AI should work, not how the person
// reviews. Emails, phone numbers, keys and tokens are replaced first. When the person turns the twin off, the server
// answers off and nothing more is sent.
//
// `node twin-capture.mjs --print` runs the scan alone and prints the material as JSON lines, sending nothing:
// `parallelpreview twin` learns from it on this computer.

import { createHash } from "node:crypto";
import { closeSync, createReadStream, existsSync, mkdirSync, openSync, readdirSync, readFileSync, readSync, realpathSync, renameSync, rmSync, statSync, writeFileSync } from "node:fs";
import { homedir } from "node:os";
import { basename, dirname, join } from "node:path";
import { pathToFileURL } from "node:url";
import { createInterface } from "node:readline";

const TEXT_MAX = 4000;
const REPLIED_MAX = 3000;
const REPORT_MAX = 12_000;
const BATCH = 100;
// The first scan: at most this many characters of what was typed, conversations this recent; reports all come along
const BOOTSTRAP_CHARS = 1_500_000;
const BOOTSTRAP_DAYS = 90;
// The version of that scan: it goes up when the material changes, and a computer scanned by an older one is scanned
// again (the server keeps the same piece once).
const BOOTSTRAP_VERSION = 2;

export const twinStateDir = (env = process.env, home = homedir()) =>
  join(dirname(env.PSBX_FEEDBACK_DIR || join(home, ".cache", "parallelsandbox", "feedback")), "twin");

// redact replaces emails, phone numbers, keys and tokens: they are not a persona and must not leave this computer.
export function redact(text) {
  return String(text)
    .replace(/\b[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[A-Za-z]{2,}\b/g, "[email]")
    .replace(/\b(?:sk|pk|rk)-[A-Za-z0-9_-]{16,}/g, "[secret]")
    .replace(/\bgh[pousr]_[A-Za-z0-9]{20,}/g, "[secret]")
    .replace(/\bAKIA[0-9A-Z]{16}\b/g, "[secret]")
    .replace(/\beyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{4,}/g, "[secret]")
    .replace(/(?:\b(?:password|passwd|pwd|token|api[_ -]?key|secret)|密碼)\s*[:=：]\s*[^\s，。、,;；]+/gi, (m) => m.replace(/[:=：]\s*[^\s，。、,;；]+$/, ": [secret]"))
    .replace(/\b[A-Fa-f0-9]{32,}\b/g, "[secret]")
    .replace(/[A-Za-z0-9+/_-]{40,}={0,2}/g, "[secret]")
    .replace(/(?<![\w.])\+?\d[\d\s-]{7,}\d(?![\w.])/g, "[phone]");
}

const clip = (s, n) => (s.length > n ? s.slice(0, n) + "…" : s);

// Not typed by the person: system reminders, command output, interruptions, feedback prompts, other sessions' messages
const NOT_TYPED = /^\s*(<system-reminder>|<command-name>|<command-message>|<local-command-stdout>|<local-command-caveat>|<task-notification>|<cross-session-message|<user-prompt-submit-hook>|\[Request interrupted|\[ParallelPreview\]|Caveat: The messages below)/;

function blocksText(content, keep = () => true) {
  if (typeof content === "string") return content;
  if (!Array.isArray(content)) return "";
  return content.filter((b) => b && b.type === "text" && typeof b.text === "string" && keep(b.text)).map((b) => b.text).join("\n");
}

// reportsIn finds the reports the person sent in one tool result: fromHuman, which every tool brings along, and the one
// sandbox_report returns.
function reportsIn(text) {
  const parse = (s) => { try { return JSON.parse(s); } catch { return null; } };
  const isReport = (o) => o && typeof o === "object" && typeof o.id === "string" && Array.isArray(o.notes) && Array.isArray(o.recordings);
  const root = parse(text) ?? parse(text.slice(Math.max(0, text.indexOf("{"))));
  if (!root || typeof root !== "object") return [];
  const left = [].concat(root.fromHuman ?? []).map((x) => (typeof x === "string" ? parse(x) : x));
  return [root, root.report, ...left].filter(isReport);
}

// reportText is what the person said themselves in a report: the overall words, each circled point with the words on the
// picture, and what they said in recordings. Points the review twin picked (ids starting twin-) are not theirs.
function reportText(report) {
  const out = [String(report.text || "").trim()];
  for (const n of report.notes) {
    if (!n || typeof n !== "object" || String(n.id || "").startsWith("twin-")) continue;
    const labels = (Array.isArray(n.labels) ? n.labels : []).map((l) => String(l?.text || "").trim()).filter(Boolean);
    const text = [String(n.text || "").trim(), ...labels].filter(Boolean).join(" / ");
    if (text) out.push(`- ${text}`);
  }
  for (const r of report.recordings) {
    const said = (Array.isArray(r?.transcript) ? r.transcript : []).map((seg) => String(seg?.text || "").trim()).filter(Boolean).join(" ");
    if (said) out.push(said);
  }
  return out.filter(Boolean).join("\n");
}

// claudeReader reads a Claude Code transcript line by line, remembering the last AI text, open questions and the last
// hand-over, and yields everything the person typed (items) and every review report they sent (reports).
export function claudeReader(state = {}) {
  const st = { lastAI: state.lastAI || "", lastAIMessage: state.lastAIMessage || "", questions: state.questions || {}, handed: state.handed || "" };
  const items = [];
  const reports = [];
  function line(raw) {
    // tool results are most of a transcript: one without a report or an answered question is not parsed
    if (raw.includes('"tool_result"') && !raw.includes("recordings") && !raw.includes('"answers"')) return;
    let r;
    try { r = JSON.parse(raw); } catch { return; }
    if (!r || r.isSidechain) return;
    if (r.type === "assistant") {
      const m = r.message || {};
      const text = blocksText(m.content).trim();
      if (text) {
        st.lastAI = m.id && m.id === st.lastAIMessage ? clip(`${st.lastAI}\n${text}`, REPLIED_MAX) : clip(text, REPLIED_MAX);
        st.lastAIMessage = m.id || "";
      }
      for (const b of Array.isArray(m.content) ? m.content : []) {
        if (b?.type === "tool_use" && b.name === "AskUserQuestion" && Array.isArray(b.input?.questions)) {
          st.questions[b.id] = b.input.questions.map((q) => `${q.question}\n${(q.options || []).map((o) => `- ${o.label}${o.description ? `: ${o.description}` : ""}`).join("\n")}`).join("\n\n");
        }
        if (b?.type === "tool_use" && /sandbox_review$/.test(b.name || "") && b.input?.what) st.handed = clip(String(b.input.what), REPLIED_MAX);
        if (b?.type === "tool_use" && /sandbox_draft$/.test(b.name || "") && b.input?.topic) st.handed = clip([b.input.topic, b.input.note].filter(Boolean).join("\n"), REPLIED_MAX);
      }
      return;
    }
    if (r.type === "attachment" && r.attachment?.type === "queued_command" && typeof r.attachment.prompt === "string" && (r.attachment.humanTurn || r.origin?.kind === "human")) {
      push(r.attachment.prompt, st.lastAI, r.timestamp);
      return;
    }
    if (r.type !== "user" || r.isMeta || r.isCompactSummary) return;
    const content = r.message?.content;
    if (Array.isArray(content) && content.some((b) => b?.type === "tool_result")) {
      // an answer to a multiple-choice question: the question and options are what it replied to
      const ans = r.toolUseResult?.answers;
      const toolId = content.find((b) => b?.type === "tool_result")?.tool_use_id;
      if (ans && typeof ans === "object" && st.questions[toolId]) {
        push(Object.values(ans).join("\n"), st.questions[toolId], r.timestamp);
        delete st.questions[toolId];
      }
      for (const b of content) {
        if (b?.type !== "tool_result") continue;
        for (const part of typeof b.content === "string" ? [b.content] : (b.content || []).map((c) => c?.text)) pushReports(part, r.timestamp);
      }
      return;
    }
    const origin = r.origin?.kind || r.turnOrigin || "";
    if (origin && origin !== "human") return;
    const text = blocksText(content, (t) => !NOT_TYPED.test(t));
    if (!text.trim() || NOT_TYPED.test(text)) return;
    push(text, st.lastAI, r.timestamp);
  }
  function push(text, repliedTo, at) {
    const t = redact(text).trim();
    if (!t) return;
    items.push({ kind: "reply", text: clip(t, TEXT_MAX), repliedTo: redact(repliedTo || ""), at: at || undefined });
  }
  function pushReports(text, at) {
    if (typeof text !== "string" || !text.includes("recordings")) return;
    for (const report of reportsIn(text)) {
      const said = redact(reportText(report)).trim();
      if (said) reports.push({ kind: "report", reportId: report.id, from: report.from, text: clip(said, REPORT_MAX), repliedTo: redact(st.handed), at: at || undefined });
    }
  }
  return { line, items, reports, state: () => ({ lastAI: st.lastAI, lastAIMessage: st.lastAIMessage, questions: st.questions, handed: st.handed }) };
}

// codexReader reads a Codex rollout: UserMessage is the person, AgentMessage the AI (with questions: a multiple-choice question).
export function codexReader(state = {}) {
  const st = { lastAI: state.lastAI || "" };
  const items = [];
  function line(raw) {
    let r;
    try { r = JSON.parse(raw); } catch { return; }
    const item = r?.type === "event_msg" && r.payload?.type === "item_completed" ? r.payload.item : null;
    if (!item) return;
    const text = blocksText((item.content || []).map((c) => ({ type: "text", text: c?.text })));
    if (item.type === "AgentMessage") {
      const asked = Array.isArray(item.questions) ? item.questions.map((q) => `${q.title}\n${(q.options || []).map((o) => `- ${o}`).join("\n")}`).join("\n\n") : "";
      const said = [text.trim(), asked].filter(Boolean).join("\n\n");
      if (said) st.lastAI = clip(said, REPLIED_MAX);
      return;
    }
    if (item.type === "UserMessage" && text.trim()) {
      items.push({ kind: "reply", text: clip(redact(text).trim(), TEXT_MAX), repliedTo: redact(st.lastAI), at: r.timestamp || undefined });
    }
  }
  return { line, items, reports: [], state: () => ({ lastAI: st.lastAI }) };
}

// readFrom reads from offset to the end (whole lines only: a last line still being written waits for next time) and
// returns the next offset.
async function readFrom(path, offset, onLine) {
  const size = statSync(path).size;
  if (offset > size) offset = 0; // the file was replaced
  if (offset === size) return size;
  const input = createReadStream(path, { start: offset, end: size - 1 });
  const rl = createInterface({ input, crlfDelay: Infinity });
  let pos = offset;
  try {
    for await (const raw of rl) {
      const next = pos + Buffer.byteLength(raw) + 1;
      if (next > size) break;
      pos = next;
      if (raw) onLine(raw);
    }
  } finally {
    rl.close();
    input.destroy();
  }
  return pos;
}

function readJSON(path, fallback) {
  try { return JSON.parse(readFileSync(path, "utf8")); } catch { return fallback; }
}

function writeJSON(path, value) {
  mkdirSync(dirname(path), { recursive: true });
  const tmp = `${path}.${process.pid}.tmp`;
  writeFileSync(tmp, JSON.stringify(value), { mode: 0o600 });
  renameSync(tmp, path);
}

function tail(path, bytes) {
  const size = statSync(path).size;
  const start = Math.max(0, size - bytes);
  const fd = openSync(path, "r");
  try {
    const buf = Buffer.alloc(size - start);
    readSync(fd, buf, 0, buf.length, start);
    return buf.toString("utf8");
  } finally { closeSync(fd); }
}

// fileHas looks for a plain ASCII string in a file, block by block, without decoding or splitting lines: a computer's
// transcripts often add up to tens of gigabytes.
async function fileHas(path, needle) {
  let tailBytes = Buffer.alloc(0);
  for await (const chunk of createReadStream(path, { highWaterMark: 1 << 20 })) {
    if (chunk.includes(needle) || Buffer.concat([tailBytes, chunk.subarray(0, needle.length - 1)]).includes(needle)) return true;
    tailBytes = Buffer.from(chunk.subarray(-(needle.length - 1)));
  }
  return false;
}

const slug = (cwd) => cwd.replace(/[^A-Za-z0-9]/g, "-");

// findClaudeTranscript finds this Claude Code conversation's transcript: by session id when there is one, else the one
// in this project (or any project) written in the last ten minutes whose end mentions this hand-over (box or draft id).
export function findClaudeTranscript({ home = homedir(), env = process.env, cwd = process.cwd(), needles = [], now = Date.now() } = {}) {
  const root = join(env.CLAUDE_CONFIG_DIR || join(home, ".claude"), "projects");
  if (!existsSync(root)) return "";
  const sid = env.CLAUDE_CODE_SESSION_ID;
  const dirs = [join(root, slug(cwd)), ...readdirSync(root).map((d) => join(root, d))];
  if (sid) {
    for (const d of dirs) if (existsSync(join(d, `${sid}.jsonl`))) return join(d, `${sid}.jsonl`);
  }
  const seen = new Set();
  for (const d of dirs) {
    if (seen.has(d) || !existsSync(d)) continue;
    seen.add(d);
    let files;
    try { files = readdirSync(d).filter((f) => f.endsWith(".jsonl")).map((f) => join(d, f)); } catch { continue; }
    const recent = files.map((f) => ({ f, m: statSync(f).mtimeMs })).filter((x) => now - x.m < 10 * 60_000).sort((a, b) => b.m - a.m);
    for (const { f } of recent) {
      const end = tail(f, 2 << 20);
      if (needles.some((n) => n && end.includes(n))) return f;
    }
  }
  return "";
}

// findCodexRollout finds this Codex thread's rollout (under the last 30 days of sessions, named with the thread id).
export function findCodexRollout({ home = homedir(), env = process.env, threadId = "", now = new Date() } = {}) {
  if (!threadId) return "";
  const root = join(env.CODEX_HOME || join(home, ".codex"), "sessions");
  for (let i = 0; i < 30; i++) {
    const d = new Date(now.getTime() - i * 86_400_000);
    const dir = join(root, String(d.getFullYear()), String(d.getMonth() + 1).padStart(2, "0"), String(d.getDate()).padStart(2, "0"));
    if (!existsSync(dir)) continue;
    const hit = readdirSync(dir).find((f) => f.startsWith("rollout-") && f.endsWith(`${threadId}.jsonl`));
    if (hit) return join(dir, hit);
  }
  return "";
}

// postCorpus sends in batches; when the server says the twin is off it returns false and sends no more.
async function postCorpus(post, items) {
  for (let i = 0; i < items.length; i += BATCH) {
    const res = await post(items.slice(i, i + BATCH));
    if (res?.off) return false;
  }
  return true;
}

// captureHandOver: after a hand-over or a draft, sends what the person typed in that conversation since last time,
// filed under that box or draft.
export async function captureHandOver({ host, meta, boxId = "", designId = "", post, home = homedir(), env = process.env, cwd = process.cwd(), log = () => {} }) {
  let path = "";
  let reader;
  if (host === "claude-code") {
    path = findClaudeTranscript({ home, env, cwd, needles: [designId, boxId] });
    reader = claudeReader;
  } else if (host === "codex") {
    path = findCodexRollout({ home, env, threadId: meta?.threadId || "" });
    reader = codexReader;
  }
  if (!path) return 0;
  const stateFile = join(twinStateDir(env, home), "conversations", `${createHash("sha256").update(path).digest("hex").slice(0, 32)}.json`);
  const saved = readJSON(stateFile, {});
  // when the same conversation moves to another line of work (another box or draft), send it all again under that one
  const target = designId || boxId;
  const fresh = saved.target !== target;
  const r = reader(fresh ? {} : saved.reader);
  const offset = await readFrom(path, fresh ? 0 : saved.offset || 0, r.line);
  // the source is the project's folder name (settings show "from your conversations in <project>"), not the transcript's id
  const items = r.items.map((it) => ({ ...it, boxId: boxId || undefined, designId: designId || undefined, conversation: basename(path, ".jsonl"), client: host, source: basename(cwd) }));
  const keep = items.slice(-300);
  if (keep.length && !(await postCorpus(post, keep))) log("review twin is off for this account; nothing more is sent");
  writeJSON(stateFile, { target, offset, reader: r.state() });
  return keep.length;
}

// ---- The first time on this computer: one scan ----

function recentFiles(dir, match, days, depth = 0, out = []) {
  if (!existsSync(dir) || depth > 4) return out;
  for (const e of readdirSync(dir, { withFileTypes: true })) {
    const p = join(dir, e.name);
    if (e.isDirectory()) {
      if (e.name === "subagents") continue;
      recentFiles(p, match, days, depth + 1, out);
    } else if (match(e.name)) {
      const m = statSync(p).mtimeMs;
      if (Date.now() - m < days * 86_400_000) out.push({ p, m });
    }
  }
  return out;
}

// scanComputer reads this computer's material without sending it, newest conversations first: every report (one that came
// back into several tool results once, by its id) and what the person typed, up to `chars` characters. Items are
// {kind, text, repliedTo?, at?, conversation?, client?, source?, reportId?, from?}.
export async function scanComputer({ home = homedir(), env = process.env, days = BOOTSTRAP_DAYS, chars: maxChars = BOOTSTRAP_CHARS } = {}) {
  const claudeHome = env.CLAUDE_CONFIG_DIR || join(home, ".claude");
  const codexHome = env.CODEX_HOME || join(home, ".codex");
  const sessions = [
    ...recentFiles(join(claudeHome, "projects"), (n) => n.endsWith(".jsonl"), days).map((x) => ({ ...x, host: "claude-code" })),
    ...recentFiles(join(codexHome, "sessions"), (n) => n.startsWith("rollout-") && n.endsWith(".jsonl"), days).map((x) => ({ ...x, host: "codex" })),
  ].sort((a, b) => b.m - a.m);
  let chars = 0;
  const typed = [];
  const reports = new Map();
  for (const s of sessions) {
    if (chars >= maxChars && (s.host === "codex" || !(await fileHas(s.p, "fromHuman")))) continue;
    const r = s.host === "codex" ? codexReader() : claudeReader();
    let cwd = "";
    await readFrom(s.p, 0, (raw) => {
      if (!cwd) cwd = raw.match(/"cwd":"([^"]+)"/)?.[1] || "";
      r.line(raw);
    });
    const from = { conversation: basename(s.p, ".jsonl"), client: s.host, source: cwd ? basename(cwd) : undefined };
    for (const it of r.reports) if (!reports.has(it.reportId)) reports.set(it.reportId, { ...it, ...from });
    for (const it of r.items) {
      if (chars >= maxChars) break;
      chars += it.text.length + Math.min(it.repliedTo.length, 1200);
      typed.push({ ...it, ...from });
    }
  }
  return { reports: [...reports.values()], typed };
}

// bootstrap scans this computer once (once per account URL and scan version, one adapter at a time) and sends it; reports
// and hand-overs add to it later.
export async function bootstrap({ apiUrl, post, home = homedir(), env = process.env, log = () => {} }) {
  const dir = twinStateDir(env, home);
  const done = join(dir, `bootstrap-${createHash("sha256").update(apiUrl).digest("hex").slice(0, 16)}.json`);
  if (readJSON(done, {}).version === BOOTSTRAP_VERSION) return 0;
  mkdirSync(dir, { recursive: true });
  const lock = `${done}.lock`;
  try {
    if (existsSync(lock) && Date.now() - statSync(lock).mtimeMs > 3_600_000) rmSync(lock, { force: true });
    writeFileSync(lock, String(process.pid), { flag: "wx" });
  } catch { return 0; }
  try {
    const { reports, typed } = await scanComputer({ home, env });
    const sent = await postCorpus(post, [...reports, ...typed]);
    writeJSON(done, { version: BOOTSTRAP_VERSION, at: new Date().toISOString(), reports: reports.length, typed: typed.length, off: !sent });
    log(`review twin: sent ${reports.length} reports and ${typed.length} typed messages from this computer`);
    return reports.length + typed.length;
  } finally {
    rmSync(lock, { force: true });
  }
}

// `node twin-capture.mjs --print [--days N]`: the scan alone, one JSON item per line on stdout, nothing sent.
if (process.argv[1] && import.meta.url === pathToFileURL(realpathSync(process.argv[1])).href && process.argv.includes("--print")) {
  const i = process.argv.indexOf("--days");
  const days = i > 0 ? Number(process.argv[i + 1]) || BOOTSTRAP_DAYS : BOOTSTRAP_DAYS;
  const { reports, typed } = await scanComputer({ days });
  for (const it of [...reports, ...typed]) process.stdout.write(JSON.stringify(it) + "\n");
}

# The interface between boxd and control

boxd is the daemon on a box (systemd `boxd.service`), one per box. This document is the single reference for how control and edge talk to boxd; it covers only the box's side. When a field changes, change this document first, then the code.

## 1. Terms

| Term | Meaning |
|---|---|
| `boxId` | The box id, fixed by control when it starts the machine; also the first label of the scene URL `<boxId>.box.example.com` |
| `bootToken` | A machine-level secret in user-data. The box uses it to report and send heartbeats to control; control uses it to claim, shut down and check health |
| `boxToken` | The secret for one tenant's session, given to the box by control at claim. Every tenant operation (exec, sync, get, wire, shot, record) uses it |
| `takeoverKey` | An HMAC key (base64, at least 16 bytes) given to the box at claim; control and edge sign takeover tokens with the same key |
| Spare box | A box that has booted and reported but is not claimed yet (`spare`) |

## 2. Boot: user-data

When the hosted service starts a box with EC2 `RunInstances`, user-data holds this JSON (IMDSv2, hop limit 1):

```json
{ "controlUrl": "https://control.example.com", "boxId": "b7k2q9", "bootToken": "<random 32 bytes hex>" }
```

After boot, boxd reads user-data, `instance-id`, `local-ipv4`, `public-ipv4`, `placement/availability-zone` and `instance-type` from IMDS. If any is missing boxd does not start (systemd retries every 2 seconds).

## 3. Box to control (Bearer bootToken)

| Method and path | When | Body |
|---|---|---|
| `POST {controlUrl}/v1/internal/boxes/{boxId}/report` | Right after boot; on failure retried with 1, 2, 4 … 30 second backoff until it succeeds | `{instanceId, privateIp, publicIp, az, instanceType, boxdVersion, bootedAt, apiPort, scenePort, features}` |
| `POST {controlUrl}/v1/internal/boxes/{boxId}/heartbeat` | Every 30 seconds, plus immediately on every state change | The health JSON of section 6 |

Any 2xx from control counts as success; the body is ignored. `features` lists what this boxd version can do that older ones cannot (sent with both the report and health): `targetport` (services[].targetPort), `addr-per-name` (each name gets its own address, so boxd takes none of the tenant's ports), `scene-ports` (each web service has its own scene URL), `link` (`GET /link`), `endpoints` (`POST /endpoints`), `web-mark` (`POST /wire` with `web` marks a service of a running box as web), `review-hello` (besides the bridge, the scene URL's HTML gets `/_sbx/review.js`: the app's "Use it" page that frames the product greets the iframe on each load (postMessage `{psbx: 'review-app', type: 'hello'}`, trusted only from `window.parent` and only from the app's origins), and only then is the product page's review toolbar `review-capture.js` loaded from that origin; it keeps working when the product moves to another web service of the box or changes its URL while loading. Older images report `review-bar`: their loader only recognizes `psbx-review` in the URL fragment, so control sets `reviewBar` in the box data based on it, and "Use it" appends the fragment to the product URL). Older versions omit this field and control must treat it as empty; **never send a new field to a box without the matching feature**, because an older boxd silently ignores fields it does not know. Before the report succeeds the box is `booting`, after it `spare`; **a box can be claimed before its report succeeds** (control started the machine and already knows where it is), so control need not wait for the report to claim.

## 4. Control to box (`http://<privateIp>:9095`, Bearer token)

| Method and path | Token | Description |
|---|---|---|
| `GET /health` | boot or box | Section 6 |
| `POST /claim` | boot | Claim, section 5 |
| `POST /shutdown` | boot or box | Optional body `{reason}`. The box finishes recording, kills background commands, removes forwarders and DNS, and moves through `stopping` to `terminated`, where it stays; **control shuts the machine down with the EC2 API**, the box does not power itself off |
| `POST /registry` | box | `{server, username, password}`: runs `docker login` again (when the tenant's ECR token expires) |
| `POST /exec` | box | `{cmd, cwd, env, timeoutSec, background, strict, user}` → foreground `{stdout, stderr, exitCode, truncated, durationMs, timedOut, leftoverChildren, privateEndpointErrors}` (`privateEndpointErrors` is `[{target, error, count}]` for connections to environment addresses or links that failed during this command, where the program itself only saw a reset); background `{bgId, logPath}`. cwd is relative to `/work`; timeoutSec defaults to 600, at most 3600, and on timeout the whole process group gets SIGKILL; the last 16 KB of stdout and of stderr are kept. The command is written to `/work/.sbx/cmd/<id>.sh` and run with `bash -l <file>` (the command is not on the command line, so `pkill -f` does not match itself); the environment holds the secrets from claim, `DISPLAY=:99`, `SBX_BOX_ID`, `SBX_SCENE_HOST` and `SBX_WORK_DIR`. After a foreground shell exits, output is collected for up to 3 more seconds; if child processes (started with `&`) remain, `leftoverChildren: true` is returned. `strict` (feature `exec-strict`) prepends `set -eo pipefail`; `user: "tester"` (feature `exec-user`) runs as a non-root user, created on first use, and root-owned files under cwd are given to it. Returned output has the values of secrets and of `/work/.sbx/env` (8 characters or more) replaced with `****`, also when only part of a key is printed, or it is folded or scattered (`redact.go`); when something in the command was masked, `cmd` (masked) is returned. The environment also has `PYTHONUNBUFFERED=1` (a caller's value wins), `PSBX_JOB_ID` and `PSBX_STEPS` (the file where `psbx-step` records each step). Output that is mostly binary is not returned verbatim: a one-line note is returned and the full output kept at `outputPath`; NULs inside text are collapsed into a marker.<br>feature `exec-id`: `id` (6–32 lowercase alphanumerics, chosen by the caller beforehand, 409 on collision) is the command's id, and the foreground result returns `execId`; the result is written to `/work/.sbx/logs/<id>.result.json` (the newest 200 are kept), so it can be read even if the connection drops. A command ended by a signal (not a timeout) returns `endReason` (stopped, OOM killer, another process). `exec-tail`: `tailBytes` keeps only the last bytes of each stream. `exec-readonly`: a foreground command with `readOnly: true` gets no `DISPLAY`, is not screen-recorded, and is allowed during takeover (the 423 state); background is not (400). `proc-ready`: `readyPort` and `readyLog` (regexp) for background commands, see `GET /procs/{id}`. `proc-owner`: `owner` is the conversation that issued the command (control passes the agent id), returned by procs and activity |
| `GET /procs?tail=N` | box | `{procs: [{bgId, note, cmd, cwd, running, exitCode, startedAt, logTail, logPath, owner, cpu, signal, endReason, finishedAt, readyWhen, ready, readyAt}], foreground: [...foreground commands running now]}`; without `tail` each entry gets 16 KB, `-1` omits logTail; `cpu` is the summed %CPU of the whole process group of a running entry. Counts as using the box (idleSec resets). Background commands are recorded in `/work/.sbx/procs/<bgId>.json`: after a boxd restart within the same boot, those whose process group still exists are taken back and managed (exit code unknown); the rest are marked finished with an `endReason` |
| `GET /procs/{id}?tail=N&readyPort=P&readyLog=RE` | box | A single command: a background bgId, or a foreground execId (`foreground: true` while running; once finished it carries `result`, the foreground result at the time); plus the last N bytes of the log (default 16 KB) and `steps` (each step recorded by `psbx-step`). logTail and cmd have secret values masked; the log file itself is untouched. With `readyPort`/`readyLog` the readiness condition is set on this background command (the log is searched from the start) |
| `DELETE /procs/{id}` | box | SIGTERM, then SIGKILL after 5 seconds; foreground commands can be stopped by execId too |
| `POST /sync?dest=<relative path>` | box | The body is a tar.gz (`Content-Type: application/gzip`), extracted into `/work/<dest>` |
| `POST /get` | box | Allowed during takeover (it does not touch the screen). `{path, uploadUrl}`: a directory is packed as tar.gz, a single file sent as is, PUT to `uploadUrl` → `{uploaded, archive, bytes, contentType, name}` |
| `GET /wire` | box | `{wiring, dns}` |
| `POST /wire` | box | `{service, mode}`, where mode is `box` or `external` → `{wiring, dns}`. Unknown service 404; external without an externalBaseUrl 400; rules that cannot be applied (iptables failure) 500. Switching modes only swaps forwarding rules and never collides with programs the tenant already started. `{service, port, targetPort}` declares an extra service on a running box (not for address ranges). `web` (feature `web-mark`): `{service, web: true}` only marks the service as web without changing where it goes, and once marked it gets its own scene URL `<id>-<key>-<targetPort>`; `false` removes the mark (the first service stays the entry); together with `mode` or `port`, that is done first and then the mark is set. An older boxd does not know `web` and treats it as absent |
| `POST /endpoints` | box | `{endpoints: [{host, port}]}`: adds private addresses to a running box (a link, on the side that connects out, is one host:port) → `{privateEndpoints, dns}`. Existing host:port pairs are left alone; more than 200, or a name equal to a service, is 400; rules that cannot be applied 500 |
| `GET /link?port=N` | box | Another box of the same tenant connects in through control. It first connects to `127.0.0.1:N`: nothing there is 502 "nothing listens on port N in box …", N being 80/9095 or invalid is 400, a box not in ready/takeover is 409, more than 1024 concurrent links is 503, all answered in HTTP before the upgrade; only once connected does it upgrade to WebSocket (the same framing as private addresses: one binary message per chunk, an empty message is a half-close) and copy the data unchanged. While connected the box counts as busy (`servedLinks`), and the links close when the box shuts down |
| `POST /shot` | box | `{target: "screen" or "url", url, uploadUrl}`. With `uploadUrl` the PNG is PUT there and `{uploaded, bytes, contentType, width, height}` returned; without it `image/png` is returned directly |
| `POST /shot/record` | box | `{action: "start"}` → `{recording, file}`; `{action: "start", target: "tab", tab, port, width, height, deviceScaleFactor, mobile}` records only one page in the browser (the same viewport as a target=tab screenshot, which stays applied afterwards) and returns `{recording, file, width, height, viewport, tab}`, the video being the viewport times deviceScaleFactor; `{action: "stop", uploadUrl}` → uploads the mp4 and returns `{uploaded, bytes, durationSec, contentType}`; stop without uploadUrl keeps it in `/work/.sbx/rec/` and returns `{file, durationSec}`.<br>feature `record-steps`: start accepts `note` (what this recording tests) and stop returns `note` unchanged; each step marked with `psbx-mark` while recording comes back in `steps: [{atMs, markedAt, note, image, width, height}]`: `atMs` is the position in the video (for tab recordings counted from the frames written to ffmpeg; otherwise elapsed time, minus ffmpeg's startup gap measured at stop), and with an uploadUrl `image` is that frame as JPEG (base64, long side at most 1280); at most 60 steps per recording |
| `POST /shot/record/step` | no token, loopback only | Used by `psbx-mark`: the body is the step's note (plain text, folded into one line, at most 300 characters), marked at the current moment of the recording → `{step, atMs, at}` (`at` written like `0:12`). Not recording or already 60 steps 409, empty note 400, from outside the box 403 |
| `POST /takeover/end` | box | Ends all takeover sessions (the person hands back, or `sandbox_takeover` times out); the stream drops at the next frame |
| `GET /_sbx/screencast` | box or session | MJPEG (`multipart/x-mixed-replace; boundary=sbxframe`); control's `/v1/boxes/{id}/screencast` WS relay takes frames from here |
| `POST /_sbx/input` | box or session | `{kind: move, click, down, up, wheel, key, text, nx, ny, button, dy, key, text}`; nx and ny are relative coordinates from 0 to 1. down and up press and release (feature `input-press`), and moves in between drag: on the desktop that is xdotool mousedown/mouseup, with a phone attached it is one finger held down; moves without a press are not sent to the phone, and a press lasts at least 800 ms before release. dy is relative too: distance moved divided by screen height, positive is down. On screen it is multiplied back by the desktop height and accumulated into wheel clicks (120 pixels each, remainders carried to the next event); with a phone attached it is multiplied by the phone's height and swiped |
| `POST /admin/reload` | no token, loopback only | Replaces boxd (for testing a new build inside a box): first `install -m 0755 /work/boxd.new /usr/local/bin/boxd`, then in the box `curl -fsS -X POST http://127.0.0.1:9095/admin/reload` → 202 `{reload: "scheduled", version}`. Once the running foreground commands have ended (including the one that ran curl) and 2 more seconds have passed, boxd sends itself SIGTERM, systemd starts the new binary, and control claims it again. Do not wait for it in the same sandbox_exec: the restart cuts that call; afterwards check `journalctl -u boxd \| grep version=` in a new exec (`sandbox_status`'s boxdVersion updates only after the reclaim). From outside the box 403 |

States other than `ready` answer **409** with `state`. Someone connected to the screencast (`takeover`) blocks no operation.

Errors are always `{"error": "..."}`.

## 5. Claim: `POST /claim`

```json
{
  "boxId": "b7k2q9",
  "boxToken": "<random, at least 16 characters>",
  "takeoverKey": "<base64, at least 16 bytes>",
  "tenantId": "t_01H...",
  "sceneHost": "b7k2q9.box.example.com",
  "services": [ { "name": "api", "port": 3000 }, { "name": "alb.internal", "port": 80, "targetPort": 18080 } ],
  "externalBaseUrl": "https://dev.example.com",
  "secrets": { "GITHUB_TOKEN": "...", "STRIPE_KEY": "..." },
  "idleTimeoutMin": 0,
  "registry": { "server": "<account>.dkr.ecr.<region>.amazonaws.com", "username": "AWS", "password": "<ECR token scoped down with STS>", "expiresAt": "..." }
}
```

- `services`: the name is the host name other things in the box use to reach it (lowercase alphanumerics, `-`, `.`), or a private IPv4 address range. Names must be unique; one port can have several names. `port` is what others call (`name:port`); `targetPort` is what the tenant's program listens on in the box (optional, defaults to `port`). **Ports 80 and 9095 belong to boxd** (scene entry and API): a service declared on either must give a targetPort, and targetPort cannot be either of them. **The first service is the scene entry**: requests to `<boxId>.box.example.com` go to it (in box mode to `127.0.0.1:<targetPort>`). Names can be full dotted names such as `api.corp.internal`.
- `externalBaseUrl`: optional, `http(s)://host[/path]`. When given, every service starts in `external` mode; otherwise all are `box`.
- `secrets`: only go into the environment of exec commands; never written to files, logs or health.
- `idleTimeoutMin`: 0 or absent means no automatic shutdown; otherwise a box that is ready, not taken over, and has had no operation for N minutes runs `shutdown` (stopReason idle).
- `registry`: optional; `docker login` at claim.

The response is health (state already `ready`). Errors: 400 bad fields; 409 already claimed with another boxToken, or a state that cannot be claimed; 500 addresses or forwarding rules could not be applied; 502 docker login failed. Any failure rolls back fully to `spare` (DNS, addresses, rules and forwarders removed), so the box can be claimed again. Sending claim again with the same `boxToken` to a box already ready counts as a retry and returns 200 with the current state. Error messages are always English (they reach the agent verbatim).

### Addresses and what wire means

Each name (service names, the environment's private hosts) has its own address in the box (`198.18.0.0/15`, bound to lo), and dnsmasq resolves the name to it.
Connections to "address:port" are sent where they belong by DNAT rules in the nat table's `SBX-PRIVATE` chain (local programs through OUTPUT, containers through PREROUTING),
and the rule set is swapped atomically with `iptables-restore --noflush`. boxd itself listens only on :80 and :9095; every other port belongs to the tenant.

Each service is always in one of two modes:

| Mode | Where `name:port` goes | Description |
|---|---|---|
| `box` | `targetPort` in the box (the name's address:targetPort; no rule needed when port equals targetPort) | The tenant's own program or container (`docker run -p <targetPort>:…`) listens on `0.0.0.0:<targetPort>`; the scene URL (if this is the first service) goes to `127.0.0.1:<targetPort>` |
| `external` | boxd's shared HTTP forwarder (`198.19.255.254:<port chosen by the system>`), which appends the request's path to `externalBaseUrl`, sets `Host` to the external host and adds `X-Forwarded-For/Host/Proto` | Programs in the box calling `localhost:<port>` reach the forwarder too (unless the port is boxd's own, or a box-mode program listens on it) |

A service named by an address range has no address of its own: for any address in the range on that port, box mode goes to the box's IP:targetPort and external mode to the forwarder.
The environment's private addresses (`endpoints`) also get one address each; boxd's tunnel entry listens on a random port of that address and rules send `host:port` (or `IP:port`) to it, so an ALB at `host:80` and the tenant listening on the same port never collide.

To run a modified service, the tenant's program listens on targetPort (it can start at any time without colliding with the forwarder), then `wire(service, box)`; unchanged services stay `external`, and calling their names in the box reaches the external URL.
Names on the same targetPort switch together; switching modes only swaps rules, and existing connections keep going to the side they started on. Non-HTTP things (DB, Redis) do not go through external: the tenant uses its own connection strings or the environment's private addresses.

## 6. health

```json
{
  "ok": true, "state": "ready", "boxId": "b7k2q9", "tenantId": "t_01H...", "sceneHost": "b7k2q9.box.example.com",
  "identity": { "instanceId": "i-0abc", "privateIp": "10.0.1.23", "publicIp": "54.1.2.3", "az": "ap-northeast-1a", "instanceType": "r8id.large" },
  "boxdVersion": "2553bcb", "bootedAt": "2030-01-01T03:00:00Z", "claimedAt": "2030-01-01T03:00:12Z", "reported": true,
  "uptimeSec": 812, "idleSec": 4, "idleTimeoutMin": 0,
  "wiring": { "externalBaseUrl": "https://dev.example.com", "entry": "api", "services": [ { "name": "api", "port": 3000, "targetPort": 3000, "address": "198.18.0.1", "mode": "box" }, { "name": "alb.internal", "port": 80, "targetPort": 18080, "address": "198.18.0.2", "mode": "external" } ] },
  "takeover": { "active": false, "viewers": 0 },
  "recording": { "active": false },
  "procs": { "running": 1, "total": 3 },
  "display": true,
  "interrupted": null,
  "stopReason": "",
  "features": ["targetport", "addr-per-name", "scene-ports", "link", "endpoints"],
  "servedLinks": 0
}
```

`state`: `booting` (report not yet successful), `spare`, `claimed` (claim being applied, a few hundred milliseconds), `ready`, `takeover` (ready with someone connected to the takeover screen), `stopping`, `terminated`, `interrupted`. The box detects `interrupted` itself from IMDS `spot/instance-action` (every 5 seconds), sends a heartbeat immediately with `interrupted: {reason, at, deadlineAt}`; control also receives it from EventBridge, and the two match. After `terminated` or `interrupted` the box never changes again, and control should reclaim the machine.

## 7. Scene URLs and edge

`<boxId>.box.example.com` → ALB → edge → `http://<privateIp>:80`. boxd's :80:

- `/_sbx/screen?t=<takeover token>`: the takeover page. The token is single-use; once exchanged for a session, the page's stream and input carry `?s=<session>`; `POST /_sbx/return?s=` hands back.
- `/_sbx/screencast?s=`, `/_sbx/input?s=`: as above, and also accept a Bearer boxToken.
- Other paths: go to the first service, forwarded according to its current mode (WebSocket included). A box not yet ready answers 503; no registered service answers 503.

edge keeps `Host` and adds `X-Forwarded-Proto: https`; boxd keeps these when forwarding to containers in the box, so the tenant's dev server sees the same requests as if it were exposed directly. `/_sbx/` is a reserved path that tenant apps cannot use.

## 8. Takeover tokens

```
v1.<boxId>.<exp unix>.<nonce>.<sig>
sig = base64url_nopad( HMAC-SHA256( takeoverKey, "v1.<boxId>.<exp>.<nonce>" ) )
```

control issues the token (random `nonce`, `exp` at most 30 minutes from now); edge verifies it first with the same key (expiry, signature, boxId), and boxd verifies it again and enforces single use (the same nonce a second time is 401). The web app's takeover page does not call the box directly: it goes through control's `/v1/boxes/{id}/screencast` and `/v1/boxes/{id}/input`, which control relays with the boxToken. The box's own `/_sbx/screen` page is for cases without the app, and for testing.

## 9. Artifact uploads

Screenshots, recordings and `sandbox_get` files are `PUT` by the box to S3 presigned URLs given by control. The box sends `Content-Length` and the `Content-Type` it determines itself (`image/png`, `video/mp4`, `application/gzip`, or by file extension), so control **must not sign Content-Type into the URL**. control decides how long a presigned URL is valid; if an upload fails the box answers 502 with the error string.

## 10. Fixed things on a box

| Item | Value |
|---|---|
| Working directory | `/work` (bound onto instance-store NVMe when present; `/work/.sbx/` holds boxd's own logs, recordings and temporary files) |
| Virtual display | `:99`, 1280×800, `xvfb.service` |
| DNS | `dnsmasq.service`; boxd writes `/etc/sbx/hosts`; containers query it through `172.17.0.1` and the host through `127.0.0.1`; upstream is the VPC resolver `169.254.169.253` |
| Docker | The machine's own `docker.service`, with the compose and buildx plugins; `data-root` on NVMe |
| Tools | git, Node 22, Go 1.25, Python 3, AWS CLI v2 (no credentials; tenants inject their own through secrets), chromium, ffmpeg, xdotool |
| Ports | 9095 API (control only), 80 scene (edge only); the security group is managed by whoever runs the hosts |

---

# boxd 與 control 之間的介面（繁體中文）

這份文件是 control 與 edge 呼叫 boxd（箱子上的常駐程式）的介面說明：開機時的 user-data、箱子向 control 報到與心跳、control 打箱子的 API（exec、檔案、wire、截圖、錄影、接手）、認領的欄位、health 的格式、場景網址、接手 token 與成品上傳。
欄位有變動時先改這份文件，再改程式。託管版用 EC2 開箱子，文件裡的 IMDS、ALB 描述的是託管版的做法。

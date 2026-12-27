# Running ParallelPreview on your own machine

You need Docker (Docker Desktop on Mac and Windows, Docker Engine with Compose on Linux) and a key from your AI
provider.

```sh
git clone https://github.com/parallel-preview/parallelpreview.git
cd parallelpreview
export ANTHROPIC_API_KEY=…   # or OPENAI_API_KEY
docker compose up
```

It prints a link. Open it: the link signs you in, and there is no sign-up. Then point your AI at the server:

```sh
npx -y parallelpreview-mcp install claude-code --server http://localhost:7373   # or codex, cursor, gemini
```

It lists what it will add to that client's settings and asks first. The adapter it adds sends your local files to a box
and brings files back, returns your feedback to the conversation that made the version, and reads what you typed to
Claude Code and Codex on this computer, so your clone learns how you review. A client that only takes a URL can use
`http://localhost:7373/mcp`, without those three.

Nothing connects to ParallelPreview's hosted service. Prompts, screenshots, what your clone learns from and what you say
while reviewing go only to the AI provider whose key you set.

## What runs

| Container | What it does |
|---|---|
| `server` | The app, the API and MCP on `http://localhost:7373`, and the draft renderer. The only published port, on this machine only |
| `boxhost` | Starts a container for every box, through this machine's Docker |
| `db` | Postgres |

Boxes are on a network of their own (`parallelpreview-boxes`). They reach the server and the internet, not the database
or Docker. A box's pages open at `http://<id>-<key>.localhost:7373`; the server forwards them to the box.

Your data is in the `parallelpreview_data` volume (screenshots, recordings, persistent folders, the secrets the server
made on its first start) and the `parallelpreview_db` volume. `docker compose down` keeps both.

`docker compose down` leaves running boxes alone. To remove them and their files too:

```sh
docker rm -f $(docker ps -aq --filter label=parallelpreview.box)
docker volume rm $(docker volume ls -q --filter name=ppbox-)
```

To see the sign-in link again: `docker compose restart server && docker compose logs --tail 10 server`.

## Settings

Set these in your shell or in an `.env` file next to `compose.yaml`.

| Variable | Default | |
|---|---|---|
| `ANTHROPIC_API_KEY`, `OPENAI_API_KEY` | | the model your clone and the AI testers use |
| `OPENAI_API_KEY` | | also turns what you say into text; without it the microphones are hidden |
| `PARALLELPREVIEW_AI_MODEL` | `claude-haiku-5-5`, or `gpt-6.1-terra` with only an OpenAI key | which model |
| `PARALLELPREVIEW_SPEECH_MODEL` | `gpt-transcribe` | which model turns speech into text |
| `ANTHROPIC_BASE_URL`, `OPENAI_BASE_URL` | the provider's own | another server with the same API, structured outputs included |
| `PARALLELPREVIEW_PORT` | 7373 | the port on this machine |
| `PARALLELPREVIEW_SLOTS` | what Docker's CPUs and memory hold, at least 1 | how much room boxes get; a box takes one, or half of one for small work; a slot is 2 CPUs and 4 GB |
| `PARALLELPREVIEW_CASH_SIGN` | `$` | the sign before money offered to testers |
| `PARALLELPREVIEW_URL` | `http://localhost:<port>` | the address people open, when a proxy of yours is in front |
| `PARALLELPREVIEW_BOX_DOMAIN` | `localhost` | the domain box pages open under, when a proxy of yours is in front |

After changing the code: `docker compose up --build`. `smoke/run.sh` then walks a whole piece of work on it, with a
stand-in for the AI provider.

## From your phone, and for other people

Out of the box everything opens on this computer only. To use versions on your phone, and to send them out to people,
put a proxy you run (Caddy, nginx, a tunnel) in front, with two names that lead to it: one for the app, and a wildcard
for box pages, each version on a name of its own.

```sh
export PARALLELPREVIEW_URL=https://preview.example.com
export PARALLELPREVIEW_BOX_DOMAIN=boxes.example.com   # box pages open at https://<id>-<key>.boxes.example.com
docker compose up
```

The proxy sends `preview.example.com` and `*.boxes.example.com` to `http://localhost:7373`, keeps the `Host` header, lets
WebSockets through, and has certificates for both names. Only the link the server prints signs in as you; someone you
send a version to opens that version alone.

## What a box on Docker cannot do

The box host serves the same API as the hosted service's machines, so the server places boxes on it without knowing the
difference.

| | Hosted | On Docker |
|---|---|---|
| Idle boxes | saved to disk and woken later | paused; their memory stays in use |
| A stopped box | kept for 7 days | deleted; persistent folders stay |
| Docker inside a box | yes | no |
| Phone emulators | yes | no |
| Fixed outgoing IP | yes | no |

---

# 在自己的電腦跑平行驗收

需要 Docker（Mac、Windows 用 Docker Desktop，Linux 用 Docker Engine 加 Compose）和一把你自己的 AI 金鑰。

```sh
git clone https://github.com/parallel-preview/parallelpreview.git
cd parallelpreview
export ANTHROPIC_API_KEY=…   # 或 OPENAI_API_KEY
docker compose up
```

啟動後會印出一個連結，打開就登入了，不用註冊。接著把 AI 接上來：

```sh
npx -y parallelpreview-mcp install claude-code --server http://localhost:7373   # 或 codex、cursor、gemini
```

它會先列出要加進設定的東西，問過才加。加進去的本機轉接器負責三件事：把你電腦上的檔案送進箱子、再拿回來；把你的回饋送回做這一版的
那個對話；讀你在這台電腦上打給 Claude Code、Codex 的話，讓驗收分身學你怎麼挑毛病。只能填網址的 AI 工具可以直接用
`http://localhost:7373/mcp`，但就沒有這三件事。

不會連到平行驗收的雲端服務。對話、截圖、分身學的材料、你驗收時說的話，只送到你設定金鑰的那一家 AI。

- 對外只開一個 port，而且只有這台電腦連得到。箱子在自己的網路裡，碰不到資料庫與 Docker。
- 資料在 `parallelpreview_data`、`parallelpreview_db` 兩個 volume，`docker compose down` 不會刪。
- 還在跑的箱子要另外刪：`docker rm -f $(docker ps -aq --filter label=parallelpreview.box)`，箱子裡的檔案再用
  `docker volume rm $(docker volume ls -q --filter name=ppbox-)` 刪。
- 要再看一次登入連結：`docker compose restart server && docker compose logs --tail 10 server`。
- 要在手機上用、要把版本發給別人試，前面放一個你自己的代理（Caddy、nginx、tunnel），把 `preview.example.com` 與
  `*.boxes.example.com` 都轉到 `http://localhost:7373`（保留 `Host`、放行 WebSocket、兩個名字都要有憑證），再設
  `PARALLELPREVIEW_URL=https://preview.example.com`、`PARALLELPREVIEW_BOX_DOMAIN=boxes.example.com`。
- 有 `OPENAI_API_KEY` 才能把說的話變成文字；沒有的話畫面上不會出現麥克風。
- 跟雲端版不同：閒置的箱子是暫停，記憶體還占著；停掉的箱子直接刪，持久資料夾留著；箱子裡沒有 Docker、手機模擬器與固定出口 IP。

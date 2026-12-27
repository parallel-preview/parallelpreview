# ParallelPreview

**You've been cloned.**

We built another you out of the things you yell at your AI. Now it picks apart every version your AI ships.

You have five AIs working. There's one of you. So we made another.

- **Your clone.** As picky as you. It learns what you push back on from what you typed to your AI and from your past
  reports, opens every version, uses it, and marks what you would have marked. Tick the ones to fix. Only those go to
  your AI.
- **You.** Stop writing bug reports. Circle it. Say it.
- **Strangers.** Not brutal enough? Send in strangers: real people with one link, or AI testers. They use it, circle and
  talk too.

You yell. Your AI fixes it: what you send goes back to the AI conversation that made the version, as its next
instruction. Your AI runs on Claude Code, Codex, Cursor or Gemini, several tasks at once, each on a computer of its own.

Creeped out? See everything it learned about you. Delete any of it.

Run all of it on your own machine, with your own AI key. Free and open source.

## Run it

You need Docker, on Mac, Linux or Windows.

```sh
git clone https://github.com/parallel-preview/parallelpreview.git
cd parallelpreview
export ANTHROPIC_API_KEY=…   # or OPENAI_API_KEY
docker compose up
```

Open the link it prints, then connect your AI:

```sh
npx -y parallelpreview-mcp install claude-code --server http://localhost:7373   # or codex, cursor, gemini
```

Ask it to build something and hand it to you with ParallelPreview. [More about running it yourself](docs/self-host.md).

## Only the clone

Have a page running already? Send your clone to it. No server, no account:

```sh
go run github.com/parallel-preview/parallelpreview/cmd/parallelpreview@latest twin http://localhost:3000
```

It learns from what you typed to Claude Code and Codex on this computer, opens the page in your Chrome, uses it, and
lists what you would want changed. `--testers 3` sends three made-up users along. What it learns stays on your
computer; the only calls go to the AI provider whose key you set.

## What's inside

| Path | What it is |
|---|---|
| `twin/` | Your clone and the AI testers |
| `server/` | Versions, feedback, screen drafts and the MCP server |
| `box/`, `dockerhost/` | The computer each task gets, and what runs it on Docker |
| `web/`, `packages/review/` | The app: using a version, circling, talking |
| `drafts/` | Draws screen drafts to circle before anything is built |
| `adapter/` | `parallelpreview-mcp`, the local adapter, and the agent skill |

## Hosted

[parallelpreview.com](https://parallelpreview.com) runs it for you: nothing to install, boxes that sleep and wake, and
real iPhones and Android phones to try your app on.

## License

`twin/`, `server/ai/` and `server/lang/` (the model interface and the languages the clone uses) and `adapter/` are MIT. Everything else is AGPL-3.0.

The images carry the licences of the packages they are built from, in `/app/licenses` (server) and
`/usr/share/doc/parallelpreview/licenses` (box). The fonts and icons the drafts draw with have theirs in `drafts/`, and
the Chinese character tables (OpenCC) in `server/speech/opencc/`.

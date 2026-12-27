# @parallelpreview/web

ParallelPreview's screens: the boxes waiting for you, a box's page where you use the version handed
over, circle what's wrong and talk, and the draft pages. Everything you send from them goes back to the
AI conversation that made the version.

The same screens run in two places:

- **The standalone app** (`app/`): what `parallelpreview serve` serves on its own port. `npm run build`
  puts it in `dist/`, with the MCP Apps page (`dist/mcp-app/takeover.html`) and the script a page under
  review loads (`dist/review-capture.js`).
- **Inside another app**, as a package: the app hands the screens a shell before importing them.

## The shell

The screens never import a design system, a speech pipeline or an i18n instance on their own. They take
them from `src/shell`, which the app fills once with `configureShell(shell)` before it imports any
screen module:

| | |
|---|---|
| `config` | the API's origin, the app's own origin and hosts, the environment name |
| `i18next`, `reactI18next` | the app's i18next and react-i18next; the screens make their own instance from it and follow its language |
| `messages` | optional: strings the app words its own way, by language and key, laid over the screens' own |
| `Button`, `Dialog`, `Switch`, `Tabs`, … | components with shadcn/ui names and props |
| `iconRegistry`, `cn` | icons by name, class name joining |
| `platformRequest`, `requireLogin`, `loginUrl`, … | how the app talks to the server and signs people in |
| `voice` | dictation and reading text off a screen; an app without speech gives the idle one |
| `review` | `@parallelpreview/review`, or the app's own copy of it |

`app/shell.tsx` is the standalone app's shell and the reference for every field.

## Develop

From the repository root:

```sh
npm ci
npm run dev -w @parallelpreview/web      # the app on Vite, /v1 proxied to PP_SERVER (default http://localhost:7373)
npm test -w @parallelpreview/web
npm run typecheck -w @parallelpreview/web
npm run build -w @parallelpreview/web
```

Licensed AGPL-3.0, like the rest of the repository outside `twin/`, `server/ai` and `adapter/`.

---

## 中文說明

平行驗收（ParallelPreview）的畫面：等你看的箱子、箱子頁（進去用交件的版本、圈選、講話）、草稿頁。從這些畫面送出的回饋，會回到做那個版本的 AI 對話。

同一份畫面跑在兩個地方：

- **自己架的 App**（`app/`）：`parallelpreview serve` 直接提供。`npm run build` 打包到 `dist/`，連同 MCP Apps 頁（`dist/mcp-app/takeover.html`）與被驗收的頁面載入的腳本（`dist/review-capture.js`）。
- **裝進別的 App 當套件**：App 先給畫面一個殼（`configureShell`），再 import 畫面。

殼提供設定、i18next 與 react-i18next、App 自己的用字（`messages`，選填，照語言與 key 蓋過畫面原本的字）、元件（shadcn/ui 的名字與 props）、圖示、跟伺服器說話與登入的方式、語音、回饋元件；每一欄的寫法看 `app/shell.tsx`。

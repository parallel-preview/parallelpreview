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

## The product's microphone during "Use it"

| | Microphone | Camera, location |
|---|---|---|
| The product page the person is using | yes, for the origin the handover opened only; another origin gets none | no |
| A product page preloaded and hidden in a browser | no | no |

A browser iframe's permissions are fixed the moment it loads (`frameAllow` in `src/lib/reviewSurface.ts`), so the hidden
preloaded copy loads without the microphone, "Use it" swaps in a copy that has it, and leaving closes that copy. When the
product listens too, the person picks who the speech is for (`src/lib/reviewTalk.ts`): talking to the product (the product
hears, and those transcript lines are sent with `to: "product"` so the AI doesn't act on them) or telling the AI what to
change (the product receives silence and keeps working).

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

進去用時產品能用麥克風：只給人正在用的那一份產品頁，而且只認交件開的那個網域；瀏覽器裡先載好藏著的那份不給，相機、定位一律不給。瀏覽器的 iframe 權限在載入那一刻就定了，所以進去用時換一份有麥克風的，離開就關掉（`src/lib/reviewSurface.ts` 的 `frameAllow`）。產品也在聽時，由人選講的話給誰（`src/lib/reviewTalk.ts`）：跟產品講話（產品聽得到，那幾句逐字稿帶 `to: "product"` 送出，AI 不拿去改），或叫 AI 改產品（產品收到靜音，照常能操作）。

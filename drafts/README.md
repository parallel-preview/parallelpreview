# Draft renderer (drafts/)

The renderer behind ParallelPreview's `sandbox_draft` MCP tool (hand-drawn phone drafts). The AI sends only JSON; the Go side (`drafts.go`) passes it to `render.py`, which checks it and draws one PNG per board. Each phone's screen is a piece of HTML written by the AI: Chromium shoots it, the shot is turned to grayscale, `class="new"` is tinted red, and the result is pasted into a hand-drawn phone frame (see "HTML screens" below). Phone frames, titles, notes and the legend are drawn in a sketch style: jittery hand-drawn lines, three colours (black, gray, red), handwritten lettering (the Iansui font). Each picture also returns the position of every phone (`phones`), which the app uses to page through them one by one.

- **Red = added or changed this time**; **black and gray = unchanged**. The legend is in the top right corner.
- The top left shows the topic and `v<version>`. A note, if given, is written below in red as is, with no "What changed in this version:" prefix (the colour and the legend already say it is new).
- Drafts: each picture (board) has two phones side by side per row; the 3rd phone starts the next row, at most 3 rows, 6 phones. Drafts are mostly viewed on a phone, where three side by side is too many. Red and gray notes go under each phone, and the circle before the title is the board number.
- Desktop windows (Mac, Windows, web): an entry in `phones` with `"desktop": true` and an optional window `title` is drawn as a 1640×1000 landscape window (title bar, three dots at the top left). Its screen is also `html` (CSS 1280×736). The `phones` area follows each entry's own width.
- How many fit on one picture: **a phone is 1 cell, a desktop window 2 cells, a row holds 2 cells, at most 3 rows (6 cells)**. Entries are laid out in `phones` order: phones pair up two per row; a desktop window takes a whole row; a phone left alone before a desktop window takes a row of its own (the right cell stays empty but is used up). So "phone, desktop, phone, desktop" is 4 rows, too many: split it over two boards or put the two phones together. More than 3 rows is exit 2: `spec.boards[0].phones: a board has at most 3 rows: …` (`board_rows` in `render.py`).
- There is no limit on the number of boards in a draft (`boards`), so a whole flow fits in one draft.

## HTML screens

An older format, a list of components (`items`, 20 kinds stacked top to bottom), could only draw list and settings pages: right-aligned chat bubbles, an input bar floating at the bottom, a side panel over the screen, icons and node graphs were impossible, and the AI had to fake them with cards and rows. Instead, each phone is a piece of HTML and the browser does the layout:

```json
{"css": "CSS shared by the whole draft (optional, placed before every screen)",
 "boards": [{"title": "…", "phones": [
   {"html": "<div class=\"new\">…</div>", "notes": [{"text": "…", "new": true}], "unchanged": false},
   {"desktop": true, "title": "Window title", "html": "…"}]}]}
```

- Screen size: a phone is 390×878 CSS px (the frame draws the earpiece and home bar; the screen is the area in between), a desktop 1280×736. `position: fixed` sticks to the screen, so bottom input bars, floating buttons and side panels sliding in from the edge go where they really are.
- Colours don't matter: the whole shot is turned to grayscale, and the area of `class="new"` is tinted red (mid gray and darker becomes fully red, lighter shades fade to white), including everything inside it. `unchanged: true` fades the screen by half and stamps "unchanged" over the middle.
- Base style `draft.css` (placed first in every screen): font Iansui (then Noto Sans TC for missing characters, then Noto Sans CJK SC for Simplified Chinese and Hangul), `muted` gray text, `scribble` gray lines standing in for unimportant text (`style="--lines:3"` sets how many), `img` a crossed image placeholder (`data-caption`), `switch` (add `on`), icons `<i class="ic ic-<name>">` (106 of them, from Lucide, see `LICENSE-lucide.txt`; the tool description lists the names, and `test_render.py` checks that the list matches `draft.css`). An icon `draft.css` doesn't have gets a warning.
- Limits: 30,000 characters per screen, 20,000 for `css`; the Go side caps the whole spec at 4 MiB (its JSON-encoded size), and `render.py` reads at most 5 MiB of input. Content taller (wider) than the screen gets a warning (e.g. `board 1 phone 2: the screen is 1420px tall but the phone shows 878px; the rest is cut off …`), and the rest is cut off as on a real phone.
- The old `items`, `panes` and `tabs` are still accepted and drawn (the tool description no longer mentions them), because older app versions have old-format examples built in; they go once those versions must update. If a phone has both, `html` is used and the rest gets a warning.

### Shooting

`shoot_screens` works board by board. It starts one Chromium (`chromium-headless-shell`, CDP over `--remote-debugging-pipe`), writes each screen to a file (CSP, `draft.css`, the shared `css`, the screen), sets the size and scale (phone 504/390, desktop 1632/1280, so the shot is exactly the area inside the frame), opens it, waits for fonts, measures (content width and height, the areas of `.new`, the text on the screen to check for missing glyphs) and shoots. As soon as a board's screens are shot, that picture is drawn and its shots are released, so memory doesn't grow with the number of boards (shooting 60 desktop windows up front peaked at 604 MB). All screens must be shot within `shot_timeout` (20 seconds plus 1.5 per screen, at most 240 seconds; the Go side allows the whole renderer 300 seconds), otherwise it is an input error asking the AI to draw something simpler.

The screen HTML is written by the AI of any account, and the server holds secrets, so there are four layers of defence:

1. Static checks (`screen_problems`, `css_problems`): no `script`, `iframe`, `object`, `embed`, `link`, `meta`, `base`, `form`, media tags, `on*` events, external URLs (`src`, `href` and `url()` allow only `data:` images and `#` fragments; `<a href>` may be anything but `javascript:`, since it loads nothing), `@import`. All problems are listed at once for the AI to fix.
2. A CSP for every screen: `default-src 'none'; style-src 'unsafe-inline'; img-src data:`. No scripts, no frames, no fonts or external images are loaded.
3. Chromium has no network (`--proxy-server` points at a closed port, `--proxy-bypass-list=<-loopback>`, `--host-resolver-rules=MAP * ~NOTFOUND`) and gets only PATH, HOME, TMPDIR, LANG and FONTCONFIG_FILE in its environment. When the renderer runs as root (as on the server), `setpriv` switches Chromium to nobody, and `--pdeathsig KILL` makes Chromium die when the renderer is killed (a Go-side timeout). `drafts.go` also gives the renderer itself only the environment variables it needs.
4. Time limits. `drafts.go` renders one draft at a time, which fits in the server's 1 GB.

`HtmlScreens` in `test_render.py` starts a real Chromium to check these (not one request from a screen reaches a local HTTP server, scripts don't run, Chromium runs as nobody when the renderer is root, Chromium exits when the renderer gets SIGKILL).

Measured in the server's image limited to 0.5 vCPU / 1 GB: 2 boards × 2 phones in 1.9 seconds, peak memory 159 MB; the largest case, 3 boards × 6 phones, in 4.3 seconds, peak 361 MB. `chromium-headless-shell` and its dependencies grow the image from 1.47 GB to 2.16 GB (uncompressed).

## Usage

```bash
python3 -I drafts/render.py OUTPUT_DIR < input.json
```

| Result | Exit code | Output |
|---|---|---|
| Success | 0 | PNGs in OUTPUT_DIR (`1.png`, `2.png`, …, one per board); one line of JSON on stdout (see below) |
| Bad input | 2 | One line of English on stderr naming the field and the problem, e.g. `spec.boards[0].phones[0].items[0].type: unknown item type "header"`, `topic: is 81 characters long, max is 80`. It is passed back to the AI as is (the Go side drops the leading `spec.`) |
| Other errors (font file missing, output folder not writable) | 1 | One line `internal error: …` on stderr |

On success, stdout:

```json
{"images":[{"file":"1.png","width":1096,"height":3426,"phones":[[4,328,544,1510],[548,328,544,1510],[4,1896,544,1510],[548,1896,544,1510]]}],"missingGlyphs":"","warnings":[]}
```

- `phones`: the area `[x, y, w, h]` of each phone on **that picture**, in pixels from the top left, in the same order as the input `phones` (left, right, then the next row). The area is the cell holding the phone frame and the notes under it, plus 12px all round. Within one picture, every screen of one kind has the same height (each row reaches below the longest notes of that kind on the picture), so the scale doesn't jump when the app pages through the phones. A board with one phone is still two columns wide (the right side empty) and has a single entry in `phones`. The Go side stores them as `[{x,y,w,h}]`.
- `missingGlyphs`: characters none of the three fonts has (e.g. emoji); they are drawn as boxes. If it is not empty, `drafts.go` tells the AI that the renderer lacks the font (it is not a typo), lists the available fonts and asks it to use other characters. Common symbols the font lacks are replaced automatically and don't count as missing: `✓✔→√`, `✕✖✗✘→×`, `➜➔⟶➡→→`, `⭐→★`, `≈→～`, `≤→≦`, `≥→≧`, `☐→□`, `☑☒→■` (only when the font really lacks them).
- `warnings`: things that could be drawn but have a problem, shown to the AI as is, e.g. phone content taller than the screen and cut off at the bottom (the picture shows "⋯ N more below, does not fit"), or small problems in the draft that were fixed (see "Input").
- The same input always produces byte-for-byte identical PNGs (the jitter uses a fixed random seed).

## Dependencies

- Python 3, Pillow 9.4 or later, fontTools 4.38 or later. On Debian bookworm (Python 3.11, Pillow 9.4, fontTools 4.38): `apt-get install -y --no-install-recommends python3 python3-pil python3-fonttools`.
- HTML screens need Chromium. The server's image installs Debian's `chromium-headless-shell` (and runs `/usr/lib/chromium/chromium-headless-shell` directly, since `/usr/bin/chromium-headless-shell` is a sh wrapper that doesn't exec); elsewhere, set the `DRAFT_CHROME` environment variable to the executable. Fonts come from `fonts/` through fontconfig, nothing to install. CJK system fonts named in CSS that the rendering machine doesn't have (PingFang SC, Microsoft YaHei, Hiragino, Source Han Sans, Noto Sans SC…, listed in `FONT_ALIASES` in `render.py`) are all mapped to Noto Sans CJK SC by fontconfig. Without Chromium, an HTML draft is an internal error (exit 1), and the HTML tests in `test_render.py` are skipped.
- Tested on amd64 with Python 3.11: Pillow 9.4.0 with fontTools 4.38.0 (the versions in the server's image), and Pillow 12.3.0 with fontTools 4.66.1; all tests pass. Python 3.9 and 3.13 were tested earlier.
- No numpy or other packages. The whole renderer is the single file `render.py`: the Go side runs it with `python3 -I`, and `-I` doesn't add the script's folder to the import path, so it is not split into modules.
- Speed (4 vCPUs, Pillow 9.4, Python start-up included): an old-format draft of 3 boards × 4 phones takes 0.6 seconds for all three boards. A board holds at most 6 phones; the tests measure 3 boards × 6 phones, under 2 seconds per board.

## Fonts

All three fonts are under the SIL Open Font License 1.1: they may be distributed with software but not sold on their own. Handwritten text on the picture uses Iansui, and characters Iansui lacks (Simplified Chinese, Hangul) use Noto Sans CJK SC. HTML screens use Iansui → Noto Sans TC → Noto Sans CJK SC.

### Iansui (handwriting)

| Item | Details |
|---|---|
| File | `fonts/Iansui-Regular-v1.020.ttf` (unmodified, renamed only to carry the version) |
| Source | GitHub ButTaiwan/iansui release `v1.020` (2025-05-30): https://github.com/ButTaiwan/iansui/releases/download/v1.020/iansui.zip |
| Internal version | The name table says `Version 1.012` (the release tag is v1.020; both are recorded) |
| sha256 | `7f1aa62e9dcbf40d0ce41a5d3f1e5ea602e66c295778ac6fefb6b84d8ed08bd5` (ttf); zip `28d58aef9b7a21c137945a4fd14138d6284a8573c0c1b123f6e5b708423348a6` |
| License | SIL Open Font License 1.1, full text in `fonts/OFL-Iansui.txt`. Copyright 2025 The Iansui Project Authors. No Reserved Font Name |

- HanziPen can't be used (an Apple system font that may not be put on a server).
- Iansui has a single weight. Bold: from 40px up, Pillow's `stroke_width=1`; below 40px `stroke_width=1` blurs the glyphs into a blob, so the same glyph is printed again 1px to the right.
- Iansui's glyphs sit higher than HanziPen's, which the sketch layout was first designed with, so text is moved down by 0.12 × the font size and the original layout positions still work.
- Iansui glyphs have many points and FreeType is slow to redraw them, so glyph masks are cached per character and pasted (Iansui has no kern table, so laying out character by character gives the same positions as Pillow laying out the whole string).

### Noto Sans TC (HTML screens)

| Item | Details |
|---|---|
| File | `fonts/NotoSansTC-Regular.ttf` (unmodified; the static TrueType build from Google Fonts) |
| Internal version | The name table says `Version 2.004-H2` (`2.004;ADBO;NotoSansTC-Regular;ADOBE`), 20,745 glyphs |
| sha256 | `8ebcf1408f46dad3b568b7fc839e00151d1e79565828463f9102bfadba928173` |
| License | SIL Open Font License 1.1, full text in `fonts/OFL-NotoSansTC.txt`. Copyright 2014-2021 Adobe (http://www.adobe.com/), Reserved Font Name 'Source' (the font is unmodified and distributed under its original name, which is fine) |

- Only the Regular weight is used. In HTML screens it is the first fallback for characters Iansui lacks (e.g. it has every Vietnamese toned letter).

### Noto Sans CJK SC (Simplified Chinese, Hangul; fallback)

| Item | Details |
|---|---|
| File | `fonts/NotoSansCJKsc-Regular.otf` (unmodified) |
| Source | GitHub notofonts/noto-cjk release `Sans2.004`: https://github.com/notofonts/noto-cjk/releases/download/Sans2.004/08_NotoSansCJKsc.zip |
| Internal version | The name table says `Version 2.004`, family `Noto Sans CJK SC`, 44,810 glyphs (Simplified and Traditional Chinese, kana, Hangul) |
| sha256 | `2c76254f6fc379fddfce0a7e84fb5385bb135d3e399294f6eeb6680d0365b74b` (otf); zip `a927e56f53bd6c3b920bc139c0b94aa36c7d9ad0cf009b159437a1a003581140` |
| License | SIL Open Font License 1.1, full text in `fonts/OFL-NotoSansCJK.txt` (the LICENSE from the zip) |

- Without it, drafts with Simplified Chinese came out largely as boxes (neither Iansui nor Noto Sans TC has Simplified glyphs), and naming PingFang SC or Microsoft YaHei in CSS did not help.
- HTML screens: the font order in `draft.css` is Iansui → Noto Sans TC → Noto Sans CJK SC; fontconfig maps the system font names CSS often uses to it (`FONT_ALIASES`).
- Handwritten text on the picture (titles, notes, items): characters Iansui lacks are drawn with it one by one, aligned to the baseline by the difference between the two fonts' ascents.
- It is 16 MB, but only the characters used are read (FreeType loads glyphs on demand), so pictures that don't need it are unaffected.

### Icons

The `.ic-*` icons in `draft.css` come from lucide-static 0.468.0 (https://lucide.dev), under the ISC License; the portions from Feather are MIT. See `LICENSE-lucide.txt`.

## Fixed text on the picture (same language as the AI's text)

The fixed text (legend, "unchanged" stamp, overflow hint) doesn't follow the account language but the text the AI wrote on the picture (`picture_lang`), so an all-English draft doesn't get a Chinese legend just because the account is set to Traditional Chinese (or to nothing):

1. First the descriptions meant for people: `topic`, `note`, each board's `title`, the `notes` under the phones.
2. If those don't tell, the text on the screens (item text, HTML screen text; the item kind `type` doesn't count).
3. Only if nothing tells (digits and symbols only), the input `lang` (the Go side passes the account language).

How it is counted: Han characters, kana, Hangul syllables and Latin words (accented letters included). One Han character (one Hangul syllable) weighs as much as one English word (CJK text often contains English words such as ETF or App, English rarely contains Han characters). If Han + kana + Hangul is at least the number of English words, it is CJK: Korean if Hangul syllables are at least Han + kana (Chinese and Japanese don't use Hangul, Korean sometimes uses Han characters), then Japanese if kana make up at least 10% (Japanese has at least 10% kana even when most of it is Han characters; "・" is also a separator in Chinese and doesn't count as kana), otherwise Traditional Chinese. If there are none, Latin words decide: Vietnamese if there are letters only Vietnamese has (ư ơ đ ă ĩ ũ and toned letters such as ạ ể ữ) and at least 30% of the words carry diacritics (one or two Vietnamese words inside English, or French é à, don't count), otherwise English.

| Where | zh-Hant (default) | en | ja | ko | vi |
|---|---|---|---|---|---|
| Legend line 1 | 紅字＝這次加的或改的 | Red = new or changed | 赤字＝今回追加・変更したもの | 빨간 글자 = 이번에 추가·변경 | Đỏ = mới hoặc đã sửa |
| Legend line 2 | 黑字、灰字＝原樣 | Black / gray = as it is | 黒字・グレー＝変更なし | 검은 글자·회색 = 변경 없음 | Đen / xám = giữ nguyên |
| `unchanged` stamp | 原樣 | UNCHANGED | 変更なし | 변경 없음 | GIỮ NGUYÊN |
| Phone content overflows | ⋯ 下面還有 N 項，手機放不下 | ⋯ N more below, does not fit | ⋯ 下にあと N 件、入りきりません | ⋯ 아래에 N개 더, 화면에 안 들어가요 | ⋯ còn N mục bên dưới, không vừa |

- The stamp's box has a fixed size; text that doesn't fit is shrunk (English UNCHANGED and Vietnamese GIỮ NGUYÊN are).
- Every character of these texts can be drawn (the tests check Iansui with fontTools, including all hiragana and katakana; Iansui has no Hangul, which is borrowed character by character from Noto Sans CJK SC; Iansui lacks some Vietnamese toned letters, 88 such as ạ ế ữ ư ơ đ, which are borrowed the same way).
- Input text is normalised to NFC first: a decomposed accent (e + U+0302 + U+0301) becomes one character (ế) before drawing, since the fonts have the precomposed characters.
- `warnings` and the error messages on stderr are always in English, whatever `lang` is.
- Line breaking: English and Vietnamese break at words (an accented letter belongs to the same word as the letters around it; a title word that doesn't fit is shrunk first rather than split), and Japanese small kana, the long vowel mark "ー" and "・" never start a line. Punctuation that doesn't fit at the end of a line still goes on that line (one or two characters past the width), except in a draft's header and the notes under phones: the margins at the picture edge and between phones are narrow, so the punctuation moves to the next line together with the word before it and the text stays within the width (`wrap(..., hang=False)`).

## Input

```json
{"lang":"en","topic":"Class page redesign","version":3,"note":"Book button back at the top right","spec":{…}}
```

| Field | Type | Required | Limit | Description |
|---|---|---|---|---|
| `topic` | string | required | 80 characters | Name of the design, written at the top left |
| `version` | integer | optional, default 1 | 1–9999 | Version number, written as `v3` (the Go side numbers versions itself; the AI doesn't need to fill it in) |
| `note` | string | optional | 300 characters | What changed in this version, written as is in red under the title with no prefix; `\n` breaks lines |
| `lang` | `"zh-Hant"` / `"en"` / `"ja"` / `"ko"` / `"vi"` | optional, default `"zh-Hant"` | | Language of the fixed text when the AI's text on the picture doesn't tell (the Go side passes the account language; the AI doesn't need to fill it in; see "Fixed text on the picture"); other values are exit 2. The AI's content is drawn as is, not translated |
| `spec` | object | required | | See "spec (phone drafts)" below (the server stores it as is) |

General rules:

- Extra or misspelled fields are always errors (never silently ignored), and the message lists the allowed fields.
- String limits count characters (one Chinese character is 1). An empty optional string is the same as not giving it.
- `new` is always `true` / `false`, default `false`; `true` = added or changed this time, drawn in red. A card's `new` applies to everything inside it.
- Tabs, control characters and zero-width characters are removed from strings; only fields marked "line breaks" keep `\n`, elsewhere it becomes a space.
- The whole input is at most 5 MiB (`MAX_INPUT_BYTES` in `render.py`).

### spec (phone drafts)

```json
{"css":"…","boards":[{"title":"…","phones":[{"html":"…","notes":[{"text":"…","new":true}]}]}]}
```

**spec**

| Field | Type | Required | Limit | Description |
|---|---|---|---|---|
| `boards` | array | required | 1 or more, no upper limit | Each board is drawn as one PNG |
| `css` | string | optional | 20,000 characters | Shared style placed before every HTML screen; checked like CSS inside a screen (no `@import`, no external `url()`) |

**board**

| Field | Type | Required | Limit | Description |
|---|---|---|---|---|
| `title` | string | required | 80 characters | Title of the picture, automatically prefixed with a circled board number |
| `phones` | array | required | 1–6 (a desktop window is 2 cells, at most 3 rows) | Two phones per row, left and right, the 3rd starts the next row; a desktop window takes a row of its own |

**phone (HTML screen; this is what the tool description documents)**

| Field | Type | Required | Limit | Description |
|---|---|---|---|---|
| `html` | string | required | 30,000 characters | The screen's HTML (may contain `<style>`, no `<html>`, `<head>` or `<body>`), see "HTML screens" above |
| `desktop` | boolean | optional | | `true` = desktop window (1280×736), takes a whole row |
| `title` | string | optional | 60 characters | Desktop windows only: the text in the title bar |
| `unchanged` | boolean | optional | | `true` = this page doesn't change: the screen is faded by half and stamped "unchanged" |
| `notes` | array | optional | 8 | Same as `notes` in the old format below |

**phone (old format: list of components, still accepted during the transition)**

| Field | Type | Required | Limit | Description |
|---|---|---|---|---|
| `items` | array | optional | 60 (120 in total including those inside cards) | Screen content, top to bottom, see the table below |
| `tabs` | array of strings | optional | 2–5, 20 characters each | Bottom tab bar; not drawn if left out |
| `tab` | string | optional | | The current bottom tab, must be one of `tabs` |
| `badges` | object | optional | values 4 characters | Red badge numbers on bottom tabs, e.g. `{"Inbox":"5"}`; keys must be in `tabs` |
| `newTabs` | array of strings | optional | | Bottom tabs added this time (drawn red), must be in `tabs` |
| `unchanged` | boolean | optional | | `true` = this page doesn't change this time: after the content, the rest is filled with gray scribbles and an "unchanged" stamp |
| `notes` | array | optional | 8 | Notes under the phone, each `{"text":"… (150 characters)","new":true}`; `new` gives a red dot and red text, otherwise gray |

The phone screen has a fixed size (520 × 1240). Content that doesn't fit is cut after the last component that fits, the bottom shows "⋯ N more below, does not fit", and `warnings` reports it; nothing is drawn outside the frame. Long text wraps automatically; single-line components such as buttons, segments, tabs and dropdowns shrink their text first and cut it with "…" only if it still doesn't fit.

Phone positions on the picture follow a fixed layout. The picture's side edges (`EDGE`, 16px) and the gap between the two phones (`PGAP`, 24px) are as narrow as possible: in the app the two phones are viewed side by side, so less margin means bigger phones (the two phones take 95% of the picture width). The picture is two phones wide (16 + 520 + 24 + 520 + 16 = 1096), or a desktop window wide if there is one (16 + 1640 + 16 = 1672), with the two phone columns centred. In a row, the left phone's frame has its top left at x = (picture width − 1064) ÷ 2 and the right one 544 further; the first row starts 30px below the header, and each next row 80px (`ROW_GAP`) below the bottom of the previous row's cells. A row's cell bottom = the screen bottom + the longest notes of that kind of screen on the picture (at least 40px without notes); note text stays within the phone's width. The output `phones` is each frame plus 12px all round (`PHONE_PAD`; the areas of the left and right phones touch but don't overlap), reaching down to the bottom of that row's cells.

**items**: every component has `type` (required) and `new` (optional). Indexes (`primary`, `selected`) start at 0, 0 = the first.

| type | Fields (＊ required) | Limits | Drawn as |
|---|---|---|---|
| `title` | `text`＊, `back`, `gear` | 80 / 20 / 16 characters | Big bold page title. `back`: a line above reading "‹ back to"; `gear`: a gear on the right with a word (e.g. Settings, Compose) |
| `sub` | `text`＊ (line breaks) | 300 characters | Small gray description |
| `label` | `text`＊, `badge` | 80 / 4 characters | Small bold gray heading (section name), optionally followed by a number badge |
| `line` | `text`＊, `right`, `tag`, `bold` | 120 / 30 / 16 characters | One line of text; `right` gray text on the right (e.g. Sent, v1), `tag` a boxed tag after the text, `bold` bold |
| `row` | `text`＊, `sub`, `right`, `badge`, `tag`, `chevron`, `image`, `button` | 120 / 160 / 30 / 4 / 16 / — / 12 characters | A list row: large text, gray text below, gray text on the right, a bottom rule. `chevron:true` draws a chevron on the right, only for rows that open another page; it is not drawn otherwise (most rows open no page, and a chevron would suggest a deeper level). `image:true` draws a rounded-square thumbnail on the left (like an app icon), with the text vertically centred on it; with a thumbnail or button `sub` is a single line, cut with "…". `button` draws a pill button on the right (Get, Open, a price); with a button the right gray text and the chevron are not drawn (if both `right` and `button` are given, `right` is dropped with a warning). Modelled on an App Store list cell |
| `para` | `text`＊ (line breaks), `bold` | 300 characters | A paragraph of body text |
| `buttons` | `items`＊, `primary` | 1–4 buttons, 20 characters each; `primary` 0–3 | A row of equal-width buttons; `primary` is the index of the filled one (0 = first), all outlined if left out |
| `tabs` | `items`＊, `selected` (default 0) | 2–6, 20 characters each | In-page sub-tabs (text + underline); the selected one is bold and underlined |
| `segment` | `items`＊, `selected` (default 0) | 2–5, 20 characters each | Segmented control (outlined pill); the selected one is filled |
| `chips` | `items`＊, `selected` | 1–12, 20 characters each | A row of small rounded tags (filters), wrapping when they don't fit; the `selected` one is filled, all outlined if left out |
| `dropdown` | `text`＊ | 80 characters | Dropdown (outline + triangle on the right) |
| `field` | `label`＊, `value`＊ | 12 / 300 characters | A small gray label on the left and a tappable value on the right (with a chevron), e.g. Link, Post to |
| `input` | `label`, `text` | 40 / 80 characters | Input box; `label` above the box, `text` the gray text inside (a hint or a filled-in value) |
| `checkbox` | `text`＊, `checked` | 120 characters | Checkbox with text |
| `picture` | `height` (default 200), `caption` | 40–800 px / 80 characters | Image placeholder (box with diagonals) with a small gray caption below |
| `scribble` | `lines` (default 3) | 1–20 lines | Gray scribbles standing in for unimportant text (the drafting rule: only important things get words) |
| `card` | `items` | Same as a phone's items, nested at most 3 levels | A card: a hand-drawn outline holding other components |
| `grid` | `items`, `columns` (default 3) | Same as a phone's items, at most 3 levels counting cards; `columns` 2–4 | Grid: left to right, a new row every `columns` cells, each cell drawn as its own component (a three-per-row app list, a row of screenshots, a full desktop store page) |
| `gap` | `size` (default 24) | 0–300 px | Empty space |
| `divider` | | | A faint gray divider line |

## Minimal example

```bash
echo '{"topic":"Sign-in page","spec":{"boards":[{"title":"Sign in","phones":[{"html":"<div style=\"padding:24px\"><h2>Sign in</h2><input class=\"new\" placeholder=\"you@example.com\" style=\"width:100%;padding:10px\"><button style=\"margin-top:16px;width:100%;padding:12px\">Sign in</button></div>","notes":[{"text":"The email field is new","new":true}]}]}]}}' \
  | python3 -I drafts/render.py /tmp/out
```

## Examples

`examples/` holds complete inputs for a sample product, a yoga class booking app:

| Input | Contents |
|---|---|
| `examples/draft.json` | HTML screens: one board with two phones and one board with a desktop class page, Traditional Chinese |
| `examples/draft_items.json` | The same scenario in the old format (component lists), two boards |
| `examples/draft_en.json` | The outer board of the same scenario, `"lang":"en"` |
| `examples/draft_ja.json` | The outer board of the same scenario, `"lang":"ja"` |
| `examples/draft_ko.json` | The outer board of the same scenario, `"lang":"ko"` |
| `examples/draft_vi.json` | The outer board of the same scenario, `"lang":"vi"` |

To draw them all (from the repository root), which writes the PNGs to `drafts/examples/out/<name>/1.png`, `2.png`, …:

```bash
for k in draft draft_items draft_en draft_ja draft_ko draft_vi; do python3 -I drafts/render.py drafts/examples/out/$k < drafts/examples/$k.json; done
```

## Tests

```bash
python3 drafts/test_render.py        # or: cd drafts && python3 -m unittest
```

HTML screens: `HtmlChecks` needs no Chromium and checks that the static checks list everything that is not allowed at once, and that the language is judged from the text on the screen (not tags or styles). `HtmlScreens` starts a real Chromium (skipped if there is none) and checks that `new` is tinted red and the rest gray, `position: fixed` sticks to the bottom, `unchanged` fades, the shared css and desktop windows work, overflow and unknown icons give warnings, missing glyphs are reported, Simplified Chinese and Hangul are drawn and CSS naming PingFang SC or Microsoft YaHei shoots the same as Noto Sans CJK SC, `data:` images and `#` fragments work, a screen can neither reach the network nor run scripts, Chromium runs as nobody when the renderer is root, Chromium ends when the renderer is killed, a timeout is an input error, and the example draws within 10 seconds. `ToolDescription` checks that the screen sizes, icon list and length limits in the tool description (`../internal/mcp/designs.go`) match the renderer.

Every test runs `render.py` in a real subprocess (as the Go side does): every example; the `phones` of every picture (count, two per row, the 3rd starting the next row, no overlap, covering the phone frame, inside the picture, the same height within a picture, no cut-off text below the last row, drawn with 2, 3, 5 and 6 phones); desktop windows taking a row and the 3-row limit; en / ja / ko / vi drafts (with the stamp and overflow hint) without missing glyphs; the fixed text complete in all five languages and drawable with the fonts; the overflow hint fitting on one line; no lang being the same as zh-Hant; every component type; overflow cutting; long text at every length limit; inputs at the size limit (under 2 seconds per picture); missing glyph reports and symbol replacement (checked against Iansui; Simplified Chinese and Hangul drawn with Noto Sans CJK and not missing, borrowed glyphs on the same baseline as Iansui's); identical output for identical input; bad input (broken JSON, non-UTF-8, unsupported lang, unknown fields, unknown components, out-of-range indexes, wrong types, count and length limits) must exit 2 with one line on stderr naming the field path.

## 繁體中文

這是 ParallelPreview 的 `sandbox_draft` 工具用的草稿繪圖器：AI 給一份 JSON，`render.py` 檢查後把每張 board 畫成一張手繪風格的 PNG。每支手機（或桌面視窗）的畫面是一段 HTML，用 Chromium 拍下來轉成灰階，`class="new"` 的部分染紅，紅色表示這次加的或改的，黑灰表示原樣。

需要 Python 3、Pillow 與 fontTools；HTML 畫面另外要 Chromium（`chromium-headless-shell`，或用環境變數 `DRAFT_CHROME` 指定執行檔）。字型在 `fonts/`（SIL Open Font License 1.1），圖示取自 Lucide（見 `LICENSE-lucide.txt`）。

執行方式：`python3 -I drafts/render.py 輸出資料夾 < 輸入.json`；成功時 exit 0、stdout 印一行 JSON，輸入有錯時 exit 2、stderr 印一行英文錯誤。範例在 `examples/`，用上面「Examples」那段指令會把 PNG 畫到 `drafts/examples/out/`。

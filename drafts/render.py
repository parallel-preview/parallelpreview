#!/usr/bin/env python3
"""ParallelPreview's draft renderer: draws the JSON an AI sends as PNG phone drafts.

Usage: python3 render.py OUTPUT_DIR < input.json
  Success: PNGs are written to OUTPUT_DIR (1.png, 2.png, ...), and stdout gets one line of JSON:
        {"images":[{"file":"1.png","width":W,"height":H,"phones":[[x,y,w,h],…]}],"missingGlyphs":"…","warnings":[…]}
        phones is the area of each phone plus the notes under it, on that picture.
  Bad input: exit 2, one line of English on stderr (passed back to the AI as is; it names the field).
  Other errors: exit 1, one line on stderr.

Each phone's screen is a piece of HTML written by the AI (plus the css shared by the whole draft). Chromium shoots it,
the shot is turned to grayscale with class="new" tinted red (shoot_screens), and it is pasted into a hand-drawn phone
frame. Phone frames, titles, notes and the legend are drawn in a sketch style: jittery hand-drawn lines, three colours
(black, gray, red), handwritten lettering (the Iansui font). The old format (items, a list of components) is still
accepted and drawn, and goes away after a transition period.
Red = added or changed this time, black/gray = unchanged. The fields are described in README.md in this folder.
The fixed text on the picture (legend, "unchanged" stamp, overflow hint) is in the same language as the text the AI
wrote on the picture (zh-Hant, en, ja, ko, vi; see picture_lang); the input lang (the account's language) is used only
when that cannot be told.
Depends only on Pillow and fontTools (must run on Debian bookworm's Pillow 9.4 and fontTools 4.38); HTML screens also
need Chromium (the server's image installs chromium-headless-shell; elsewhere set DRAFT_CHROME). The program is this
one file so the Go side can run it directly with python3 -I;
draft.css in this folder is the base style of HTML screens, and fonts/ holds the fonts.
"""
import base64
import fcntl
import io
import json
import math
import os
import random
import re
import select
import shutil
import signal
import sys
import tempfile
import time
import unicodedata
from html.parser import HTMLParser
from xml.sax.saxutils import escape as xml_escape

from PIL import Image, ImageDraw, ImageFont, ImageOps
from fontTools.ttLib import TTFont

HERE = os.path.dirname(os.path.abspath(__file__))
FONT_PATH = os.path.join(HERE, 'fonts', 'Iansui-Regular-v1.020.ttf')         # drafts (handwriting)
CLEAN_FONT_PATH = os.path.join(HERE, 'fonts', 'NotoSansTC-Regular.ttf')       # characters Iansui lacks, in HTML screens (font order of draft.css)
# full CJK set (Simplified, Traditional, Japanese, Korean; 44,810 glyphs): last resort for characters neither font
# above has (without it, Simplified Chinese came out as boxes)
CJK_FONT_PATH = os.path.join(HERE, 'fonts', 'NotoSansCJKsc-Regular.otf')

INK, GRAY, LIGHT, RED, WHITE = (40, 40, 40), (140, 140, 140), (210, 210, 210), (214, 58, 58), (255, 255, 255)
LIGHT_RED = (240, 175, 175)   # light red for new scribbles and image placeholders

MAX_INPUT_BYTES = 5 << 20   # the Go side caps the whole spec at 4 MiB (designSpecMax); this leaves room for topic and note

# Fixed text on the picture, in the same language as the text the AI wrote on it (picture_lang). Keep English short;
# the "unchanged" stamp shrinks its text when it does not fit.
# The legend must be at most 418px wide to fit in the top right corner of the narrowest draft (two columns, 1096 wide):
# 'Red = new or changed this version' was 470px and got pushed below the note, so "this version" was dropped.
# The note is drawn as is, with no "What changed in this version:" prefix: red already means changed, the legend says so.
LANGS = ('zh-Hant', 'en', 'ja', 'ko', 'vi')
TEXT = {
    'zh-Hant': {
        'legend_new': '紅字＝這次加的或改的',
        'legend_same': '黑字、灰字＝原樣',
        'stamp': '原樣',
        'more': '⋯ 下面還有 {n} 項，手機放不下',
    },
    'en': {
        'legend_new': 'Red = new or changed',
        'legend_same': 'Black / gray = as it is',
        'stamp': 'UNCHANGED',
        'more': '⋯ {n} more below, does not fit',
    },
    'ja': {
        'legend_new': '赤字＝今回追加・変更したもの',
        'legend_same': '黒字・グレー＝変更なし',
        'stamp': '変更なし',
        'more': '⋯ 下にあと {n} 件、入りきりません',
    },
    'ko': {
        'legend_new': '빨간 글자 = 이번에 추가·변경',
        'legend_same': '검은 글자·회색 = 변경 없음',
        'stamp': '변경 없음',
        'more': '⋯ 아래에 {n}개 더, 화면에 안 들어가요',
    },
    'vi': {
        'legend_new': 'Đỏ = mới hoặc đã sửa',
        'legend_same': 'Đen / xám = giữ nguyên',
        'stamp': 'GIỮ NGUYÊN',
        'more': '⋯ còn {n} mục bên dưới, không vừa',
    },
}
TX = dict(TEXT['zh-Hant'])  # the current picture's language (L is a field-kind constant, don't reuse the name)


def set_lang(lang):
    TX.clear()
    TX.update(TEXT[lang])


_KANA = re.compile(r'[\u3041-\u309f\u30a1-\u30fa\u30fc-\u30ff\u31f0-\u31ff\uff66-\uff9f]')  # "・" is not counted: Chinese uses it as a separator too
_HAN = re.compile(r'[\u3400-\u4dbf\u4e00-\u9fff\uf900-\ufaff]')
_HANGUL = re.compile(r'[\uac00-\ud7a3\u1100-\u11ff\u3130-\u318f]')
# Latin letters together with accented ones (Vietnamese and French à é ư ạ ế, and combining marks) form one word
_LATIN = 'A-Za-z\u00c0-\u00d6\u00d8-\u00f6\u00f8-\u024f\u0300-\u036f\u1e00-\u1eff'
_WORD = re.compile('[%s]+' % _LATIN)
# letters only Vietnamese uses: đ ă ơ ư ĩ ũ and the Vietnamese toned letters of Latin Extended Additional (ạ ế ữ ỳ…)
_VI = re.compile(r'[\u0102\u0103\u0110\u0111\u0128\u0129\u0168\u0169\u01a0\u01a1\u01af\u01b0\u1ea0-\u1ef9]')


def text_lang(texts):
    """Which language these texts are in (zh-Hant, en, ja, ko, vi); None when there are only digits and symbols.
    One Han character (one Hangul syllable) weighs as much as one English word: CJK text often contains English words
    (ETF, App), English text rarely contains Han characters.
    At least as many Hangul syllables as Han characters and kana means Korean (Chinese and Japanese don't use Hangul,
    Korean sometimes uses Han characters);
    then kana: Japanese has at least 10% kana even when it is mostly Han characters; Chinese almost never uses kana.
    Latin words: Vietnamese when there are letters only Vietnamese has (ư ơ đ ạ ể…) and at least 30% of the words carry
    diacritics (most Vietnamese sentences have them on more than half the words; one or two Vietnamese words in English,
    or French é à, don't count); otherwise English."""
    s = unicodedata.normalize('NFC', ' '.join(texts))
    kana, han, hangul, words = len(_KANA.findall(s)), len(_HAN.findall(s)), len(_HANGUL.findall(s)), len(_WORD.findall(s))
    if kana + han + hangul and kana + han + hangul >= words:
        if hangul >= kana + han:
            return 'ko'
        return 'ja' if kana * 10 >= kana + han else 'zh-Hant'
    if not words:
        return None
    marked = sum(1 for w in _WORD.findall(s) if not w.isascii())
    return 'vi' if _VI.search(s) and marked * 10 >= words * 3 else 'en'


def spec_texts(v):
    """Every piece of text in the spec that is drawn on the picture (the item kind, type, is not drawn and does not
    count; an HTML screen counts its text, not its tags and styles, html and css)."""
    if isinstance(v, str):
        yield v
    elif isinstance(v, dict):
        for k, x in v.items():
            if k not in ('type', 'html', 'css'):
                yield from spec_texts(x)
    elif isinstance(v, (list, tuple)):
        for x in v:
            yield from spec_texts(x)


def picture_lang(doc):
    """Which language the fixed text on the picture uses: the same as the text the AI wrote on it (otherwise an
    all-English draft gets a Chinese legend).
    First the descriptions meant for people (topic, note, each board's title, the notes under the phones), then the
    text on the screens, and only when neither tells, the input lang (the Go side passes the account's language)."""
    notes = [doc['topic'], doc['note']]
    for board in doc['spec']['boards']:
        notes.append(board['title'])
        notes += [t for ph in board['phones'] for t, _ in ph['notes']]
    return text_lang(notes) or text_lang(spec_texts(doc['spec'])) or doc['lang']


def legend():
    return [(TX['legend_new'], RED), (TX['legend_same'], GRAY)]

RNG = random.Random(11)


class InputError(Exception):
    """Bad input: the message goes to the AI as is, so it must say which field is wrong."""


# ======================================================================
# Fonts
# ======================================================================

_font_cache = {}
CMAP = set()
MISSING = set()
WARNINGS = []
FALLBACK = set()        # characters the picture's font lacks, drawn with Noto Sans CJK instead (code points of CJK_FONT_PATH)

# common symbols the font lacks → ones it has (replaced only when the font really lacks them)
SUBST = {
    '✓': '√', '✔': '√', '✅': '√', '☑': '■', '☒': '■', '☐': '□',
    '✕': '×', '✖': '×', '✗': '×', '✘': '×', '❌': '×',
    '➜': '→', '➔': '→', '⟶': '→', '➡': '→', '⇢': '→', '⬅': '←', '⬆': '↑', '⬇': '↓',
    '⭐': '★', '≈': '～', '≤': '≦', '≥': '≧',
}
# characters not drawn: zero-width characters, emoji variation selectors
_DROP = {'​', '‌', '‍', '⁠', '﻿', '︎', '️'}


_cmaps = {}


def font_cmap(path):
    """Which characters this font file has (a set of code points, read once and remembered)."""
    c = _cmaps.get(path)
    if c is None:
        if not os.path.exists(path):
            raise RuntimeError('font file not found: ' + path)
        tt = TTFont(path, lazy=True)
        try:
            c = set(tt.getBestCmap().keys())
        finally:
            tt.close()
        _cmaps[path] = c
    return c


def load_font():
    """Read which characters the draft font (Iansui) has: missing glyphs and symbol replacement are checked against it;
    characters Noto Sans CJK has are drawn, and only those neither has count as missing."""
    CMAP.clear()
    CMAP.update(font_cmap(FONT_PATH))
    FALLBACK.clear()
    FALLBACK.update(font_cmap(CJK_FONT_PATH))


def F(size):
    size = int(round(size))
    f = _font_cache.get(size)
    if f is None:
        layout = getattr(getattr(ImageFont, 'Layout', None), 'BASIC', None)
        if layout is None:
            layout = ImageFont.LAYOUT_BASIC
        f = ImageFont.truetype(FONT_PATH, size, layout_engine=layout)
        _font_cache[size] = f
    return f


_cjk_font_cache = {}


def KF(size):
    """Noto Sans CJK: draws the characters Iansui lacks, e.g. Simplified Chinese, Hangul."""
    size = int(round(size))
    f = _cjk_font_cache.get(size)
    if f is None:
        layout = getattr(getattr(ImageFont, 'Layout', None), 'BASIC', None)
        if layout is None:
            layout = ImageFont.LAYOUT_BASIC
        f = ImageFont.truetype(CJK_FONT_PATH, size, layout_engine=layout)
        _cjk_font_cache[size] = f
    return f


def use_cjk(ch):
    """Handwritten draft text: characters Iansui lacks but Noto Sans CJK has are drawn with Noto Sans CJK."""
    o = ord(ch)
    return o not in font_cmap(FONT_PATH) and o in font_cmap(CJK_FONT_PATH)


def cjk_dy(size):
    """How many px to move Noto Sans CJK glyphs down to share Iansui's baseline (Pillow draws down from the font's
    ascender, and the two fonts' ascenders differ)."""
    return F(size).getmetrics()[0] - KF(size).getmetrics()[0]


def clean(s, multiline=False):
    """Tidy one piece of input text: replace control characters and symbols the font lacks, record characters that
    are really missing.
    Normalise to NFC first: decomposed accents (e + U+0302 + U+0301) become one character (ế); the fonts have the
    precomposed characters, not the combining marks (such as U+0309)."""
    s = unicodedata.normalize('NFC', s)
    s = s.replace('\r\n', '\n').replace('\r', '\n').replace('\t', ' ')
    out = []
    for ch in s:
        if ch == '\n':
            out.append('\n' if multiline else ' ')
            continue
        if ch in _DROP or (ord(ch) < 32) or (0x7f <= ord(ch) < 0xa0):
            continue
        if ch.isspace():
            out.append(' ' if ch != '　' else ch)
            continue
        if ord(ch) not in CMAP:
            rep = SUBST.get(ch)
            if rep and all(ord(c) in CMAP for c in rep):
                ch = rep
            elif ord(ch) not in FALLBACK:   # characters Noto Sans CJK has are drawn (Simplified Chinese, Hangul); only those neither has are missing
                MISSING.add(ch)
        out.append(ch)
    return ''.join(out)


_adv = {}      # (char, size) → advance width
_glyph = {}    # (char, size, stroke) → (mask, x offset, y offset); None for blank characters


def adv(ch, size):
    k = (ch, size)
    a = _adv.get(k)
    if a is None:
        a = _adv[k] = (KF(size) if use_cjk(ch) else F(size)).getlength(ch)
    return a


def glyph(ch, size, stroke):
    """Grayscale mask of one character (drawn once and remembered). Iansui glyphs have many points and FreeType is
    slow to redraw them: having Pillow draw whole strings takes several seconds for a big table; with a per-character
    cache the same picture is several times faster."""
    k = (ch, size, stroke)
    if k in _glyph:
        return _glyph[k]
    pad = 4 + stroke
    m = Image.new('L', (int(size * 2.2) + 2 * pad, int(size * 1.7) + 2 * pad), 0)
    if use_cjk(ch):
        ImageDraw.Draw(m).text((pad, pad + cjk_dy(size)), ch, font=KF(size), fill=255, stroke_width=stroke, stroke_fill=255)
    else:
        ImageDraw.Draw(m).text((pad, pad), ch, font=F(size), fill=255, stroke_width=stroke, stroke_fill=255)
    bb = m.getbbox()
    g = None if bb is None else (m.crop(bb), bb[0] - pad, bb[1] - pad)
    _glyph[k] = g
    return g


def tl(t, size, bold=False):
    """Text width (Iansui has no kern table, so the sum per character equals what Pillow measures for the string)."""
    if not t:
        return 0
    size = int(round(size))
    return sum(adv(ch, size) for ch in t) + (bold_extra(size) if bold else 0)


def bold_extra(size):
    return 2 if size >= 40 else 1


def txt(d, xy, t, size=28, col=INK, bold=False):
    """Write text, return its width. y follows the layout first made for the HanziPen font, whose glyphs sit a
    little lower than Iansui's, so everything is moved down.

    Bold: Iansui has only one weight. stroke_width=1 below 30px blurs the glyphs into a blob,
    so small text is printed a second time 1px to the right; Pillow's stroke_width is used only from 40px up.
    """
    if not t:
        return 0
    size = int(round(size))
    x = xy[0]
    y = int(round(xy[1] + size * 0.12))
    stroke = 1 if (bold and size >= 40) else 0
    twice = bold and not stroke
    for ch in t:
        g = glyph(ch, size, stroke)
        if g is not None:
            m, ox, oy = g
            xi = int(round(x)) + ox
            d.bitmap((xi, y + oy), m, fill=col)
            if twice:
                d.bitmap((xi + 1, y + oy), m, fill=col)
        x += adv(ch, size)
    return tl(t, size, bold)


def fit(t, size, maxw, bold=False):
    """Cut a line that does not fit and add "…"."""
    if tl(t, size, bold) <= maxw:
        return t
    while t and tl(t + '…', size, bold) > maxw:
        t = t[:-1]
    return (t.rstrip() + '…') if t else '…'


NO_START = set('，。、；：」）！？』,.;:!?)]}…‧・ーぁぃぅぇぉっゃゅょゎァィゥェォッャュョヮヵヶ')
NO_END = set('「（『([{')
_TOKEN = re.compile(r'[' + _LATIN + r'0-9%:./\-_@#&+=?~\'",;!()\[\]{}<>*$^|\\]+|\s+|.')


def wrap(t, size, maxw, bold=False, hang=True):
    """Word wrap: runs of Latin letters and digits are not split (only per character when too long), and punctuation
    never starts a line. Manual \\n line breaks are kept.
    hang: punctuation that does not fit at the end of a line hangs there anyway, one or two characters past maxw; with
    False it moves to the next line together with the word before it (if the whole line is one word, its last character
    goes along), staying within maxw: the edges of a draft and the gaps between phones are narrow, and text past them
    would be cut off by the edge or run into the next phone's notes."""
    maxw = max(maxw, size * 2)

    def measure(s):
        return tl(s, size, bold)
    lines = []
    for para in t.split('\n'):
        lines.extend(_wrap_one(para, maxw, measure, hang))
    return lines or ['']


def _wrap_one(t, maxw, measure, hang=True):
    toks = []
    for tk in _TOKEN.findall(t):
        if len(tk) > 1 and not tk.isspace() and measure(tk) > maxw:
            toks.extend(tk)       # too-long Latin/digit runs are split per character
        else:
            toks.append(tk)
    lines, cur = [], ''
    brk = 0     # where in cur the line's last word (with any opening bracket before it) starts: with hang=False the line breaks here
    for tk in toks:
        over = cur and measure(cur + tk) > maxw and not tk.isspace()
        cut = 0
        if over and tk in NO_START and not hang:
            # punctuation does not fit and must not hang: carry the last word to the next line; if the whole line is one word,
            # or carrying it is still too wide, carry only its last character
            cut = brk
            if not cur[:cut].strip() or measure(cur[cut:] + tk) > maxw:
                cut = len(cur) - 1
                while cut > 0 and (cur[cut] in NO_START or cur[cut].isspace() or cur[cut - 1] in NO_END):
                    cut -= 1
            if not cur[:cut].strip():
                cut = 0     # nothing to split (the line is a single character): hang it at the end after all
        if over and tk not in NO_START:
            carry = ''
            while len(cur) > 1 and cur[-1] in NO_END:
                carry, cur = cur[-1] + carry, cur[:-1]
            lines.append(cur.rstrip())
            cur = carry + tk
            brk = 0
        elif cut:
            lines.append(cur[:cut].rstrip())
            cur = cur[cut:] + tk
            brk = 0
        elif not cur and tk.isspace():
            continue
        else:
            if tk not in NO_START and not tk.isspace():
                brk = len(cur)
                while brk and cur[brk - 1] in NO_END:
                    brk -= 1
            cur += tk
    if cur.strip():
        lines.append(cur.rstrip())
    return lines or ['']


# ======================================================================
# Hand-drawn lines and shapes
# ======================================================================

def rline(d, a, b, col=INK, w=3, j=1.6):
    (x0, y0), (x1, y1) = a, b
    L = math.hypot(x1 - x0, y1 - y0) or 1
    n = max(2, int(L / 45))
    nx, ny = -(y1 - y0) / L, (x1 - x0) / L
    pts = []
    for i in range(n + 1):
        t = i / n
        o = RNG.uniform(-j, j) if 0 < i < n else RNG.uniform(-j, j) * 0.4
        pts.append((x0 + (x1 - x0) * t + nx * o, y0 + (y1 - y0) * t + ny * o))
    d.line(pts, fill=col, width=w, joint='curve')


def rrect(d, x0, y0, x1, y1, col=INK, w=3, ov=5):
    rline(d, (x0 - ov, y0), (x1 + RNG.uniform(0, ov), y0), col, w)
    rline(d, (x1, y0 - ov), (x1, y1 + RNG.uniform(0, ov)), col, w)
    rline(d, (x1 + ov, y1), (x0 - RNG.uniform(0, ov), y1), col, w)
    rline(d, (x0, y1 + ov), (x0, y0 - RNG.uniform(0, ov)), col, w)


def chev(d, x, y, col=GRAY, left=False, s=11):
    k = -1 if left else 1
    rline(d, (x, y - s), (x + s * k, y), col, 3, 0.3)
    rline(d, (x + s * k, y), (x, y + s), col, 3, 0.3)


def tri(d, x, y, col=INK, s=16):
    d.polygon([(x, y), (x + s, y), (x + s / 2, y + s * 0.7)], fill=col)


def badge(d, cx, cy, n, col=RED):
    """Filled circle (a pill for longer text) with white text."""
    w = max(32, tl(n, 22, True) + 16)
    d.rounded_rectangle((cx - w / 2, cy - 16, cx + w / 2, cy + 16), radius=16, fill=col)
    txt(d, (cx - tl(n, 22, True) / 2, cy - 15), n, 22, WHITE, True)
    return w


def tagbox(d, x, y, t, col=RED, size=22):
    w = tl(t, size) + 16
    d.rounded_rectangle((x, y, x + w, y + size + 12), radius=8, outline=col, width=2)
    txt(d, (x + 8, y + 3), t, size, col)
    return w


def gear(d, cx, cy, col=RED, r=15):
    d.ellipse((cx - r, cy - r, cx + r, cy + r), outline=col, width=3)
    d.ellipse((cx - 5, cy - 5, cx + 5, cy + 5), outline=col, width=2)
    for k in range(8):
        a = math.radians(k * 45 + 10)
        rline(d, (cx + r * math.cos(a), cy + r * math.sin(a)),
              (cx + (r + 8) * math.cos(a), cy + (r + 8) * math.sin(a)), col, 5, 0.2)


def checkmark(d, x, y, on, col=INK):
    rrect(d, x, y, x + 30, y + 30, col, 3, 2)
    if on:
        rline(d, (x + 6, y + 16), (x + 13, y + 24), col, 4, 0.2)
        rline(d, (x + 13, y + 24), (x + 27, y + 4), col, 4, 0.2)


def notes_height(items, width, size=26):
    """How tall notes_block would be (without drawing)."""
    return sum(len(wrap(t, size, width - 26, hang=False)) * (size + 8) + 12 for t, _ in items)


def notes_block(d, x, y, items, width, size=26):
    """Notes under a phone: a dot and text, red = added or changed this time, gray = unchanged. The text stays within
    the phone's width (the next phone is only PGAP away)."""
    for t, col in items:
        d.ellipse((x + 2, y + size / 2 - 3 + 4, x + 12, y + size / 2 + 7 + 4), fill=col)
        for ln in wrap(t, size, width - 26, hang=False):
            txt(d, (x + 24, y), ln, size, col)
            y += size + 8
        y += 12
    return y


# ======================================================================
# Draft header (hand-drawn style)
# ======================================================================

def legend_size(legend):
    return max(tl(t, 28) for t, _ in legend) + 40, 44 * len(legend)


def draw_legend(d, x, y, legend):
    for i, (t, c) in enumerate(legend):
        d.rectangle((x, y + 8 + 44 * i, x + 26, y + 34 + 44 * i), fill=c)
        txt(d, (x + 40, y + 2 + 44 * i), t, 28, c)


def draw_header(d, W, big_title, num, topic, version, note, legend):
    """Top left: the big title (with a circled number on drafts), topic + v<n>, note (what changed in this version,
    drawn as is in red); top right: the legend. Returns the y of the header's bottom.
    Only EDGE is left on each side, and wrapped text never goes past it (hang=False)."""
    lw, lh = legend_size(legend)
    lx = W - EDGE - lw
    x0 = EDGE + 86 if num else EDGE
    side = lx - 40 - x0 >= 480          # the title still fits with the legend on the right
    tw = (lx - 40 - x0) if side else (W - EDGE - x0)
    if side:
        draw_legend(d, lx, 36, legend)
    if num:
        d.ellipse((EDGE - 2, 34, EDGE + 64, 100), outline=INK, width=4)
        nw = tl(num, 44, True)
        txt(d, (EDGE + 31 - nw / 2, 34), num, 44, INK, True)
    y = 36
    vt = 'v%d' % version
    if num:
        for ln in wrap(big_title, 52, tw, True, hang=False):
            txt(d, (x0, y), ln, 52, INK, True)
            y += 66
        # topic + version: one size smaller, under the title
        lines = wrap(topic, 30, tw - tl(vt, 26) - 40, hang=False)
        for i, ln in enumerate(lines):
            w = txt(d, (x0, y + 6), ln, 30, INK)
            if i == len(lines) - 1:
                tagbox(d, x0 + w + 14, y + 8, vt, INK, 26)
            y += 46
    else:
        lines = wrap(big_title, 52, tw - tl(vt, 30) - 40, True, hang=False)
        for i, ln in enumerate(lines):
            w = txt(d, (x0, y), ln, 52, INK, True)
            if i == len(lines) - 1:
                tagbox(d, x0 + w + 18, y + 16, vt, INK, 30)
            y += 66
    if note:
        y += 6
        nx0 = EDGE
        avail = (lx - 40 - nx0) if (side and y < 36 + lh + 10) else (W - EDGE - nx0)
        for ln in wrap(note, 28, avail, hang=False):
            txt(d, (nx0, y), ln, 28, RED)
            y += 40
    if not side:
        y += 10
        draw_legend(d, EDGE, y, legend)
        y += lh
    return max(y, 36 + lh if side else y) + 10


# ======================================================================
# Input checks
# ======================================================================

def jtype(v):
    if v is None:
        return 'null'
    if isinstance(v, bool):
        return 'boolean'
    if isinstance(v, (int, float)):
        return 'number'
    if isinstance(v, str):
        return 'string'
    if isinstance(v, list):
        return 'array'
    if isinstance(v, dict):
        return 'object'
    return type(v).__name__


# Draft content (parse_draft): small problems are fixed and drawn anyway (unknown fields dropped, too-long text cut),
# each noted in warnings; other errors don't stop at the first one: the whole draft is checked and all of them listed
# at once, so the AI fixes everything in one go (otherwise a draft can be rejected again and again, one error at a time).
# The top-level topic and note still stop at the first error: topic identifies the design and must not be cut.
LENIENT = [False]
ERRORS = []
MAX_REPORTED_ERRORS = 20


class _Skip(Exception):
    """Draft check: this one (an item, a phone, a board's field) is wrong and already recorded in ERRORS; skip it and
    check the next."""


def fail(path, msg):
    if LENIENT[0]:
        ERRORS.append('%s: %s' % (path, msg))
        raise _Skip()
    raise InputError('%s: %s' % (path, msg))


def warn_fixed(path, msg):
    """Draft: note a small problem that was fixed (the path drops spec. as errors do)."""
    WARNINGS.append('%s: %s' % (path[len('spec.'):] if path.startswith('spec.') else path, msg))


def cut(v, maxlen, path):
    """Draft: cut too-long text to the limit (the last character becomes …) and note it."""
    warn_fixed(path, 'was %d characters long, cut to %d' % (len(v), maxlen))
    return v[:maxlen - 1] + '…'


def lenient_read(read, fallback):
    """Draft: read one field; if it is wrong (already in ERRORS), use fallback and go on checking other fields."""
    try:
        return read()
    except _Skip:
        return fallback


def kp(path, key):
    """Field path: top-level fields are just the name (topic), nested ones read like spec.boards[0].title."""
    return ('%s.%s' % (path, key)) if path else key


def need_obj(v, path):
    if not isinstance(v, dict):
        fail(path, 'must be an object, got %s' % jtype(v))
    return v


def only_keys(obj, path, allowed, warn=True):
    """Unknown fields: in a draft they are removed and noted (with warn=False the caller notes them) and the removed
    fields are returned; otherwise they are an error."""
    dropped = {}
    for k in list(obj):
        if k not in allowed:
            if LENIENT[0]:
                dropped[k] = obj.pop(k)
                if warn:
                    warn_fixed(path, 'ignored unknown field "%s" (allowed: %s)' % (k, ', '.join(allowed)))
                continue
            fail(path, 'unknown field "%s" (allowed: %s)' % (k, ', '.join(allowed)))
    return dropped


def get_str(obj, key, path, maxlen, required=False, multiline=False):
    p = kp(path, key)
    v = obj.get(key)
    if v is None:
        if required:
            fail(p, 'is required (string)')
        return ''
    if not isinstance(v, str):
        fail(p, 'must be a string, got %s' % jtype(v))
    n = len(v)
    if n > maxlen:
        if not LENIENT[0]:
            fail(p, 'is %d characters long, max is %d' % (n, maxlen))
        v = cut(v, maxlen, p)
    v = clean(v, multiline).strip()
    if required and not v:
        fail(p, 'must not be empty')
    return v


def get_bool(obj, key, path, default=False):
    v = obj.get(key)
    if v is None:
        return default
    if not isinstance(v, bool):
        fail(kp(path, key), 'must be true or false, got %s' % jtype(v))
    return v


def get_int(obj, key, path, lo, hi, default=None, required=False):
    p = kp(path, key)
    v = obj.get(key)
    if v is None:
        if required:
            fail(p, 'is required (integer)')
        return default
    if isinstance(v, bool) or not isinstance(v, (int, float)) or (isinstance(v, float) and not v.is_integer()):
        fail(p, 'must be an integer, got %s' % (jtype(v) if not isinstance(v, float) else repr(v)))
    v = int(v)
    if v < lo or v > hi:
        fail(p, 'is %d, must be between %d and %d' % (v, lo, hi))
    return v


def get_list(obj, key, path, lo, hi, required=False):
    p = kp(path, key)
    v = obj.get(key)
    if v is None:
        if required and lo > 0:
            fail(p, 'is required (array)')
        v = []
    if not isinstance(v, list):
        fail(p, 'must be an array, got %s' % jtype(v))
    if hi is not None and len(v) > hi:
        fail(p, 'has %d entries, max is %d' % (len(v), hi))
    if len(v) < lo:
        fail(p, 'needs at least %d %s, got %d' % (lo, 'entry' if lo == 1 else 'entries', len(v)))
    return v


def get_strlist(obj, key, path, lo, hi, maxlen, required=False):
    raw = get_list(obj, key, path, lo, hi, required)
    out = []
    for i, v in enumerate(raw):
        p = '%s[%d]' % (kp(path, key), i)
        if not isinstance(v, str):
            fail(p, 'must be a string, got %s' % jtype(v))
        if len(v) > maxlen:
            if not LENIENT[0]:
                fail(p, 'is %d characters long, max is %d' % (len(v), maxlen))
            v = cut(v, maxlen, p)
        v = clean(v).strip()
        if not v:
            fail(p, 'must not be empty')
        out.append(v)
    return out


def check_index(it, key, items, path):
    v = it.get(key)
    if v is not None and v >= len(items):
        fail(kp(path, key), 'is %d but there are only %d items (0 = first)' % (v, len(items)))


# ---------- Draft items ----------

# Each item type: field → (kind, parameters…). Every type also has 'type' and 'new'.
S, T, B, I, L = 'str', 'text', 'bool', 'int', 'strlist'
ITEM_FIELDS = {
    'title':    {'text': (S, 80, True), 'back': (S, 20), 'gear': (S, 16)},
    'sub':      {'text': (T, 300, True)},
    'label':    {'text': (S, 80, True), 'badge': (S, 4)},
    'line':     {'text': (S, 120, True), 'right': (S, 30), 'tag': (S, 16), 'bold': (B,)},
    'row':      {'text': (S, 120, True), 'sub': (S, 160), 'right': (S, 30), 'badge': (S, 4), 'tag': (S, 16),
                 'chevron': (B,), 'image': (B,), 'button': (S, 12)},
    'para':     {'text': (T, 300, True), 'bold': (B,)},
    'buttons':  {'items': (L, 1, 4, 20, True), 'primary': (I, 0, 3)},
    'tabs':     {'items': (L, 2, 6, 20, True), 'selected': (I, 0, 5, 0)},
    'segment':  {'items': (L, 2, 5, 20, True), 'selected': (I, 0, 4, 0)},
    'chips':    {'items': (L, 1, 12, 20, True), 'selected': (I, 0, 11)},
    'dropdown': {'text': (S, 80, True)},
    'field':    {'label': (S, 12, True), 'value': (S, 300, True)},
    'input':    {'label': (S, 40), 'text': (S, 80)},
    'checkbox': {'text': (S, 120, True), 'checked': (B,)},
    'picture':  {'height': (I, 40, 800, 200), 'caption': (S, 80)},
    'scribble': {'lines': (I, 1, 20, 3)},
    'card':     {'items': ('items',)},
    'grid':     {'columns': (I, 2, 4, 3), 'items': ('items',)},
    'gap':      {'size': (I, 0, 300, 24)},
    'divider':  {},
}
MAX_ITEMS = 60          # max items in one items array
MAX_ITEMS_PHONE = 120   # max items in one phone (counting those inside cards)
MAX_CARD_DEPTH = 3


def parse_items(raw_list, path, depth, counter):
    out = []
    for i, raw in enumerate(raw_list):
        # draft: if this item is wrong (already recorded), skip it and check the next
        try:
            out.append(parse_item(raw, '%s[%d]' % (path, i), depth, counter))
        except _Skip:
            pass
    return out


def parse_item(raw, p, depth, counter):
    it = need_obj(raw, p)
    typ = it.get('type')
    if typ is None:
        fail(p + '.type', 'is required (one of: %s)' % ', '.join(ITEM_FIELDS))
    if not isinstance(typ, str) or typ not in ITEM_FIELDS:
        fail(p + '.type', 'unknown item type %s (allowed: %s)' % (json.dumps(typ, ensure_ascii=False),
                                                                   ', '.join(ITEM_FIELDS)))
    fields = ITEM_FIELDS[typ]
    allowed = ['type', 'new'] + list(fields)
    dropped = only_keys(it, p, allowed, warn=False)
    # a required text is missing but an unknown field with text was given (e.g. a sub item written as
    # {"type": "sub", "sub": "…"}): use that field as this one
    for k, spec in fields.items():
        required = spec[0] in (S, T) and len(spec) > 2 and spec[2] is True or spec[0] == L and len(spec) > 4 and spec[4] is True
        if it.get(k) is not None or not required:
            continue
        for dk, dv in dropped.items():
            fits = (isinstance(dv, str) and dv.strip()) if spec[0] != L else (
                isinstance(dv, list) and dv and all(isinstance(x, str) for x in dv))
            if fits:
                it[k] = dropped.pop(dk)
                warn_fixed(p, 'used unknown field "%s" as "%s"' % (dk, k))
                break
    for dk in dropped:
        warn_fixed(p, 'ignored unknown field "%s" (allowed: %s)' % (dk, ', '.join(allowed)))
    counter[0] += 1
    if counter[0] > MAX_ITEMS_PHONE:
        if counter[0] == MAX_ITEMS_PHONE + 1:
            fail(p, 'too many items in one phone (max %d, counting items inside cards)' % MAX_ITEMS_PHONE)
        raise _Skip()   # items over the limit in one phone are reported once
    o = {'type': typ, 'new': get_bool(it, 'new', p)}
    for k, spec in fields.items():
        kind = spec[0]
        if kind == S:
            o[k] = get_str(it, k, p, spec[1], len(spec) > 2 and spec[2])
        elif kind == T:
            o[k] = get_str(it, k, p, spec[1], len(spec) > 2 and spec[2], multiline=True)
        elif kind == B:
            o[k] = get_bool(it, k, p, spec[1] if len(spec) > 1 else False)
        elif kind == I:
            o[k] = get_int(it, k, p, spec[1], spec[2], spec[3] if len(spec) > 3 else None)
        elif kind == L:
            o[k] = get_strlist(it, k, p, spec[1], spec[2], spec[3], len(spec) > 4 and spec[4])
        elif kind == 'items':
            if depth >= MAX_CARD_DEPTH:
                fail(p, 'cards and grids can be nested at most %d levels deep' % MAX_CARD_DEPTH)
            o[k] = parse_items(get_list(it, k, p, 0, MAX_ITEMS), p + '.items', depth + 1, counter)
    for k in ('primary', 'selected'):
        if k in fields:
            check_index(o, k, o['items'], p)
    # a row's right side fits only one thing: with a button, the gray right text and the chevron are not drawn
    if typ == 'row' and o['button'] and o['right']:
        warn_fixed(p + '.right', 'ignored because "button" is set (the button takes the right side)')
        o['right'] = ''
    return o


CSS = ['']   # the shared css read by parse_draft_boards (parse_draft puts it in the returned spec)


def parse_draft(spec):
    LENIENT[0] = True
    del ERRORS[:]
    CSS[0] = ''
    try:
        boards = parse_draft_boards(spec)
    except _Skip:
        boards = []
    finally:
        LENIENT[0] = False
    if len(ERRORS) == 1:
        raise InputError(ERRORS[0])
    if ERRORS:
        shown = [e[len('spec.'):] if e.startswith('spec.') else e for e in ERRORS[:MAX_REPORTED_ERRORS]]
        more = len(ERRORS) - len(shown)
        raise InputError('%d problems; fix them all, then call again: %s%s' % (
            len(ERRORS), '; '.join('(%d) %s' % (i + 1, e) for i, e in enumerate(shown)),
            '; and %d more' % more if more else ''))
    return {'boards': boards, 'css': CSS[0]}


MAX_BOARD_ROWS = 3   # at most 3 rows per picture: two phones or one desktop window per row (drafts are mostly viewed on a phone,
# three side by side is too many)


def board_rows(phones):
    """The rows of a picture, each a list of indexes into phones: phones go two side by side, the 3rd starts the next
    row; a desktop window takes a whole row, and a phone left alone before it takes a row of its own (right side empty).
    A phone is 1 cell, a desktop 2, a row holds 2 cells, at most 3 rows (6 cells)."""
    rows, cur = [], []
    for i, ph in enumerate(phones):
        if ph['desktop']:
            if cur:
                rows.append(cur)
                cur = []
            rows.append([i])
        else:
            cur.append(i)
            if len(cur) == 2:
                rows.append(cur)
                cur = []
    if cur:
        rows.append(cur)
    return rows


def parse_draft_boards(spec):
    sp = 'spec'
    only_keys(spec, sp, ['boards', 'css'])
    CSS[0] = lenient_read(lambda: parse_css(spec, sp), '')
    boards = []
    # no limit on the number of boards: one draft holds a whole flow (a cap of 3 boards would split a 27-step flow
    # into three drafts)
    for bi, rb in enumerate(get_list(spec, 'boards', sp, 1, None, True)):
        bp = '%s.boards[%d]' % (sp, bi)
        try:
            rb = need_obj(rb, bp)
        except _Skip:
            continue
        only_keys(rb, bp, ['title', 'phones'])
        board = {'title': lenient_read(lambda: get_str(rb, 'title', bp, 80, True), ''), 'phones': []}
        for pi, rp in enumerate(lenient_read(lambda: get_list(rb, 'phones', bp, 1, 6, True), [])):
            try:
                board['phones'].append(parse_phone(rp, '%s.phones[%d]' % (bp, pi)))
            except _Skip:
                pass
        if len(board_rows(board['phones'])) > MAX_BOARD_ROWS:
            lenient_read(lambda: fail(bp + '.phones', 'a board has at most %d rows: two phones side by side, or one desktop window, per row '
                                      '(a phone alone before a desktop window takes a row); put the rest on another board'
                                      % MAX_BOARD_ROWS), None)
        boards.append(board)
    return boards


def parse_phone(rp, pp):
    rp = need_obj(rp, pp)
    if rp.get('html') is not None:
        return parse_html_phone(rp, pp)
    # old format: item lists (items, panes); the tool description no longer mentions it, but older app versions still
    # have examples of it built in
    only_keys(rp, pp, ['tabs', 'tab', 'badges', 'newTabs', 'unchanged', 'items', 'notes', 'desktop', 'title', 'panes'])
    ph = {'tabs': [], 'tab': '', 'badges': {}, 'newTabs': [], 'unchanged': False,
          'desktop': lenient_read(lambda: get_bool(rp, 'desktop', pp), False), 'title': '', 'panes': []}
    if ph['desktop']:
        parse_desktop(rp, pp, ph)
    else:
        if rp.get('panes') is not None:
            lenient_read(lambda: fail(pp + '.panes', 'only a desktop window has panes: add "desktop": true, or give the phone "items"'), None)
        if rp.get('title') is not None:
            lenient_read(lambda: fail(pp + '.title', 'only a desktop window has a title: put a phone heading in items as {"type": "title"}'), None)
        try:
            parse_phone_tabs(rp, pp, ph)
        except _Skip:
            pass
        ph['items'] = parse_items(lenient_read(lambda: get_list(rp, 'items', pp, 0, MAX_ITEMS), []), pp + '.items', 0, [0])
    ph['notes'] = parse_notes(rp, pp)
    return ph


def parse_notes(rp, pp):
    """Notes under a phone: [(text, is_new)]."""
    notes = []
    for ni, rn in enumerate(lenient_read(lambda: get_list(rp, 'notes', pp, 0, 8), [])):
        np_ = '%s.notes[%d]' % (pp, ni)
        try:
            rn = need_obj(rn, np_)
            only_keys(rn, np_, ['text', 'new'])
            notes.append((get_str(rn, 'text', np_, 150, True), get_bool(rn, 'new', np_)))
        except _Skip:
            pass
    return notes


def parse_desktop(rp, pp, ph):
    """Desktop window (Mac, Windows, web): a title bar and a few panes side by side, left to right, each a list of items
    (the same items as phones)."""
    for k in ('tabs', 'tab', 'badges', 'newTabs', 'items'):
        if rp.get(k) is not None:
            lenient_read(lambda: fail('%s.%s' % (pp, k), 'a desktop window has no %s: put the screen in "panes"'
                                      % ('bottom tab bar' if k != 'items' else 'items of its own')), None)
    ph['title'] = lenient_read(lambda: get_str(rp, 'title', pp, 60), '')
    ph['unchanged'] = lenient_read(lambda: get_bool(rp, 'unchanged', pp), False)
    counter = [0]
    for ki, rk in enumerate(lenient_read(lambda: get_list(rp, 'panes', pp, 1, 4, True), [])):
        kp_ = '%s.panes[%d]' % (pp, ki)
        try:
            rk = need_obj(rk, kp_)
            only_keys(rk, kp_, ['items', 'width', 'unchanged'])
            ph['panes'].append({
                'width': lenient_read(lambda: get_int(rk, 'width', kp_, 1, 4, 1), 1),
                'unchanged': lenient_read(lambda: get_bool(rk, 'unchanged', kp_), False),
                'items': parse_items(lenient_read(lambda: get_list(rk, 'items', kp_, 0, MAX_ITEMS), []), kp_ + '.items', 0, counter),
            })
        except _Skip:
            pass


def parse_phone_tabs(rp, pp, ph):
    """Bottom tabs, current tab, badges, new tabs, unchanged: they refer to each other, so the first error stops here
    (items are still checked)."""
    ph['tabs'] = get_strlist(rp, 'tabs', pp, 0, 5, 20)
    if len(ph['tabs']) == 1:
        fail(pp + '.tabs', 'needs at least 2 tabs (or leave it out for no bottom tab bar)')
    ph['tab'] = get_str(rp, 'tab', pp, 20)
    if ph['tab'] and ph['tab'] not in ph['tabs']:
        fail(pp + '.tab', '"%s" is not one of tabs %s' % (ph['tab'], json.dumps(ph['tabs'], ensure_ascii=False)))
    badges = rp.get('badges') or {}
    need_obj(badges, pp + '.badges')
    for k, v in badges.items():
        kp = '%s.badges.%s' % (pp, k)
        k2 = clean(k).strip()
        if k2 not in ph['tabs']:
            fail(kp, 'badge key must be one of tabs %s' % json.dumps(ph['tabs'], ensure_ascii=False))
        if not isinstance(v, str) or not v.strip():
            fail(kp, 'must be a short non-empty string (max 4 characters), e.g. "5"')
        if len(v) > 4:
            v = cut(v, 4, kp)
        ph['badges'][k2] = clean(v).strip()
    ph['newTabs'] = get_strlist(rp, 'newTabs', pp, 0, 5, 20)
    for t in ph['newTabs']:
        if t not in ph['tabs']:
            fail(pp + '.newTabs', '"%s" is not one of tabs %s' % (t, json.dumps(ph['tabs'], ensure_ascii=False)))
    ph['unchanged'] = get_bool(rp, 'unchanged', pp)


def parse_input(raw):
    try:
        doc = json.loads(raw)
    except ValueError as e:
        raise InputError('input is not valid JSON: %s' % e)
    need_obj(doc, 'input')
    only_keys(doc, 'input', ['topic', 'version', 'note', 'lang', 'spec'])
    # missing glyphs are checked against the fonts this picture really uses (topic and note too), so load the fonts first
    load_font()
    lang = doc.get('lang')
    if lang is None:
        lang = 'zh-Hant'
    if lang not in LANGS:
        fail('lang', 'must be one of %s, got %s' % (', '.join('"%s"' % l for l in LANGS), json.dumps(lang, ensure_ascii=False)))
    out = {
        'lang': lang,
        'topic': get_str(doc, 'topic', '', 80, True),
        'version': get_int(doc, 'version', '', 1, 9999, 1),
        'note': get_str(doc, 'note', '', 300, multiline=True),
    }
    spec = doc.get('spec')
    if spec is None:
        fail('spec', 'is required (object)')
    need_obj(spec, 'spec')
    out['spec'] = parse_draft(spec)
    return out


# ======================================================================
# Drafts: phones
# ======================================================================

PW, PH = 520, 1240      # phone width and height
# The picture's side edges and the gap between phones are as narrow as possible: in the app the phones are viewed
# two side by side, so less margin means bigger phones (edges of 60 and a gap of 90 gave each phone only 41.6% of the
# picture width; now 47.4%)
EDGE = 16               # left/right edge of the picture (header, phones and desktop windows start here)
PGAP = 24               # between phones (left and right)
ROW_GAP = 80            # between rows: from below the previous row's lowest notes to the next row's frames
TAB_H = 128             # bottom tab bar height
DW, DH = 1640, 1000     # desktop window width and height (over three times a phone's width, landscape)
DESK_BAR = 56           # desktop window title bar height


class Phone:
    """A phone's content is first drawn on its own layer (coordinates from the phone's top left), then cropped into the
    phone frame, so nothing is ever drawn outside the frame."""

    def __init__(self, has_tabs):
        self.im = Image.new('RGB', (PW, PH), WHITE)
        self.d = ImageDraw.Draw(self.im)
        self.cx0, self.cx1 = 34, PW - 34
        self.y = 64
        self.clip = (PH - TAB_H - 10) if has_tabs else (PH - 56)
        self.top = 64
        self._cards = []

    @property
    def W(self):
        return self.cx1 - self.cx0


class Pane(Phone):
    """One pane of a desktop window: the same items as a phone, drawn on its own layer (sized to the pane), then cropped
    into the pane."""

    def __init__(self, w, h):
        self.im = Image.new('RGB', (w, h), WHITE)
        self.d = ImageDraw.Draw(self.im)
        self.cx0, self.cx1 = 26, w - 26
        self.y = 22
        self.clip = h - 26
        self.top = 22
        self._cards = []


def colors(new):
    """Returns (main colour, secondary colour): all red for new; black and gray for unchanged."""
    return (RED, RED) if new else (INK, GRAY)


def it_title(p, it, new):
    d = p.d
    col, sub = colors(new)
    if it['back']:
        chev(d, p.cx0 + 10, p.y + 16, col, left=True)
        txt(d, (p.cx0 + 26, p.y), fit(it['back'], 26, p.W - 30), 26, sub)
        p.y += 44
    gw = 0
    g = it['gear']
    if g:
        g = fit(g, 26, p.W * 0.4)
        gw = tl(g, 26) + 64
    y0 = p.y
    # English words are not split: if the longest word doesn't fit, shrink first (down to 30px), split only if it still doesn't
    size = 44
    longest = max([tk for tk in _TOKEN.findall(it['text']) if not tk.isspace()] or [''], key=lambda tk: tl(tk, 44, True))
    while size > 30 and tl(longest, size, True) > p.W - gw:
        size -= 2
    for ln in wrap(it['text'], size, p.W - gw, True):
        txt(d, (p.cx0, p.y + (44 - size) * 0.5), ln, size, col, True)
        p.y += size + 14
    if g:
        gx = p.cx1 - 20
        gear(d, gx, y0 + 28, col)
        txt(d, (gx - 34 - tl(g, 26), y0 + 12), g, 26, col)
    p.y += 14


def it_sub(p, it, new):
    _, sub = colors(new)
    for ln in wrap(it['text'], 25, p.W):
        txt(p.d, (p.cx0, p.y), ln, 25, sub)
        p.y += 35
    p.y += 6


def it_label(p, it, new):
    col, sub = colors(new)
    p.y += 10
    bw = 0
    if it['badge']:
        bw = max(32, tl(it['badge'], 22, True) + 16) + 20
    t = fit(it['text'], 25, p.W - bw, True)
    w = txt(p.d, (p.cx0, p.y), t, 25, sub, True)
    if it['badge']:
        badge(p.d, p.cx0 + w + 12 + (bw - 20) / 2, p.y + 16, it['badge'], col)
    p.y += 44


def right_column(p, right, size, maxfrac=0.45):
    """Small text on the right: wraps within the right side when too long. Returns (lines, width)."""
    if not right:
        return [], 0
    lines = wrap(right, size, p.W * maxfrac)
    return lines, max(tl(ln, size) for ln in lines)



def it_line(p, it, new):
    d = p.d
    col, sub = colors(new)
    size = 28
    rl, rw = right_column(p, it['right'], 24)
    avail = p.W - (rw + 16 if rw else 0)
    lines = wrap(it['text'], size, avail, it['bold'])
    y0 = p.y
    for i, ln in enumerate(lines):
        txt(d, (p.cx0, y0 + i * (size + 10)), ln, size, col, it['bold'])
    ly = y0 + (len(lines) - 1) * (size + 10)
    if it['tag']:
        t = fit(it['tag'], 22, avail - 16)
        tw = tl(t, 22) + 16
        last = tl(lines[-1], size, it['bold'])
        if last + 10 + tw <= avail:
            tagbox(d, p.cx0 + last + 10, ly + 4, t, sub)
        else:
            ly += size + 10
            tagbox(d, p.cx0, ly + 4, t, sub)
    for i, ln in enumerate(rl):
        txt(d, (p.cx1 - tl(ln, 24), y0 + (size - 24) / 2 + 2 + i * 32), ln, 24, sub)
    p.y = max(ly + size + 16, y0 + len(rl) * 32 + 12)


ROW_IMAGE = 84          # side of the thumbnail at a row's left (a rounded square like an app icon)
ROW_BUTTON_H = 50       # height of the pill button at a row's right


def row_button_width(t):
    t, s = shrink_to(t, 24, 150)
    return max(96, tl(t, s, True) + 44)


def it_row(p, it, new):
    d = p.d
    col, sub = colors(new)
    btn = it['button']
    # a chevron means tapping opens another page, so it is drawn only with an explicit chevron: true (most rows open
    # no page, and a chevron by default would suggest a deeper level)
    chevw = 26 if it['chevron'] and not btn else 0
    bw = row_button_width(btn) if btn else 0
    rl, rw = right_column(p, it['right'], 24, 0.4)
    imgw = ROW_IMAGE + 18 if it['image'] else 0
    x0 = p.cx0 + imgw
    avail = p.W - imgw - chevw - (bw + 16 if bw else 0) - (rw + 14 if rw else 0)
    y0 = p.y
    lines = wrap(it['text'], 30, avail)
    # an App Store style cell (thumbnail or button): one line of description, "…" when it doesn't fit; the text block
    # is vertically centred on the thumbnail
    store_cell = it['image'] or bool(btn)
    sub_lines = ([fit(it['sub'], 23, avail)] if store_cell else wrap(it['sub'], 23, avail)) if it['sub'] else []
    text_h = len(lines) * 42 + len(sub_lines) * 30
    y = y0 + 10 + (max(0, (ROW_IMAGE - text_h) / 2) if it['image'] else 0)
    for ln in lines:
        txt(d, (x0, y), ln, 30, col)
        y += 42
    # tag and badge follow the last line
    ext = []
    if it['tag']:
        ext.append(('tag', fit(it['tag'], 22, avail - 16)))
    if it['badge']:
        ext.append(('badge', it['badge']))
    if ext:
        need = sum((tl(v, 22) + 16) if k == 'tag' else max(32, tl(v, 22, True) + 16) for k, v in ext) + 12 * len(ext)
        last = tl(lines[-1], 30)
        if last + 12 + need <= avail:
            x, ly = x0 + last + 12, y - 42
        else:
            x, ly = x0, y
            y += 42
        for k, v in ext:
            if k == 'tag':
                x += tagbox(d, x, ly + 4, v, sub) + 12
            else:
                w = max(32, tl(v, 22, True) + 16)
                badge(d, x + w / 2, ly + 18, v, col)
                x += w + 12
    if sub_lines:
        for ln in sub_lines:
            txt(d, (x0, y), ln, 23, sub)
            y += 30
        h = y - y0 + 12
    else:
        h = y - y0 + 14
    for i, ln in enumerate(rl):
        txt(d, (p.cx1 - chevw - tl(ln, 24), y0 + 16 + i * 32), ln, 24, sub)
    h = max(h, 16 + len(rl) * 32 + 18, 66)
    if it['image']:
        h = max(h, ROW_IMAGE + 24)
        iy = y0 + (h - 4 - ROW_IMAGE) / 2
        lc = LIGHT_RED if new else LIGHT
        d.rounded_rectangle((p.cx0, iy, p.cx0 + ROW_IMAGE, iy + ROW_IMAGE), radius=20,
                            outline=RED if new else GRAY, width=3)
        rline(d, (p.cx0 + 10, iy + 10), (p.cx0 + ROW_IMAGE - 10, iy + ROW_IMAGE - 10), lc, 2, 0.6)
        rline(d, (p.cx0 + ROW_IMAGE - 10, iy + 10), (p.cx0 + 10, iy + ROW_IMAGE - 10), lc, 2, 0.6)
    if btn:
        h = max(h, ROW_BUTTON_H + 24)
        by = y0 + (h - 4 - ROW_BUTTON_H) / 2
        bx = p.cx1 - bw
        d.rounded_rectangle((bx, by, p.cx1, by + ROW_BUTTON_H), radius=ROW_BUTTON_H // 2,
                            fill=(250, 226, 226) if new else (236, 236, 236))
        t, s = shrink_to(btn, 24, bw - 28)
        txt(d, (bx + (bw - tl(t, s, True)) / 2, by + ROW_BUTTON_H / 2 - s * 0.62), t, s, col, True)
    if chevw:
        chev(d, p.cx1 - 8, y0 + 30, sub)
    rline(d, (x0, y0 + h - 4), (p.cx1, y0 + h - 4), LIGHT, 2, 0.4)
    p.y = y0 + h


def it_para(p, it, new):
    col, _ = colors(new)
    for ln in wrap(it['text'], 27, p.W, it['bold']):
        txt(p.d, (p.cx0, p.y), ln, 27, col, it['bold'])
        p.y += 37
    p.y += 8


def shrink_to(t, size, maxw, bold=False, smallest=20):
    """Too-long text is shrunk first (down to smallest), then cut."""
    while size > smallest and tl(t, size, bold) > maxw:
        size -= 1
    return fit(t, size, maxw, bold), size


def it_buttons(p, it, new):
    d = p.d
    col, _ = colors(new)
    items, prim = it['items'], it['primary']
    gap, h = 12, 56
    n = len(items)
    bw = (p.W - gap * (n - 1)) / n
    for i, t in enumerate(items):
        x0 = p.cx0 + i * (bw + gap)
        if i == prim:
            d.rounded_rectangle((x0, p.y, x0 + bw, p.y + h), radius=12, fill=col)
            fc = WHITE
        else:
            d.rounded_rectangle((x0, p.y, x0 + bw, p.y + h), radius=12, outline=col, width=3)
            fc = col
        t, s = shrink_to(t, 27, bw - 16)
        txt(d, (x0 + (bw - tl(t, s)) / 2, p.y + 28 - s * 0.62), t, s, fc)
    p.y += h + 20


def it_tabs(p, it, new):
    d = p.d
    col, _ = colors(new)
    items, sel = it['items'], it['selected']
    size, gap = 27, 30
    while size > 21 and sum(tl(t, size, i == sel) for i, t in enumerate(items)) + gap * (len(items) - 1) > p.W:
        size -= 1
        gap = max(16, gap - 2)
    cell = (p.W - gap * (len(items) - 1)) / len(items)
    if sum(tl(t, size, i == sel) for i, t in enumerate(items)) + gap * (len(items) - 1) > p.W:
        items = [fit(t, size, cell, i == sel) for i, t in enumerate(items)]
    x = p.cx0
    for i, t in enumerate(items):
        w = txt(d, (x, p.y), t, size, col, i == sel)
        if i == sel:
            rline(d, (x, p.y + 42), (x + w, p.y + 42), col, 4, 0.4)
        x += w + gap
    rline(d, (p.cx0, p.y + 50), (p.cx1, p.y + 50), LIGHT, 2, 0.3)
    p.y += 68


def it_segment(p, it, new):
    """Segmented control: the selected segment is filled."""
    d = p.d
    col, _ = colors(new)
    items, sel = it['items'], it['selected']
    h = 54
    n = len(items)
    w = p.W / n
    d.rounded_rectangle((p.cx0, p.y, p.cx1, p.y + h), radius=14, outline=col, width=3)
    for i, t in enumerate(items):
        x0 = p.cx0 + i * w
        if i == sel:
            d.rounded_rectangle((x0 + 4, p.y + 4, x0 + w - 4, p.y + h - 4), radius=11, fill=col)
        elif i and i != sel + 1:
            rline(d, (x0, p.y + 12), (x0, p.y + h - 12), col, 2, 0.3)
        t, s = shrink_to(t, 25, w - 14, i == sel)
        txt(d, (x0 + (w - tl(t, s, i == sel)) / 2, p.y + 27 - s * 0.62), t, s, WHITE if i == sel else col, i == sel)
    p.y += h + 22


def it_chips(p, it, new):
    d = p.d
    col, sub = colors(new)
    line_col = RED if new else GRAY
    x, y = p.cx0, p.y
    for i, t in enumerate(it['items']):
        t = fit(t, 23, p.W - 24)
        w = tl(t, 23) + 24
        if x + w > p.cx1 + 1 and x > p.cx0:
            x, y = p.cx0, y + 52
        if i == it['selected']:
            d.rounded_rectangle((x, y, x + w, y + 40), radius=20, fill=col)
            txt(d, (x + 12, y + 6), t, 23, WHITE)
        else:
            d.rounded_rectangle((x, y, x + w, y + 40), radius=20, outline=line_col, width=2)
            txt(d, (x + 12, y + 6), t, 23, col)
        x += w + 10
    p.y = y + 58


def it_dropdown(p, it, new):
    d = p.d
    col, _ = colors(new)
    d.rounded_rectangle((p.cx0, p.y, p.cx1, p.y + 52), radius=10, outline=col, width=3)
    txt(d, (p.cx0 + 14, p.y + 10), fit(it['text'], 26, p.W - 64), 26, col)
    tri(d, p.cx1 - 34, p.y + 20, col)
    p.y += 70


def it_field(p, it, new):
    """Small gray label and a tappable value (with a chevron on the right)."""
    d = p.d
    col, sub = colors(new)
    lab = fit(it['label'], 22, p.W * 0.35)
    lw = max(62, tl(lab, 22) + 14)
    txt(d, (p.cx0, p.y + 3), lab, 22, sub)
    x = p.cx0 + lw
    y0 = p.y
    for ln in wrap(it['value'], 25, p.cx1 - x - 26):
        txt(d, (x, p.y), ln, 25, col)
        p.y += 35
    chev(d, p.cx1 - 8, y0 + 14, col, s=9)
    p.y += 8


def it_input(p, it, new):
    d = p.d
    col, sub = colors(new)
    if it['label']:
        txt(d, (p.cx0, p.y), fit(it['label'], 22, p.W), 22, sub)
        p.y += 34
    d.rounded_rectangle((p.cx0, p.y, p.cx1, p.y + 56), radius=10, outline=RED if new else GRAY, width=2)
    if it['text']:
        txt(d, (p.cx0 + 14, p.y + 12), fit(it['text'], 25, p.W - 28), 25, sub)
    p.y += 74


def it_checkbox(p, it, new):
    d = p.d
    col, _ = colors(new)
    checkmark(d, p.cx0, p.y + 4, it['checked'], col)
    y = p.y
    for ln in wrap(it['text'], 27, p.W - 46):
        txt(d, (p.cx0 + 46, y), ln, 27, col)
        y += 37
    p.y = max(y + 8, p.y + 52)


def it_picture(p, it, new):
    d = p.d
    _, sub = colors(new)
    lc = LIGHT_RED if new else LIGHT
    h = it['height']
    rrect(d, p.cx0, p.y, p.cx1, p.y + h, RED if new else LIGHT, 3)
    rline(d, (p.cx0, p.y), (p.cx1, p.y + h), lc, 2)
    rline(d, (p.cx1, p.y), (p.cx0, p.y + h), lc, 2)
    p.y += h + 8
    if it['caption']:
        for ln in wrap(it['caption'], 22, p.W):
            txt(d, (p.cx0, p.y), ln, 22, sub)
            p.y += 30
        p.y += 8
    else:
        p.y += 12


def it_scribble(p, it, new):
    """Gray scribble: stands in for unimportant text."""
    col = LIGHT_RED if new else LIGHT
    n = it['lines']
    for i in range(n):
        w = p.W * (RNG.uniform(0.45, 0.7) if i == n - 1 and n > 1 else RNG.uniform(0.7, 0.95))
        rline(p.d, (p.cx0, p.y + 12), (p.cx0 + w, p.y + 12), col, 10, 1.0)
        p.y += 30
    p.y += 4


def it_card(p, it, new):
    y0, cx0, cx1 = p.y, p.cx0, p.cx1
    p.cx0 += 18
    p.cx1 -= 18
    p.y += 16
    draw_items(p, it['items'], new)
    p.cx0, p.cx1 = cx0, cx1
    rrect(p.d, cx0, y0, cx1, p.y + 4, RED if new else GRAY, 3)
    p.y += 26


GRID_GAP = 28           # gap between grid cells


def it_grid(p, it, new):
    """Grid: items left to right, a new row when one is full (like the three-per-row Mac App Store), each cell drawn as
    its own item."""
    cx0, cx1 = p.cx0, p.cx1
    n = it['columns']
    cw = (p.W - GRID_GAP * (n - 1)) / n
    items = it['items']
    for r in range(0, len(items), n):
        if p.y > p.clip:
            break
        top = bottom = p.y
        for c, cell in enumerate(items[r:r + n]):
            p.cx0 = round(cx0 + c * (cw + GRID_GAP))
            p.cx1 = round(cx0 + c * (cw + GRID_GAP) + cw)
            p.y = top
            DRAW[cell['type']](p, cell, new or cell['new'])
            bottom = max(bottom, p.y)
        p.y = bottom
    p.cx0, p.cx1 = cx0, cx1


def it_gap(p, it, new):
    p.y += it['size']


def it_divider(p, it, new):
    rline(p.d, (p.cx0, p.y + 10), (p.cx1, p.y + 10), LIGHT_RED if new else LIGHT, 2, 0.4)
    p.y += 24


DRAW = {
    'title': it_title, 'sub': it_sub, 'label': it_label, 'line': it_line, 'row': it_row, 'para': it_para,
    'buttons': it_buttons, 'tabs': it_tabs, 'segment': it_segment, 'chips': it_chips, 'dropdown': it_dropdown,
    'field': it_field, 'input': it_input, 'checkbox': it_checkbox, 'picture': it_picture,
    'scribble': it_scribble, 'card': it_card, 'grid': it_grid, 'gap': it_gap, 'divider': it_divider,
}


def draw_items(p, items, new_parent, ends=None):
    for it in items:
        if p.y > p.clip:                # already past the phone: the rest need not be drawn
            if ends is not None:
                ends.append(p.y)
            continue
        DRAW[it['type']](p, it, new_parent or it['new'])
        if ends is not None:
            ends.append(p.y)


def stamp_unchanged(p):
    """A page not changed this time: gray scribbles and an "unchanged" stamp."""
    d = p.d
    top = p.y + 20
    i = 0
    while top + i * 110 < p.clip - 20:
        y = top + i * 110
        rline(d, (p.cx0, y), (p.cx1, y), LIGHT, 2, 0.5)
        if y + 50 < p.clip - 10:
            rline(d, (p.cx0, y + 50), (min(p.cx1, p.cx0 + RNG.randint(180, 380)), y + 50), LIGHT, 10, 1.0)
        i += 1
    space_top = p.y + 10
    if p.clip - space_top >= 170:
        sy0 = (space_top + p.clip) / 2 - 65
    else:
        sy0 = (p.top + p.clip) / 2 - 65     # no free space: stamp over the content
    draw_stamp(d, p.im.width / 2, sy0, min(300, p.im.width - 24))    # a narrow desktop pane can't fit a 300-wide stamp


def draw_stamp(d, cx, sy0, sw):
    """The "unchanged" stamp: a gray box centred at x = cx, top sy0, width sw, height 130, filled white over what is
    below."""
    sx0 = cx - sw / 2
    d.rectangle((sx0, sy0, sx0 + sw, sy0 + 130), fill=WHITE)
    rrect(d, sx0, sy0, sx0 + sw, sy0 + 130, GRAY, 5)
    t = TX['stamp']
    size = 64
    while size > 28 and tl(t, size, True) > sw - 44:  # the English UNCHANGED must shrink to fit the box
        size -= 2
    txt(d, (sx0 + sw / 2 - tl(t, size, True) / 2, sy0 + 74 - 0.745 * size), t, size, GRAY, True)


def phone_frame(d, x0, y0):
    x1, y1 = x0 + PW, y0 + PH
    d.rounded_rectangle((x0, y0, x1, y1), radius=54, outline=INK, width=4)
    d.rounded_rectangle((x0 + 2, y0 + 3, x1 + 1, y1 + 2), radius=55, outline=INK, width=2)
    mx = x0 + PW / 2
    rline(d, (mx - 80, y0 + 26), (mx + 80, y0 + 26), INK, 8, 0.4)
    rline(d, (mx - 70, y1 - 22), (mx + 70, y1 - 22), INK, 5, 0.4)


def tabbar(d, x0, y0, ph):
    tabs = ph['tabs']
    ty = y0 + PH - TAB_H
    rline(d, (x0, ty), (x0 + PW, ty), INK, 3)
    n = len(tabs)
    cw = PW / n
    for i, t in enumerate(tabs):
        on = t == ph['tab']
        col = RED if t in ph['newTabs'] else INK
        cx = x0 + cw / 2 + cw * i
        bw = max(32, tl(ph['badges'][t], 22, True) + 16) if t in ph['badges'] else 0
        extra = bw * 0.75 if bw else 0          # the badge hangs at the text's top right, so the text moves left a little
        s, size = shrink_to(t, 28, cw - 14 - extra, on, 20)
        w = tl(s, size, on)
        tx = cx - (w + extra) / 2
        txt(d, (tx, ty + 26 + (28 - size) / 2), s, size, col, on)
        if on:
            rline(d, (tx, ty + 70), (tx + w, ty + 70), col, 4, 0.5)
        if bw:
            badge(d, tx + w + bw / 2 - 6, ty + 18, ph['badges'][t], RED if t in ph['newTabs'] else INK)


def render_phone(board, d, x0, y0, ph, label):
    """Draw a phone: content drawn on a layer and cropped to the frame; overflow gets a "…" hint at the bottom."""
    p = Phone(bool(ph['tabs']))
    ends = []
    draw_items(p, ph['items'], False, ends)
    overflow = p.y > p.clip
    if ph['unchanged']:
        stamp_unchanged(p)          # with too much content the stamp goes in the middle of the visible area
    cut = p.clip
    hidden = 0
    if overflow:
        limit = p.clip - 58
        fits = [e for e in ends if e <= limit]
        cut = max(fits) if fits else 64
        if limit - cut > 0.3 * (p.clip - 64):     # one big card doesn't fit: cut right at limit
            cut = limit
        hidden = sum(1 for e in ends if e > cut)
        WARNINGS.append('%s: content is taller than the phone screen; the last %d item(s) were cut off '
                        '(move them to another phone or shorten them)' % (label, hidden))
    # paste only the part inside the phone frame
    region = p.im.crop((8, 50, PW - 8, int(cut)))
    board.paste(region, (x0 + 8, y0 + 50))
    if overflow:
        hy = y0 + cut + 6
        rline(d, (x0 + 34, hy), (x0 + PW - 34, hy), LIGHT, 2, 0.6)
        t = fit(TX['more'].format(n=hidden), 24, PW - 68)
        txt(d, (x0 + PW / 2 - tl(t, 24) / 2, hy + 10), t, 24, GRAY)
    if ph['tabs']:
        tabbar(d, x0, y0, ph)
    phone_frame(d, x0, y0)


def desktop_frame(d, x0, y0, title, new):
    """Desktop window frame: rounded box, title bar, three dots at the top left (Mac style), title centred."""
    x1, y1 = x0 + DW, y0 + DH
    d.rounded_rectangle((x0, y0, x1, y1), radius=18, outline=INK, width=4)
    d.rounded_rectangle((x0 + 2, y0 + 3, x1 + 1, y1 + 2), radius=19, outline=INK, width=2)
    rline(d, (x0, y0 + DESK_BAR), (x1, y0 + DESK_BAR), INK, 3)
    for i in range(3):
        cx, cy = x0 + 30 + i * 30, y0 + DESK_BAR / 2
        d.ellipse((cx - 8, cy - 8, cx + 8, cy + 8), outline=INK, width=3)
    if title:
        t = fit(title, 26, DW - 260)
        txt(d, (x0 + DW / 2 - tl(t, 26) / 2, y0 + DESK_BAR / 2 - 15), t, 26, RED if new else INK)


def pane_widths(panes):
    """Pane widths: split by the width ratios; the last pane takes what rounding leaves."""
    inner = DW - 8
    total = sum(p['width'] for p in panes) or 1
    ws = [int(inner * p['width'] / total) for p in panes]
    if ws:
        ws[-1] = inner - sum(ws[:-1])
    return ws


def render_desktop(board, d, x0, y0, ph, label):
    """Draw a desktop window: each pane's content drawn on its own layer and cropped to the pane, with a vertical line
    between panes."""
    x = x0 + 4
    top = y0 + DESK_BAR + 2
    h = DH - DESK_BAR - 6
    for ki, (pane, w) in enumerate(zip(ph['panes'], pane_widths(ph['panes']))):
        p = Pane(w, h)
        ends = []
        draw_items(p, pane['items'], False, ends)
        overflow = p.y > p.clip
        if pane['unchanged'] or ph['unchanged']:
            stamp_unchanged(p)
        cut = p.clip
        hidden = 0
        if overflow:
            limit = p.clip - 50
            fits = [e for e in ends if e <= limit]
            cut = max(fits) if fits else p.top
            if limit - cut > 0.3 * (p.clip - p.top):
                cut = limit
            hidden = sum(1 for e in ends if e > cut)
            WARNINGS.append('%s pane %d: content is taller than the window; the last %d item(s) were cut off '
                            '(make the pane shorter or move items to another pane)' % (label, ki + 1, hidden))
        board.paste(p.im.crop((0, 0, w, int(cut))), (x, top))
        if overflow:
            hy = top + cut + 6
            rline(d, (x + 26, hy), (x + w - 26, hy), LIGHT, 2, 0.6)
            t = fit(TX['more'].format(n=hidden), 22, w - 52)
            txt(d, (x + w / 2 - tl(t, 22) / 2, hy + 8), t, 22, GRAY)
        if ki:
            rline(d, (x, top), (x, y0 + DH - 4), INK, 3, 0.6)
        x += w
    desktop_frame(d, x0, y0, ph['title'], False)


# ======================================================================
# Drafts: screens written as HTML and shot with Chromium (item lists could not draw chat rooms, floating input bars,
# or side panels over the screen)
#
# Each phone's (desktop window's) html is that screen's content; together with the css shared by the whole draft it is
# shot with Chromium and pasted inside the phone frame, in place of an item list. Phone frames, each picture's title, the
# notes under phones and the legend are still drawn by this program. The shot is turned to grayscale and the area of
# class="new" is tinted red; unchanged screens are faded by half and stamped "unchanged". One render opens a single
# Chromium and shoots the screens in turn over CDP (--remote-debugging-pipe).
#
# The screen HTML is written by the AI of any account, and the server's machine holds secrets, so there are four layers:
#   1. Static checks (screen_problems, css_problems): no script, iframe, object, link, meta, base, form, media tags,
#      on* events, external URLs (src, href, url() allow only data: images and # fragments), @import. Errors are spelled
#      out for the AI to fix.
#   2. A CSP for every screen: default-src 'none', only inline styles and data: images; no scripts, frames or fonts load.
#   3. Chromium has no network (the proxy points at a closed port, no name resolves) and gets only the environment
#      variables it needs; when the server runs as root, Chromium runs as nobody (setpriv), and it dies when the
#      renderer dies (--pdeathsig).
#   4. A time limit (shot_timeout: SHOT_TIMEOUT seconds plus SHOT_TIMEOUT_PER_SCREEN per screen); past it everything is
#      killed and an error asks the AI to draw something simpler.
# The old items (item lists) are still accepted and drawn the old way: older app versions have examples of the old
# format built in; it goes once those versions must update.
# ======================================================================

SCREEN_HTML_MAX = 30000     # max characters of one screen's html
SCREEN_CSS_MAX = 20000      # max characters of the css shared by the whole draft
PHONE_CSS_W = 390           # CSS width of a phone screen
DESK_CSS_W = 1280           # CSS width of a desktop window
# Max seconds to start Chromium and shoot every screen: 20 seconds plus 1.5 per screen (9 screens: 33.5 seconds, close
# to the 32 used when the number of boards was capped), at most 240 seconds (the Go side gives the whole renderer 300
# seconds, designRenderMax)
SHOT_TIMEOUT = 20
SHOT_TIMEOUT_PER_SCREEN = 1.5
SHOT_TIMEOUT_MAX = 240
NOBODY = 65534
CSS_PATH = os.path.join(HERE, 'draft.css')
FONT_DIR = os.path.join(HERE, 'fonts')
# Where the screen is pasted, from the top left of the phone (desktop window) frame: for phones the same area the old
# items use (room for the earpiece above and the home bar below), for desktops from below the title bar to the frame
PHONE_AREA = (8, 50, PW - 8, PH - 56)
DESK_AREA = (4, DESK_BAR + 2, DW - 4, DH - 4)
SCREEN_CSP = "default-src 'none'; style-src 'unsafe-inline'; img-src data:"

_BANNED_TAGS = {
    'script': ' (the screen is a still picture: nothing runs)',
    'noscript': '', 'template': '', 'slot': '',
    'iframe': ' (draw the content itself)', 'frame': '', 'frameset': '', 'object': '', 'embed': '', 'applet': '', 'param': '',
    'portal': '', 'link': ' (put styles in css or a <style> element)', 'meta': '', 'base': '',
    'form': ' (inputs and buttons can stand on their own)',
    'video': ' (draw a <div class="img" data-caption="…"> instead)', 'audio': '', 'source': '', 'track': '',
}
# attributes that load something: only data: images and # fragments; <a href> loads nothing, so anything but
# javascript: is fine
_URL_ATTRS = {'src', 'srcset', 'href', 'xlink:href', 'poster', 'data', 'action', 'formaction', 'background', 'ping',
              'cite', 'longdesc', 'manifest', 'codebase', 'archive', 'lowsrc', 'dynsrc', 'usemap', 'icon'}
_CSS_URL = re.compile(r'url\(\s*([\'"]?)(.*?)\1\s*\)', re.I | re.S)


def _short(u, n=60):
    u = ' '.join(u.split())
    return u if len(u) <= n else u[:n - 1] + '…'


def css_problems(css):
    """What a piece of CSS may not contain, one English sentence each: @import, url() pointing outside, image-set(),
    </style>."""
    out = []
    low = css.lower()
    if '@import' in low:
        out.append('@import is not allowed (nothing is loaded from outside: write the rules here)')
    if '</style' in low:
        out.append('css must not contain </style>')
    if 'image-set(' in low:
        out.append('image-set() is not allowed')
    for m in _CSS_URL.finditer(css):
        u = m.group(2).strip()
        if not (u.lower().startswith('data:') or u.startswith('#')):
            out.append('url(%s): nothing is loaded from a link; use a data: URL, an icon class (ic ic-…) or class="img"' % _short(u))
    return out


class _ScreenChecker(HTMLParser):
    """One pass over the screen HTML: records what is not allowed (problems) and the text on the screen (text, used to
    tell the language)."""

    def __init__(self):
        super().__init__(convert_charrefs=True)
        self.problems = []
        self.text = []
        self.styles = []
        self.icons = set()      # ic-<name> classes used
        self._style = 0

    def handle_starttag(self, tag, attrs):
        self._check(tag, attrs)
        if tag == 'style':
            self._style += 1

    def handle_startendtag(self, tag, attrs):
        self._check(tag, attrs)

    def handle_endtag(self, tag):
        if tag == 'style' and self._style:
            self._style -= 1

    def handle_data(self, data):
        (self.styles if self._style else self.text).append(data)

    def _check(self, tag, attrs):
        if tag in _BANNED_TAGS:
            self.problems.append('<%s> is not allowed%s' % (tag, _BANNED_TAGS[tag]))
        for name, value in attrs:
            v = (value or '').strip()
            if name == 'class':
                self.icons.update(c for c in v.split() if c.startswith('ic-'))
            if name.startswith('on'):
                self.problems.append('<%s %s>: event handlers are not allowed (the screen is a still picture)' % (tag, name))
            elif name == 'style':
                self.problems += ['<%s style>: %s' % (tag, p) for p in css_problems(v)]
            elif name in _URL_ATTRS:
                lv = v.lower()
                if tag == 'a' and name == 'href' and not lv.startswith('javascript:'):
                    continue
                if not v or v.startswith('#') or lv.startswith('data:image/'):
                    continue
                self.problems.append('<%s %s="%s">: nothing is loaded from a link; use a data:image/ URL, an icon '
                                     '(<i class="ic ic-…"></i>) or a placeholder (<div class="img"></div>)' % (tag, name, _short(v)))


def screen_problems(markup):
    """Returns (problems, text on the screen, icon classes draft.css does not have)."""
    c = _ScreenChecker()
    c.feed(markup)
    c.close()
    for css in c.styles:
        c.problems += ['<style>: ' + p for p in css_problems(css)]
    return c.problems, ' '.join(' '.join(c.text).split()), sorted(c.icons - known_icons())


_icons = []


def known_icons():
    """The icon classes (ic-<name>) draft.css has."""
    if not _icons:
        with open(CSS_PATH, encoding='utf-8') as f:
            _icons.append({'ic-' + n for n in re.findall(r'^\.ic-([a-z0-9-]+)\{', f.read(), re.M)})
    return _icons[0]


def problems_text(problems):
    shown = problems[:6]
    more = len(problems) - len(shown)
    return '; '.join(shown) + ('; and %d more' % more if more else '')


def parse_css(spec, sp):
    """The css shared by the whole draft (placed before every screen)."""
    css = spec.get('css')
    if css is None:
        return ''
    p = sp + '.css'
    if not isinstance(css, str):
        fail(p, 'must be a string of CSS, got %s' % jtype(css))
    if len(css) > SCREEN_CSS_MAX:
        fail(p, 'is %d characters long, max is %d' % (len(css), SCREEN_CSS_MAX))
    problems = css_problems(css)
    if problems:
        fail(p, problems_text(problems))
    return css


def parse_html_phone(rp, pp):
    """A phone (desktop window) whose screen is HTML: html, notes, unchanged; desktops also have desktop and title.
    Old items, panes, tabs and the like given alongside are ignored with a warning."""
    desktop = lenient_read(lambda: get_bool(rp, 'desktop', pp), False)
    for k in ('items', 'panes', 'tabs', 'tab', 'badges', 'newTabs') + (() if desktop else ('title',)):
        if rp.get(k) is not None:
            rp.pop(k)
            warn_fixed('%s.%s' % (pp, k), 'ignored: the screen is drawn from "html"%s' % (
                '' if k != 'title' else ' (only a desktop window has a title; put the heading in html)'))
    only_keys(rp, pp, ['html', 'notes', 'unchanged', 'desktop', 'title'])
    ph = {'desktop': desktop, 'unchanged': lenient_read(lambda: get_bool(rp, 'unchanged', pp), False),
          'title': lenient_read(lambda: get_str(rp, 'title', pp, 60), '') if desktop else '', 'html': '', 'text': ''}

    def read_html():
        p = pp + '.html'
        v = rp.get('html')
        if not isinstance(v, str):
            fail(p, 'must be a string of HTML (the screen\'s content), got %s' % jtype(v))
        if len(v) > SCREEN_HTML_MAX:
            fail(p, 'is %d characters long, max is %d: put styles used on several screens in css, or split the screen'
                 % (len(v), SCREEN_HTML_MAX))
        if not v.strip():
            fail(p, 'must not be empty')
        problems, text, unknown = screen_problems(v)
        if problems:
            fail(p, problems_text(problems))
        if unknown:
            warn_fixed(p, 'no such icon: %s (draws nothing; the icon names are listed in the tool description)'
                       % ', '.join(unknown))
        ph['html'], ph['text'] = v, text

    lenient_read(read_html, None)
    ph['notes'] = parse_notes(rp, pp)
    return ph


def screen_document(base_css, css, markup, lang):
    """The full HTML page of one screen: CSP, base style, shared css, and the screen content inside #screen."""
    return ('<!doctype html><html lang="%s"><head><meta charset="utf-8">'
            '<meta http-equiv="Content-Security-Policy" content="%s">'
            '<style>%s</style><style>%s</style></head><body><div id="screen">%s</div></body></html>'
            % (lang, SCREEN_CSP, base_css, css, markup))


class ShotTimeout(Exception):
    pass


def chrome_path():
    """The Chromium executable. Debian's /usr/bin/chromium-headless-shell is a sh wrapper without exec: run the binary
    it wraps, so --pdeathsig lands on Chromium itself (on sh, Chromium would be left behind when the renderer is killed)."""
    exe = os.environ.get('DRAFT_CHROME')
    if exe:
        return exe
    if os.access('/usr/lib/chromium/chromium-headless-shell', os.X_OK):
        return '/usr/lib/chromium/chromium-headless-shell'
    for name in ('chromium-headless-shell', 'chromium', 'chromium-browser', 'google-chrome', 'chrome'):
        p = shutil.which(name)
        if p:
            return p
    return None


# measured in the screen before the shot: once fonts are ready, returns the content's width and height, the areas of
# class="new" (CSS px) and the text on the screen (for missing glyphs)
MEASURE_JS = '''document.fonts.ready.then(() => {
  const d = document.documentElement, b = document.body;
  const news = Array.from(document.querySelectorAll('.new'), (e) => {
    const r = e.getBoundingClientRect();
    return [r.left, r.top, r.width, r.height];
  }).filter((r) => r[2] > 0 && r[3] > 0);
  return {w: Math.max(d.scrollWidth, b.scrollWidth), h: Math.max(d.scrollHeight, b.scrollHeight),
          news: news, text: b.innerText.slice(0, 20000)};
})'''


class Chrome:
    """A headless Chromium driven over CDP: --remote-debugging-pipe reads commands from fd 3 and writes replies to
    fd 4, each a JSON message ending in \\0. All calls share one deadline (deadline, time.monotonic); past it
    ShotTimeout is raised."""

    def __init__(self, work, deadline):
        exe = chrome_path()
        if not exe:
            raise RuntimeError('chromium not found (install chromium-headless-shell, or set DRAFT_CHROME)')
        self.deadline = deadline
        self.buf = b''
        self.n = 0
        self.events = []
        self.session = None
        profile = os.path.join(work, 'profile')
        cache = os.path.join(work, 'fc-cache')
        for p in (profile, cache):
            os.mkdir(p, 0o700)
        # fonts: fontconfig looks in drafts/fonts first (Iansui, Noto Sans TC, Noto Sans CJK SC), then the system
        # configuration; system fonts named in CSS (PingFang, Microsoft YaHei…, not on the rendering machine) are
        # mapped to Noto Sans CJK SC (FONT_ALIASES)
        conf = os.path.join(work, 'fonts.conf')
        with open(conf, 'w', encoding='utf-8') as f:
            f.write('<?xml version="1.0"?><!DOCTYPE fontconfig SYSTEM "fonts.dtd"><fontconfig><dir>%s</dir>'
                    '<cachedir>%s</cachedir>%s<include ignore_missing="yes">/etc/fonts/fonts.conf</include></fontconfig>'
                    % (xml_escape(FONT_DIR), xml_escape(cache), font_aliases_conf()))
        os.chmod(conf, 0o644)
        args = [exe, '--headless', '--remote-debugging-pipe', '--no-sandbox', '--disable-gpu', '--disable-dev-shm-usage',
                '--no-first-run', '--no-default-browser-check', '--disable-extensions', '--disable-background-networking',
                '--disable-component-update', '--disable-sync', '--disable-default-apps', '--mute-audio', '--hide-scrollbars',
                '--font-render-hinting=none', '--force-color-profile=srgb',
                '--disable-features=Translate,MediaRouter,OptimizationHints,AutofillServerCommunication',
                '--proxy-server=socks5://127.0.0.1:9', '--proxy-bypass-list=<-loopback>', '--host-resolver-rules=MAP * ~NOTFOUND',
                '--user-data-dir=' + profile, 'about:blank']
        setpriv = shutil.which('setpriv')
        if setpriv:
            pre = [setpriv]
            if os.geteuid() == 0:
                pre += ['--reuid', str(NOBODY), '--regid', str(NOBODY), '--clear-groups', '--no-new-privs']
                for p in (work, profile, cache):
                    os.chown(p, NOBODY, NOBODY)
            args = pre + ['--pdeathsig', 'KILL', '--'] + args
        env = {'PATH': '/usr/bin:/bin', 'HOME': work, 'TMPDIR': work, 'LANG': 'C.UTF-8', 'FONTCONFIG_FILE': conf}
        r_cmd, w_cmd = os.pipe()
        r_res, w_res = os.pipe()
        # move them to 10 or above first (close-on-exec), then dup2 them to 3 and 4 in the child: a pipe that happened to be
        # 3 or 4 already would otherwise be dup2'd onto itself
        hi = [fcntl.fcntl(fd, fcntl.F_DUPFD_CLOEXEC, 10) for fd in (r_cmd, w_res)]
        os.close(r_cmd)
        os.close(w_res)
        self.log = os.path.join(work, 'chrome.log')
        try:
            self.pid = os.posix_spawn(args[0], args, env, setsid=True, file_actions=[
                (os.POSIX_SPAWN_DUP2, hi[0], 3), (os.POSIX_SPAWN_DUP2, hi[1], 4),
                (os.POSIX_SPAWN_OPEN, 0, '/dev/null', os.O_RDONLY, 0),
                (os.POSIX_SPAWN_OPEN, 1, self.log, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600),
                (os.POSIX_SPAWN_DUP2, 1, 2)])
        finally:
            for fd in hi:
                os.close(fd)
        self.w, self.r = w_cmd, r_res

    def _read(self):
        while b'\0' not in self.buf:
            left = self.deadline - time.monotonic()
            if left <= 0 or not select.select([self.r], [], [], left)[0]:
                raise ShotTimeout()
            chunk = os.read(self.r, 1 << 20)
            if not chunk:
                raise RuntimeError('chromium exited: ' + self.log_tail())
            self.buf += chunk
        raw, _, self.buf = self.buf.partition(b'\0')
        return json.loads(raw)

    def call(self, method, params=None, session=None):
        self.n += 1
        msg = {'id': self.n, 'method': method, 'params': params or {}}
        if session:
            msg['sessionId'] = session
        data = json.dumps(msg).encode() + b'\0'
        while data:
            data = data[os.write(self.w, data):]
        while True:
            m = self._read()
            if m.get('id') == self.n:
                if 'error' in m:
                    raise RuntimeError('%s: %s' % (method, m['error'].get('message')))
                return m.get('result', {})
            if 'method' in m:
                self.events.append(m)

    def wait_event(self, method, session):
        while True:
            for i, e in enumerate(self.events):
                if e['method'] == method and e.get('sessionId') == session:
                    return self.events.pop(i)
            m = self._read()
            if 'method' in m:
                self.events.append(m)

    def open(self):
        t = self.call('Target.createTarget', {'url': 'about:blank'})
        s = self.call('Target.attachToTarget', {'targetId': t['targetId'], 'flatten': True})['sessionId']
        self.call('Page.enable', session=s)
        self.call('Emulation.setScriptExecutionDisabled', {'value': True}, s)
        self.call('Emulation.setDefaultBackgroundColorOverride', {'color': {'r': 255, 'g': 255, 'b': 255, 'a': 1}}, s)
        self.session = s

    def shoot(self, url, w, h, scale):
        """Open one screen file, measure, shoot: returns (RGB image, dict of measurements). The image is w×h CSS px times
        scale."""
        s = self.session
        self.call('Emulation.setDeviceMetricsOverride', {'width': w, 'height': h, 'deviceScaleFactor': scale, 'mobile': False}, s)
        self.events = []
        nav = self.call('Page.navigate', {'url': url}, s)
        if nav.get('errorText'):
            raise RuntimeError('navigate: ' + nav['errorText'])
        self.wait_event('Page.loadEventFired', s)
        r = self.call('Runtime.evaluate', {'expression': MEASURE_JS, 'awaitPromise': True, 'returnByValue': True}, s)
        if 'exceptionDetails' in r:
            raise RuntimeError('measure: ' + json.dumps(r['exceptionDetails'])[:300])
        shot = self.call('Page.captureScreenshot', {'format': 'png', 'clip': {'x': 0, 'y': 0, 'width': w, 'height': h, 'scale': 1}}, s)
        return Image.open(io.BytesIO(base64.b64decode(shot['data']))).convert('RGB'), r['result']['value']

    def log_tail(self):
        try:
            with open(self.log, 'rb') as f:
                return ' '.join(f.read()[-600:].decode('utf-8', 'replace').split())
        except OSError:
            return ''

    def close(self):
        for fd in (self.w, self.r):
            try:
                os.close(fd)
            except OSError:
                pass
        try:
            os.killpg(self.pid, signal.SIGKILL)
        except (ProcessLookupError, PermissionError):
            pass
        try:
            os.waitpid(self.pid, 0)
        except ChildProcessError:
            pass


# CJK system fonts the AI often names in screen CSS. None of them is on the rendering machine: map them to Noto Sans
# CJK SC (the most complete sans serif), otherwise Chromium falls back to its default font (naming PingFang SC or
# Microsoft YaHei would do nothing)
FONT_ALIASES = (
    'PingFang SC', 'PingFang TC', 'PingFang HK', 'Hiragino Sans GB', 'Hiragino Sans', 'Hiragino Kaku Gothic ProN',
    'Heiti SC', 'Heiti TC', 'STHeiti', 'Songti SC', 'Songti TC', 'Apple SD Gothic Neo',
    'Microsoft YaHei', 'Microsoft YaHei UI', 'Microsoft JhengHei', 'Microsoft JhengHei UI', 'SimHei', 'SimSun', 'NSimSun',
    'Malgun Gothic', 'Meiryo', 'Yu Gothic', 'MS Gothic',
    'Source Han Sans', 'Source Han Sans SC', 'Source Han Sans TC', 'Source Han Sans CN', 'Source Han Sans TW',
    'Source Han Sans JP', 'Source Han Sans KR', 'Noto Sans SC', 'Noto Sans HK', 'Noto Sans JP', 'Noto Sans KR',
    'Noto Sans CJK', 'Noto Sans CJK TC', 'Noto Sans CJK HK', 'Noto Sans CJK JP', 'Noto Sans CJK KR',
    'WenQuanYi Micro Hei', 'WenQuanYi Zen Hei',
)


def font_aliases_conf():
    return ''.join('<alias binding="same"><family>%s</family><prefer><family>Noto Sans CJK SC</family></prefer></alias>'
                   % xml_escape(n) for n in FONT_ALIASES)


def html_cmap():
    """Characters HTML screens can draw: Iansui, Noto Sans TC, Noto Sans CJK (the font order of the base style)."""
    return font_cmap(FONT_PATH) | font_cmap(CLEAN_FONT_PATH) | font_cmap(CJK_FONT_PATH)


def tint_screen(im, news, scale, unchanged):
    """A shot screen: turned to grayscale; unchanged ones faded by half; the areas of class="new" tinted red: mid gray
    and darker (text, lines, icons) fully red, lighter shades fading to white (a light gray background turns pale pink,
    white stays white), so thin line icons don't become a barely visible pale red."""
    g = im.convert('L')
    out = g.convert('RGB')
    if unchanged:
        out = Image.blend(out, Image.new('RGB', out.size, WHITE), 0.45)
    for x, y, w, h in news:
        box = (max(0, int(x * scale)), max(0, int(y * scale)),
               min(out.width, int(math.ceil((x + w) * scale))), min(out.height, int(math.ceil((y + h) * scale))))
        if box[2] > box[0] and box[3] > box[1]:
            out.paste(ImageOps.colorize(g.crop(box), black=RED, white=WHITE, mid=RED, midpoint=190), box[:2])
    return out


def shot_timeout(n):
    """Max seconds to shoot n screens (see SHOT_TIMEOUT)."""
    return min(SHOT_TIMEOUT_MAX, SHOT_TIMEOUT + SHOT_TIMEOUT_PER_SCREEN * n)


def shoot_screens(doc, each_board=None):
    """Shoot the draft's HTML screens and store each in its phone's shot (already grayscale, tinted and faded). As soon
    as a board's screens are shot, each_board(bi, board) is called (render_draft draws that picture there and lets go of
    the shots) without waiting for the rest: a desktop shot is about 4.6 MB, and with no limit on the number of boards,
    dozens kept at once would use most of the server's 1 GB (60 desktop screens measured 604 MB)."""
    boards = doc['spec']['boards']
    done = each_board or (lambda bi, board: None)
    screens = [ph for b in boards for ph in b['phones'] if 'html' in ph]
    if not screens:
        for bi, board in enumerate(boards):
            done(bi, board)
        return
    with open(CSS_PATH, encoding='utf-8') as f:
        base_css = f.read()
    cmap = html_cmap()
    limit = shot_timeout(len(screens))
    work = tempfile.mkdtemp(prefix='psbx-shot-')
    os.chmod(work, 0o755)   # Chromium running as nobody must be able to read the screen files
    chrome = None
    try:
        chrome = Chrome(work, time.monotonic() + limit)
        chrome.open()
        for bi, board in enumerate(boards):
            for pi, ph in enumerate(board['phones']):
                if 'html' not in ph:
                    continue
                label = 'board %d %s %d' % (bi + 1, 'desktop' if ph['desktop'] else 'phone', pi + 1)
                ax0, ay0, ax1, ay1 = DESK_AREA if ph['desktop'] else PHONE_AREA
                aw, ah = ax1 - ax0, ay1 - ay0
                cw = DESK_CSS_W if ph['desktop'] else PHONE_CSS_W
                scale = aw / cw
                ch = int(round(ah / scale))
                path = os.path.join(work, 'screen-%d-%d.html' % (bi + 1, pi + 1))
                with open(path, 'w', encoding='utf-8') as f:
                    f.write(screen_document(base_css, doc['spec'].get('css', ''), ph['html'], doc.get('plang') or doc['lang']))
                os.chmod(path, 0o644)
                im, m = chrome.shoot('file://' + path, cw, ch, scale)
                if im.size != (aw, ah):
                    canvas = Image.new('RGB', (aw, ah), WHITE)
                    canvas.paste(im.crop((0, 0, min(aw, im.width), min(ah, im.height))), (0, 0))
                    im = canvas
                where = 'window' if ph['desktop'] else 'phone'
                if m['h'] > ch + 4:
                    WARNINGS.append('%s: the screen is %dpx tall but the %s shows %dpx; the rest is cut off '
                                    '(move it to another %s or make it shorter)' % (label, m['h'], where, ch, where))
                if m['w'] > cw + 4:
                    WARNINGS.append('%s: the screen is %dpx wide but the %s shows %dpx; the right side is cut off'
                                    % (label, m['w'], where, cw))
                for c in m['text']:
                    if not c.isspace() and c not in _DROP and ord(c) >= 32 and ord(c) not in cmap:
                        MISSING.add(c)
                ph['shot'] = tint_screen(im, m['news'], scale, ph['unchanged'])
            t = time.monotonic()
            done(bi, board)
            chrome.deadline += time.monotonic() - t     # time spent drawing the picture doesn't count against the shooting deadline
    except ShotTimeout:
        raise InputError('drawing the screens took longer than %d seconds; make them simpler (fewer elements, '
                         'smaller shadows and filters)' % limit)
    finally:
        if chrome:
            chrome.close()
        shutil.rmtree(work, ignore_errors=True)


def paste_screen(board, d, x0, y0, ph):
    """Paste the HTML screen into the phone (desktop window) frame, stamp unchanged ones, then draw the frame. A desktop
    window's bottom corners are round, and the screen is clipped to match."""
    ax0, ay0 = (DESK_AREA if ph['desktop'] else PHONE_AREA)[:2]
    shot = ph['shot']
    mask = None
    if ph['desktop']:
        r = 14
        mask = Image.new('L', shot.size, 0)
        ImageDraw.Draw(mask).rounded_rectangle((0, -r, shot.width - 1, shot.height - 1), radius=r, fill=255)
    board.paste(shot, (x0 + ax0, y0 + ay0), mask)
    if ph['unchanged']:
        draw_stamp(d, x0 + ax0 + shot.width / 2, y0 + ay0 + shot.height / 2 - 65, min(300, shot.width - 24))
    if ph['desktop']:
        desktop_frame(d, x0, y0, ph['title'], False)
    else:
        phone_frame(d, x0, y0)


def screen_size(ph):
    return (DW, DH) if ph['desktop'] else (PW, PH)


def render_draft(doc, outdir):
    images = []

    def each_board(bi, board):
        images.append(draw_board(doc, bi, board, outdir))
        for ph in board['phones']:
            ph.pop('shot', None)    # picture done: let go of its shots

    shoot_screens(doc, each_board)  # draw each picture as soon as its HTML screens are shot
    return images


def draw_board(doc, bi, board, outdir):
    """Draw one picture (board) and save it as <n>.png; returns its file name, size and the area of each phone."""
    topic, version, note = doc['topic'], doc['version'], doc['note']
    RNG.seed(11 + bi)
    phones = board['phones']
    rows = board_rows(phones)
    # two phones per row (one phone still gets two columns), or a desktop's width if there is a desktop window; the two
    # phone columns are centred
    W = EDGE + (DW if any(ph['desktop'] for ph in phones) else 2 * PW + PGAP) + EDGE
    phone_x = (W - 2 * PW - PGAP) // 2
    # height left under each: the same for every screen of one kind (down to the longest notes of that kind), so the
    # scale does not jump when the app pages through the phones one by one
    foot = {}
    for ph in phones:
        sw = screen_size(ph)[0]
        h = 30 + notes_height([(t, None) for t, _ in ph['notes']], sw) if ph['notes'] else 0
        foot[ph['desktop']] = max(foot.get(ph['desktop'], 40), h)
    rows_h = sum(screen_size(phones[r[0]])[1] + foot[phones[r[0]]['desktop']] for r in rows) + ROW_GAP * (len(rows) - 1)
    im = Image.new('RGB', (W, rows_h + 1600), WHITE)    # the header is at most about 1200 tall (title, topic and note all full)
    d = ImageDraw.Draw(im)
    hy = draw_header(d, W, board['title'], str(bi + 1), topic, version, note, legend())
    rects = [None] * len(phones)
    py = hy + 30
    for row in rows:
        sw, sh = screen_size(phones[row[0]])
        bottom = py + sh + foot[phones[row[0]]['desktop']]
        for col, pi in enumerate(row):
            ph = phones[pi]
            x0 = EDGE if ph['desktop'] else phone_x + (PW + PGAP) * col
            label = 'board %d %s %d' % (bi + 1, 'desktop' if ph['desktop'] else 'phone', pi + 1)
            if 'html' in ph:
                paste_screen(im, d, x0, py, ph)
            elif ph['desktop']:
                render_desktop(im, d, x0, py, ph, label)
            else:
                render_phone(im, d, x0, py, ph, label)
            if ph['notes']:
                items = [(t, RED if n else GRAY) for t, n in ph['notes']]
                notes_block(d, x0, py + sh + 30, items, sw)
            rects[pi] = phone_rect(x0, sw, py, bottom)
        py = bottom + ROW_GAP
    H = bottom + 30
    im = im.crop((0, 0, W, H))
    img = save(im, outdir, '%d.png' % (bi + 1))
    img['phones'] = rects
    return img


PHONE_PAD = 12          # margin around a phone's area (phones are PGAP 24 apart, so half each never overlaps; the picture edge is EDGE 16,
# so it stays inside)


def phone_rect(x0, w, py, bottom):
    """A phone's (or desktop window's) area on the picture, [x, y, w, h] in pixels: the frame plus the notes under it,
    with PHONE_PAD all round. bottom is the bottom of that row (the same for one kind of screen, see render_draft)."""
    y0 = int(py - PHONE_PAD)
    return [int(x0 - PHONE_PAD), y0, int(w + 2 * PHONE_PAD), int(bottom + 10) - y0]


# ======================================================================
# Main
# ======================================================================

def save(im, outdir, name):
    # zlib level 3: on Debian's Pillow 9.4 (no zlib-ng) a 30-megapixel picture saves 0.5 s faster than at the default
    # level 6, with files about 20% bigger
    im.save(os.path.join(outdir, name), compress_level=3)
    return {'file': name, 'width': im.width, 'height': im.height}


def main(argv):
    if len(argv) != 2:
        sys.stderr.write('usage: render.py OUTPUT_DIR < input.json\n')
        return 2
    outdir = argv[1]
    try:
        raw = sys.stdin.buffer.read(MAX_INPUT_BYTES + 1)
        if len(raw) > MAX_INPUT_BYTES:
            raise InputError('input is larger than %d bytes' % MAX_INPUT_BYTES)
        try:
            raw = raw.decode('utf-8')
        except UnicodeDecodeError:
            raise InputError('input is not valid UTF-8')
        doc = parse_input(raw)
        doc['plang'] = picture_lang(doc)
        set_lang(doc['plang'])
        os.makedirs(outdir, exist_ok=True)
        images = render_draft(doc, outdir)
    except InputError as e:
        sys.stderr.write(' '.join(str(e).split('\n')) + '\n')
        return 2
    except Exception as e:  # noqa: BLE001 other errors print one line, easy for the Go side to log
        sys.stderr.write('internal error: %s: %s\n' % (type(e).__name__, ' '.join(str(e).split('\n'))))
        return 1
    out = {'images': images, 'missingGlyphs': ''.join(sorted(MISSING)), 'warnings': WARNINGS}
    sys.stdout.write(json.dumps(out, ensure_ascii=False) + '\n')
    return 0


if __name__ == '__main__':
    sys.exit(main(sys.argv))

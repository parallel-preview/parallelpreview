#!/usr/bin/env python3
"""Tests for render.py. Run: python3 drafts/test_render.py (or python3 -m unittest inside drafts/).

Every test really runs render.py (as a subprocess, the way the Go side calls it) and checks the exit code,
stdout/stderr and the PNGs.
"""
import copy
import importlib.util
import json
import os
import shutil
import subprocess
import sys
import tempfile
import time
import unittest

from PIL import Image, ImageDraw

HERE = os.path.dirname(os.path.abspath(__file__))
RENDER = os.path.join(HERE, 'render.py')
EXAMPLES = os.path.join(HERE, 'examples')

_spec = importlib.util.spec_from_file_location('render_mod', RENDER)
R = importlib.util.module_from_spec(_spec)
_spec.loader.exec_module(R)


_TMP = []


def tearDownModule():
    for d in _TMP:
        shutil.rmtree(d, ignore_errors=True)


def run(doc, outdir=None, raw=None, args=None):
    """Run render.py; returns (exit code, stdout, stderr, output folder, seconds)."""
    if outdir is None:
        outdir = tempfile.mkdtemp(prefix='render_test_')
        _TMP.append(outdir)
    data = raw if raw is not None else json.dumps(doc, ensure_ascii=False).encode('utf-8')
    t = time.time()
    cp = subprocess.run([sys.executable, '-I', RENDER] + ([outdir] if args is None else args),
                        input=data, capture_output=True, timeout=60)
    return cp.returncode, cp.stdout.decode('utf-8'), cp.stderr.decode('utf-8'), outdir, time.time() - t


def load_example(name):
    with open(os.path.join(EXAMPLES, name + '.json'), encoding='utf-8') as f:
        return json.load(f)


# ---------- Test inputs ----------

def kitchen_sink_draft():
    """Every item type, bottom tabs with badges and newTabs, on a narrow (two-column) picture."""
    items = [
        {'type': 'title', 'text': '審核', 'gear': '撰寫', 'back': '更多'},
        {'type': 'sub', 'text': '9/25 週五‧今天要發 4 篇'},
        {'type': 'label', 'text': '要你處理', 'badge': '3'},
        {'type': 'line', 'text': '08:30 Threads', 'tag': '破圈曝光', 'right': '已發'},
        {'type': 'line', 'text': '12:30 新手村', 'tag': '導購', 'right': '等你貼', 'new': True},
        {'type': 'row', 'text': '該你貼：手沖咖啡新手村', 'sub': '12:30‧導購‧肯亞 AA 限量 30 包', 'badge': '1', 'new': True},
        {'type': 'row', 'text': '5 篇貼文等你審', 'right': '看全部', 'chevron': False},
        {'type': 'para', 'text': '肯亞 AA 限量 30 包，冷萃後莓果味更明顯，泡 12 小時剛好。', 'bold': True},
        {'type': 'tabs', 'items': ['留言', '海巡', '設定'], 'selected': 1},
        {'type': 'segment', 'items': ['日', '週', '月'], 'selected': 2, 'new': True},
        {'type': 'chips', 'items': ['破圈曝光', '獲得追蹤', '形象塑造', '導購'], 'selected': 3},
        {'type': 'dropdown', 'text': '範本：撰寫從有勾的挑'},
        {'type': 'field', 'label': '連結', 'value': 'example.com/kenya-aa', 'new': True},
        {'type': 'input', 'label': 'Email', 'text': 'you@example.com'},
        {'type': 'checkbox', 'text': '同步發到 IG', 'checked': True},
        {'type': 'picture', 'height': 120, 'caption': '商品照'},
        {'type': 'scribble', 'lines': 3},
        {'type': 'divider'},
        {'type': 'card', 'new': True, 'items': [
            {'type': 'line', 'text': '肯亞 AA', 'bold': True},
            {'type': 'card', 'items': [{'type': 'scribble', 'lines': 2}]},
        ]},
        {'type': 'grid', 'columns': 2, 'items': [{'type': 'picture', 'height': 60}, {'type': 'picture', 'height': 60, 'new': True}]},
        {'type': 'gap', 'size': 10},
        {'type': 'buttons', 'items': ['通過', '修改', '不採用'], 'primary': 0},
    ]
    tabs = {'tabs': ['今天', '審核', '排程', '回覆', '更多'], 'tab': '審核',
            'badges': {'審核': '5', '回覆': '12'}, 'newTabs': ['排程']}
    return {
        'topic': '貼文審核頁', 'version': 1,
        'spec': {'boards': [{'title': '每一種元件', 'phones': [
            dict(tabs, items=items[:11], notes=[{'text': '紅點是新的', 'new': True}, {'text': '灰點是原樣'}]),
            dict(tabs, items=items[11:]),
        ]}]},
    }


def overflow_draft():
    rows = [{'type': 'row', 'text': '第 %d 列' % (i + 1), 'sub': '說明文字'} for i in range(40)]
    return {'topic': '超出測試', 'version': 1,
            'spec': {'boards': [{'title': '超出', 'phones': [
                {'items': rows},
                {'tabs': ['一', '二'], 'tab': '一',
                 'items': [{'type': 'card', 'items': [{'type': 'para', 'text': '很長的段落。' * 40}] * 3}]},
            ]}]}}


def long_text_draft():
    """Very long text, Latin/digit runs without spaces, every limit: nothing may be drawn outside the frame."""
    long_word = 'https://example.com/' + 'a' * 100
    return {'topic': '長' * 80, 'version': 9999, 'note': '改' * 300,
            'spec': {'boards': [{'title': '標' * 80, 'phones': [{
                'tabs': ['很長很長的分頁名稱一', '很長很長的分頁名稱二', '三', '四', '五'], 'tab': '三',
                'badges': {'五': '999'},
                'items': [
                    {'type': 'title', 'text': '題' * 80, 'back': '返' * 20, 'gear': '齒' * 16},
                    {'type': 'line', 'text': long_word, 'right': '右' * 30, 'tag': '標' * 16},
                    {'type': 'row', 'text': '列' * 120, 'sub': '說' * 160, 'right': '右' * 30, 'badge': '9999',
                     'tag': '標' * 16},
                    {'type': 'buttons', 'items': ['按' * 20] * 4, 'primary': 3},
                    {'type': 'segment', 'items': ['段' * 20] * 5, 'selected': 4},
                    {'type': 'tabs', 'items': ['頁' * 20] * 6, 'selected': 5},
                    {'type': 'chips', 'items': ['籤' * 20] * 12, 'selected': 11},
                    {'type': 'field', 'label': '標' * 12, 'value': long_word},
                    {'type': 'dropdown', 'text': '選' * 80},
                ],
                'notes': [{'text': '註' * 150, 'new': i % 2 == 0} for i in range(8)],
            }]}]}}


def max_draft():
    """3 boards × 6 phones (3 rows), all full: for timing."""
    doc = load_example('draft_items')
    b = doc['spec']['boards']
    third = copy.deepcopy(b[0])
    third['title'] = '第三張'
    b.append(third)
    for board in b:
        board['phones'] += copy.deepcopy(board['phones'][:2])
    return doc


# ---------- Tests ----------

class RenderOK(unittest.TestCase):
    def check_ok(self, doc, n_images=None, max_seconds_per_image=None):
        code, out, err, outdir, secs = run(doc)
        self.assertEqual(code, 0, err)
        self.assertEqual(err, '')
        lines = out.strip().split('\n')
        self.assertEqual(len(lines), 1, 'stdout must be exactly one line')
        res = json.loads(lines[0])
        self.assertIn('images', res)
        self.assertIn('missingGlyphs', res)
        if n_images is not None:
            self.assertEqual(len(res['images']), n_images)
        for i, img in enumerate(res['images']):
            self.assertEqual(img['file'], '%d.png' % (i + 1))
            with Image.open(os.path.join(outdir, img['file'])) as im:
                self.assertEqual(im.format, 'PNG')
                self.assertEqual((im.width, im.height), (img['width'], img['height']))
                self.assertLessEqual(im.width, 2470)
        if max_seconds_per_image:
            self.assertLess(secs / max(1, len(res['images'])), max_seconds_per_image,
                            'took %.2fs for %d images' % (secs, len(res['images'])))
        return res, outdir

    def test_examples(self):
        for name, n in (('draft', 2), ('draft_items', 2), ('draft_en', 1), ('draft_ja', 1), ('draft_ko', 1), ('draft_vi', 1)):
            if name == 'draft' and not R.chrome_path():
                continue    # HTML screens need Chromium (HtmlScreens reports the skip)
            with self.subTest(name):
                res, _ = self.check_ok(load_example(name), n)
                self.assertEqual(res['missingGlyphs'], '')
                self.assertEqual(res['warnings'], [])

    def check_phone_positions(self, img, outdir, n):
        """The phones of one picture: two per row (left, right), the 3rd starts the next row; no overlap, inside the
        picture, covering the phone frame, the same y within a row, all the same height (the scale doesn't jump when the
        app pages through them one by one), nothing below the last row."""
        phones = img['phones']
        self.assertEqual(len(phones), n)
        self.assertEqual(img['width'], R.EDGE + 2 * R.PW + R.PGAP + R.EDGE, 'two phones wide')
        for i, (x, y, w, h) in enumerate(phones):
            self.assertTrue(all(isinstance(v, int) for v in (x, y, w, h)))
            self.assertGreaterEqual(x, 0)
            self.assertGreaterEqual(y, 0)
            self.assertLessEqual(x + w, img['width'])
            self.assertLessEqual(y + h, img['height'])
            frame_x = R.EDGE + (R.PW + R.PGAP) * (i % 2)
            self.assertLessEqual(x, frame_x - 4)
            self.assertGreaterEqual(x + w, frame_x + R.PW + 4)
            self.assertGreaterEqual(h, R.PH)
            if i % 2:
                self.assertEqual(y, phones[i - 1][1], 'two phones side by side in a row')
                self.assertGreaterEqual(x, phones[i - 1][0] + phones[i - 1][2], 'phones overlap or are out of order')
            elif i:
                self.assertGreaterEqual(y, phones[i - 2][1] + phones[i - 2][3], 'the next row is below the one before')
        self.assertEqual(len({h for _, _, _, h in phones}), 1, 'every phone on one image is the same height')
        # no cut-off text below the last row: white from the bottom of the area to the bottom of the picture
        with Image.open(os.path.join(outdir, img['file'])) as im:
            _, y, _, h = phones[-1]
            below = im.convert('L').crop((0, y + h, im.width, im.height))
            self.assertEqual(below.getextrema()[0], 255, 'something is drawn below the last row')

    def test_draft_phone_positions(self):
        """Each draft picture comes with the area of every phone (plus its notes): at most two per row, more go further down,
        at most 6 per picture."""
        doc = load_example('draft_items')
        res, outdir = self.check_ok(doc, 2)
        for img, board in zip(res['images'], doc['spec']['boards']):
            self.check_phone_positions(img, outdir, len(board['phones']))
        for n in (2, 3, 5, 6):
            with self.subTest(phones=n):
                d = load_example('draft_items')
                b = d['spec']['boards'][0]
                b['phones'] = (b['phones'] * 2)[:n]
                d['spec']['boards'] = [b]
                res, outdir = self.check_ok(d, 1)
                self.assertEqual(res['warnings'], [])
                self.check_phone_positions(res['images'][0], outdir, n)
                self.assertEqual(len({y for _, y, _, _ in res['images'][0]['phones']}), (n + 1) // 2, 'rows')
        # a one-phone picture (still two columns wide) returns only that phone
        one = {'topic': 't', 'spec': {'boards': [{'title': 'x', 'phones': [{'items': []}]}]}}
        res, _ = self.check_ok(one, 1)
        self.assertEqual(len(res['images'][0]['phones']), 1)

    def test_every_item_type(self):
        doc = kitchen_sink_draft()
        used = set()

        def walk(items):
            for it in items:
                used.add(it['type'])
                walk(it.get('items', []) if it['type'] in ('card', 'grid') else [])
        for ph in doc['spec']['boards'][0]['phones']:
            walk(ph['items'])
        self.assertEqual(used, set(R.ITEM_FIELDS), 'kitchen sink must use every item type')
        res, _ = self.check_ok(doc, 1)
        self.assertEqual(res['missingGlyphs'], '')
        self.assertEqual(res['warnings'], [])

    def test_row_with_image_and_button(self):
        # App Store style list cell: thumbnail on the left, name and one line of description in the middle, pill button on
        # the right (gray fill when unchanged, light red when new)
        rows = [
            {'type': 'row', 'text': 'Starbucks TW', 'sub': '美食佳飲', 'image': True, 'button': '打開'},
            {'type': 'row', 'text': '台股情緒指數', 'sub': '即時追蹤台股市場情緒', 'image': True, 'button': '試用', 'new': True},
            {'type': 'row', 'text': '破底翻選股', 'sub': '篩出破底翻型態的潛力股', 'image': True, 'button': '99 點',
             'right': '灰字', 'new': True},
        ]
        doc = {'topic': '清單', 'version': 1, 'spec': {'boards': [{'title': '一格', 'phones': [{'items': rows}]}]}}
        res, outdir = self.check_ok(doc, 1)
        self.assertEqual(res['warnings'], [
            'boards[0].phones[0].items[2].right: ignored because "button" is set (the button takes the right side)'])
        with Image.open(os.path.join(outdir, '1.png')) as im:
            colors = {c for _, c in im.convert('RGB').getcolors(1 << 20)}
        self.assertIn((236, 236, 236), colors, 'unchanged row button is a gray pill')
        self.assertIn((250, 226, 226), colors, 'new row button is a light red pill')

    def test_row_chevron_only_when_asked(self):
        """A chevron means tapping opens another page: a row without chevron gets none, only chevron: true draws one.
        The same for rows with right text, tags or thumbnails; with a button, the button takes the right side and no
        chevron is drawn even if asked for."""
        def draw(row):
            doc = {'topic': '右箭頭', 'version': 1,
                   'spec': {'boards': [{'title': '清單', 'phones': [{'items': [row]}]}]}}
            res, outdir = self.check_ok(doc, 1)
            self.assertEqual(res['warnings'], [])
            x, y, _, _ = res['images'][0]['phones'][0]
            # the chevron is at the right of the first row: from the phone frame's top left, the content's right edge is
            # PW − 34 and the first item starts at y = 64
            ax, ay = x + R.PHONE_PAD + R.PW - 34, y + R.PHONE_PAD + 64
            with open(os.path.join(outdir, '1.png'), 'rb') as f:
                png = f.read()
            with Image.open(os.path.join(outdir, '1.png')) as im:
                darkest = im.convert('L').crop((ax - 14, ay + 14, ax + 8, ay + 50)).getextrema()[0]
            return png, darkest
        rows = [
            {'type': 'row', 'text': 'Threads 帳號頁截圖', 'sub': '已上傳'},
            {'type': 'row', 'text': '1. 品牌名稱', 'tag': '必做', 'badge': '1'},
            {'type': 'row', 'text': '5 篇貼文等你審', 'right': '看全部'},
            {'type': 'row', 'text': 'Starbucks TW', 'sub': '美食佳飲', 'image': True},
        ]
        for row in rows:
            with self.subTest(row['text']):
                self.assertEqual(draw(row)[0], draw(dict(row, chevron=False))[0], 'a row without chevron draws no arrow')
        self.assertEqual(draw(rows[0])[1], 255, 'nothing is drawn at the right of a row without chevron')
        self.assertLess(draw(dict(rows[0], chevron=True))[1], 200, 'chevron: true draws the arrow')
        btn = {'type': 'row', 'text': 'Starbucks TW', 'image': True, 'button': '打開'}
        self.assertEqual(draw(dict(btn, chevron=True))[0], draw(btn)[0], 'the button takes the right side')

    def test_desktop_window_with_panes(self):
        # desktop window (a Mac marketplace): sidebar, list and product page as three panes, on one picture with a phone
        desk = {'desktop': True, 'title': 'Market', 'panes': [
            {'width': 1, 'items': [{'type': 'label', 'text': '資料'}, {'type': 'row', 'text': '市集', 'chevron': False}]},
            {'width': 2, 'items': [{'type': 'chips', 'items': ['全部', '投資'], 'selected': 0},
                                   {'type': 'row', 'text': '台股大盤', 'sub': '一頁看完今天的台股', 'image': True, 'button': '試用', 'new': True}]},
            {'width': 3, 'unchanged': True, 'items': [{'type': 'title', 'text': '台股大盤'}, {'type': 'picture', 'height': 260}]},
        ], 'notes': [{'text': '左邊列表、右邊商品頁', 'new': True}]}
        doc = {'topic': 'Mac 市集', 'version': 1, 'spec': {'boards': [
            {'title': '桌面', 'phones': [desk, {'items': [{'type': 'title', 'text': '手機'}]}]}]}}
        res, outdir = self.check_ok(doc, 1)
        self.assertEqual(res['warnings'], [])
        img = res['images'][0]
        # the desktop window takes a whole row, the phone goes on the next row (the two columns centred)
        (dx, dy, dw, dh), (px, py, pw, ph) = img['phones']
        self.assertEqual(dw, R.DW + 2 * R.PHONE_PAD)
        self.assertEqual(pw, R.PW + 2 * R.PHONE_PAD)
        self.assertEqual(img['width'], R.EDGE + R.DW + R.EDGE)
        self.assertEqual(dx, R.EDGE - R.PHONE_PAD)
        self.assertEqual(px, (img['width'] - 2 * R.PW - R.PGAP) // 2 - R.PHONE_PAD)
        self.assertGreaterEqual(py, dy + dh, 'the phone is on the row below the desktop window')
        self.assertGreaterEqual(dh, R.DH)
        self.assertGreaterEqual(ph, R.PH)
        self.assertEqual(R.board_rows([{'desktop': d} for d in (False, True, False, False, False)]), [[0], [1], [2, 3], [4]])
        self.assertEqual(R.pane_widths([{'width': 1}, {'width': 2}, {'width': 3}]), [272, 544, 816])
        with Image.open(os.path.join(outdir, '1.png')) as im:
            colors = {c for _, c in im.convert('RGB').getcolors(1 << 20)}
        self.assertIn((250, 226, 226), colors, 'the new row button in the list pane is drawn')
        # at most 3 rows per picture (6 cells: a phone is 1, a desktop 2): three desktops, or two desktops and two phones, are fine
        phone = {'items': []}
        for ok in ([desk, desk, desk], [desk, desk, phone, phone], [phone, phone, desk, phone, phone]):
            res, _ = self.check_ok({'topic': 't', 'spec': {'boards': [{'title': 'x', 'phones': ok}]}}, 1)
            self.assertEqual(len(res['images'][0]['phones']), len(ok))
        # more than 3 rows, panes on a phone, tabs on a desktop, a desktop without panes: all errors
        def err(doc, want):
            code, out, msg, _, _ = run(doc)
            self.assertEqual(code, 2, msg)
            self.assertIn(want, msg)
        many = {'topic': 't', 'spec': {'boards': [{'title': 'x', 'phones': [desk, desk, desk, phone]}]}}
        err(many, 'at most 3 rows')
        lone = {'topic': 't', 'spec': {'boards': [{'title': 'x', 'phones': [phone, desk, phone, desk]}]}}
        err(lone, 'a phone alone before a desktop window takes a row')
        phone_panes = {'topic': 't', 'spec': {'boards': [{'title': 'x', 'phones': [{'panes': [{'items': []}]}]}]}}
        err(phone_panes, 'only a desktop window has panes')
        desk_tabs = {'topic': 't', 'spec': {'boards': [{'title': 'x', 'phones': [dict(desk, tabs=['a', 'b'])]}]}}
        err(desk_tabs, 'a desktop window has no bottom tab bar')
        no_panes = {'topic': 't', 'spec': {'boards': [{'title': 'x', 'phones': [{'desktop': True}]}]}}
        err(no_panes, 'panes')

    def test_grid_places_cells_side_by_side(self):
        # a full Mac marketplace page: App Store style rows, three per row; the three buttons of a row are at the same
        # height, left to right
        cell = {'type': 'row', 'text': '台股大盤', 'sub': '一頁看完今天的台股', 'image': True, 'button': '試用', 'new': True}
        desk = {'desktop': True, 'panes': [{'items': [{'type': 'grid', 'columns': 3, 'items': [cell] * 5}]}]}
        doc = {'topic': 'Mac 市集', 'version': 1, 'spec': {'boards': [{'title': '整頁', 'phones': [desk]}]}}
        res, outdir = self.check_ok(doc, 1)
        self.assertEqual(res['warnings'], [])
        with Image.open(os.path.join(outdir, '1.png')) as im:
            px = im.convert('RGB').load()
            w, h = im.size
            # buttons on each horizontal line (button fill; one split by its text is not two): three in the first row, two in
            # the second
            counts = []
            for y in range(h):
                xs = [x for x in range(0, w, 2) if px[x, y] == (250, 226, 226)]
                counts.append(sum(1 for a, b in zip([-999] + xs, xs) if b - a > 80))
        self.assertEqual(max(counts), 3)
        self.assertIn(2, counts)
        self.assertGreater(min(i for i, c in enumerate(counts) if c == 2), max(i for i, c in enumerate(counts) if c == 3))
        bad = {'topic': 't', 'spec': {'boards': [{'title': 'x', 'phones': [
            {'items': [{'type': 'grid', 'columns': 5, 'items': []}]}]}]}}
        code, out, msg, _, _ = run(bad)
        self.assertEqual(code, 2, msg)
        self.assertIn('columns', msg)

    def test_overflow_is_cut_and_warned(self):
        res, _ = self.check_ok(overflow_draft(), 1)
        self.assertEqual(len(res['warnings']), 2, res['warnings'])
        self.assertIn('cut off', res['warnings'][0])

    def test_long_text_at_limits(self):
        self.check_ok(long_text_draft(), 1)

    def test_max_sizes_render_fast(self):
        # within 2 seconds per picture (Python start-up and font loading included)
        self.check_ok(max_draft(), 3, max_seconds_per_image=2.0)

    def test_missing_glyphs(self):
        # checked against Iansui: characters with a substitute are not missing
        doc = load_example('draft_items')
        doc['note'] = '✓ 完成 🙂 ≈ 三成 ✗'
        res, _ = self.check_ok(doc, 2)
        self.assertEqual(res['missingGlyphs'], '🙂')

    def test_output_is_deterministic(self):
        doc = load_example('draft_items')
        _, d1 = self.check_ok(doc)
        _, d2 = self.check_ok(doc)
        with open(os.path.join(d1, '1.png'), 'rb') as a, open(os.path.join(d2, '1.png'), 'rb') as b:
            self.assertEqual(a.read(), b.read())


class Languages(unittest.TestCase):
    """The fixed text on the picture (legend, "unchanged" stamp, overflow hint) is in the language of the text the AI
    wrote on it, and the fonts have every character."""

    def lang_docs(self, lang):
        """The draft example plus a phone that overflows and is stamped: uses all the fixed text."""
        d = load_example('draft_' + lang)
        row, title = {'en': ('Row %d', 'Overflow'), 'ja': ('行 %d', 'はみ出し'), 'ko': ('행 %d', '넘침'), 'vi': ('Dòng %d', 'Tràn màn hình')}[lang]
        rows = [{'type': 'row', 'text': row % i} for i in range(30)]
        d['spec']['boards'].append({'title': title, 'phones': [
            {'items': rows, 'unchanged': True}]})
        return d

    def check_lang(self, lang):
        draft = self.lang_docs(lang)
        code, out, err, outdir, _ = run(draft)
        self.assertEqual(code, 0, err)
        res = json.loads(out)
        self.assertEqual(len(res['images']), 2)
        self.assertEqual(res['missingGlyphs'], '', 'input text has glyphs the font lacks')
        for img in res['images']:
            with Image.open(os.path.join(outdir, img['file'])) as im:
                self.assertEqual((im.width, im.height), (img['width'], img['height']))
        self.assertTrue(any('cut off' in w for w in res['warnings']))
        # every character of the fixed text can be drawn (fontTools checks the cmap): what Iansui lacks (Hangul),
        # Noto Sans CJK fills in
        R.load_font()
        for key, t in R.TEXT[lang].items():
            missing = ''.join(c for c in t.format(n=12) if not c.isspace() and ord(c) not in R.CMAP and ord(c) not in R.FALLBACK)
            self.assertEqual(missing, '', '%s %s: font lacks %r' % (lang, key, missing))

    def test_en(self):
        self.check_lang('en')
        self.assertEqual(R.TEXT['en']['stamp'], 'UNCHANGED')

    def test_ja(self):
        self.check_lang('ja')
        kana = [c for c in range(0x3041, 0x3097)] + [c for c in range(0x30A1, 0x30FB)] + [0x30FC]
        R.load_font()
        self.assertEqual(''.join(chr(c) for c in kana if c not in R.CMAP), '', 'the font lacks some kana')

    def test_ko(self):
        """Korean: legend, stamp and overflow hint can be drawn; Hangul is borrowed per character from Noto Sans CJK and is
        not counted as missing."""
        self.check_lang('ko')
        self.assertEqual(R.TEXT['ko']['stamp'], '변경 없음')

    def test_vi(self):
        """Vietnamese: legend, stamp and overflow hint can be drawn; toned letters Iansui lacks (ạ ế ữ ư ơ đ…) are
        borrowed per character from Noto Sans CJK, not counted as missing and without losing tones; Noto Sans TC, which
        follows Iansui in HTML screens, has every Vietnamese letter."""
        self.check_lang('vi')
        letters = 'ĐđĂăÂâÊêÔôƠơƯưĨĩŨũ' + ''.join(chr(c) for c in range(0x1EA0, 0x1EFA)) + 'àáãèéìíòóõùúýÀÁÃÈÉÌÍÒÓÕÙÚÝ'
        R.load_font()
        self.assertEqual(''.join(c for c in letters if ord(c) not in R.CMAP and ord(c) not in R.FALLBACK), '')
        self.assertTrue(R.use_cjk('ể') and R.use_cjk('ư') and not R.use_cjk('a') and not R.use_cjk('é'))
        self.assertEqual(''.join(c for c in letters if ord(c) not in R.font_cmap(R.CLEAN_FONT_PATH)), '')
        # decomposed tones (NFD) are composed into one character first: no missing glyphs, no lost tones
        R.MISSING.clear()
        nfd = 'Thie\u0302\u0301t ke\u0302\u0301 chuye\u0302\u0309n'
        self.assertEqual(R.clean(nfd), 'Thiết kế chuyển')
        self.assertEqual(R.MISSING, set())

    def test_vi_words_do_not_split(self):
        """Vietnamese wraps at spaces; toned letters belong to the same word as the letters around them, so words are
        never split."""
        R.load_font()
        size, maxw = 24, 200
        t = 'Liệt kê mọi phác thảo, schema và kiến trúc trong các sandbox đang chạy, mới nhất trước'
        lines = R.wrap(t, size, maxw)
        self.assertGreater(len(lines), 2)
        self.assertEqual(' '.join(lines), t)
        words = set(t.split())
        for ln in lines:
            for w in ln.split():
                self.assertIn(w, words, ln)

    def test_zh_hant_is_default(self):
        doc = load_example('draft_items')
        self.assertNotIn('lang', doc)
        _, _, _, d1, _ = run(doc)
        doc['lang'] = 'zh-Hant'
        _, _, _, d2, _ = run(doc)
        with open(os.path.join(d1, '1.png'), 'rb') as a, open(os.path.join(d2, '1.png'), 'rb') as b:
            self.assertEqual(a.read(), b.read())

    def test_every_language_has_every_text(self):
        keys = set(R.TEXT['zh-Hant'])
        for lang in R.LANGS:
            self.assertEqual(set(R.TEXT[lang]), keys, lang)
            # the overflow hint must fit on one line (with 999 items too), or it would be cut to "…"
            R.load_font()
            more = R.TEXT[lang]['more'].format(n=999)
            self.assertLessEqual(R.tl(more, 24), R.PW - 68, '%s: %r does not fit in the phone' % (lang, more))

    def test_text_lang(self):
        cases = [
            (['每個 ETF 的比例放在代號下面一行'], 'zh-Hant'),
            (['QQQ VOO VTI 的目標比例'], 'zh-Hant'),                 # Chinese with English words
            (["Each ETF's weights now sit on one short line under the ticker"], 'en'),
            (['The 今天 tab moves to the left'], 'en'),              # English with one Chinese word
            (['今回の変更：一覧に検索を追加'], 'ja'),                  # Japanese with many Han characters
            (['設定・通知・帳號'], 'zh-Hant'),                        # "・" is not kana
            (['목록 위에 전환을 추가'], 'ko'),
            (['ETF 비중을 티커 아래 한 줄로'], 'ko'),                   # Korean with English words
            (['대한민국(大韓民國) 지도'], 'ko'),                        # Korean occasionally uses Han characters
            (['The 설정 tab moves to the left'], 'en'),              # English with one Korean word
            (['Thêm nút chuyển phía trên danh sách'], 'vi'),
            (['Cài đặt'], 'vi'),
            (['Tỷ trọng ETF nằm dưới mã cổ phiếu'], 'vi'),          # Vietnamese with English words
            (['The Cài đặt tab moves to the left of the list'], 'en'),  # English with one Vietnamese word
            (['Café menu with crème brûlée and a résumé page'], 'en'),  # French é è û is not Vietnamese
            (['Thie\u0302\u0301t ke\u0302\u0301 mới'], 'vi'),             # decomposed tones (NFD)
            (['40%', '$1,500', ''], None),
        ]
        for texts, want in cases:
            self.assertEqual(R.text_lang(texts), want, texts)

    def test_picture_lang(self):
        """First the descriptions meant for people (topic, note, picture titles, notes under phones), then the text on the
        screens, and lang when neither tells."""
        def lang_of(doc):
            return R.picture_lang(R.parse_input(json.dumps(doc, ensure_ascii=False)))
        for name, want in (('draft', 'zh-Hant'), ('draft_en', 'en'), ('draft_ja', 'ja'), ('draft_ko', 'ko'), ('draft_vi', 'vi')):
            doc = load_example(name)
            doc['lang'] = 'zh-Hant' if want == 'en' else 'en'
            self.assertEqual(lang_of(doc), want, name)
        # descriptions in Chinese, screens in English (drawing the English version of an app): the legend is for the person
        # looking at the picture, so it follows the descriptions
        doc = {'topic': '持股追蹤', 'note': '每檔 ETF 的比例改成一行', 'spec': {'boards': [
            {'title': '目標比例對照', 'phones': [{'items': [
                {'type': 'title', 'text': 'ETF Allocation'},
                {'type': 'row', 'text': 'VOO', 'sub': 'Target 40% · Now 37%', 'right': '-3.0%'},
                {'type': 'buttons', 'items': ['Add ETF', 'Edit targets']}]}]}]}}
        self.assertEqual(lang_of(doc), 'zh-Hant')
        # the descriptions don't tell (digits only): use the text on the screens
        doc.update(topic='2026', note='')
        doc['spec']['boards'][0]['title'] = '1'
        self.assertEqual(lang_of(doc), 'en')
        # no letters, Han characters or kana anywhere: use the account language, Traditional Chinese if none is given
        doc['spec']['boards'][0]['phones'][0]['items'] = [{'type': 'row', 'text': '40%', 'right': '$1,500'}]
        for lang in R.LANGS:
            doc['lang'] = lang
            self.assertEqual(lang_of(doc), lang)
        del doc['lang']
        self.assertEqual(lang_of(doc), 'zh-Hant')

    def test_fixed_words_follow_the_picture_not_the_account(self):
        """An all-English draft must not get a Chinese legend: whatever the account language (lang), the picture is
        byte-for-byte the same."""
        for name in ('draft', 'draft_en', 'draft_ja', 'draft_ko', 'draft_vi'):
            pngs = set()
            for lang in R.LANGS:
                doc = load_example(name)
                doc['lang'] = lang
                code, _, err, outdir, _ = run(doc)
                self.assertEqual(code, 0, err)
                with open(os.path.join(outdir, '1.png'), 'rb') as f:
                    pngs.add(f.read())
            self.assertEqual(len(pngs), 1, name)

    def test_note_is_drawn_as_is(self):
        """The note is drawn as is under the title, with no "What changed in this version:" prefix (the red text and the
        legend already say it is new)."""
        note = 'Weights now sit on one short line'
        drawn = []
        txt = R.txt
        R.txt = lambda d, xy, t, size=28, col=R.INK, bold=False: drawn.append((t, col)) or R.tl(t, size, bold)
        try:
            d = ImageDraw.Draw(Image.new('RGB', (2470, 800), R.WHITE))
            R.load_font()
            R.draw_header(d, 2470, 'Title', '1', 'Topic', 2, note, R.legend())
        finally:
            R.txt = txt
        self.assertIn((note, R.RED), drawn)
        for lang in R.LANGS:
            self.assertNotIn('changed', R.TEXT[lang])

    def test_legend_sits_top_right_on_the_narrowest_draft(self):
        """Drafts with one or two phones are the narrowest (two columns wide); the legend still sits top right in every
        language (English that is too long would be pushed below the note)."""
        W = R.EDGE + 2 * R.PW + R.PGAP + R.EDGE
        spots = []
        draw_legend = R.draw_legend
        R.draw_legend = lambda d, x, y, legend: spots.append(y)
        try:
            R.load_font()
            for lang in R.LANGS:
                R.set_lang(lang)
                R.draw_header(ImageDraw.Draw(Image.new('RGB', (W, 600), R.WHITE)), W, 'Title', '1', 'Topic', 2, 'Note',
                              R.legend())
        finally:
            R.draw_legend = draw_legend
            R.set_lang('zh-Hant')
        self.assertEqual(spots, [36] * len(R.LANGS))

    def test_draft_margins_are_as_narrow_as_they_can_be(self):
        """Wide side edges or a wide gap between the two phones make the phones small in the app. The two phones take
        over 90% of the picture width, and the areas of the left and right phones neither overlap nor leave the picture."""
        W = R.EDGE + 2 * R.PW + R.PGAP + R.EDGE
        self.assertGreaterEqual(2 * R.PW / W, 0.94)
        self.assertGreaterEqual(R.EDGE, R.PHONE_PAD, 'the phone range stays inside the picture')
        self.assertGreaterEqual(R.PGAP, 2 * R.PHONE_PAD, 'the two phone ranges do not overlap')

    def test_draft_text_never_runs_past_its_width(self):
        """The margins at the picture edge and between phones are narrow, so notes and header text must not run past
        their width: punctuation that doesn't fit at the end of a line moves to the next line with the word before it
        (hanging punctuation sticks out one or two characters, into the next phone's notes or past the picture edge).
        Elsewhere punctuation still hangs."""
        R.load_font()
        size = 26
        maxw = R.tl('好' * 19, size)
        texts = [
            '好' * 19 + '。' + '好' * 5,
            '好' * 18 + '「」。' + '好' * 30,
            '好' * 17 + '（好）。' + '好' * 30,
            '點「看全部」會打開清單（最多 20 筆）。點任何一筆就進到那一筆的內容，再點一次回到清單……都不用另外存檔。',
            'Tap "See all" to open the list (up to 20 rows). Tap any row to open it, then tap again to go back.',
            '「すべて見る」をタップすると一覧が開きます（最大 20 件）。もう一度タップすると戻ります。チェックボックスー。',
            'a https://example.com/' + 'a' * 13 + '。' + '好' * 5,
            'https://example.com/' + 'a' * 17 + '）。' + '好' * 5,
        ]
        for t in texts:
            with self.subTest(t[:14]):
                lines = R.wrap(t, size, maxw, hang=False)
                self.assertEqual(''.join(lines).replace(' ', ''), t.replace(' ', ''), 'no text is lost')
                self.assertGreater(len(lines), 1)
                for ln in lines:
                    self.assertLessEqual(R.tl(ln, size), maxw, ln)
                    self.assertNotIn(ln[0], R.NO_START, ln)
                    self.assertNotIn(ln[-1], R.NO_END, ln)
        t = texts[0]
        self.assertEqual(R.wrap(t, size, maxw, hang=False), ['好' * 18, '好。' + '好' * 5])
        self.assertEqual(R.wrap(t, size, maxw), ['好' * 19 + '。', '好' * 5], 'hanging punctuation stays the default')
        self.assertGreater(R.tl(R.wrap(t, size, maxw)[0], size), maxw)
        # the notes height uses the same wrapping
        self.assertEqual(R.notes_height([(t, R.RED)], maxw + 26), 2 * (size + 8) + 12)


class RenderErrors(unittest.TestCase):
    def check_err(self, doc=None, want=(), raw=None, args=None):
        code, out, err, _, _ = run(doc, raw=raw, args=args)
        self.assertEqual(code, 2, 'stdout=%r stderr=%r' % (out, err))
        self.assertEqual(out, '')
        self.assertTrue(err.endswith('\n'))
        self.assertEqual(err.count('\n'), 1, 'stderr must be one line: %r' % err)
        for w in want:
            self.assertIn(w, err)
        return err

    def test_bad_json_and_args(self):
        self.check_err(raw=b'{"topic": "x",', want=['not valid JSON'])
        self.check_err(raw=b'\xff\xfe', want=['UTF-8'])
        self.check_err(raw=b'[]', want=['input: must be an object'])
        self.check_err(raw=b'{}', args=[], want=['usage'])

    def test_field_errors(self):
        draft = load_example('draft_items')
        cases = []

        def case(mut, *want):
            d = copy.deepcopy(draft)
            mut(d)
            cases.append((d, want))

        case(lambda d: d.pop('topic'), 'topic: is required')
        case(lambda d: d.update(version='3'), 'version: must be an integer')
        case(lambda d: d.update(lang='fr'), 'lang: must be one of "zh-Hant", "en", "ja", "ko", "vi", got "fr"')
        case(lambda d: d.update(lang='zh-TW'), 'lang: must be one of "zh-Hant", "en", "ja", "ko", "vi"')
        case(lambda d: d.update(lang='ko-KR'), 'lang: must be one of "zh-Hant", "en", "ja", "ko", "vi"')
        case(lambda d: d.update(lang='vi-VN'), 'lang: must be one of "zh-Hant", "en", "ja", "ko", "vi"')
        case(lambda d: d.update(lang=1), 'lang: must be one of "zh-Hant", "en", "ja", "ko", "vi", got 1')
        case(lambda d: d.update(extra=1), 'unknown field "extra"')
        case(lambda d: d.pop('spec'), 'spec: is required')
        case(lambda d: d['spec']['boards'][0]['phones'][0]['items'][0].update(type='header'),
             'spec.boards[0].phones[0].items[0].type: unknown item type "header"')
        case(lambda d: d['spec']['boards'][0]['phones'][0]['items'][1].update(selected=2),
             'spec.boards[0].phones[0].items[1].selected: is 2 but there are only 2 items')
        case(lambda d: d['spec']['boards'][0]['phones'][0]['items'][1].update(new='yes'),
             'items[1].new: must be true or false')
        case(lambda d: d['spec']['boards'][0]['phones'][0].update(tabs=['a', 'b'], tab='c'),
             'phones[0].tab: "c" is not one of tabs')
        case(lambda d: d['spec']['boards'][0]['phones'][0]['items'][0].update(text=''),
             'items[0].text: must not be empty')
        case(lambda d: d['spec']['boards'][0]['phones'][0]['notes'].append('字串'),
             'phones[0].notes[3]: must be an object')
        for d, want in cases:
            with self.subTest(want=want[0]):
                self.check_err(d, want)

    def test_limits(self):
        # count limits
        d = load_example('draft_items')
        d['spec']['boards'] = d['spec']['boards'] * 6
        code, out, err, _, _ = run(d)
        self.assertEqual(code, 0, err)    # no limit on the number of boards
        self.assertEqual(len(json.loads(out)['images']), 12)
        d = load_example('draft_items')
        d['spec']['boards'][0]['phones'] += d['spec']['boards'][0]['phones'][:3]
        self.check_err(d, ['spec.boards[0].phones: has 7 entries, max is 6'])
        d = load_example('draft_items')
        d['spec']['boards'][0]['phones'][0]['items'] = [{'type': 'gap'}] * 61
        self.check_err(d, ['items: has 61 entries, max is 60'])
        d = load_example('draft_items')
        d['spec']['boards'][0]['phones'][0]['notes'] = [{'text': 'x'}] * 9
        self.check_err(d, ['notes: has 9 entries, max is 8'])
        d = load_example('draft_items')
        d['spec']['boards'][0]['phones'][0]['items'] = [{'type': 'card', 'items': [{'type': 'gap'}] * 60}] * 2
        self.check_err(d, ['too many items in one phone (max 120'])
        d = load_example('draft_items')
        d['spec']['boards'][0]['phones'][0]['items'] = [{'type': 'card', 'items': [
            {'type': 'card', 'items': [{'type': 'card', 'items': [{'type': 'card', 'items': []}]}]}]}]
        self.check_err(d, ['nested at most 3 levels'])
        # length limits
        d = load_example('draft_items')
        d['topic'] = '字' * 81
        self.check_err(d, ['topic: is 81 characters long, max is 80'])
        d = load_example('draft_items')
        d['note'] = '字' * 301
        self.check_err(d, ['note: is 301 characters long, max is 300'])
        # too-long text inside a draft: cut to the limit and drawn anyway, warnings say what was cut (topic and note above
        # are still errors)
        for mut, want in (
                (lambda d: d['spec']['boards'][1].update(title='字' * 81),
                 'boards[1].title: was 81 characters long, cut to 80'),
                (lambda d: d['spec']['boards'][0]['phones'][0]['items'][0].update(text='字' * 81),
                 'boards[0].phones[0].items[0].text: was 81 characters long, cut to 80'),
                (lambda d: d['spec']['boards'][0]['phones'][0]['items'].append({'type': 'para', 'text': '字' * 301}),
                 'boards[0].phones[0].items[3].text: was 301 characters long, cut to 300')):
            d = load_example('draft_items')
            mut(d)
            code, out, err, _, _ = run(d)
            with self.subTest(want=want):
                self.assertEqual(code, 0, err)
                self.assertIn(want, json.loads(out)['warnings'])
        d = load_example('draft_items')
        d['spec']['boards'][0]['phones'][0]['items'][0] = {'type': 'picture', 'height': 900}
        self.check_err(d, ['items[0].height: is 900, must be between 40 and 800'])
        self.check_err(raw=b'{"topic":"' + b'a' * R.MAX_INPUT_BYTES + b'"}', want=['larger than'])


class RenderDraftLenient(unittest.TestCase):
    """Small problems in a draft are fixed and drawn anyway, other errors are listed all at once (so a draft is not
    rejected again and again, one error at a time)."""

    def test_small_problems_are_fixed_and_warned(self):
        # typical mistakes: an extra layout in spec, extra value/sub on items, a label of 17 characters (limit 12)
        d = load_example('draft_items')
        d['spec']['layout'] = 'two-column'
        items = d['spec']['boards'][0]['phones'][0]['items']
        items.append({'type': 'field', 'label': '量能倍數（今日量 ÷ 5 日均量）', 'value': '2.0 倍'})
        items.append({'type': 'dropdown', 'text': '排序：成交值', 'value': 'amount'})
        items.append({'type': 'line', 'text': '台積電', 'sub': '2330'})
        # text in an unknown field while the expected field is empty: that field is used as the expected one
        items.append({'type': 'sub', 'sub': '9/25 週五'})
        items.append({'type': 'chips', 'chips': ['量能', '漲幅']})
        d['spec']['boards'][0]['phones'][1]['items'][3]['lable'] = 'x'
        code, out, err, outdir, _ = run(d)
        self.assertEqual(code, 0, err)
        res = json.loads(out)
        w = res['warnings']
        self.assertIn('spec: ignored unknown field "layout" (allowed: boards, css)', w)
        self.assertIn('boards[0].phones[0].items[3].label: was 17 characters long, cut to 12', w)
        self.assertIn('boards[0].phones[0].items[4]: ignored unknown field "value" (allowed: type, new, text)', w)
        self.assertIn('boards[0].phones[0].items[5]: ignored unknown field "sub" (allowed: type, new, text, right, tag, bold)', w)
        self.assertIn('boards[0].phones[0].items[6]: used unknown field "sub" as "text"', w)
        self.assertIn('boards[0].phones[0].items[7]: used unknown field "chips" as "items"', w)
        self.assertIn('boards[0].phones[1].items[3]: ignored unknown field "lable" '
                      '(allowed: type, new, text, sub, right, badge, tag, chevron, image, button)', w)
        self.assertEqual(len(res['images']), 2)
        for img in res['images']:
            self.assertTrue(os.path.exists(os.path.join(outdir, img['file'])))

    def test_every_error_at_once(self):
        d = load_example('draft_items')
        ph = d['spec']['boards'][0]['phones'][0]
        ph['items'][0] = {'type': 'header', 'text': 'x'}
        ph['items'].append({'type': 'picture', 'height': 900})
        ph['notes'].append('字串')
        d['spec']['boards'][1]['phones'][1]['items'][1]['selected'] = 9
        err = RenderErrors.check_err(self, d)
        self.assertTrue(err.startswith('4 problems; fix them all, then call again: '
                                       '(1) boards[0].phones[0].items[0].type: unknown item type "header"'), err)
        self.assertIn('; (2) boards[0].phones[0].items[3].height: is 900, must be between 40 and 800', err)
        self.assertIn('; (3) boards[0].phones[0].notes[3]: must be an object, got string', err)
        self.assertIn('; (4) boards[1].phones[1].items[1].selected: is 9, must be between 0 and 4', err)
        self.assertNotIn('spec.', err)

    def test_one_error_keeps_its_message(self):
        d = load_example('draft_items')
        d['spec']['boards'][0]['phones'][0]['items'][0] = {'type': 'header', 'text': 'x'}
        err = RenderErrors.check_err(self, d)
        self.assertTrue(err.startswith('spec.boards[0].phones[0].items[0].type: unknown item type "header"'), err)

    def test_long_error_lists_are_cut(self):
        d = load_example('draft_items')
        d['spec']['boards'][0]['phones'][0]['items'] = [{'type': 'nope'}] * 25
        err = RenderErrors.check_err(self, d)
        self.assertTrue(err.startswith('25 problems;'), err)
        self.assertIn('(20) boards[0].phones[0].items[19].type', err)
        self.assertNotIn('(21) ', err)
        self.assertTrue(err.rstrip().endswith('; and 5 more'), err)

def designs_go():
    # the sandbox_draft tool's description lives in the server (server/mcp/designs.go in this repository)
    path = os.path.join(HERE, '..', 'server', 'mcp', 'designs.go')
    if not os.path.exists(path):
        raise unittest.SkipTest('server/mcp/designs.go is not in this checkout')
    with open(path, encoding='utf-8') as f:
        return f.read()


class ToolDescription(unittest.TestCase):
    """The sandbox_draft description and parameters (internal/mcp/designs.go) match the renderer."""

    def test_screen_sizes(self):
        """The screen sizes in the description are the areas pasted into the phone frame and desktop window, in CSS px."""
        src = designs_go()
        for (x0, y0, x1, y1), cw in ((R.PHONE_AREA, R.PHONE_CSS_W), (R.DESK_AREA, R.DESK_CSS_W)):
            ch = int(round((y1 - y0) / ((x1 - x0) / cw)))
            self.assertIn('%d×%d' % (cw, ch), src)

    def test_icons_match_css(self):
        """The icons the description lists are exactly those draft.css has (same list, same order)."""
        import re
        listed = re.search(r'const draftIcons = "([^"]*)"', designs_go()).group(1).split()
        with open(R.CSS_PATH, encoding='utf-8') as f:
            have = re.findall(r'^\.ic-([a-z0-9-]+)\{', f.read(), re.M)
        self.assertEqual(listed, have)

    def test_classes_exist(self):
        with open(R.CSS_PATH, encoding='utf-8') as f:
            css = f.read()
        for cls in ('muted', 'scribble', 'img', 'switch', 'ic'):
            self.assertIn('.%s ' % cls, css + ' ', cls)

    def test_limits(self):
        src = designs_go()
        self.assertIn('"html":{"type":"string","maxLength":%d' % R.SCREEN_HTML_MAX, src)
        self.assertIn('"css":{"type":"string","maxLength":%d' % R.SCREEN_CSS_MAX, src)


# Simplified Chinese characters that once came out as boxes in drafts, plus Hangul
REPORTED_CHARS = '传动图对师开张弹换时显竖满简约纸综编艺节视认说贴轻辑这进选页顿频风한글'


def html_doc(*phones, css=None, title='畫面', topic='HTML 畫面'):
    spec = {'boards': [{'title': title, 'phones': list(phones)}]}
    if css is not None:
        spec['css'] = css
    return {'topic': topic, 'version': 1, 'spec': spec}


def screen_origin(rect, desktop=False):
    """An area from phones → the screen's top left on the picture and the scale (CSS px → picture px)."""
    x0, y0 = rect[0] + R.PHONE_PAD, rect[1] + R.PHONE_PAD
    ax0, ay0, ax1, _ = R.DESK_AREA if desktop else R.PHONE_AREA
    return x0 + ax0, y0 + ay0, (ax1 - ax0) / (R.DESK_CSS_W if desktop else R.PHONE_CSS_W)


class HtmlChecks(unittest.TestCase):
    """Static checks of screen HTML: no Chromium needed, blocked before shooting, every problem listed at once."""

    def test_rejects_what_could_load_or_run(self):
        bad = [
            '<script>alert(1)</script>',
            '<iframe src="https://example.com"></iframe>',
            '<div onclick="x()">a</div>',
            '<img src="https://example.com/a.png">',
            '<img src="file:///etc/passwd">',
            '<link rel="stylesheet" href="https://example.com/a.css">',
            '<style>@import url(https://example.com/a.css);</style>',
            '<div style="background:url(https://example.com/a.png)">a</div>',
            '<a href="javascript:alert(1)">a</a>',
            '<svg><image href="https://example.com/a.png"/></svg>',
            '<meta http-equiv="refresh" content="0;url=https://example.com">',
            '<object data="x.pdf"></object>',
        ]
        code, _, err, _, _ = run(html_doc(*[{'html': h} for h in bad[:6]]))
        self.assertEqual(code, 2, err)
        for i in range(6):
            self.assertIn('boards[0].phones[%d].html' % i, err)
        for want in ('<script> is not allowed', '<iframe> is not allowed', 'event handlers are not allowed',
                     'nothing is loaded from a link', '<link> is not allowed'):
            self.assertIn(want, err)
        for h in bad[6:]:
            with self.subTest(h):
                code, _, err, _, _ = run(html_doc({'html': h}))
                self.assertEqual(code, 2, err)
                self.assertIn('boards[0].phones[0].html', err)
        code, _, err, _, _ = run(html_doc({'html': '<p>a</p>'}, css='.a{background:url(//example.com/a.png)}'))
        self.assertEqual(code, 2, err)
        self.assertIn('css: url(//example.com/a.png)', err)

    def test_size_and_type(self):
        code, _, err, _, _ = run(html_doc({'html': '<p>' + 'a' * R.SCREEN_HTML_MAX + '</p>'}))
        self.assertEqual(code, 2)
        self.assertIn('max is %d' % R.SCREEN_HTML_MAX, err)
        code, _, err, _, _ = run(html_doc({'html': ['<p>a</p>']}))
        self.assertEqual(code, 2)
        self.assertIn('must be a string of HTML', err)

    def test_language_from_screen_text_not_tags(self):
        """The text on the screen decides the legend language: English words in tags and styles don't count."""
        doc = R.parse_input(json.dumps(html_doc(
            {'html': '<div class="muted" style="display:flex;align-items:center">設定</div><p>帳號與通知</p>'},
            title='1', topic='2'), ensure_ascii=False))
        self.assertEqual(R.picture_lang(doc), 'zh-Hant')
        doc = R.parse_input(json.dumps(html_doc({'html': '<p>Settings</p><p>Account</p>'}, title='1', topic='2')))
        self.assertEqual(R.picture_lang(doc), 'en')


@unittest.skipUnless(R.chrome_path(), 'Chromium is not installed (the server image: chromium-headless-shell; elsewhere set DRAFT_CHROME)')
class HtmlScreens(unittest.TestCase):
    """HTML screens really shot with Chromium: position, red tint, fading, warnings, security."""

    def check_ok(self, doc, n=1):
        code, out, err, outdir, _ = run(doc)
        self.assertEqual(code, 0, err)
        res = json.loads(out)
        self.assertEqual(len(res['images']), n)
        return res, outdir

    def board(self, res, outdir, i=0):
        return Image.open(os.path.join(outdir, res['images'][i]['file'])).convert('RGB')

    def test_new_is_red_the_rest_gray(self):
        html = ('<div class="new" style="position:fixed;left:20px;top:20px;width:150px;height:150px;background:#000"></div>'
                '<div style="position:fixed;left:220px;top:20px;width:150px;height:150px;background:#2a5"></div>'
                '<div style="position:fixed;left:20px;bottom:20px;width:150px;height:60px;background:#000"></div>')
        res, outdir = self.check_ok(html_doc({'html': html}))
        im = self.board(res, outdir)
        ox, oy, s = screen_origin(res['images'][0]['phones'][0])
        r, g, b = im.getpixel((int(ox + 95 * s), int(oy + 95 * s)))
        self.assertTrue(r > 180 and g < 100 and b < 100, (r, g, b))      # new: red
        r, g, b = im.getpixel((int(ox + 295 * s), int(oy + 95 * s)))
        self.assertTrue(r == g == b and 60 < r < 200, (r, g, b))          # colours turn gray too
        r, g, b = im.getpixel((int(ox + 95 * s), int(oy + (R.PHONE_AREA[3] - R.PHONE_AREA[1]) - 50 * s)))
        self.assertTrue(r == g == b and r < 40, (r, g, b))               # position: fixed; bottom sits at the bottom of the screen
        self.assertEqual(res['warnings'], [])

    def test_unchanged_is_faint_and_stamped(self):
        res, outdir = self.check_ok(html_doc({'html': '<div style="position:fixed;inset:0;background:#000"></div>', 'unchanged': True}))
        im = self.board(res, outdir)
        ox, oy, s = screen_origin(res['images'][0]['phones'][0])
        r, g, b = im.getpixel((int(ox + 40 * s), int(oy + 40 * s)))
        self.assertTrue(r == g == b and 100 < r < 130, (r, g, b))

    def test_shared_css_and_desktop(self):
        css = '.blk{position:fixed;left:0;top:0;width:100px;height:100px;background:#000}'
        res, outdir = self.check_ok(html_doc({'html': '<div class="blk"></div>'},
                                             {'desktop': True, 'title': 'Mac', 'html': '<div class="blk"></div>'}, css=css))
        im = self.board(res, outdir)
        phone, desk = res['images'][0]['phones']
        self.assertEqual(desk[2], R.DW + 2 * R.PHONE_PAD)
        for rect, desktop in ((phone, False), (desk, True)):
            ox, oy, s = screen_origin(rect, desktop)
            self.assertLess(im.getpixel((int(ox + 50 * s), int(oy + 50 * s)))[0], 40)

    def test_overflow_and_unknown_icon_warn(self):
        res, _ = self.check_ok(html_doc({'html': '<div style="height:2000px"></div><i class="ic ic-nope"></i><i class="ic ic-search"></i>'}))
        text = ' '.join(res['warnings'])
        self.assertRegex(text, r'board 1 phone 1: the screen is 20\d\dpx tall but the phone shows 878px; the rest is cut off')
        self.assertIn('no such icon: ic-nope', text)
        self.assertNotIn('ic-search', text)

    def test_missing_glyph_and_items_ignored(self):
        res, _ = self.check_ok(html_doc({'html': '<p>完成 🙂</p>', 'items': [{'type': 'title', 'text': 'x'}]}))
        self.assertEqual(res['missingGlyphs'], '🙂')
        self.assertTrue(any('items: ignored' in w for w in res['warnings']), res['warnings'])

    def test_simplified_chinese_and_system_font_names(self):
        """Simplified Chinese and Hangul can be drawn; CSS naming system fonts the rendering machine lacks (PingFang SC,
        Microsoft YaHei) shoots exactly the same as naming Noto Sans CJK SC."""
        text = '素材剪辑工作台 视频 弹窗 한글'
        p = '<p style="margin:0;font-size:28px;line-height:40px;font-family:%s">' + text + '</p>'
        res, outdir = self.check_ok(html_doc({'html': p % "'PingFang SC', sans-serif"},
                                             {'html': p % "'Microsoft YaHei'"},
                                             {'html': p % "'Noto Sans CJK SC'"}))
        self.assertEqual(res['missingGlyphs'], '')
        im = self.board(res, outdir)
        crops = []
        for rect in res['images'][0]['phones']:
            ox, oy, s = screen_origin(rect)
            crops.append(im.crop((int(ox), int(oy), int(ox + 380 * s), int(oy + 48 * s))).tobytes())
        self.assertEqual(crops[0], crops[2], 'PingFang SC is not drawn with Noto Sans CJK SC')
        self.assertEqual(crops[1], crops[2], 'Microsoft YaHei is not drawn with Noto Sans CJK SC')
        self.assertGreater(sum(1 for v in crops[2][::3] if v < 128), 200)

    def test_data_images_and_fragments_allowed(self):
        png = 'data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNkYPhfDwAChwGA60e6kgAAAABJRU5ErkJggg=='
        html = ('<img src="%s" style="width:40px"><svg width="40" height="40"><defs><circle id="c" cx="20" cy="20" r="10"/></defs>'
                '<use href="#c"/></svg><a href="https://example.com">連結</a><div style="background:url(%s)">x</div>' % (png, png))
        self.check_ok(html_doc({'html': html}))

    def test_page_cannot_load_or_run_anything(self):
        """Should the static checks miss something, the CSP and the missing network still hold: not one request from the
        screen reaches a local HTTP server, and scripts don't run."""
        import http.server
        import threading
        hits = []

        class H(http.server.BaseHTTPRequestHandler):
            def do_GET(self):
                hits.append(self.path)
                self.send_response(200)
                self.end_headers()

            def log_message(self, *a):
                pass

        srv = http.server.HTTPServer(('127.0.0.1', 0), H)
        threading.Thread(target=srv.serve_forever, daemon=True).start()
        u = 'http://127.0.0.1:%d' % srv.server_address[1]
        html = ('<img src="{u}/img"><iframe src="{u}/frame"></iframe><iframe src="file:///etc/hostname"></iframe>'
                '<link rel="stylesheet" href="{u}/css"><div style="width:50px;height:50px;background:url({u}/bg)"></div>'
                '<script>document.documentElement.style.background="#f00";fetch("{u}/fetch")</script>'
                '<object data="{u}/obj"></object><video src="{u}/video" autoplay></video>').format(u=u)
        work = tempfile.mkdtemp(prefix='render_test_')
        _TMP.append(work)
        os.chmod(work, 0o755)
        with open(R.CSS_PATH, encoding='utf-8') as f:
            base = f.read()
        path = os.path.join(work, 'screen.html')
        with open(path, 'w', encoding='utf-8') as f:
            f.write(R.screen_document(base, '', html, 'en'))
        os.chmod(path, 0o644)
        c = R.Chrome(work, time.monotonic() + 20)
        try:
            c.open()
            im, _ = c.shoot('file://' + path, 390, 400, 1)
        finally:
            c.close()
            srv.shutdown()
        self.assertEqual(hits, [])
        reds = sum(1 for r, g, b in im.getdata() if r > 200 and g < 80 and b < 80)
        self.assertEqual(reds, 0, 'a script ran')

    @unittest.skipUnless(hasattr(os, 'geteuid') and os.geteuid() == 0, 'only when running as root (like the server)')
    def test_chrome_runs_as_nobody_without_secrets(self):
        os.environ['DRAFT_TEST_SECRET'] = 'do-not-leak'
        work = tempfile.mkdtemp(prefix='render_test_')
        _TMP.append(work)
        os.chmod(work, 0o755)
        c = R.Chrome(work, time.monotonic() + 20)
        try:
            c.open()
            with open('/proc/%d/status' % c.pid) as f:
                uid = [ln.split()[1] for ln in f if ln.startswith('Uid:')][0]
            try:
                with open('/proc/%d/environ' % c.pid, 'rb') as f:
                    env = f.read()
            except PermissionError:
                env = b''       # no CAP_SYS_PTRACE in a container: even root can't read nobody's environment, which is better still
        finally:
            c.close()
            del os.environ['DRAFT_TEST_SECRET']
        self.assertEqual(int(uid), R.NOBODY)
        self.assertNotIn(b'do-not-leak', env)

    @unittest.skipUnless(os.path.exists('/proc/self/status'), 'needs /proc (Linux)')
    def test_chrome_dies_with_the_renderer(self):
        """When the renderer is killed (a Go-side timeout is SIGKILL), Chromium goes with it and is not left behind on the
        server."""
        script = ('import importlib.util, os, sys, tempfile, time\n'
                  'spec = importlib.util.spec_from_file_location("r", sys.argv[1])\n'
                  'R = importlib.util.module_from_spec(spec); spec.loader.exec_module(R)\n'
                  'work = tempfile.mkdtemp(); os.chmod(work, 0o755)\n'
                  'c = R.Chrome(work, time.monotonic() + 30); c.open()\n'
                  'print(c.pid, flush=True); time.sleep(60)\n')
        p = subprocess.Popen([sys.executable, '-I', '-c', script, RENDER], stdout=subprocess.PIPE)
        pid = int(p.stdout.readline())
        p.kill()
        p.wait()
        p.stdout.close()

        def alive():
            try:
                with open('/proc/%d/status' % pid) as f:
                    return not any(ln.startswith('State:') and 'Z' in ln.split()[1] for ln in f)
            except FileNotFoundError:
                return False

        deadline = time.time() + 5
        while alive() and time.time() < deadline:
            time.sleep(0.1)
        self.assertFalse(alive(), 'chromium %d outlived the renderer' % pid)

    def test_timeout_is_an_input_error(self):
        doc = R.parse_input(json.dumps(html_doc({'html': '<p>a</p>'})))
        doc['plang'] = 'zh-Hant'
        old = R.SHOT_TIMEOUT, R.SHOT_TIMEOUT_PER_SCREEN
        R.SHOT_TIMEOUT, R.SHOT_TIMEOUT_PER_SCREEN = 0.01, 0
        try:
            with self.assertRaises(R.InputError) as cm:
                R.shoot_screens(doc)
        finally:
            R.SHOT_TIMEOUT, R.SHOT_TIMEOUT_PER_SCREEN = old
        self.assertIn('took longer than', str(cm.exception))

    def test_timeout_grows_with_screens(self):
        self.assertEqual(R.shot_timeout(9), 33.5)
        self.assertEqual(R.shot_timeout(40), 80)
        self.assertEqual(R.shot_timeout(1000), R.SHOT_TIMEOUT_MAX)

    def test_example_is_fast(self):
        """The example (two phones and one desktop window) is drawn within 10 seconds, Chromium start-up included."""
        t = time.time()
        self.check_ok(load_example('draft'), 2)
        self.assertLess(time.time() - t, 10)


class FontAndGlyphs(unittest.TestCase):
    def test_font_and_license_present(self):
        for path in (R.FONT_PATH, R.CLEAN_FONT_PATH, R.CJK_FONT_PATH):
            self.assertTrue(os.path.exists(path), path)
        for name in ('OFL-Iansui.txt', 'OFL-NotoSansTC.txt', 'OFL-NotoSansCJK.txt'):
            with open(os.path.join(HERE, 'fonts', name), encoding='utf-8-sig') as f:
                self.assertIn('SIL OPEN FONT LICENSE Version 1.1', f.read())

    def test_common_symbols_in_font(self):
        R.load_font()
        for ch in '‧…→←／＋＝：、，。「」（）？！％～×√★□■↑↓':
            self.assertIn(ord(ch), R.CMAP, 'the font is missing %r' % ch)
        for src, dst in R.SUBST.items():
            self.assertTrue(all(ord(c) in R.CMAP for c in dst), 'substitute for %r is not in the font' % src)

    def test_clean_substitutes_and_reports(self):
        R.load_font()
        R.MISSING.clear()
        self.assertEqual(R.clean('✓ 完成\t✗'), '√ 完成 ×')
        self.assertEqual(R.MISSING, set())
        R.clean('🙂️')
        self.assertEqual(R.MISSING, {'🙂'})
        self.assertEqual(R.clean('一\n二'), '一 二')
        self.assertEqual(R.clean('一\n二', multiline=True), '一\n二')

    def test_reported_chars_are_not_missing(self):
        """Simplified Chinese characters that once came out as boxes (plus Hangul): characters Iansui lacks are drawn with
        Noto Sans CJK and not counted as missing; HTML screens can shoot them too."""
        R.load_font()
        R.MISSING.clear()
        self.assertEqual(R.clean(REPORTED_CHARS), REPORTED_CHARS)
        self.assertEqual(R.MISSING, set())
        for ch in REPORTED_CHARS:
            self.assertIsNotNone(R.glyph(ch, 28, 0), ch)
            self.assertGreater(R.adv(ch, 28), 20, ch)
        self.assertTrue(R.html_cmap() >= {ord(c) for c in REPORTED_CHARS})

    def test_fallback_glyph_sits_on_the_same_line(self):
        """In handwritten draft text, a character borrowed from Noto Sans CJK (这) sits at about the same height as Iansui's
        (這), neither floating up nor dropping down."""
        R.load_font()
        for size in (20, 28, 40):
            mk, _, top_k = R.glyph('这', size, 0)
            mi, _, top_i = R.glyph('這', size, 0)
            bot_k, bot_i = top_k + mk.height, top_i + mi.height
            self.assertLessEqual(abs(bot_k - bot_i), max(2, size // 8), (size, bot_k, bot_i))
            self.assertLessEqual(abs(top_k - top_i), max(2, size // 6), (size, top_k, top_i))

    def test_simplified_draft_has_no_missing_glyphs(self):
        doc = load_example('draft_items')
        doc['topic'] = '素材剪辑工作台'
        doc['note'] = REPORTED_CHARS
        doc['spec']['boards'][0]['title'] = '视频弹窗 轻综艺 进度'
        doc['spec']['boards'][0]['phones'][0]['items'].insert(0, {'type': 'para', 'text': REPORTED_CHARS})
        code, out, err, _, _ = run(doc)
        self.assertEqual(code, 0, err)
        self.assertEqual(json.loads(out)['missingGlyphs'], '')


if __name__ == '__main__':
    unittest.main()

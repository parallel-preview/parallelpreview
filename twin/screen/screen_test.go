package screen

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image/png"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// These drive a real headless Chromium; they skip when none is installed (PARALLELPREVIEW_CHROME names one).
const testerE2EPage = `<!doctype html><meta charset=utf-8><meta name=viewport content="width=device-width"><title>tester e2e</title>
<body style="margin:0;font:16px sans-serif">
<p id=who></p>
<button id=b style="margin:20px;width:200px;height:60px" onclick="this.textContent='pressed';localStorage.setItem('k','v')">press me</button>
<form onsubmit="event.preventDefault();document.getElementById('out').textContent='sent:'+document.getElementById('i').value">
<input id=i placeholder="your name" style="margin:20px;width:300px;height:40px">
</form>
<p id=out></p>
<div style="height:2000px"></div>
<script>document.getElementById('who').textContent = 'saved:' + (localStorage.getItem('k') || 'none') + ' w:' + innerWidth</script>`

func TestTesterScreenE2E(t *testing.T) {
	needChromium(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(testerE2EPage))
	}))
	defer srv.Close()
	ts := &Manager{Options: Options{ProfileDir: t.TempDir()}}
	defer ts.CloseAll()
	ctx := context.Background()

	shot, err := ts.Open(ctx, OpenRequest{ID: "a", URL: srv.URL, Lang: "zh-TW"})
	if err != nil {
		t.Fatal(err)
	}
	img, err := png.Decode(bytes.NewReader(shot.PNG))
	if err != nil {
		t.Fatal(err)
	}
	if b := img.Bounds(); b.Dx() != 390 || b.Dy() != 844 {
		t.Fatalf("screenshot is %dx%d, want the phone's 390x844", b.Dx(), b.Dy())
	}
	if bytes.Equal(shot.PNG, shot.Marked) {
		t.Fatal("the marked screenshot should differ from the clean one")
	}
	button := 0
	for _, m := range shot.Marks {
		if m.Text == "press me" {
			button = m.N
		}
	}
	if button == 0 || shot.Title != "tester e2e" {
		t.Fatalf("marks=%+v title=%q", shot.Marks, shot.Title)
	}
	s := ts.get("a")
	text := func(id string) string {
		v, _, _ := s.c.eval("document.getElementById('"+id+"').textContent", 5*time.Second)
		var out string
		_ = json.Unmarshal(v, &out)
		return out
	}
	if got := text("who"); got != "saved:none w:390" {
		t.Fatalf("who=%q (the page should see a 390-wide phone)", got)
	}
	if _, err := s.Act(Step{Action: "click", Mark: button}); err != nil {
		t.Fatal(err)
	}
	if got := text("b"); got != "pressed" {
		t.Fatalf("button text after the click = %q", got)
	}
	input := 0
	for _, m := range s.marks {
		if m.Text == "your name" {
			input = m.N
		}
	}
	if _, err := s.Act(Step{Action: "type", Mark: input, Text: "小林"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Act(Step{Action: "key", Key: "Enter"}); err != nil {
		t.Fatal(err)
	}
	if got := text("out"); got != "sent:小林" {
		t.Fatalf("out=%q", got)
	}
	if _, err := s.Act(Step{Action: "scroll", Direction: "down", Amount: 3}); err != nil {
		t.Fatal(err)
	}
	if v, _, _ := s.c.eval("scrollY", 5*time.Second); string(v) == "0" {
		t.Fatal("scroll did not move the page")
	}
	// open another address, then back: the first page again
	if shot, err := s.Act(Step{Action: "open", URL: srv.URL + "/other"}); err != nil || !strings.HasSuffix(shot.URL, "/other") {
		t.Fatalf("open: %v %+v", err, shot)
	}
	if shot, err := s.Act(Step{Action: "back"}); err != nil || strings.HasSuffix(shot.URL, "/other") {
		t.Fatalf("back: %v url=%s", err, shot.URL)
	}
	// the browser's own empty page before the first one is not part of what is being tried
	if _, err := s.Act(Step{Action: "back"}); !errors.Is(err, ErrBadStep) {
		t.Fatalf("back on the page the tester was sent to: %v", err)
	}
	if _, err := s.Act(Step{Action: "click", Mark: 999}); !errors.Is(err, ErrBadStep) {
		t.Fatalf("a mark that is not on the screenshot should be a bad step: %v", err)
	}

	// another tester is another browser: it cannot see what the first one stored
	if _, err := ts.Open(ctx, OpenRequest{ID: "b", URL: srv.URL}); err != nil {
		t.Fatal(err)
	}
	s2 := ts.get("b")
	if v, _, _ := s2.c.eval("document.getElementById('who').textContent", 5*time.Second); !strings.Contains(string(v), "saved:none") {
		t.Fatalf("the second tester saw the first one's storage: %s", v)
	}
	_ = ts.Close(ctx, "a")
	if ts.get("a") != nil {
		t.Fatal("closed screen is still listed")
	}
}

// Elements that only have click listeners get numbers too (a list row with el.onclick =, a card with addEventListener);
// a root that takes clicks for everything inside (as React does) is not one big mark: only the button inside is.
const testerClickE2EPage = `<!doctype html><meta charset=utf-8><meta name=viewport content="width=device-width"><title>click e2e</title>
<body style="margin:20px;font:16px sans-serif">
<ul id=l style="padding:0;list-style:none"></ul>
<div id=card style="margin:12px 0;padding:16px;background:#eee">listened card</div>
<div id=root style="padding:16px;background:#ddf"><p>delegating root</p><button id=inner>inner button</button></div>
<script>
const li = document.createElement('li'); li.textContent = 'buy milk'; li.style.padding = '8px 0';
li.onclick = () => { li.style.textDecoration = 'line-through' };
document.getElementById('l').appendChild(li);
document.getElementById('card').addEventListener('click', () => { document.getElementById('card').textContent = 'card opened' });
document.getElementById('root').addEventListener('click', () => {});
</script>`

func TestTesterScreenClickListenersE2E(t *testing.T) {
	needChromium(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(testerClickE2EPage))
	}))
	defer srv.Close()
	ts := &Manager{Options: Options{ProfileDir: t.TempDir()}}
	defer ts.CloseAll()
	shot, err := ts.Open(context.Background(), OpenRequest{ID: "c", URL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	marks := map[string]int{}
	for _, m := range shot.Marks {
		marks[m.Text]++
		if m.Text == "buy milk" {
			marks["li"] = m.N
		}
		if strings.HasPrefix(m.Text, "delegating root") {
			t.Fatalf("the delegating root container got a mark of its own: %+v", m)
		}
	}
	if marks["li"] == 0 || marks["listened card"] != 1 || marks["inner button"] != 1 {
		t.Fatalf("marks=%+v", shot.Marks)
	}
	s := ts.get("c")
	if _, err := s.Act(Step{Action: "click", Mark: marks["li"]}); err != nil {
		t.Fatal(err)
	}
	if v, _, _ := s.c.eval("document.querySelector('li').style.textDecoration", 5*time.Second); !strings.Contains(string(v), "line-through") {
		t.Fatalf("tapping the li by its mark did nothing: %s", v)
	}
	// marking must not change the page: the WeakSet lives on window, the DOM gets no attributes
	if v, _, _ := s.c.eval("document.querySelectorAll('[data-psbx-click]').length + document.body.innerHTML.includes('psbx')", 5*time.Second); string(v) != "0" {
		t.Fatalf("marking changed the page: %s", v)
	}
}

func (m *Manager) get(id string) *Screen {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.list[id]
}

func needChromium(t *testing.T) {
	t.Helper()
	if _, err := FindChromium(); err != nil {
		t.Skip(err)
	}
}

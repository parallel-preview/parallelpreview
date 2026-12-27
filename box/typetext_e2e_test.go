package box

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// Real-machine test for typing during takeover: run it in a box with the virtual display (:99) and Chromium.
//
//	SBX_IME_E2E=1 go test ./box/ -run TestTypingReachesChromium -v -count=1
//
// Same path as takeover: one POST /_sbx/input per message (boxd's real handler, box token auth, exactly how control's
// relay sends it) → textTyper → xmodmap/xdotool → a Chromium textarea. The textarea reports its content to the test on
// every change, and the test compares it character by character. One round runs with IBus and one without (Chromium
// in a box can run either way).

const imeE2EPage = `<!doctype html><meta charset=utf-8><title>IME</title>
<body style="margin:0">
<textarea id=i autofocus style="font-size:28px;width:100vw;height:100vh;box-sizing:border-box;border:0"></textarea>
<script>
const i = document.getElementById('i');
i.focus(); window.onfocus = () => i.focus(); i.onblur = () => setTimeout(() => i.focus(), 0);
let seq = 0;
const report = () => fetch('/v', {method: 'POST', body: JSON.stringify({seq: ++seq, v: i.value})});
i.addEventListener('input', report);
fetch('/ready', {method: 'POST'});
</script>`

// imeE2ESentence is 240 characters of common and rare characters and full-width punctuation, with no repeated passage (so wrong order is visible).
func imeE2ESentence() string {
	s := "請幫我把這份週報整理好寄給老闆和同事謝謝今天下午三點開會記得帶筆電與投影線上次討論的預算表還沒更新" +
		"麻煩先確認客戶名單再把合約草稿傳到共用資料夾如果有問題就直接打電話給我週末前要交出去所以請盡快處理" +
		"另外倉庫的庫存數字跟系統對不上需要有人去盤點一下順便看看冷氣是不是又壞了夏天快到了不能再拖延下去" +
		"鬱龘齉爨驫靐麤灩鑾籲讙釁鸞躪纜鑿，。、；：「」『』（）？！…—～《》〈〉【】" +
		"晚上聚餐改到七點半地點在車站旁邊的餐廳大家別遲到喔" +
		"明天早上九點要跟供應商視訊確認交貨時間請把最新的訂單數量和出貨條件整理成一頁"
	r := []rune(s)
	if len(r) > 240 {
		r = r[:240]
	}
	return string(r)
}

type imeE2E struct {
	t     *testing.T
	input string // /_sbx/input
	mu    sync.Mutex
	seq   int
	value string
	ready chan struct{}
}

func (e *imeE2E) serve() *httptest.Server {
	var once sync.Once
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			io.WriteString(w, imeE2EPage)
			return
		case "/ready":
			once.Do(func() { close(e.ready) })
		case "/v":
			var v struct {
				Seq int    `json:"seq"`
				V   string `json:"v"`
			}
			if json.NewDecoder(r.Body).Decode(&v) == nil {
				e.mu.Lock()
				if v.Seq > e.seq {
					e.seq, e.value = v.Seq, v.V
				}
				e.mu.Unlock()
			}
		}
		w.WriteHeader(http.StatusNoContent)
	}))
}

// send posts one takeover input and, like control's relay, waits for boxd's answer before the next one.
func (e *imeE2E) send(m inputMsg) {
	body, _ := json.Marshal(m)
	req, _ := http.NewRequest(http.MethodPost, e.input, bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+testBoxToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatalf("input %+v: %v", m, err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		e.t.Fatalf("input %+v: HTTP %d", m, resp.StatusCode)
	}
}

// settle waits until the textarea content has not changed for one second and returns it.
func (e *imeE2E) settle() string {
	last, stable := -1, time.Now()
	for time.Since(stable) < time.Second {
		time.Sleep(100 * time.Millisecond)
		e.mu.Lock()
		seq := e.seq
		e.mu.Unlock()
		if seq != last {
			last, stable = seq, time.Now()
		}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.value
}

func (e *imeE2E) clear() {
	e.send(inputMsg{Kind: "key", Key: "a", Modifiers: []string{"Control"}})
	e.send(inputMsg{Kind: "key", Key: "Backspace"})
	if v := e.settle(); v != "" {
		e.t.Fatalf("clear: textarea still has %q", v)
	}
}

// imeDiff describes the difference: how many characters arrived and the first wrong position.
func imeDiff(got, want string) string {
	g, w := []rune(got), []rune(want)
	i := 0
	for i < len(g) && i < len(w) && g[i] == w[i] {
		i++
	}
	return fmt.Sprintf("got %d chars want %d, first difference at %d: got %q want %q",
		len(g), len(w), i, string(g[i:min(len(g), i+5)]), string(w[i:min(len(w), i+5)]))
}

func TestTypingReachesChromium(t *testing.T) {
	if os.Getenv("SBX_IME_E2E") == "" {
		t.Skip("SBX_IME_E2E not set: needs the box's virtual screen and Chromium")
	}
	// Borrowed keycodes are recorded in a temp file; afterwards they are cleared, leaving the box's keymap as it was before the test.
	useSlotsFile(t, filepath.Join(t.TempDir(), "ime-keycodes"))
	env := newTestBox(t)
	api := newAPI(t, env)
	api.json(http.MethodPost, "/claim", testBootToken, claimRequest(nil, ""), http.StatusOK)
	t.Cleanup(func() {
		for _, k := range env.box.typer.slots {
			_ = xCmd("xmodmap", "-e", fmt.Sprintf("keycode %d =", k)).Run()
		}
	})

	rounds := []struct {
		name string
		env  []string
	}{
		{"ibus", []string{"GTK_IM_MODULE=ibus", "QT_IM_MODULE=ibus", "IBUS_ADDRESS=unix:path=/run/sbx-ibus/bus"}},
		{"noibus", nil},
	}
	for _, rd := range rounds {
		t.Run(rd.name, func(t *testing.T) {
			e := &imeE2E{t: t, input: api.url + "/_sbx/input", ready: make(chan struct{})}
			page := e.serve()
			defer page.Close()
			cmd := exec.Command("chromium", "--no-sandbox", "--test-type", "--user-data-dir="+t.TempDir(),
				"--no-first-run", "--no-default-browser-check", "--disable-features=Translate",
				"--window-position=0,0", "--window-size=900,400", "--app="+page.URL+"/")
			cmd.Env = append(os.Environ(), "DISPLAY="+displayNum, "LC_ALL=C.UTF-8")
			var drop []string
			if rd.env == nil {
				drop = []string{"GTK_IM_MODULE=", "QT_IM_MODULE=", "IBUS_ADDRESS="}
			}
			cmd.Env = filterEnv(cmd.Env, drop)
			cmd.Env = append(cmd.Env, rd.env...)
			cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
			if err := cmd.Start(); err != nil {
				t.Fatalf("chromium: %v", err)
			}
			defer func() {
				_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
				_ = cmd.Wait()
			}()
			select {
			case <-e.ready:
			case <-time.After(30 * time.Second):
				t.Fatal("test page never loaded")
			}
			// Raise the test page window and focus the textarea (setup, not the path under test).
			var win string
			for i := 0; i < 60 && win == ""; i++ {
				out, _ := xCmd("xdotool", "search", "--onlyvisible", "--pid", fmt.Sprint(cmd.Process.Pid)).Output()
				if f := strings.Fields(string(out)); len(f) > 0 {
					win = f[len(f)-1]
				} else {
					out, _ = xCmd("xdotool", "search", "--onlyvisible", "--name", "^IME").Output()
					if f := strings.Fields(string(out)); len(f) > 0 {
						win = f[len(f)-1]
					}
				}
				if win == "" {
					time.Sleep(500 * time.Millisecond)
				}
			}
			if win == "" {
				t.Fatal("test page window not found")
			}
			_ = xCmd("xdotool", "windowactivate", "--sync", win).Run()
			time.Sleep(1500 * time.Millisecond)
			_ = xCmd("xdotool", "mousemove", "300", "200", "click", "1").Run()
			time.Sleep(500 * time.Millisecond)
			e.clear()

			// 1. 240 CJK characters, one per message
			s := imeE2ESentence()
			start := time.Now()
			for _, r := range s {
				e.send(inputMsg{Kind: "text", Text: string(r)})
			}
			took := time.Since(start)
			got := e.settle()
			n := len([]rune(s))
			if n != 240 {
				t.Fatalf("sentence has %d chars, want 240", n)
			}
			t.Logf("%s one char per message: %d chars in %v (%.1f ms/char)", rd.name, n, took.Round(time.Millisecond), float64(took.Milliseconds())/float64(n))
			if got != s {
				t.Errorf("%s one char per message: %s", rd.name, imeDiff(got, s))
			} else {
				t.Logf("%s one char per message: %d/%d in order", rd.name, n, n)
			}

			// 2. A whole sentence in one message (CJK, English, digits and punctuation mixed)
			e.clear()
			whole := "請把第3季報表（Q3 v2.1）寄給 Amy 和 Ben，截止 10/15 下午5點！謝謝～"
			start = time.Now()
			e.send(inputMsg{Kind: "text", Text: whole})
			t.Logf("%s whole sentence (%d chars) in one message: boxd answered in %v", rd.name, len([]rune(whole)), time.Since(start).Round(time.Millisecond))
			if got := e.settle(); got != whole {
				t.Errorf("%s whole sentence: %s", rd.name, imeDiff(got, whole))
			} else {
				t.Logf("%s whole sentence: intact", rd.name)
			}

			// 3. English, digits, symbols; Enter and Backspace keys
			e.clear()
			ascii := `Hello World 0123456789 !@#$%^&*()_+-=[]{};':",./<>?` + "`~|\\"
			e.send(inputMsg{Kind: "text", Text: ascii})
			for _, k := range []string{"x", "y", "z"} {
				e.send(inputMsg{Kind: "key", Key: k})
			}
			e.send(inputMsg{Kind: "key", Key: "Backspace"})
			e.send(inputMsg{Kind: "key", Key: "Enter"})
			e.send(inputMsg{Kind: "text", Text: "第二行 line2"})
			wantASCII := ascii + "xy\n第二行 line2"
			if got := e.settle(); got != wantASCII {
				t.Errorf("%s ascii/keys: %s", rd.name, imeDiff(got, wantASCII))
			} else {
				t.Logf("%s ascii, digits, symbols, Enter, Backspace: all correct", rd.name)
			}

			// 4. Text after emoji and rare (extension block) characters must stay intact
			e.clear()
			tricky := []string{"開", "😀", "心", "𠀀", "𪚥", "👍🏽", "好", "é", "É", "ñ", "中", "文", "字"}
			for _, c := range tricky {
				e.send(inputMsg{Kind: "text", Text: c})
			}
			e.send(inputMsg{Kind: "text", Text: "一句話😀裡面𠀀有表情跟罕用字"})
			e.send(inputMsg{Kind: "text", Text: "後面的字都要對"})
			want := strings.Join(tricky, "") + "一句話😀裡面𠀀有表情跟罕用字" + "後面的字都要對"
			got = e.settle()
			if got != want {
				t.Errorf("%s emoji/rare: %s", rd.name, imeDiff(got, want))
			} else {
				t.Logf("%s emoji and rare characters: all arrived, text after them intact", rd.name)
			}
			if !strings.HasSuffix(got, "後面的字都要對") {
				t.Errorf("%s text after emoji/rare characters broke: %q", rd.name, got)
			}
		})
	}
}

// filterEnv removes environment variables that start with any prefix in drop.
func filterEnv(env, drop []string) []string {
	out := env[:0:0]
next:
	for _, kv := range env {
		for _, d := range drop {
			if strings.HasPrefix(kv, d) {
				continue next
			}
		}
		out = append(out, kv)
	}
	return out
}

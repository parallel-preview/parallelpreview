package box

import (
	"net/http"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

func TestAndroidTypingReachesChromium(t *testing.T) {
	if os.Getenv("SBX_ANDROID_IME_E2E") == "" {
		t.Skip("needs an attached Android emulator")
	}
	serial := "emulator-5554"
	adb := func(args ...string) string {
		t.Helper()
		out, err := exec.Command("adb", append([]string{"-s", serial}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("adb %v: %v %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	old := adb("shell", "settings", "get", "secure", "default_input_method")
	env := newTestBox(t)
	api := newAPI(t, env)
	api.json(http.MethodPost, "/claim", testBootToken, claimRequest(nil, ""), http.StatusOK)
	env.box.devices.d["e2e"] = &attachedDevice{req: DeviceAttachRequest{Platform: "android", Serial: serial}}
	e := &imeE2E{t: t, input: api.url + "/_sbx/input", ready: make(chan struct{})}
	page := e.serve()
	defer page.Close()
	port := strings.TrimPrefix(page.URL, "http://127.0.0.1:")
	adb("reverse", "tcp:18765", "tcp:"+port)
	t.Cleanup(func() { exec.Command("adb", "-s", serial, "reverse", "--remove", "tcp:18765").Run() })
	adb("shell", "am", "start", "-a", "android.intent.action.VIEW", "-d", "http://127.0.0.1:18765")
	select {
	case <-e.ready:
	case <-time.After(30 * time.Second):
		t.Fatal("Chrome did not open the input page")
	}
	adb("shell", "input", "tap", "400", "500")
	var want string
	for _, r := range []rune("中文逐字輸入測試你好世界鬱龘齉🙂") {
		e.send(inputMsg{Kind: "text", Text: string(r)})
		want += string(r)
	}
	if got := e.settle(); got != want {
		t.Fatal(imeDiff(got, want))
	}
	time.Sleep(15 * time.Second)
	sentence := "閒置後再打中文 English 123，標點與 emoji🙂 都要完整。"
	e.send(inputMsg{Kind: "text", Text: sentence})
	want += sentence
	e.send(inputMsg{Kind: "key", Key: "Backspace"})
	want = strings.TrimSuffix(want, "。")
	e.send(inputMsg{Kind: "text", Text: "abc"})
	want += "abc"
	if got := e.settle(); got != want {
		t.Fatal(imeDiff(got, want))
	}
	if got := adb("shell", "settings", "get", "secure", "default_input_method"); got != old {
		t.Fatalf("keyboard not restored: %q, want %q", got, old)
	}
	t.Logf("Android real handler: %d characters, idle input, emoji and backspace passed", len([]rune(want)))
}

package boxes

import (
	"context"
	"encoding/base64"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// review_phone_test.go — a review's phone is not thrown away while nobody opens it, and if it really is lost it is
// restored as soon as the person opens the review:
//   - The recipe and two shell scripts: how recipe.tsv is read; the stash and reinstall scripts actually run once
//     against fake adb and psbx-ios (needs bash).
//   - Against a real Postgres (skipped when TEST_POSTGRES_URI is unset): the reaper no longer freezes the box 5
//     minutes after the review, brings the just-frozen phone back in the same pass, and then discards it because it
//     cannot reach the frozen box; a phone coming back while its box sleeps freezes again; a lost phone is replaced
//     and its app reinstalled when the person opens the review.

func TestParseReviewPhones(t *testing.T) {
	tsv := "review\trv1\n" +
		"phone\t0\tandroid\tpixel_9\t15\n" +
		"app\t0\tcom.example.notes\n" +
		"app\t0\tbad pkg;rm\n" +
		"launch\t0\tcom.example.notes\n" +
		"phone\t1\tios\tiPhone 17 Pro\t26.5\n" +
		"app\t1\tcom.example.notes\tNotes.app\n" +
		"app\t1\tcom.example.evil\t../x.app\n" +
		"launch\t1\tcom.example.notes\n" +
		"phone\t2\tandroid\tpixel_9\t15\n" + // no app: does not count
		"phone\t3\twatch\tx\t1\n" +
		"junk\n"
	id, phones := parseReviewPhones(tsv)
	if id != "rv1" || len(phones) != 2 {
		t.Fatalf("review id and two phones with apps: %q %+v", id, phones)
	}
	a, i := phones[0], phones[1]
	if a.Platform != PlatformAndroid || a.Model != "pixel_9" || a.OSVersion != "15" || len(a.Apps) != 1 || a.Apps[0].ID != "com.example.notes" || a.Launch != "com.example.notes" {
		t.Fatalf("android phone: %+v", a)
	}
	if i.Platform != PlatformIOS || i.Model != "iPhone 17 Pro" || len(i.Apps) != 1 || i.Apps[0].Bundle != "Notes.app" || i.Launch != "com.example.notes" {
		t.Fatalf("iPhone: %+v", i)
	}
	if id, phones := parseReviewPhones(""); id != "" || len(phones) != 0 {
		t.Fatalf("empty recipe: %q %+v", id, phones)
	}
}

// fakePhoneTools puts fake adb and psbx-ios in dir: each call appends a line to calls.log and answers like an
// Android phone or an iPhone depending on the arguments.
func fakePhoneTools(t *testing.T, dir string) string {
	t.Helper()
	log := filepath.Join(dir, "calls.log")
	adb := `#!/bin/bash
echo "adb $*" >> ` + log + `
[ "$1" = -s ] && shift 2
case "$1 $2 $3" in
  "get-state  ") echo device ;;
  "shell dumpsys activity") echo '  topResumedActivity=ActivityRecord{2b4f u0 com.example.notes/.MainActivity t23}' ;;
  "shell pm list") printf 'package:com.example.notes\r\npackage:com.example.helper\r\n' ;;
  "shell pm path")
    if [ "$4" = com.example.notes ]; then printf 'package:/data/app/~~a/com.example.notes-1/base.apk\r\npackage:/data/app/~~a/com.example.notes-1/split_config.arm64_v8a.apk\r\n'
    else printf 'package:/data/app/~~b/com.example.helper-1/base.apk\r\n'; fi ;;
  "shell dumpsys package") echo '    lastUpdateTime=2026-11-10 13:10:22' ;;
  "shell getprop sys.boot_completed") echo 1 ;;
esac
if [ "$1" = pull ]; then mkdir -p "$3" && touch "$3/$(basename "$2")"; fi
exit 0
`
	ios := `#!/bin/bash
echo "psbx-ios $*" >> ` + log + `
case "$1 $2" in
  "simctl spawn") echo '123	0	UIKitApplication:com.example.notes[1a2b][rb-legacy]'; echo '-	0	UIKitApplication:com.apple.mobilesafari[3c4d]' ;;
  "simctl listapps") cat <<'EOF'
{
    "com.apple.mobilesafari" =     {
        ApplicationType = System;
    };
    "com.example.notes" =     {
        ApplicationType = User;
        CFBundleIdentifier = "com.example.notes";
    };
}
EOF
  ;;
  "simctl get_app_container") echo "/Users/lease1/Library/Developer/CoreSimulator/Devices/U/data/Containers/Bundle/Application/X/Notes.app" ;;
esac
if [ "$1" = pull ]; then mkdir -p "$3/$(basename "$2")"; fi
exit 0
`
	for name, body := range map[string]string{"adb": adb, "psbx-ios": ios} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return log
}

func runPhoneScript(t *testing.T, dir, script string) string {
	t.Helper()
	cmd := exec.Command("bash", "-c", script)
	cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"))
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("script failed: %v\n%s", err, out)
	}
	return string(out)
}

// The stash script against fake adb and psbx-ios: Android stashes both user-installed apps (with split APKs) and
// launches the one on top; the iPhone stashes the user's app; the recipe reads back. The reinstall script installs
// them on a new phone and opens the same app.
func TestReviewPhoneScriptsAgainstFakeTools(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("needs bash")
	}
	tmp := t.TempDir()
	bin := filepath.Join(tmp, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	log := fakePhoneTools(t, bin)
	root := filepath.Join(tmp, "review-phone")
	devs := []*Device{
		{ID: "d1", Platform: PlatformAndroid, Model: "pixel_9", OSVersion: "15", Serial: "emulator-5554"},
		{ID: "d2", Platform: PlatformIOS, Model: "iPhone 17 Pro", OSVersion: "26.5"},
	}
	stash := strings.ReplaceAll(reviewPhoneStashScript("rv42", devs), reviewPhoneDir, root)
	out := runPhoneScript(t, bin, stash)
	if !strings.HasSuffix(strings.TrimSpace(out), `{"phones":2}`) {
		t.Fatalf("both phones stashed: %s", out)
	}
	for _, f := range []string{"0/com.example.notes/base.apk", "0/com.example.notes/split_config.arm64_v8a.apk", "0/com.example.helper/base.apk", "1/Notes.app"} {
		if _, err := os.Stat(filepath.Join(root, f)); err != nil {
			t.Fatalf("missing %s: %v", f, err)
		}
	}
	raw, err := os.ReadFile(filepath.Join(root, "recipe.tsv"))
	if err != nil {
		t.Fatal(err)
	}
	id, phones := parseReviewPhones(string(raw))
	if id != "rv42" || len(phones) != 2 {
		t.Fatalf("recipe: %q %+v\n%s", id, phones, raw)
	}
	if a := phones[0]; a.Platform != PlatformAndroid || len(a.Apps) != 2 || a.Launch != "com.example.notes" || a.Model != "pixel_9" {
		t.Fatalf("android in recipe: %+v", a)
	}
	if i := phones[1]; i.Platform != PlatformIOS || len(i.Apps) != 1 || i.Apps[0].Bundle != "Notes.app" || i.Launch != "com.example.notes" || i.Model != "iPhone 17 Pro" {
		t.Fatalf("iPhone in recipe: %+v", i)
	}
	if _, err := os.Stat(root + ".new"); !os.IsNotExist(err) {
		t.Fatalf("the staging folder is moved into place: %v", err)
	}

	// The next review has only Android: the previously stashed iPhone copy is replaced
	runPhoneScript(t, bin, strings.ReplaceAll(reviewPhoneStashScript("rv43", devs[:1]), reviewPhoneDir, root))
	raw, _ = os.ReadFile(filepath.Join(root, "recipe.tsv"))
	if id, phones := parseReviewPhones(string(raw)); id != "rv43" || len(phones) != 1 {
		t.Fatalf("a new handoff replaces the old stash: %q %+v", id, phones)
	}
	if _, err := os.Stat(filepath.Join(root, "1")); !os.IsNotExist(err) {
		t.Fatalf("the old iPhone stash is gone: %v", err)
	}

	_ = os.Truncate(log, 0)
	android := strings.ReplaceAll(reviewPhoneInstallScript(phones[0], &Device{Serial: "emulator-5556"}), reviewPhoneDir, root)
	if out := runPhoneScript(t, bin, android); !strings.Contains(out, `{"ok":true}`) {
		t.Fatalf("android reinstall: %s", out)
	}
	calls, _ := os.ReadFile(log)
	for _, want := range []string{
		"adb -s emulator-5556 install-multiple -r -t -g " + root + "/0/com.example.notes/base.apk " + root + "/0/com.example.notes/split_config.arm64_v8a.apk",
		"adb -s emulator-5556 install -r -t -g " + root + "/0/com.example.helper/base.apk",
		"adb -s emulator-5556 shell monkey -p com.example.notes -c android.intent.category.LAUNCHER 1",
	} {
		if !strings.Contains(string(calls), want) {
			t.Fatalf("android reinstall should run %q:\n%s", want, calls)
		}
	}

	_ = os.Truncate(log, 0)
	iphone := reviewPhone{Index: 1, Platform: PlatformIOS, Apps: []reviewPhoneApp{{ID: "com.example.notes", Bundle: "Notes.app"}}, Launch: "com.example.notes"}
	if out := runPhoneScript(t, bin, reviewPhoneInstallScript(iphone, &Device{})); !strings.Contains(out, `{"ok":true}`) {
		t.Fatalf("iPhone reinstall: %s", out)
	}
	calls, _ = os.ReadFile(log)
	for _, want := range []string{
		"psbx-ios sync /work/.sbx/review-phone/1",
		"psbx-ios install .sbx/review-phone/1/Notes.app",
		"psbx-ios launch com.example.notes",
	} {
		if !strings.Contains(string(calls), want) {
			t.Fatalf("iPhone reinstall should run %q:\n%s", want, calls)
		}
	}
}

// reviewPhoneHarness is freezeHarness with the production idle rules (freeze after 20 minutes, 5 minutes after a
// review), with the box already handed over for review (its screen, with an Android phone attached).
func reviewPhoneHarness(t *testing.T, name string, gh int64) (*harness, *Box, *fakeDeviced, *Device, *Review) {
	t.Helper()
	h, b, dd, d := freezeHarness(t, name, gh, 4)
	h.svc.freezeAfter, h.svc.reviewFreezeAfter = 20*time.Minute, 5*time.Minute
	r, err := h.svc.RequestReview(context.Background(), b, "旋轉手機，畫面跟著轉成橫的", reviewBox)
	if err != nil {
		t.Fatal(err)
	}
	return h, b, dd, d, r
}

// unopenedReviewFreezes plays the production case: a review unopened for 6 minutes (freezeAfter not yet reached);
// the reaper freezes the phone first, then the box in the same pass once the phone is frozen.
func unopenedReviewFreezes(t *testing.T, h *harness, b *Box, dd *fakeDeviced, d *Device) {
	t.Helper()
	ctx := context.Background()
	h.sql(`UPDATE boxes SET last_used_at = now() - interval '6 minutes' WHERE id = $1`, b.ID)
	h.sql(`UPDATE reviews SET created_at = now() - interval '6 minutes' WHERE box_id = $1 AND status = 'waiting'`, b.ID)
	h.boxd.mu.Lock()
	h.boxd.idleSec = 360
	h.boxd.mu.Unlock()
	NewReaper(h.svc).Once(ctx)
	if got := h.device(d.ID); got.Status != DeviceFreezing {
		t.Fatalf("an unopened review parks its phone first: %s", got.Status)
	}
	dd.report(map[string]any{"deviceId": d.ID, "status": "ready", "serial": "emulator-6000", "port": 6001, "sshUser": "psbxdev"})
	dd.report(map[string]any{"deviceId": d.ID, "status": "frozen"})
	NewReaper(h.svc).Once(ctx)
	if st, _ := h.boxState(b.ID); st != StatusFrozen {
		t.Fatalf("then the box freezes: %s", st)
	}
}

// In the pass where the box freezes, the reaper must not retry bringing phones back from the same stale list (still
// saying ready): that would bring the just-frozen phone back, fail to reach the frozen box and discard it, so the
// box wakes later without its phone. The phone stays frozen and comes back with the box when the person opens it.
func TestUnopenedPhoneReviewKeepsItsPhoneAgainstPostgres(t *testing.T) {
	h, b, dd, d, _ := reviewPhoneHarness(t, "tenant-review-phone-keep", 3301)
	ctx := context.Background()
	unopenedReviewFreezes(t, h, b, dd, d)
	time.Sleep(300 * time.Millisecond) // give a background phone thaw by the reaper time to show up
	if got := h.device(d.ID); got.Status != DeviceFrozen {
		t.Fatalf("the parked phone stays frozen with its box: %s (%s)", got.Status, got.FailReason)
	}
	// Later passes (nobody used the box after the phone froze) do not bring it back either
	NewReaper(h.svc).Once(ctx)
	time.Sleep(200 * time.Millisecond)
	if got := h.device(d.ID); got.Status != DeviceFrozen {
		t.Fatalf("still frozen on later rounds: %s", got.Status)
	}

	// The person opens the review: the box wakes and the phone comes back and attaches
	keys := thawWith(t, dd, d.ID, 6007)
	cur, _ := h.store.Get(ctx, b.ID)
	woke, err := h.svc.WakeForPerson(ctx, cur, false)
	if err != nil || woke.Status != StatusReady {
		t.Fatalf("wake: %v %+v", err, woke)
	}
	if k, ok := <-keys; !ok || k == "" {
		t.Fatalf("the phone thaws with the box")
	}
	if got := h.device(d.ID); got.Status != DeviceReady {
		t.Fatalf("the same phone is back: %s", got.Status)
	}
	if p, _ := h.svc.WakeProgress(ctx, b.ID); !p.Awake() {
		t.Fatalf("awake with its phone: %+v", p)
	}
}

// The box froze while its phone was coming back from frozen (or was frozen all along): failing to reach it means
// the box is asleep, not that the phone is broken. The phone freezes again instead of being discarded.
func TestPhoneComingBackToASleepingBoxFreezesAgainAgainstPostgres(t *testing.T) {
	h, b, dd, d, _ := reviewPhoneHarness(t, "tenant-review-phone-refreeze", 3302)
	ctx := context.Background()
	unopenedReviewFreezes(t, h, b, dd, d)

	// A reaper holding a stale box record that says ready brings the phone back
	stale, _ := h.store.Get(ctx, b.ID)
	stale.Status = StatusReady
	keys := thawWith(t, dd, d.ID, 6009)
	h.svc.thawDevices(ctx, stale)
	if k, ok := <-keys; !ok || k == "" {
		t.Fatalf("deviced should have been asked to bring it back")
	}
	got := h.device(d.ID)
	if got.Status != DeviceFreezing || got.FailReason != "" {
		t.Fatalf("a phone back while its box sleeps freezes again instead of failing: %s %q", got.Status, got.FailReason)
	}
	dd.report(map[string]any{"deviceId": d.ID, "status": "ready", "serial": "emulator-6010", "port": 6009, "sshUser": "psbxdev"})
	dd.report(map[string]any{"deviceId": d.ID, "status": "frozen"})
	if got := h.device(d.ID); got.Status != DeviceFrozen {
		t.Fatalf("frozen again, waiting for the box: %s", got.Status)
	}
}

// serveNewPhone acts as deviced in the background: it waits for control to request a new phone, reports it ready
// with serial, and returns that phone's id.
func serveNewPhone(t *testing.T, dd *fakeDeviced, platform, serial string) <-chan string {
	t.Helper()
	ids := make(chan string, 1)
	go func() {
		for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
			for _, w := range dd.report() {
				if w.Platform == platform {
					dd.report(map[string]any{"deviceId": w.DeviceID, "status": "ready", "serial": serial, "osVersion": "15", "model": "pixel_9", "port": 6021, "sshUser": "psbxdev"})
					ids <- w.DeviceID
					return
				}
			}
		}
		close(ids)
	}()
	return ids
}

// The phone is lost (the device host restarted and the frozen snapshot went with it): when the person opens the
// review a new phone is leased from the apps stashed at handoff, the app shows the phone coming back, and once it
// is ready the same app is reinstalled and opened, so the screen shows something.
func TestOpeningAPhoneReviewBringsALostPhoneBackAgainstPostgres(t *testing.T) {
	h, b, dd, d, r := reviewPhoneHarness(t, "tenant-review-phone-restore", 3303)
	ctx := context.Background()
	recipe := "review\t" + r.ID + "\nphone\t0\tandroid\tpixel_9\t15\napp\t0\tcom.example.notes\nlaunch\t0\tcom.example.notes\n"
	h.boxd.mu.Lock()
	h.boxd.execResult = func(req ExecRequest) *ExecResult {
		switch {
		case strings.Contains(req.Cmd, "stash_android 0 'SERIAL-"):
			return &ExecResult{Stdout: `{"phones":1}`}
		case strings.Contains(req.Cmd, "base64 -w 0"):
			return &ExecResult{Stdout: `{"recipe":"` + base64.StdEncoding.EncodeToString([]byte(recipe)) + `"}`}
		case strings.Contains(req.Cmd, "monkey -p"):
			return &ExecResult{Stdout: `{"ok":true}`}
		}
		return nil
	}
	h.boxd.mu.Unlock()
	execs := func(part string) []ExecRequest {
		h.boxd.mu.Lock()
		defer h.boxd.mu.Unlock()
		var out []ExecRequest
		for _, e := range h.boxd.execs {
			if strings.Contains(e.Cmd, part) {
				out = append(out, e)
			}
		}
		return out
	}
	for deadline := time.Now().Add(5 * time.Second); len(execs("stash_android 0")) == 0 && time.Now().Before(deadline); {
		time.Sleep(50 * time.Millisecond)
	}
	if got := execs("stash_android 0"); len(got) != 1 || !strings.Contains(got[0].Cmd, "printf 'review\\t%s\\n' "+shq(r.ID)) {
		t.Fatalf("the handoff stashes the phone's apps once, tagged with the review: %+v", got)
	}

	// The phone is lost: the device host restarted and the frozen snapshot went with it
	unopenedReviewFreezes(t, h, b, dd, d)
	dd.restart()
	dd.report()
	if got := h.device(d.ID); got.Status != DeviceFailed {
		t.Fatalf("the lost phone is failed: %s", got.Status)
	}

	newID := serveNewPhone(t, dd, PlatformAndroid, "emulator-6020")
	cur, _ := h.store.Get(ctx, b.ID)
	woke, err := h.svc.WakeForPerson(ctx, cur, false)
	if err != nil || woke.Status != StatusReady {
		t.Fatalf("wake: %v %+v", err, woke)
	}
	if p, _ := h.svc.WakeProgress(ctx, b.ID); p.Phase != WakePhasePhone || p.Phone != PlatformAndroid {
		t.Fatalf("the app shows the phone coming back: %+v", p)
	}
	// The app calls again every few seconds: a restore in progress does not lease a second phone
	if _, err := h.svc.WakeForPerson(ctx, woke, false); err != nil {
		t.Fatal(err)
	}
	id, ok := <-newID
	if !ok || id == d.ID {
		t.Fatalf("a new phone is leased: %q", id)
	}
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if p, _ := h.svc.WakeProgress(ctx, b.ID); p.Awake() {
			break
		}
	}
	if p, _ := h.svc.WakeProgress(ctx, b.ID); !p.Awake() {
		t.Fatalf("awake once the app is back: %+v", p)
	}
	if got := h.device(id); got.Status != DeviceReady || got.Model != "pixel_9" {
		t.Fatalf("the new phone is attached: %+v", got)
	}
	install := execs("monkey -p")
	if len(install) != 1 || !strings.Contains(install[0].Cmd, "s='emulator-6020'") || !strings.Contains(install[0].Cmd, "put 'com.example.notes'") ||
		!strings.Contains(install[0].Cmd, "monkey -p 'com.example.notes'") {
		t.Fatalf("the review's app is reinstalled on the new phone and opened, once: %+v", install)
	}
	if n := len(execs("base64 -w 0")); n != 1 {
		t.Fatalf("the stash is read once per restore: %d", n)
	}
	open, _ := h.store.ListOpenDevicesForBox(ctx, b.ID)
	if len(open) != 1 {
		t.Fatalf("exactly one phone: %+v", open)
	}
	fresh, _ := h.store.Get(ctx, b.ID)
	if !fresh.ScreenInUse {
		t.Fatalf("the box's screen shows the phone again")
	}
	var restoring string
	var until *time.Time
	if err := h.pool.QueryRow(`SELECT phone_restore, phone_restore_until FROM boxes WHERE id = $1`, b.ID).Scan(&restoring, &until); err != nil {
		t.Fatal(err)
	}
	if restoring != "" || until != nil {
		t.Fatalf("the restore claim is released: %q %v", restoring, until)
	}
}

// A review with no stash in the box, a stash from another review, or a review that is not a phone: opening it
// leases no phone and does not look in the box every time.
func TestNoPhoneRestoreWithoutThisReviewsStashAgainstPostgres(t *testing.T) {
	h, b, dd, d, _ := reviewPhoneHarness(t, "tenant-review-phone-nostash", 3304)
	ctx := context.Background()
	stale := "review\tsomeOtherReview\nphone\t0\tandroid\tpixel_9\t15\napp\t0\tcom.example.notes\nlaunch\t0\tcom.example.notes\n"
	h.boxd.mu.Lock()
	h.boxd.execResult = func(req ExecRequest) *ExecResult {
		if strings.Contains(req.Cmd, "base64 -w 0") {
			return &ExecResult{Stdout: `{"recipe":"` + base64.StdEncoding.EncodeToString([]byte(stale)) + `"}`}
		}
		return nil
	}
	h.boxd.mu.Unlock()
	unopenedReviewFreezes(t, h, b, dd, d)
	dd.restart()
	dd.report()

	cur, _ := h.store.Get(ctx, b.ID)
	woke, err := h.svc.WakeForPerson(ctx, cur, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.WakeForPerson(ctx, woke, false); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	open, _ := h.store.ListOpenDevicesForBox(ctx, b.ID)
	if len(open) != 0 {
		t.Fatalf("no phone is leased for another review's stash: %+v", open)
	}
	h.boxd.mu.Lock()
	reads := 0
	for _, e := range h.boxd.execs {
		if strings.Contains(e.Cmd, "base64 -w 0") {
			reads++
		}
	}
	h.boxd.mu.Unlock()
	if reads != 1 {
		t.Fatalf("looked in the box once, then waits: %d", reads)
	}
	if p, _ := h.svc.WakeProgress(ctx, b.ID); !p.Awake() {
		t.Fatalf("nothing to wait for: %+v", p)
	}
}

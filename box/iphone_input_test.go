package box

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// A person taps the iPhone on the box screen: normalized coordinates become simulator points, sent to AXe on the Mac.
func TestIOSInputCommandMapsToPoints(t *testing.T) {
	w, h, ok := parseIOSSize("1206 2622 3\n")
	if !ok || w != 402 || h != 874 {
		t.Fatalf("iPhone 17 Pro is 402x874 points: %v %v %v", w, h, ok)
	}
	if _, _, ok := parseIOSSize("psbx-lease: 找不到"); ok {
		t.Fatal("output it cannot parse must not pass as measured")
	}
	cases := []struct {
		m     inputMsg
		args  string
		stdin string
	}{
		{inputMsg{Kind: "click", NX: 0.5, NY: 0.5}, "tap 201 437", ""},
		{inputMsg{Kind: "wheel", NX: 0.5, NY: 0.5, DY: 0.25}, "swipe 201 437 201 219 0.2", ""},
		{inputMsg{Kind: "wheel", NX: 0.5, NY: 0.9, DY: -0.25}, "swipe 201 786 201 873 0.2", ""},
		{inputMsg{Kind: "key", Key: "Enter"}, "key 40", ""},
		{inputMsg{Kind: "key", Key: "Backspace"}, "key 42", ""},
		{inputMsg{Kind: "key", Key: "Home"}, "button home", ""},
		{inputMsg{Kind: "key", Key: "a"}, "type", "a"},
		{inputMsg{Kind: "text", Text: "25 min"}, "type", "25 min"},
		{inputMsg{Kind: "text", Text: "中文 123🙂"}, "unicode", "中文 123🙂"},
		{inputMsg{Kind: "key", Key: "齉"}, "unicode", "齉"},
		{inputMsg{Kind: "down", NX: 0.5, NY: 0.5}, "down 201 437", ""},
		{inputMsg{Kind: "move", NX: 0.1, NY: 0.1}, "move 40 87", ""},
		{inputMsg{Kind: "up", NX: 0.1, NY: 0.1}, "up 40 87", ""},
		{inputMsg{Kind: "key", Key: "F13"}, "", ""},
	}
	for _, c := range cases {
		args, stdin := IOSInputCommand(c.m, w, h)
		if strings.Join(args, " ") != c.args || stdin != c.stdin {
			t.Fatalf("%+v:\n got %q stdin %q\nwant %q stdin %q", c.m, args, stdin, c.args, c.stdin)
		}
	}
}

// The iOS screen streams AXe frames (several a second), falling back to burst screenshots only when that breaks.
func TestIOSStreamUsesAXeThenFallsBack(t *testing.T) {
	ios := deviceScreen{platform: platformIOS, serial: "UDID"}
	cmd, codec := ios.streamCmd("mjpeg", 10, 1)
	line := plainShell(strings.Join(cmd.Args, " "))
	if codec != "mjpeg" || !strings.Contains(line, "psbx-ios stream 10 60 0.50") {
		t.Fatalf("iOS must stream AXe first: codec=%q %q", codec, line)
	}
	if strings.Contains(line, "psbx-ios stream 10 60 0.50 1") {
		t.Fatalf("the takeover view wants the lit screen itself (taps are mapped by its proportions), without the recording frame: %q", line)
	}
	if i, j := strings.Index(line, "psbx-ios stream"), strings.Index(line, "screenshotjpeg"); j < i {
		t.Fatalf("when the stream breaks it must continue with burst screenshots: %q", line)
	}
	if got := plainShell(iosStream(60, 2)); !strings.HasSuffix(got, "psbx-ios stream 15 60 0.25 2>/dev/null") {
		t.Fatalf("fps has a cap and scale must shrink: %q", got)
	}
}

// The first thing an agent does with an iPhone is ask psbx-ios what it can do: help must answer inside the box without connecting to the Mac.
func TestIOSShimHelpListsInputVerbs(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh")
	}
	root := t.TempDir()
	bin := filepath.Join(root, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "ssh"), []byte("#!/bin/sh\necho SSH_CALLED\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	old := shimDir
	shimDir = bin
	defer func() { shimDir = old }()
	if err := installIOSShims(DeviceAttachRequest{SSHUser: "psbxtest", Host: "203.0.113.7"}, filepath.Join(root, "key")); err != nil {
		t.Fatal(err)
	}
	for _, arg := range []string{"help", "--help", ""} {
		args := []string{filepath.Join(bin, "psbx-ios")}
		if arg != "" {
			args = append(args, arg)
		}
		cmd := exec.Command(sh, args...)
		cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin"}
		out, err := cmd.Output()
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{"tap <x> <y>", "type", "unicode", "sandbox_review", "install"} {
			if !strings.Contains(string(out), want) {
				t.Fatalf("psbx-ios %s is missing %q:\n%s", arg, want, out)
			}
		}
		if strings.Contains(string(out), "SSH_CALLED") {
			t.Fatalf("help must not connect to the Mac: %s", out)
		}
	}
}

// iPhone recordings record the simulator (AXe frames), not the box's empty :99.
func TestIOSRecordingUsesTheSimulatorStream(t *testing.T) {
	line := iosRecordCmd("/work/.sbx/rec/rec-1.mp4")
	if !strings.Contains(plainShell(line), "psbx-ios stream 10 60 0.50 1 ") {
		t.Fatalf("recording must take the simulator stream, with every frame the same size (no distortion when an iPhone Duo folds or unfolds): %s", line)
	}
	if !strings.Contains(plainShell(iosStepRecordCmd("/work/.sbx/steps/a.mp4")), "psbx-ios stream 6 60 0.50 1 ") {
		t.Fatalf("per-step recording too: %s", iosStepRecordCmd("/work/.sbx/steps/a.mp4"))
	}
	for _, want := range []string{"-f mjpeg", "-use_wallclock_as_timestamps 1", "'/work/.sbx/rec/rec-1.mp4'"} {
		if !strings.Contains(line, want) {
			t.Fatalf("recording command is missing %q: %s", want, line)
		}
	}
	if strings.Contains(line, "x11grab") {
		t.Fatalf("must not record :99: %s", line)
	}
}

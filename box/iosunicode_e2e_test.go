package box

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Set SBX_IOS_UNICODE_DEVICE_ID, SBX_IOS_UNICODE_HOST and
// SBX_IOS_UNICODE_USER in a box with an attached iPhone to exercise the
// generated lease shim and its copy of the simulator helper.
func TestIOSUnicodeShimReachesSimulator(t *testing.T) {
	id := os.Getenv("SBX_IOS_UNICODE_DEVICE_ID")
	if id == "" {
		t.Skip("no leased iPhone")
	}
	host := os.Getenv("SBX_IOS_UNICODE_HOST")
	user := os.Getenv("SBX_IOS_UNICODE_USER")
	if host == "" || user == "" {
		t.Fatal("iOS test requires host and lease user")
	}
	if err := installIOSShims(DeviceAttachRequest{DeviceID: id, Host: host, SSHUser: user}, filepath.Join(deviceDir, id+".key")); err != nil {
		t.Fatal(err)
	}
	for _, value := range []string{"中文🙂", "重新輸入齉與空格"} {
		ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
		cmd := exec.CommandContext(ctx, "psbx-ios", "unicode")
		cmd.Stdin = strings.NewReader(value)
		out, err := cmd.CombinedOutput()
		cancel()
		if err != nil || !strings.Contains(string(out), "dispatched") {
			t.Fatalf("iOS Unicode helper failed: %v %s", err, out)
		}
	}
}

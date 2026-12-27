package box

import (
	"context"
	_ "embed"
	"encoding/base64"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"time"
)

//go:embed androidime/psbx-ime.apk
var androidIMEAPK []byte

const androidIME = "com.parallelsandbox.ime/.PsbxIme"

var androidInputMu sync.Mutex
var broadcastResult = regexp.MustCompile(`Broadcast completed: result=(-?\d+)`)

type androidRunner func(context.Context, ...string) (string, error)

func runAndroid(ctx context.Context, args ...string) (string, error) {
	out, err := exec.CommandContext(ctx, "adb", args...).CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("adb failed: %w", err)
	}
	return strings.TrimSpace(string(out)), nil
}

func unicodeInput(m inputMsg) string {
	text := m.Text
	if m.Kind == "key" && len([]rune(m.Key)) == 1 {
		text = m.Key
	} else if m.Kind != "text" {
		return ""
	}
	for _, r := range text {
		if r > 127 {
			return text
		}
	}
	return ""
}

func typeAndroidUnicode(ctx context.Context, serial, text string, run androidRunner) (err error) {
	shell := func(ctx context.Context, args ...string) (string, error) {
		return run(ctx, append([]string{"-s", serial, "shell"}, args...)...)
	}
	old, err := shell(ctx, "settings", "get", "secure", "default_input_method")
	if err != nil {
		return err
	}
	if old == "" || old == "null" {
		return fmt.Errorf("Android has no current input method")
	}
	installed, err := shell(ctx, "pm", "list", "packages", "com.parallelsandbox.ime")
	if err != nil {
		return err
	}
	if installed == "" {
		apk, err := os.CreateTemp("", "psbx-ime-*.apk")
		if err != nil {
			return err
		}
		defer os.Remove(apk.Name())
		_, writeErr := apk.Write(androidIMEAPK)
		closeErr := apk.Close()
		if writeErr != nil {
			return writeErr
		}
		if closeErr != nil {
			return closeErr
		}
		out, err := run(ctx, "-s", serial, "install", "-r", apk.Name())
		if err != nil {
			return err
		}
		if !strings.Contains(out, "Success") {
			return fmt.Errorf("Android input method installation failed")
		}
	}
	if _, err := shell(ctx, "ime", "enable", androidIME); err != nil {
		return err
	}
	defer func() {
		restore, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, restoreErr := shell(restore, "ime", "set", old); restoreErr != nil && err == nil {
			err = fmt.Errorf("restore Android input method: %w", restoreErr)
		}
	}()
	if _, err := shell(ctx, "ime", "set", androidIME); err != nil {
		return err
	}
	encoded := base64.StdEncoding.EncodeToString([]byte(text))
	for {
		out, err := shell(ctx, "am", "broadcast", "--receiver-foreground", "-a", "com.parallelsandbox.ime.COMMIT", "-p", "com.parallelsandbox.ime", "--es", "b64", encoded)
		if err != nil {
			return err
		}
		result := broadcastResult.FindStringSubmatch(out)
		if len(result) != 2 {
			return fmt.Errorf("Android input method returned no result")
		}
		switch result[1] {
		case "1":
			return nil
		case "0", "2":
			select {
			case <-ctx.Done():
				return fmt.Errorf("Android input connection not ready: %w", ctx.Err())
			case <-time.After(50 * time.Millisecond):
			}
		default:
			return fmt.Errorf("Android input method rejected text (result %s)", result[1])
		}
	}
}

package box

import (
	"context"
	"encoding/base64"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestAndroidUnicodeRestoresKeyboardAndRetriesOnlyUncommittedText(t *testing.T) {
	for _, outcome := range []string{"success", "rejected", "transport"} {
		t.Run(outcome, func(t *testing.T) {
			var calls []string
			broadcasts := 0
			run := func(ctx context.Context, args ...string) (string, error) {
				line := strings.Join(args, " ")
				calls = append(calls, line)
				switch {
				case strings.Contains(line, "settings get"):
					return "original/.Keyboard", nil
				case strings.Contains(line, "pm list packages"):
					return "package:/data/app/ime.apk", nil
				case strings.Contains(line, "am broadcast"):
					broadcasts++
					decoded, err := base64.StdEncoding.DecodeString(args[len(args)-1])
					if err != nil || string(decoded) != "你好🙂 ' & 空白" {
						t.Fatalf("text changed in transit: %q, %v", decoded, err)
					}
					if outcome == "transport" {
						return "", errors.New("connection lost after send")
					}
					if outcome == "rejected" {
						return "Broadcast completed: result=3", nil
					}
					if broadcasts == 1 {
						return "Broadcast completed: result=2", nil
					}
					return "Broadcast completed: result=1", nil
				}
				return "", nil
			}
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			err := typeAndroidUnicode(ctx, "emulator-5554", "你好🙂 ' & 空白", run)
			if (err == nil) != (outcome == "success") {
				t.Fatalf("outcome %s: %v", outcome, err)
			}
			if !strings.HasSuffix(calls[len(calls)-1], "ime set original/.Keyboard") {
				t.Fatalf("original keyboard was not restored: %v", calls)
			}
			want := 1
			if outcome == "success" {
				want = 2
			}
			if broadcasts != want {
				t.Fatalf("got %d broadcasts, want %d", broadcasts, want)
			}
		})
	}
}

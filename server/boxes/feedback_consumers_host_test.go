package boxes

import "testing"

func TestFeedbackHostPatternAcceptsClientNames(t *testing.T) {
	for _, host := range []string{"codex", "claude-code", "cursor", "gemini"} {
		if !feedbackHostPattern.MatchString(host) {
			t.Fatalf("%s rejected", host)
		}
	}
	for _, host := range []string{"", "C", "Cursor", "cursor/ide", "a", "x-" + string(make([]byte, 40))} {
		if feedbackHostPattern.MatchString(host) {
			t.Fatalf("%q accepted", host)
		}
	}
}

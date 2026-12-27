package boxes

import (
	"strings"
	"testing"
)

// Sent only after the person used this version on the handover page: the report line must say the next step is to make the changes, try them, and hand the next version over with sandbox_review, drawing a draft only if the report asks for one.
func TestReviewFeedbackTextAsksForTheNextBuild(t *testing.T) {
	text := reviewFeedbackText("0 annotated notes and 1 recordings")
	if !strings.HasPrefix(text, "Review feedback: 0 annotated notes and 1 recordings. Read the attached report") {
		t.Fatalf("must start with the report summary: %q", text)
	}
	for _, want := range []string{"hand the next version over with sandbox_review", "no draft (sandbox_draft) or approval question first", "only when this feedback asks for one"} {
		if !strings.Contains(text, want) {
			t.Errorf("the report line must say %q: %q", want, text)
		}
	}
}

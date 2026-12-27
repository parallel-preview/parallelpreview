package boxes

import (
	"encoding/json"
	"strings"
	"testing"
)

// Words said to the product while it listens (to: product) are not feedback: organizing the report marks them, learning how the owner reviews skips them.
func TestWordsSaidToTheProductAreNotFeedback(t *testing.T) {
	report := &HumanReport{Recordings: []json.RawMessage{json.RawMessage(`{"id":"rec-1","transcript":[
		{"startMs":12000,"endMs":14000,"text":"show me yesterday","to":"product"},
		{"startMs":21000.333333333332,"endMs":24000.666666666668,"text":"put refunds on top"}]}`)}}

	material, _ := organizeMaterial(report)
	for _, want := range []string{"0:12 (said to the product while using it, not feedback) show me yesterday\n", "0:21 put refunds on top\n"} {
		if !strings.Contains(material, want) {
			t.Fatalf("missing %q:\n%s", want, material)
		}
	}
	for _, withPictures := range []bool{true, false} {
		script, _ := reportScript(report, nil, withPictures)
		if strings.Contains(script, "yesterday") || !strings.Contains(script, "put refunds on top") {
			t.Fatalf("withPictures=%v:\n%s", withPictures, script)
		}
	}
}

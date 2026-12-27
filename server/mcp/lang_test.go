package mcp

import (
	"strings"
	"testing"

	"github.com/parallel-preview/parallelpreview/server/lang"
)

// TestEveryLanguageHasPhrases: every language in lang.Supported has a language phrase for the tool descriptions and
// a name for the "Ready for you" tab (in English the tab name is Ready for you).
func TestEveryLanguageHasPhrases(t *testing.T) {
	for _, l := range lang.Supported {
		if p := humanLanguagePhrase[l]; !strings.HasSuffix(p, "(the language the person reads)") {
			t.Errorf("humanLanguagePhrase is missing %s: %q", l, p)
		}
		if _, ok := readyTabName[l]; !ok && l != lang.En {
			t.Errorf("readyTabName is missing %s", l)
		}
	}
	if readyTabLabel("ko") != `"검수 대기" (Ready for you)` {
		t.Fatal(readyTabLabel("ko"))
	}
	if readyTabLabel("vi") != `"Chờ bạn kiểm tra" (Ready for you)` || humanLanguagePhrase["vi"] != "in Vietnamese (the language the person reads)" {
		t.Fatal(readyTabLabel("vi"))
	}
}

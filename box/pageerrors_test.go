package box

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// Page errors are condensed from CDP events into a few short lines: console.error, uncaught exceptions and failed
// resources each in their own group; cleared on navigation; each message recorded once; past the limit only counted;
// messages that are not errors are ignored.
func TestPageLogObserve(t *testing.T) {
	l := newPageLog()
	ev := func(method, params string) bool { return l.observe(method, json.RawMessage(params)) }

	ev("Runtime.consoleAPICalled", `{"type":"log","args":[{"type":"string","value":"hello"}]}`)
	ev("Runtime.consoleAPICalled", `{"type":"error","args":[{"type":"string","value":"boot failed:"},{"type":"number","value":42},{"type":"object","subtype":"error","description":"Error: x\n    at a.js:1"}]}`)
	ev("Runtime.exceptionThrown", `{"exceptionDetails":{"text":"Uncaught","url":"http://localhost:5173/src/main.ts","lineNumber":11,"exception":{"type":"object","subtype":"error","description":"TypeError: cannot read 'x'\n    at main.ts:12"}}}`)
	ev("Log.entryAdded", `{"entry":{"source":"network","level":"error","text":"Failed to load resource: net::ERR_NAME_NOT_RESOLVED","url":"https://cdn.example.test/maintenance.json"}}`)
	ev("Log.entryAdded", `{"entry":{"source":"network","level":"error","text":"Failed to load resource: net::ERR_NAME_NOT_RESOLVED","url":"https://cdn.example.test/maintenance.json"}}`)
	ev("Log.entryAdded", `{"entry":{"source":"violation","level":"verbose","text":"Forced reflow"}}`)
	ev("Log.entryAdded", `{"entry":{"source":"security","level":"error","text":"Refused to load the script because it violates CSP"}}`)
	if !ev("Runtime.executionContextCreated", `{"context":{"id":1}}`) {
		t.Error("other Runtime events are consumed, not queued for waitEvent")
	}
	if ev("Page.loadEventFired", `{}`) {
		t.Error("Page events go to the waitEvent queue")
	}

	got := l.snapshot()
	want := &PageErrors{
		Console: []string{
			"boot failed: 42 Error: x",
			"Uncaught TypeError: cannot read 'x' (http://localhost:5173/src/main.ts:12)",
			"Refused to load the script because it violates CSP",
		},
		FailedRequests: []string{"https://cdn.example.test/maintenance.json net::ERR_NAME_NOT_RESOLVED"},
	}
	if g, w := fmt.Sprint(got), fmt.Sprint(want); g != w {
		t.Fatalf("\n got %s\nwant %s", g, w)
	}

	ev("Runtime.executionContextsCleared", `{}`)
	if l.snapshot() != nil {
		t.Fatal("a navigation starts the list over")
	}
	for i := 0; i < maxPageErrors+3; i++ {
		ev("Runtime.consoleAPICalled", fmt.Sprintf(`{"type":"error","args":[{"type":"string","value":"e%d %s"}]}`, i, strings.Repeat("x", 400)))
	}
	got = l.snapshot()
	if len(got.Console) != maxPageErrors || got.More != 3 || !strings.HasPrefix(got.Console[0], "e0 ") || len([]rune(got.Console[0])) != maxPageErrorLen+1 {
		t.Fatalf("keeps the first %d, cut to %d characters, counts the rest: %d kept, more %d, first %q", maxPageErrors, maxPageErrorLen, len(got.Console), got.More, got.Console[0][:20])
	}
}

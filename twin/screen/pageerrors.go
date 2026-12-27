package screen

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"unicode/utf8"
)

// pageerrors.go — every step's shot carries the errors the page itself reported: console.error, uncaught
// exceptions, and resources that failed to load. Runtime.* and Log.* events are collected on the screen's own
// CDP connection; a navigation of the main frame clears them, like DevTools without "Preserve log".

const (
	// maxPageErrors is how many of each kind are listed (the first ones: when loading is stuck, the first error is usually why); the rest are only counted.
	maxPageErrors = 10
	// maxPageErrorLen is the longest one entry can be, in characters.
	maxPageErrorLen = 300
)

// PageErrors are the errors the page reported itself. Absent when there are none.
type PageErrors struct {
	// Console holds console.error, failed console.assert, uncaught exceptions and what the browser blocked (CSP, mixed content).
	Console []string `json:"console,omitempty"`
	// FailedRequests are resources that failed to load: the URL and why (net::ERR_NAME_NOT_RESOLVED, the server responded with a status of 404).
	FailedRequests []string `json:"failedRequests,omitempty"`
	// More counts the entries over the limit that are not listed.
	More int `json:"more,omitempty"`
}

// pageLog collects page errors on one CDP connection: cdp.readLoop calls observe, each shot calls snapshot.
type pageLog struct {
	mu      sync.Mutex
	console []string
	failed  []string
	more    int
	seen    map[string]bool
}

func newPageLog() *pageLog {
	return &pageLog{seen: map[string]bool{}}
}

func (l *pageLog) reset() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.console, l.failed, l.more = nil, nil, 0
	l.seen = map[string]bool{}
}

// snapshot returns what was collected so far, or nil when nothing was.
func (l *pageLog) snapshot() *PageErrors {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.console) == 0 && len(l.failed) == 0 && l.more == 0 {
		return nil
	}
	return &PageErrors{Console: append([]string(nil), l.console...), FailedRequests: append([]string(nil), l.failed...), More: l.more}
}

func (l *pageLog) add(list *[]string, s string) {
	s = strings.TrimSpace(s)
	if s == "" {
		return
	}
	if utf8.RuneCountInString(s) > maxPageErrorLen {
		s = string([]rune(s)[:maxPageErrorLen]) + "…"
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	// Each message once: a failing poll or a console.error in a loop must not push the other errors out.
	if l.seen[s] {
		return
	}
	l.seen[s] = true
	if len(*list) >= maxPageErrors {
		l.more++
		return
	}
	*list = append(*list, s)
}

// remoteObject is the part of Runtime's RemoteObject used here.
type remoteObject struct {
	Type                string          `json:"type"`
	Value               json.RawMessage `json:"value"`
	UnserializableValue string          `json:"unserializableValue"`
	Description         string          `json:"description"`
}

func (o remoteObject) text() string {
	if len(o.Value) > 0 {
		var s string
		if json.Unmarshal(o.Value, &s) == nil {
			return s
		}
		return string(o.Value)
	}
	if o.UnserializableValue != "" {
		return o.UnserializableValue
	}
	return firstLine(o.Description)
}

// observe looks at one CDP event and returns true for the ones it owns (Runtime.*, Log.*), which readLoop then keeps
// out of the event queue: hundreds of console messages would fill it and push out Page.loadEventFired.
func (l *pageLog) observe(method string, params json.RawMessage) bool {
	switch method {
	case "Runtime.consoleAPICalled":
		var p struct {
			Type string         `json:"type"`
			Args []remoteObject `json:"args"`
		}
		if json.Unmarshal(params, &p) == nil && (p.Type == "error" || p.Type == "assert") {
			parts := make([]string, 0, len(p.Args))
			for _, a := range p.Args {
				parts = append(parts, a.text())
			}
			msg := strings.Join(parts, " ")
			if p.Type == "assert" {
				msg = "Assertion failed: " + msg
			}
			l.add(&l.console, msg)
		}
	case "Runtime.exceptionThrown":
		var p struct {
			Details struct {
				Text       string        `json:"text"`
				URL        string        `json:"url"`
				LineNumber int           `json:"lineNumber"`
				Exception  *remoteObject `json:"exception"`
			} `json:"exceptionDetails"`
		}
		if json.Unmarshal(params, &p) == nil {
			d := p.Details
			// text is a prefix such as "Uncaught"; the exception itself is in exception.description (first line: type and message).
			msg := d.Text
			if d.Exception != nil {
				if desc := d.Exception.text(); desc != "" {
					msg = strings.TrimSpace(d.Text + " " + desc)
				}
			}
			if d.URL != "" {
				msg += fmt.Sprintf(" (%s:%d)", d.URL, d.LineNumber+1)
			}
			l.add(&l.console, msg)
		}
	case "Log.entryAdded":
		var p struct {
			Entry struct {
				Source string `json:"source"`
				Level  string `json:"level"`
				Text   string `json:"text"`
				URL    string `json:"url"`
			} `json:"entry"`
		}
		if json.Unmarshal(params, &p) == nil && p.Entry.Level == "error" {
			e := p.Entry
			if e.Source == "network" {
				why := strings.TrimPrefix(e.Text, "Failed to load resource: ")
				if e.URL != "" {
					why = e.URL + " " + why
				}
				l.add(&l.failed, why)
			} else {
				msg := e.Text
				if e.URL != "" && !strings.Contains(msg, e.URL) {
					msg += " (" + e.URL + ")"
				}
				l.add(&l.console, msg)
			}
		}
	case "Runtime.executionContextsCleared":
		// The main frame navigated: the last page's errors are not this page's.
		l.reset()
	default:
		return strings.HasPrefix(method, "Runtime.") || strings.HasPrefix(method, "Log.")
	}
	return true
}

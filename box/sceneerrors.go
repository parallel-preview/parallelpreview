package box

import (
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"sync"
	"time"
)

// sceneerrors.go — why scene URLs (sceneUrl and each web service's URL) recently failed to proxy. The errors go to
// control in /health's sceneErrors, and sandbox_status matches them to services[].lastProxyError by targetPort.
// Without this, a scene URL answering 502/503/504 while curl localhost:5173 in the box returns 200 does not say which
// hop failed. This records boxd's hop: connection refused (nothing listening, or listening only on an address other
// than 127.0.0.1), timeouts, 5xx from the service itself, and scene URLs that map to no service. Errors on edge's hop
// (box not ready, machine unreachable) are already written in the response itself.

// SceneError is the latest failure of one proxy target. Port is the targetPort in box mode (0 for external).
type SceneError struct {
	Target string    `json:"target"`
	Port   int       `json:"port,omitempty"`
	At     time.Time `json:"at"`
	Status int       `json:"status"`
	Error  string    `json:"error"`
	// Count is how many times the same target failed within sceneErrorWindow before At, this one included.
	Count int `json:"count"`
}

// sceneErrorWindow is how old a failure can be and still be reported (if things worked since, an old error only
// misleads); sceneErrorsMax is the most targets reported.
const (
	sceneErrorWindow = 30 * time.Minute
	sceneErrorsMax   = 10
)

type sceneErrors struct {
	mu   sync.Mutex
	last map[string]*SceneError
	now  func() time.Time
}

func newSceneErrors(now func() time.Time) *sceneErrors {
	return &sceneErrors{last: map[string]*SceneError{}, now: now}
}

// note records one failure. target is the proxy target; status is the status code returned to the browser.
func (s *sceneErrors) note(target *url.URL, status int, msg string) {
	if s == nil {
		return
	}
	key := ""
	port := 0
	if target != nil {
		key = target.String()
		if target.Hostname() == "127.0.0.1" {
			port, _ = strconv.Atoi(target.Port())
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	e := s.last[key]
	if e == nil || now.Sub(e.At) > sceneErrorWindow {
		e = &SceneError{Target: key, Port: port}
		s.last[key] = e
	}
	e.At, e.Status, e.Error = now, status, msg
	e.Count++
}

// noteResponse records a 5xx answered by the upstream itself (a dev server proxy that cannot reach its backend, a crashed service).
func (s *sceneErrors) noteResponse(target *url.URL, status int) {
	if status < 500 {
		return
	}
	s.note(target, status, fmt.Sprintf("the service answered HTTP %d", status))
}

// list returns the failures still within sceneErrorWindow, newest first, at most sceneErrorsMax.
func (s *sceneErrors) list() []SceneError {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	var out []SceneError
	for k, e := range s.last {
		if now.Sub(e.At) > sceneErrorWindow {
			delete(s.last, k)
			continue
		}
		out = append(out, *e)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].At.After(out[j].At) })
	if len(out) > sceneErrorsMax {
		out = out[:sceneErrorsMax]
	}
	return out
}

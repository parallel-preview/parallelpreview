package box

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

// When a scene URL cannot be proxied (nothing listening), the browser still gets 503 (scenerestart.go), and /health's
// sceneErrors records which port, what error and how many times, so control's sandbox_status can put it in
// services[].lastProxyError by targetPort. A 5xx from the service itself is recorded too; requests that succeed are not.
func TestSceneErrorsAreReportedInHealth(t *testing.T) {
	env := newTestBox(t)
	api := newAPI(t, env)
	target := freePort(t)
	api.json(http.MethodPost, "/claim", testBootToken, claimRequest([]ServiceSpec{{Name: "web.test.internal", Port: target, Web: true}}, ""), http.StatusOK)
	scene := httptest.NewServer(env.box.SceneHandler())
	defer scene.Close()
	oldWait := sceneRestartWait
	sceneRestartWait = 300 * time.Millisecond // the proxy retries for a while when nothing listens (scenerestart.go); the test need not wait the full 3 seconds
	t.Cleanup(func() { sceneRestartWait = oldWait })
	for range 2 {
		resp, err := http.Get(scene.URL + "/")
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusServiceUnavailable {
			t.Fatalf("nothing listening: HTTP %d", resp.StatusCode)
		}
	}
	errs := env.box.Health().SceneErrors
	if len(errs) != 1 || errs[0].Port != target || errs[0].Status != http.StatusServiceUnavailable || errs[0].Count != 2 || !strings.Contains(errs[0].Error, "connection refused") {
		t.Fatalf("scene errors: %+v", errs)
	}
	// The service is up but answers 503 itself.
	serveOnPort(t, target, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) }))
	resp, err := http.Get(scene.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	errs = env.box.Health().SceneErrors
	if len(errs) != 1 || errs[0].Status != http.StatusServiceUnavailable || !strings.Contains(errs[0].Error, "HTTP 503") {
		t.Fatalf("an upstream 5xx is recorded too: %+v", errs)
	}
	// Errors older than half an hour are no longer reported.
	env.advance(31 * time.Minute)
	if errs = env.box.Health().SceneErrors; len(errs) != 0 {
		t.Fatalf("old errors must expire: %+v", errs)
	}
	env.box.Shutdown("end")
}

func TestSceneErrorsKeepTheNewestFew(t *testing.T) {
	now := time.Date(2026, 10, 6, 1, 0, 0, 0, time.UTC)
	s := newSceneErrors(func() time.Time { return now })
	for i := range sceneErrorsMax + 3 {
		now = now.Add(time.Second)
		s.note(&url.URL{Scheme: "http", Host: "127.0.0.1:" + string(rune('0'+i%10)) + "00" + string(rune('0'+i/10))}, 502, "refused")
	}
	got := s.list()
	if len(got) != sceneErrorsMax || !got[0].At.After(got[len(got)-1].At) {
		t.Fatalf("newest first, capped: %+v", got)
	}
	s.noteResponse(nil, 404)
	if len(s.list()) != sceneErrorsMax {
		t.Fatal("4xx from the service is not a proxy failure")
	}
}

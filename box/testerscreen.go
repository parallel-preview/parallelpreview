package box

import (
	"errors"
	"net/http"
	"path/filepath"
	"time"

	"github.com/parallel-preview/parallelpreview/twin/screen"
)

// testerscreen.go — POST /screens, POST /screens/{id}, DELETE /screens/{id}: tester screens.
//
// Each AI tester or review twin sent out to test gets one: its own headless Chromium and its own profile
// (sign-in state and cookies don't leak between them), at phone size. It never touches the box's :99, which
// is the screen the person and the AI building this version use.
// The code that opens the browser, takes one action per step, waits for the screen to settle and numbers
// elements lives in twin/screen, the same code `parallelpreview twin` uses locally; this file only wires it
// to the boxd API.

const (
	// testerScreensMax caps the tester screens open at once in one box: a Chromium takes about 300 MB, a box has 8 GiB.
	testerScreensMax = 6
	// testerIdleMax is how long an unused tester screen stays open: if control dies midway, the screen must not hold memory forever.
	testerIdleMax = 15 * time.Minute
	// testerProfileTag lets tab.go skip the platform's own headless browsers when it looks for a debug port.
	testerProfileTag = screen.ProfileTag
	// testerMicDir holds the testers' microphone voice, one Chinese and one English clip (made in box/image/Dockerfile).
	testerMicDir = "/opt/psbx/fake-mic"
)

// newTesterScreens returns a box's tester screens: profiles live in /work/.sbx/testers and browsers run headless on the box's virtual display (never shown on screen).
func newTesterScreens(workDir string) *screen.Manager {
	return &screen.Manager{
		Options: screen.Options{
			Chromium:   "chromium",
			Env:        []string{"DISPLAY=" + displayNum},
			ProfileDir: filepath.Join(workDir, ".sbx", "testers"),
			MicDir:     testerMicDir,
		},
		Max:     testerScreensMax,
		IdleMax: testerIdleMax,
	}
}

func (b *Box) handleTesterOpen(w http.ResponseWriter, r *http.Request) {
	var req screen.OpenRequest
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if err := req.Validate(); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if !b.requireReady(w) {
		return
	}
	b.touch()
	shot, err := b.testers.Open(r.Context(), req)
	writeTesterShot(w, shot, err)
}

func (b *Box) handleTesterAct(w http.ResponseWriter, r *http.Request) {
	var req screen.Step
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if !b.requireReady(w) {
		return
	}
	b.touch()
	shot, err := b.testers.Act(r.Context(), r.PathValue("id"), req)
	writeTesterShot(w, shot, err)
}

func (b *Box) handleTesterClose(w http.ResponseWriter, r *http.Request) {
	_ = b.testers.Close(r.Context(), r.PathValue("id"))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// writeTesterShot maps the error kind to a status code for control: 400 (this step can't be done, try another), 404 (screen closed), 429 (too many open), 502 (browser error).
func writeTesterShot(w http.ResponseWriter, shot *screen.Shot, err error) {
	switch {
	case err == nil:
		writeJSON(w, http.StatusOK, shot)
	case errors.Is(err, screen.ErrBusy):
		writeErr(w, http.StatusTooManyRequests, err)
	case errors.Is(err, screen.ErrNoScreen):
		writeErr(w, http.StatusNotFound, err)
	case errors.Is(err, screen.ErrBadStep):
		writeErr(w, http.StatusBadRequest, err)
	default:
		writeErr(w, http.StatusBadGateway, err)
	}
}

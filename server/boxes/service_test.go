package boxes

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"

	"github.com/parallel-preview/parallelpreview/server/db"
	"github.com/parallel-preview/parallelpreview/server/migrations"
	"github.com/parallel-preview/parallelpreview/twin/screen"
)

// service_test.go runs whole flows on a real Postgres (skipped without TEST_POSTGRES_URI): a spare box reporting in, claiming, quotas, exec,
// takeovers blocking and handing back, tenants not seeing each other, spot reclaim events, stopping, usage levels, the takeover relay. boxd and EC2 are fakes.

func openTestDB(t *testing.T) (*sql.DB, string) {
	t.Helper()
	uri := os.Getenv("TEST_POSTGRES_URI")
	if uri == "" {
		t.Skip("TEST_POSTGRES_URI not set")
	}
	schema := fmt.Sprintf("control_test_%d", time.Now().UnixNano()%1_000_000_000)
	ctx := context.Background()
	pool, err := db.Open(ctx, uri, schema)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Migrate(ctx, pool, schema, migrations.FS); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(`DROP SCHEMA ` + schema + ` CASCADE`)
		pool.Close()
	})
	return pool, schema
}

// CountActiveByTenant counts this tenant's boxes that are not stopped (frozen ones too), for tests to check how many were started and stopped.
func (s *Store) CountActiveByTenant(ctx context.Context, tenantID string) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM boxes WHERE tenant_id = $1 AND status IN ('claimed', 'ready', 'takeover', 'frozen', 'stopping')`, tenantID).Scan(&n)
	return n, err
}

func seedTenant(t *testing.T, pool *sql.DB, id, plan string, ghID int64) (Principal, string) {
	t.Helper()
	if _, err := pool.Exec(`INSERT INTO tenants (id, github_user_id, github_login, plan, screen_orientation) VALUES ($1, $2, $3, $4, 'landscape')`, id, ghID, id+"-login", plan); err != nil {
		t.Fatal(err)
	}
	key := "psbx_" + id + "_" + NewID()
	testKeys[key] = Principal{TenantID: id, Plan: plan, KeyID: "key-" + id}
	return Principal{TenantID: id, Plan: plan}, key
}

// testKeys is the tests' table of API keys; in production cmd/control makes a boxes.Authenticator from keys and auth.
var testKeys = map[string]Principal{}

type fakeKeyAuth struct{}

func (fakeKeyAuth) Authenticate(r *http.Request) (Principal, error) {
	return fakeKeyAuth{}.VerifyKey(r.Context(), BearerToken(r))
}

func (fakeKeyAuth) VerifyKey(_ context.Context, key string) (Principal, error) {
	p, ok := testKeys[key]
	if !ok {
		return Principal{}, ErrUnauthorized
	}
	return p, nil
}

// fakeBoxd is a fake box: it records claims, can be taken over, and answers exec with 423 while someone watches the screen.
type fakeBoxd struct {
	mu        sync.Mutex
	signer    *Signer
	boxID     string
	claim     *ClaimRequest
	state     string
	viewers   int
	shutdowns int
	execs     []ExecRequest
	inputs    []string
	inputGate <-chan struct{}
	attaches  []DeviceAttachRequest
	detaches  []string
	attached  map[string]bool // devices attached now (attach adds, detach removes)
	rejectAll bool
	idleSec   int
	// down: the machine the box is on is gone and connections just break (the case where a host counts as gone only when its boxes do not answer either)
	down bool

	// humanExecs are commands with X-Psbx-Human (given by a person, allowed during a takeover).
	humanExecs []string
	// answers and call counts for reusing build results
	buildFP    string
	buildRuns  int
	buildFetch int
	// The Go module cache: buildGoModKey is the goModKey fingerprint returns; goModRuns records the download and upload URLs each /build/run got;
	// a non-empty goModFail makes a run with a download URL answer with this goModError (the object is gone from the store).
	buildGoModKey string
	goModRuns     []map[string]string
	goModFail     string
	// claims counts calls to /claim; a non-nil claimGate holds the claim there, like one still in progress.
	claims    int
	claimGate chan struct{}
	// onClaim, when set, runs once /claim has checked the boot token (what happens in control while boxd handles the claim).
	onClaim func()
	// A non-nil attachGate holds attaching a device there (not attached yet), like boxd still connecting a phone that has just booted.
	attachGate <-chan struct{}
	// holdScreencast: after a few frames the stream stays open until the relay's side closes (the real boxd streams on and on).
	holdScreencast bool
	// stallScreencast: not even headers, until the relay's side closes (what an older boxd does while a phone's screen does not move).
	stallScreencast bool
	// screencastIME: whether the stream was asked to carry "can this field be typed in" (ime=1).
	screencastIME []bool
	// The private addresses POST /endpoints got; the state of private addresses and the number of incoming links health returns.
	endpoints        []PrivateEndpoint
	privateEndpoints []PrivateEndpointStatus
	servedLinks      int
	// The state of background commands (GET /procs/{id}), the containers activity returns, the /wire calls received.
	procs       map[string]ProcStatus
	killedProcs []string
	containers  []map[string]any
	wires       []map[string]any
	// wireGets counts GET /wire; a non-nil wiring is what it returns, otherwise the services from the claim (web as claimed).
	wireGets int
	wiring   *WiringTable
	// registryLogins are the docker logins POST /registry got (renewed tokens).
	registryLogins []RegistryLogin
	// procSummary is the number of commands health returns: background ones still running, foreground ones not finished.
	procSummary ProcSummary
	// A non-nil recordingAt means a recording is on (the start time health reports); recordStops are the upload URLs POST /shot/record stop got.
	recordingAt *time.Time
	recordStops []string
	// recordStarts are the whole bodies POST /shot/record start got; recordSteps are the steps stop returns (noted by psbx-mark), and stop returns start's note too, like newer boxd.
	recordStarts []map[string]any
	recordSteps  []RecordedStep
	// screenInUse is health's "something is on the screen"; shotTargets are the targets POST /shot got, shotBodies the whole bodies;
	// a non-empty shotInfo is returned as X-Sbx-Shot (base64 JSON) with a single screenshot, like newer boxd.
	screenInUse bool
	// Tester screens (POST /screens): URLs opened, steps done, screens closed; mark 99 counts as not on the screen (400).
	screenOpens  []screen.OpenRequest
	screenSteps  []screen.Step
	screenCloses []string
	shotTargets  []string
	shotBodies   []map[string]any
	shotInfo     string
	// A non-empty captureNext makes a foreground exec with capture return this capture id; captureUploads are what POST /capture/upload got.
	captureNext    string
	captureUploads []map[string]string
	// execResult can answer given foreground commands; nil falls back to the usual fake answer.
	execResult func(ExecRequest) *ExecResult
	// replayRenders and replayUploads are what POST /replay/render and /replay/upload got; replayState is the progress returned (empty = done).
	// replayBytes and replaySeconds are the size and length of the finished video; a non-empty replayUploadErr makes /replay/upload answer 502 with it (the upload URL was refused).
	replayRenders   []ReplayRenderRequest
	replayUploads   []map[string]string
	replayState     string
	replayBytes     int64
	replaySeconds   float64
	replayUploadErr string
	// adbOffline: GET /device/state reports these devices as adb offline; reconnects are the device ids POST /device/reconnect got (once back, no longer offline).
	adbOffline map[string]bool
	reconnects []string
	// restarts are the device ids POST /device/restart got.
	restarts []string
}

func (f *fakeBoxd) health() Health {
	f.mu.Lock()
	defer f.mu.Unlock()
	h := Health{OK: true, State: f.state, BoxID: f.boxID, BoxdVersion: "test", Display: true, IdleSec: f.idleSec, ScreenInUse: f.screenInUse}
	if f.recordingAt != nil {
		h.Recording = RecordingStatus{Active: true, StartedAt: f.recordingAt, File: ".sbx/rec/rec-1.mp4"}
	}
	if f.claim != nil {
		h.TenantID = f.claim.TenantID
		h.Wiring = &WiringTable{Entry: "api", Services: []WiredService{{Name: "api", Port: 3000, Mode: "box"}}}
	}
	if f.viewers > 0 {
		h.State = "takeover"
		h.Takeover = TakeoverStatus{Active: true, Viewers: f.viewers}
	}
	h.PrivateEndpoints, h.ServedLinks = f.privateEndpoints, f.servedLinks
	h.Procs = f.procSummary
	return h
}

func (f *fakeBoxd) containerList() []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.containers
}

func (f *fakeBoxd) handler() http.Handler {
	writeJSON := func(w http.ResponseWriter, status int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(v)
	}
	mux := http.NewServeMux()
	testerShot := func(url string) screen.Shot {
		return screen.Shot{PNG: []byte("clean-png"), Marked: []byte("marked-png"), Width: 390, Height: 844, URL: url, Title: "預約",
			Marks: []screen.Mark{{N: 1, X: 20, Y: 100, W: 200, H: 48, Role: "button", Text: "預約"}}, Settled: true}
	}
	mux.HandleFunc("POST /screens", func(w http.ResponseWriter, r *http.Request) {
		var req screen.OpenRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		// like boxd, only lower-case letters, digits and -
		if !regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`).MatchString(req.ID) {
			writeJSON(w, 400, map[string]string{"error": "id must be 1-63 lowercase letters, digits or -"})
			return
		}
		f.mu.Lock()
		f.screenOpens = append(f.screenOpens, req)
		f.mu.Unlock()
		writeJSON(w, 200, testerShot(req.URL))
	})
	mux.HandleFunc("POST /screens/{id}", func(w http.ResponseWriter, r *http.Request) {
		var req screen.Step
		_ = json.NewDecoder(r.Body).Decode(&req)
		f.mu.Lock()
		f.screenSteps = append(f.screenSteps, req)
		f.mu.Unlock()
		if req.Mark == 99 {
			writeJSON(w, 400, map[string]string{"error": "bad step: mark 99 is not on the last screenshot"})
			return
		}
		if req.Mark == 98 {
			writeJSON(w, 502, map[string]string{"error": "Runtime.evaluate: Inspected target navigated or closed"})
			return
		}
		writeJSON(w, 200, testerShot("https://box.example/page/done"))
	})
	mux.HandleFunc("DELETE /screens/{id}", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.screenCloses = append(f.screenCloses, r.PathValue("id"))
		f.mu.Unlock()
		writeJSON(w, 200, map[string]any{"ok": true})
	})
	mux.HandleFunc("POST /build/fingerprint", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		fp := f.buildFP
		f.mu.Unlock()
		if fp == "" {
			fp = strings.Repeat("a", 64)
		}
		out := map[string]any{"fingerprint": fp, "files": 3, "bytes": 1234, "ms": 7}
		f.mu.Lock()
		if f.buildGoModKey != "" {
			out["goModKey"] = f.buildGoModKey
		}
		f.mu.Unlock()
		writeJSON(w, 200, out)
	})
	mux.HandleFunc("POST /build/fetch", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.buildFetch++
		f.mu.Unlock()
		writeJSON(w, 200, map[string]any{"restored": true, "bytes": 4096, "files": 2, "ms": 900})
	})
	mux.HandleFunc("POST /build/run", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Cmd            string `json:"cmd"`
			UploadURL      string `json:"uploadUrl"`
			GoModKey       string `json:"goModKey"`
			GoModURL       string `json:"goModUrl"`
			GoModUploadURL string `json:"goModUploadUrl"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		f.mu.Lock()
		f.buildRuns++
		if req.GoModKey != "" {
			f.goModRuns = append(f.goModRuns, map[string]string{"key": req.GoModKey, "get": req.GoModURL, "put": req.GoModUploadURL})
		}
		goModFail := f.goModFail
		f.mu.Unlock()
		if strings.Contains(req.Cmd, "fail") {
			writeJSON(w, 200, map[string]any{"rc": 2, "ms": 10, "stderr": "boom", "packed": false, "bytes": 0})
			return
		}
		out := map[string]any{"rc": 0, "ms": 4200, "stdout": "built", "packed": req.UploadURL != "", "bytes": 4096}
		switch {
		case req.GoModURL != "" && goModFail != "":
			out["goModError"] = goModFail
		case req.GoModURL != "":
			out["goMod"], out["goModBytes"] = "restored", 8192
		case req.GoModUploadURL != "":
			out["goMod"], out["goModBytes"] = "saved", 8192
		}
		writeJSON(w, 200, out)
	})
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, 200, f.health()) })
	mux.HandleFunc("POST /shot/record", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		var req struct{ Action, UploadURL string }
		req.Action, _ = body["action"].(string)
		req.UploadURL, _ = body["uploadUrl"].(string)
		f.mu.Lock()
		defer f.mu.Unlock()
		switch {
		case req.Action == "start":
			now := time.Now()
			f.recordingAt = &now
			f.recordStarts = append(f.recordStarts, body)
			if body["target"] == "tab" {
				writeJSON(w, 200, map[string]any{"recording": true, "file": ".sbx/rec/rec-1.mp4", "width": 1080, "height": 1920,
					"viewport": map[string]any{"width": 360, "height": 640, "devicePixelRatio": 3}, "tab": map[string]any{"id": "T1", "emulated": true}})
				return
			}
			writeJSON(w, 200, map[string]any{"recording": true, "file": ".sbx/rec/rec-1.mp4"})
		case req.Action == "stop" && f.recordingAt == nil:
			writeJSON(w, 409, map[string]string{"error": "not recording"})
		default:
			f.recordingAt = nil
			f.recordStops = append(f.recordStops, req.UploadURL)
			out := map[string]any{"file": ".sbx/rec/rec-1.mp4", "durationSec": 60, "contentType": "video/mp4", "steps": f.recordSteps}
			if n := len(f.recordStarts); n > 0 && f.recordStarts[n-1]["note"] != nil {
				out["note"] = f.recordStarts[n-1]["note"]
			}
			f.recordSteps = nil
			writeJSON(w, 200, out)
		}
	})
	mux.HandleFunc("GET /disk", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{
			"filesystems": []map[string]any{{"path": "/work", "sizeGb": 40, "usedGb": 12.5, "freeGb": 27.5}},
			"work":        []map[string]any{{"path": "/work/app", "mb": 900}},
			"measuredAt":  "2026-10-06T00:00:00Z",
		})
	})
	mux.HandleFunc("GET /activity", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{
			"background": []map[string]any{{"bgId": "bg1", "cmd": "npm start", "cwd": "/work/app", "running": true, "exitCode": 0, "logTail": "", "logPath": "/work/.sbx/logs/bg1.log"}},
			"top":        []any{}, "load1": 0.2, "cpus": 2, "at": "2026-09-22T12:00:00Z",
			"containers": f.containerList(),
		})
	})
	mux.HandleFunc("POST /claim", func(w http.ResponseWriter, r *http.Request) {
		var req ClaimRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		if !f.signer.BootTokenMatches(req.BoxID, BearerToken(r)) {
			writeJSON(w, 401, map[string]string{"error": "bad boot token"})
			return
		}
		f.mu.Lock()
		hook := f.onClaim
		f.mu.Unlock()
		if hook != nil {
			hook()
		}
		if f.rejectAll {
			writeJSON(w, 400, map[string]string{"error": "port 3000 busy"})
			return
		}
		if _, err := base64.StdEncoding.DecodeString(req.TakeoverKey); err != nil {
			writeJSON(w, 400, map[string]string{"error": "takeoverKey not base64"})
			return
		}
		f.mu.Lock()
		f.claims++
		// Like the real boxd: another claim while the last one is still applying its settings gets 409.
		if f.state == "claimed" {
			f.mu.Unlock()
			writeJSON(w, 409, map[string]string{"error": "box state claimed cannot be claimed"})
			return
		}
		gate := f.claimGate
		if gate != nil {
			f.state = "claimed"
		}
		f.mu.Unlock()
		if gate != nil {
			<-gate
		}
		f.mu.Lock()
		f.claim = &req
		f.state = "ready"
		f.mu.Unlock()
		writeJSON(w, 200, f.health())
	})
	authed := func(r *http.Request) bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.claim != nil && BearerToken(r) == f.claim.BoxToken
	}
	mux.HandleFunc("POST /shutdown", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.shutdowns++
		f.state = "stopping"
		f.mu.Unlock()
		writeJSON(w, 200, map[string]any{"ok": true})
	})
	mux.HandleFunc("POST /exec", func(w http.ResponseWriter, r *http.Request) {
		if !authed(r) {
			writeJSON(w, 401, map[string]string{"error": "bad token"})
			return
		}
		human := r.Header.Get("X-Psbx-Human") == "1"
		f.mu.Lock()
		if f.viewers > 0 && !human {
			f.mu.Unlock()
			writeJSON(w, 423, map[string]any{"error": "taken over", "takeover": true})
			return
		}
		var req ExecRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		f.execs = append(f.execs, req)
		if human {
			f.humanExecs = append(f.humanExecs, req.Cmd)
		}
		n := len(f.execs)
		execResult := f.execResult
		f.mu.Unlock()
		if req.Background {
			id := fmt.Sprintf("bg-%d", n)
			writeJSON(w, 200, ExecResult{BgID: id, LogPath: "/work/.sbx/logs/" + id + ".log"})
			return
		}
		res := ExecResult{Stdout: "ran: " + req.Cmd, ExitCode: 0, DurationMs: 3}
		// The fake box has no HTML service by default; a number in the command itself must not count as a detected port.
		if strings.Contains(req.Cmd, "Accept: text/html") {
			res.Stdout = ""
		}
		if execResult != nil {
			if result := execResult(req); result != nil {
				res = *result
			}
		}
		f.mu.Lock()
		if req.Capture && f.captureNext != "" {
			res.Capture = &StepCaptureRef{ID: f.captureNext}
		}
		f.mu.Unlock()
		writeJSON(w, 200, res)
	})
	mux.HandleFunc("POST /replay/render", func(w http.ResponseWriter, r *http.Request) {
		if !authed(r) {
			writeJSON(w, 401, map[string]string{"error": "bad token"})
			return
		}
		var req ReplayRenderRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		f.mu.Lock()
		f.replayRenders = append(f.replayRenders, req)
		state := f.replayState
		f.mu.Unlock()
		if state == "" {
			state = "done"
		}
		writeJSON(w, 202, ReplayJob{ID: req.ID, State: state})
	})
	mux.HandleFunc("GET /replay/render/{id}", func(w http.ResponseWriter, r *http.Request) {
		if !authed(r) {
			writeJSON(w, 401, map[string]string{"error": "bad token"})
			return
		}
		f.mu.Lock()
		state, bytes, seconds := f.replayState, f.replayBytes, f.replaySeconds
		f.mu.Unlock()
		if state == "" || state == "running" {
			state = "done"
		}
		job := ReplayJob{ID: r.PathValue("id"), State: state, Error: map[bool]string{true: "player crashed"}[state == "failed"]}
		if state == "done" {
			job.Bytes, job.DurationSec = bytes, seconds
		}
		writeJSON(w, 200, job)
	})
	mux.HandleFunc("POST /replay/upload", func(w http.ResponseWriter, r *http.Request) {
		if !authed(r) {
			writeJSON(w, 401, map[string]string{"error": "bad token"})
			return
		}
		var req map[string]string
		_ = json.NewDecoder(r.Body).Decode(&req)
		f.mu.Lock()
		f.replayUploads = append(f.replayUploads, req)
		uploadErr := f.replayUploadErr
		f.mu.Unlock()
		if uploadErr != "" {
			writeJSON(w, 502, map[string]string{"error": uploadErr})
			return
		}
		writeJSON(w, 200, map[string]int{"bytes": 1234})
	})
	mux.HandleFunc("POST /capture/upload", func(w http.ResponseWriter, r *http.Request) {
		if !authed(r) {
			writeJSON(w, 401, map[string]string{"error": "bad token"})
			return
		}
		var req map[string]string
		_ = json.NewDecoder(r.Body).Decode(&req)
		f.mu.Lock()
		f.captureUploads = append(f.captureUploads, req)
		f.mu.Unlock()
		writeJSON(w, 200, CaptureUploadResult{Video: &CapturedFile{Bytes: 81234, DurationSec: 14}, Shot: &CapturedFile{Bytes: 20123}})
	})
	mux.HandleFunc("POST /device/attach", func(w http.ResponseWriter, r *http.Request) {
		if !authed(r) {
			writeJSON(w, 401, map[string]string{"error": "bad token"})
			return
		}
		var req DeviceAttachRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		f.mu.Lock()
		gate := f.attachGate
		f.mu.Unlock()
		if gate != nil {
			select {
			case <-gate:
			case <-r.Context().Done():
				return
			}
		}
		f.mu.Lock()
		f.attaches = append(f.attaches, req)
		if f.attached == nil {
			f.attached = map[string]bool{}
		}
		f.attached[req.DeviceID] = true
		f.mu.Unlock()
		writeJSON(w, 200, DeviceAttachResult{DeviceID: req.DeviceID, Serial: req.Serial})
	})
	mux.HandleFunc("POST /device/detach", func(w http.ResponseWriter, r *http.Request) {
		if !authed(r) {
			writeJSON(w, 401, map[string]string{"error": "bad token"})
			return
		}
		var req struct {
			DeviceID string `json:"deviceId"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		f.mu.Lock()
		defer f.mu.Unlock()
		if !f.attached[req.DeviceID] {
			writeJSON(w, 404, map[string]string{"error": "no attached device " + req.DeviceID})
			return
		}
		delete(f.attached, req.DeviceID)
		f.detaches = append(f.detaches, req.DeviceID)
		writeJSON(w, 200, map[string]any{"ok": true})
	})
	mux.HandleFunc("GET /device/state", func(w http.ResponseWriter, r *http.Request) {
		if !authed(r) {
			writeJSON(w, 401, map[string]string{"error": "bad token"})
			return
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		out := []BoxDeviceState{}
		for id := range f.attached {
			st := BoxDeviceState{DeviceID: id, Platform: PlatformAndroid, ADB: "device", Tunnel: true}
			if f.adbOffline[id] {
				st.ADB = "offline"
			}
			out = append(out, st)
		}
		writeJSON(w, 200, map[string]any{"devices": out})
	})
	mux.HandleFunc("POST /device/reconnect", func(w http.ResponseWriter, r *http.Request) {
		if !authed(r) {
			writeJSON(w, 401, map[string]string{"error": "bad token"})
			return
		}
		var req struct {
			DeviceID string `json:"deviceId"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		f.mu.Lock()
		defer f.mu.Unlock()
		if !f.attached[req.DeviceID] {
			writeJSON(w, 502, map[string]string{"error": "no attached device " + req.DeviceID})
			return
		}
		f.reconnects = append(f.reconnects, req.DeviceID)
		delete(f.adbOffline, req.DeviceID)
		writeJSON(w, 200, DeviceAttachResult{DeviceID: req.DeviceID, Serial: "emulator-5554"})
	})
	mux.HandleFunc("POST /device/restart", func(w http.ResponseWriter, r *http.Request) {
		if !authed(r) {
			writeJSON(w, 401, map[string]string{"error": "bad token"})
			return
		}
		var req struct {
			DeviceID string `json:"deviceId"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		f.mu.Lock()
		defer f.mu.Unlock()
		if !f.attached[req.DeviceID] {
			writeJSON(w, 502, map[string]string{"error": "no attached device " + req.DeviceID})
			return
		}
		f.restarts = append(f.restarts, req.DeviceID)
		writeJSON(w, 200, DeviceAttachResult{DeviceID: req.DeviceID, Serial: "emulator-5554", Screen: true})
	})
	mux.HandleFunc("POST /endpoints", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Endpoints []PrivateEndpoint `json:"endpoints"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		f.mu.Lock()
		f.endpoints = append(f.endpoints, req.Endpoints...)
		f.mu.Unlock()
		writeJSON(w, 200, map[string]any{"privateEndpoints": []PrivateEndpointStatus{}})
	})
	mux.HandleFunc("POST /registry", func(w http.ResponseWriter, r *http.Request) {
		var login RegistryLogin
		_ = json.NewDecoder(r.Body).Decode(&login)
		f.mu.Lock()
		f.registryLogins = append(f.registryLogins, login)
		f.mu.Unlock()
		writeJSON(w, 200, map[string]any{"ok": true, "server": login.Server})
	})
	mux.HandleFunc("GET /procs", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		list := make([]ProcStatus, 0, len(f.procs))
		for _, st := range f.procs {
			list = append(list, st)
		}
		f.mu.Unlock()
		writeJSON(w, 200, map[string]any{"procs": list})
	})
	mux.HandleFunc("DELETE /procs/{id}", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		f.mu.Lock()
		st, ok := f.procs[id]
		if ok {
			st.Running = false
			st.ExitCode = -1
			f.procs[id] = st
			f.killedProcs = append(f.killedProcs, id)
		}
		f.mu.Unlock()
		if !ok {
			writeJSON(w, 404, map[string]string{"error": "bgId not found"})
			return
		}
		writeJSON(w, 200, map[string]bool{"killed": true})
	})
	mux.HandleFunc("GET /procs/{id}", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		st, ok := f.procs[r.PathValue("id")]
		// Like newer boxd: readyPort sets a readiness condition; the fake counts as ready at once.
		if p := r.URL.Query().Get("readyPort"); ok && p != "" {
			st.ReadyWhen, st.Ready = "port "+p, true
			f.procs[r.PathValue("id")] = st
		}
		f.mu.Unlock()
		if !ok {
			writeJSON(w, 404, map[string]string{"error": "bgId not found"})
			return
		}
		writeJSON(w, 200, st)
	})
	mux.HandleFunc("POST /wire", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.mu.Lock()
		f.wires = append(f.wires, body)
		f.mu.Unlock()
		// The real boxd returns the box's current wiring, with the name just wired in it. The fake does too,
		// or an assertion like "the returned table shows what was just changed" could never catch anything here.
		name, _ := body["service"].(string)
		if name == "" {
			name = "api"
		}
		port := 3000
		if p, ok := body["port"].(float64); ok && p > 0 {
			port = int(p)
		}
		mode, _ := body["mode"].(string)
		if mode == "" {
			mode = "box"
		}
		// The real boxd knows web only when it reports web-mark; the fake takes it always, and f.wires tells whether control sent it
		web, _ := body["web"].(bool)
		writeJSON(w, 200, WireResult{Wiring: WiringTable{Entry: name, Services: []WiredService{{Name: name, Port: port, Mode: mode, Web: web}}}, DNS: map[string]string{name: "10.0.0.9"}})
	})
	mux.HandleFunc("GET /wire", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.wireGets++
		if f.wiring != nil {
			writeJSON(w, 200, WireResult{Wiring: *f.wiring})
			return
		}
		t := WiringTable{}
		if f.claim != nil {
			for _, sv := range f.claim.Services {
				if sv.IsLink() {
					continue
				}
				if t.Entry == "" {
					t.Entry = sv.Name
				}
				t.Services = append(t.Services, WiredService{Name: sv.Name, Port: sv.Port, TargetPort: sv.Target(), Mode: "box", Web: sv.Web})
			}
		}
		writeJSON(w, 200, WireResult{Wiring: t})
	})
	mux.HandleFunc("POST /shot", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Target string   `json:"target"`
			URLs   []string `json:"urls"`
		}
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &req)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		f.mu.Lock()
		f.shotTargets = append(f.shotTargets, req.Target)
		f.shotBodies = append(f.shotBodies, body)
		info := f.shotInfo
		f.mu.Unlock()
		if info != "" {
			w.Header().Set("X-Sbx-Shot", base64.StdEncoding.EncodeToString([]byte(info)))
		}
		if len(req.URLs) > 0 {
			files := make([]ShotFile, 0, len(req.URLs))
			for i, u := range req.URLs {
				files = append(files, ShotFile{URL: u, Path: fmt.Sprintf(".sbx/shots/%d.png", i), Bytes: 9})
			}
			writeJSON(w, 200, map[string]any{"files": files})
			return
		}
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write([]byte("\x89PNG fake"))
	})
	mux.HandleFunc("POST /scene/action", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			JS         string `json:"js"`
			TimeoutSec int    `json:"timeoutSec"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.JS == "" {
			writeJSON(w, 400, map[string]any{"error": "js is required"})
			return
		}
		writeJSON(w, 200, map[string]any{"result": json.RawMessage(`"ran: ` + req.JS + `"`), "pages": 1})
	})
	// Like the real boxd, it returns changed: how many files were really written into dest.
	mux.HandleFunc("POST /sync", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"ok": true, "dest": r.URL.Query().Get("dest"), "changed": 3})
	})
	mux.HandleFunc("POST /get", func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Path, UploadURL string }
		_ = json.NewDecoder(r.Body).Decode(&req)
		writeJSON(w, 200, UploadResult{Uploaded: true, Bytes: 12, ContentType: "text/plain", Name: "out.txt"})
	})
	// Like the real boxd: ending a takeover only clears the session; streams already open stay, and viewers with them (the relay closes them itself).
	mux.HandleFunc("POST /takeover/end", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"ok": true})
	})
	mux.HandleFunc("GET /_sbx/screencast", func(w http.ResponseWriter, r *http.Request) {
		if !authed(r) {
			http.Error(w, "unauthorized", 401)
			return
		}
		ime := r.URL.Query().Get("ime") == "1"
		f.mu.Lock()
		f.viewers++
		stall := f.stallScreencast
		f.screencastIME = append(f.screencastIME, ime)
		f.mu.Unlock()
		defer func() {
			f.mu.Lock()
			f.viewers--
			f.mu.Unlock()
		}()
		if stall {
			<-r.Context().Done()
			return
		}
		w.Header().Set("Content-Type", "multipart/x-mixed-replace; boundary=sbxframe")
		w.WriteHeader(200)
		if ime {
			// The real boxd sends its current state as soon as a stream opens. The relay must not pass extra fields or kinds it does not know on to the app.
			for _, part := range []string{`{"type":"ime","editable":true,"note":"<b>x</b>"}`, `{"type":"navigate","url":"https://evil.example"}`} {
				fmt.Fprintf(w, "--sbxframe\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s\r\n", len(part), part)
			}
		}
		for i := 0; i < 3; i++ {
			frame := []byte(fmt.Sprintf("\xff\xd8frame%d\xff\xd9", i))
			fmt.Fprintf(w, "--sbxframe\r\nContent-Type: image/jpeg\r\nContent-Length: %d\r\n\r\n", len(frame))
			_, _ = w.Write(frame)
			_, _ = w.Write([]byte("\r\n"))
			w.(http.Flusher).Flush()
		}
		f.mu.Lock()
		hold := f.holdScreencast
		f.mu.Unlock()
		if hold {
			<-r.Context().Done()
			return
		}
		fmt.Fprint(w, "--sbxframe--\r\n")
	})
	mux.HandleFunc("POST /_sbx/input", func(w http.ResponseWriter, r *http.Request) {
		if !authed(r) {
			http.Error(w, "unauthorized", 401)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.inputs = append(f.inputs, string(raw))
		gate := f.inputGate
		f.mu.Unlock()
		if gate != nil {
			select {
			case <-gate:
			case <-r.Context().Done():
				return
			}
		}
		w.WriteHeader(204)
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		down := f.down
		f.mu.Unlock()
		if down {
			if hj, ok := w.(http.Hijacker); ok {
				if c, _, err := hj.Hijack(); err == nil {
					_ = c.Close()
				}
			}
			return
		}
		mux.ServeHTTP(w, r)
	})
}

type fakeArtifacts struct {
	mu   sync.Mutex
	puts map[string][]byte
}

func (a *fakeArtifacts) PresignPut(_ context.Context, key string, _ time.Duration) (string, error) {
	return "https://s3.test/put/" + key, nil
}
func (a *fakeArtifacts) PresignGet(_ context.Context, key string, _ time.Duration) (string, error) {
	return "https://s3.test/get/" + key + "?X-Amz-Expires=3600", nil
}
func (a *fakeArtifacts) PresignGetStable(ctx context.Context, key string, ttl time.Duration) (string, error) {
	return a.PresignGet(ctx, key, ttl)
}
func (a *fakeArtifacts) Put(_ context.Context, key, _ string, body []byte) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.puts == nil {
		a.puts = map[string][]byte{}
	}
	a.puts[key] = body
	return nil
}
func (a *fakeArtifacts) Get(_ context.Context, key string) ([]byte, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	body, ok := a.puts[key]
	if !ok {
		return nil, errors.New("no such key")
	}
	return body, nil
}
func (a *fakeArtifacts) Delete(_ context.Context, key string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.puts, key)
	return nil
}
func (a *fakeArtifacts) DeleteUnder(_ context.Context, prefix string) (int, int64, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	var n int
	var total int64
	for k, v := range a.puts {
		if strings.HasPrefix(k, prefix) {
			n++
			total += int64(len(v))
			delete(a.puts, k)
		}
	}
	return n, total, nil
}
func (a *fakeArtifacts) SizeUnder(_ context.Context, prefix string) (int64, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	var n int64
	for k, v := range a.puts {
		if strings.HasPrefix(k, prefix) {
			n += int64(len(v))
		}
	}
	return n, nil
}

type harness struct {
	t        *testing.T
	pool     *sql.DB
	schema   string
	store    *Store
	svc      *Service
	relay    *Relay
	signer   *Signer
	ec2      *fakeLauncher
	boxd     *fakeBoxd
	boxdSrv  *httptest.Server
	internal *gin.Engine
	rest     *gin.Engine
	port     int
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	gin.SetMode(gin.TestMode)
	pool, schema := openTestDB(t)
	signer := mustSigner()
	boxd := &fakeBoxd{signer: signer, state: "spare", procs: map[string]ProcStatus{"bg-1": {BgID: "bg-1", Running: true, LogPath: "/work/.sbx/logs/bg-1.log"}}}
	boxdSrv := httptest.NewServer(boxd.handler())
	t.Cleanup(boxdSrv.Close)
	u, _ := url.Parse(boxdSrv.URL)
	port, _ := strconv.Atoi(u.Port())
	h := &harness{t: t, schema: schema, signer: signer, boxd: boxd, boxdSrv: boxdSrv, port: port}
	h.wire(pool)
	return h
}

// wire makes a control task from this pool: Service, relay, internal endpoints and REST, with the task's own fake EC2.
func (h *harness) wire(pool *sql.DB) {
	cipher, _ := NewCipher(base64.StdEncoding.EncodeToString([]byte("01234567890123456789012345678901")))
	h.pool = pool
	h.ec2 = &fakeLauncher{}
	h.store = NewStore(pool)
	h.svc = NewService(Deps{
		Store: h.store, Boxd: NewBoxdClient(h.port, h.port), Launcher: h.ec2, Artifacts: &fakeArtifacts{}, Signer: h.signer, Cipher: cipher,
		Domain: "box.example.com", AppURL: "https://app.example.com", ShortLinks: echoShortLinks{}, Member: h.store.TenantMember,
	})
	keys := fakeKeyAuth{}
	h.internal = gin.New()
	internalAPI := NewInternalAPI(h.svc, keys, "event-token", "internal-token")
	internalAPI.SetEgressGatewayToken("gw-token")
	internalAPI.SetLogServiceToken("log-service-token")
	internalAPI.Register(h.internal)
	h.relay = NewRelay(h.svc, Chain{keys}, nil)
	h.rest = gin.New()
	NewREST(h.svc, Chain{keys}, h.relay).Register(h.rest)
}

// task is another control task on the same database: its own pool, Service, relay, routes and fake EC2, sharing one fake boxd.
func (h *harness) task() *harness {
	h.t.Helper()
	pool, err := db.Open(context.Background(), os.Getenv("TEST_POSTGRES_URI"), h.schema)
	if err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(func() { pool.Close() })
	o := &harness{t: h.t, schema: h.schema, signer: h.signer, boxd: h.boxd, boxdSrv: h.boxdSrv, port: h.port}
	o.wire(pool)
	return o
}

// spare makes a spare box that has reported in (the machine's IP points at the fake boxd), with its scene URL key set when written to the table, like the spare pool does.
// killed tells whether DELETE /procs/{id} stopped this bgId.
func (h *harness) boxdKilled(bgID string) bool {
	h.boxd.mu.Lock()
	defer h.boxd.mu.Unlock()
	for _, id := range h.boxd.killedProcs {
		if id == bgID {
			return true
		}
	}
	return false
}

func (h *harness) spare() *Box {
	h.t.Helper()
	id, key := NewBoxID(), NewSceneKey()
	b := &Box{ID: id, Status: StatusSpare, Lifecycle: LifecycleSpot, InstanceID: "i-" + id, InstanceType: "r8id.large", SceneKey: key, SceneHost: SceneHost(id, key, "box.example.com"), BoxToken: h.signer.BootToken(id)}
	if err := h.store.InsertSpare(context.Background(), b); err != nil {
		h.t.Fatal(err)
	}
	// The spare pool records the AMI a box started with (returned by RunInstances); only one with the current AMI can be claimed
	if err := h.store.SetInstance(context.Background(), id, b.InstanceID, b.InstanceType, "", "", LifecycleSpot, h.svc.Launcher().ImageID()); err != nil {
		h.t.Fatal(err)
	}
	b.ImageID = h.svc.Launcher().ImageID()
	h.boxd.mu.Lock()
	h.boxd.boxID = id
	h.boxd.state = "spare"
	h.boxd.claim = nil
	h.boxd.mu.Unlock()
	rep, _ := json.Marshal(Report{Identity: Identity{InstanceID: "i-" + id, PrivateIP: "127.0.0.1", PublicIP: "203.0.113.5", AZ: "ap-northeast-1a", InstanceType: "r8id.large"}, BoxdVersion: "test", APIPort: h.port, ScenePort: h.port})
	code, body := h.call(h.internal, "POST", "/v1/internal/boxes/"+id+"/report", h.signer.BootToken(id), rep, nil)
	if code != 200 {
		h.t.Fatalf("report: %d %s", code, body)
	}
	return b
}

func (h *harness) call(r *gin.Engine, method, path, token string, body []byte, headers map[string]string) (int, string) {
	h.t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(string(body)))
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w.Code, w.Body.String()
}

func TestServiceStartToStop(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	free, key := seedTenant(t, h.pool, "tenant-a", PlanFree, 1001)
	other, _ := seedTenant(t, h.pool, "tenant-b", PlanPro, 1002)
	if err := h.svc.SetSecret(ctx, free.TenantID, "API_TOKEN", "s3cr3t"); err != nil {
		t.Fatal(err)
	}

	// A spare box is claimed after reporting in: boxd gets the decrypted secrets, the status is ready, startedFrom is spare.
	spare := h.spare()
	b, err := h.svc.Start(ctx, free, StartRequest{Services: []ServiceSpec{{Name: "api", Port: 3000}}, ExternalBaseURL: "https://staging.example.com/", SecretNames: []string{"API_TOKEN"}, IdleTimeoutMin: 30})
	if err != nil {
		t.Fatal(err)
	}
	if b.ID != spare.ID || b.Status != StatusReady || b.StartedFrom != StartedFromSpare || b.TenantID != free.TenantID || b.ReadyAt == nil {
		t.Fatalf("claimed box: %+v", b)
	}
	if h.boxd.claim == nil || h.boxd.claim.Secrets["API_TOKEN"] != "s3cr3t" || h.boxd.claim.BoxToken != b.BoxToken || h.boxd.claim.ExternalBaseURL != "https://staging.example.com" || h.boxd.claim.IdleTimeoutMin != 30 || h.boxd.claim.SceneHost != b.SceneHost {
		t.Fatalf("claim request: %+v", h.boxd.claim)
	}
	// The scene URL's key is made when the spare box is written to the table and kept by the claim; the host name boxd gets and the agent's sceneUrl are the same
	if len(b.SceneKey) != 10 || b.SceneKey != spare.SceneKey || b.SceneHost != b.ID+"-"+b.SceneKey+".box.example.com" || h.svc.SceneURL(b) != "https://"+b.SceneHost {
		t.Fatalf("claimed spare scene key/host: key=%q spare key=%q host=%q url=%q", b.SceneKey, spare.SceneKey, b.SceneHost, h.svc.SceneURL(b))
	}
	if h.boxd.claim.BoxToken == h.signer.BootToken(b.ID) {
		t.Fatal("claim token must differ from the boot token")
	}
	if _, err := h.store.ClaimSpare(ctx, ClaimParams{TenantID: free.TenantID, BoxToken: NewBoxToken()}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("no spare left, got %v", err)
	}

	// No spare box: a cold start on a machine from the fake EC2; claimed once boxd has reported (simulated in the background), and Start returns when it is ready.
	reported := make(chan string, 1)
	go func() {
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			list, _ := h.store.ListByStatus(ctx, StatusClaimed)
			for _, c := range list {
				if c.StartedFrom == StartedFromCold && c.InstanceID != "" {
					h.boxd.mu.Lock()
					h.boxd.boxID, h.boxd.state, h.boxd.claim = c.ID, "spare", nil
					h.boxd.mu.Unlock()
					rep, _ := json.Marshal(Report{Identity: Identity{InstanceID: c.InstanceID, PrivateIP: "127.0.0.1", AZ: "ap-northeast-1a", InstanceType: "r8id.large"}, APIPort: h.port, ScenePort: h.port})
					if code, body := h.call(h.internal, "POST", "/v1/internal/boxes/"+c.ID+"/report", "wrong", rep, nil); code != 401 {
						t.Errorf("bad boot token must be rejected: %d %s", code, body)
					}
					if code, body := h.call(h.internal, "POST", "/v1/internal/boxes/"+c.ID+"/report", h.signer.BootToken(c.ID), rep, nil); code != 200 {
						t.Errorf("report: %d %s", code, body)
					}
					reported <- c.ID
					return
				}
			}
			time.Sleep(100 * time.Millisecond)
		}
		reported <- ""
	}()
	cold, err := h.svc.Start(ctx, free, StartRequest{Services: []ServiceSpec{{Name: "web", Port: 8080}}})
	if err != nil {
		t.Fatal(err)
	}
	if id := <-reported; id != cold.ID {
		t.Fatalf("reported %q but started %q", id, cold.ID)
	}
	if len(h.ec2.runs) != 1 || cold.Status != StatusReady || cold.StartedFrom != StartedFromCold || cold.InstanceID == "" || cold.ReadyAt == nil {
		t.Fatalf("cold start: runs=%d box=%+v", len(h.ec2.runs), cold)
	}
	if len(cold.SceneKey) != 10 || cold.SceneKey == b.SceneKey || cold.SceneHost != cold.ID+"-"+cold.SceneKey+".box.example.com" || h.boxd.claim.SceneHost != cold.SceneHost {
		t.Fatalf("cold box scene key/host: key=%q host=%q claimed with %q", cold.SceneKey, cold.SceneHost, h.boxd.claim.SceneHost)
	}

	// There is no limit on boxes at the same time: a free account starts a third and a fourth (each from a spare).
	h.spare()
	third, err := h.svc.Start(ctx, free, StartRequest{})
	if err != nil || third.Status != StatusReady {
		t.Fatalf("third box: %+v %v", third, err)
	}
	h.spare()
	fourth, err := h.svc.Start(ctx, free, StartRequest{})
	if err != nil || fourth.Status != StatusReady {
		t.Fatalf("there is no box limit, the fourth box must start: %+v %v", fourth, err)
	}
	if n, _ := h.store.CountActiveByTenant(ctx, free.TenantID); n != 4 {
		t.Fatalf("active count %d", n)
	}
	if err := h.svc.Stop(ctx, fourth, "sandbox_stop"); err != nil {
		t.Fatal(err)
	}

	// Tenants do not see each other.
	if _, err := h.store.GetOwned(ctx, other.TenantID, b.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("other tenant must not see the box: %v", err)
	}
	if list, _ := h.store.ListByTenant(ctx, other.TenantID, true); len(list) != 0 {
		t.Fatal("other tenant list must be empty")
	}

	// exec, wire, shot and get all go through the fake boxd.
	h.boxd.mu.Lock()
	h.boxd.boxID, h.boxd.state = third.ID, "ready"
	h.boxd.claim = &ClaimRequest{BoxID: third.ID, BoxToken: third.BoxToken, TenantID: free.TenantID}
	h.boxd.mu.Unlock()
	res, err := h.svc.Exec(ctx, third, ExecRequest{Cmd: "echo hi"})
	if err != nil || res.Stdout != "ran: echo hi" {
		t.Fatalf("exec: %+v %v", res, err)
	}
	if wr, err := h.svc.Wire(ctx, third, "api", "box", 0, 0, nil); err != nil || wr.Wiring.Entry != "api" {
		t.Fatalf("wire: %+v %v", wr, err)
	}
	if _, err := h.svc.Wire(ctx, third, "api", "sideways", 0, 0, nil); err == nil {
		t.Fatal("bad mode must fail")
	}
	shot, err := h.svc.Shot(ctx, third, "screen", "")
	if err != nil || !strings.HasPrefix(shot.URL, "https://s3.test/get/tenants/tenant-a/boxes/"+third.ID+"/shots/") || len(shot.PNG) == 0 {
		t.Fatalf("shot: %+v %v", shot, err)
	}
	dl, err := h.svc.Get(ctx, third, "out/out.txt")
	// Files sandbox_get hands over go to transfer/ (not counted as storage, deleted by the bucket after a day), not tenants/.
	if err != nil || dl.Name != "out.txt" || !strings.Contains(dl.URL, "/get/transfer/tenant-a/"+third.ID+"/") || strings.Contains(dl.URL, "/tenants/") {
		t.Fatalf("get: %+v %v", dl, err)
	}
	// Getting files of the same name twice within a second gives two files; the later one must not overwrite the earlier.
	if dl2, err := h.svc.Get(ctx, third, "out/out.txt"); err != nil || dl2.URL == dl.URL {
		t.Fatalf("second get of the same name must get its own key: %v", err)
	}
	// sandbox_status's disk hands on what boxd measured as it is.
	var disk struct {
		Filesystems []struct {
			Path   string  `json:"path"`
			UsedGB float64 `json:"usedGb"`
		} `json:"filesystems"`
		Work []struct {
			Path string `json:"path"`
			MB   int    `json:"mb"`
		} `json:"work"`
	}
	if raw := h.svc.BoxdDisk(ctx, third); raw == nil || json.Unmarshal(raw, &disk) != nil || len(disk.Filesystems) != 1 || disk.Filesystems[0].UsedGB != 12.5 || len(disk.Work) != 1 || disk.Work[0].MB != 900 {
		t.Fatalf("disk: %s", raw)
	}
	view := h.svc.Status(ctx, third)
	thirdScene := "https://" + third.ID + "-" + third.SceneKey + ".box.example.com"
	if view.Health == nil || view.Health.State != "ready" || third.SceneKey == "" || view.SceneURL != thirdScene || view.TakeoverURL != "https://app.example.com/box/"+third.ID {
		t.Fatalf("status view: %+v", view)
	}
	if code, body := h.call(h.rest, "GET", "/v1/boxes", key, nil, nil); code != 200 || !strings.Contains(body, `"sceneUrl":"`+thirdScene+`"`) {
		t.Fatalf("REST box list must carry the keyed sceneUrl: %d %s", code, body)
	}

	// A takeover: the agent waits, the person connects through the relay (waiting → active), types, hands back with a note; the agent gets the note and the box is ready again.
	tk, err := h.svc.RequestTakeover(ctx, third, "please log in", false)
	if err != nil || tk.Status != TakeoverWaiting {
		t.Fatalf("takeover: %+v %v", tk, err)
	}
	if again, _ := h.svc.RequestTakeover(ctx, third, "again", false); again.ID != tk.ID {
		t.Fatal("second request must return the open takeover")
	}
	if cur, _ := h.store.Get(ctx, third.ID); cur.Status != StatusTakeover {
		t.Fatalf("box status %s", cur.Status)
	}
	if _, err := h.svc.Exec(ctx, third, ExecRequest{Cmd: "true"}); err != nil {
		t.Fatalf("exec while nobody is connected must still work: %v", err)
	}
	waited := make(chan *Takeover, 1)
	go func() {
		done, err := h.svc.WaitTakeover(ctx, tk.ID, nil)
		if err != nil {
			t.Errorf("wait: %v", err)
		}
		waited <- done
	}()
	tokenURL := h.svc.TakeoverURL(third, tk)
	tokenValue := tokenURL[strings.Index(tokenURL, "?t=")+3:]
	restSrv := httptest.NewServer(h.rest)
	defer restSrv.Close()
	wsBase := "ws" + strings.TrimPrefix(restSrv.URL, "http")
	// A bad token: upgrade first, then close with 4401, so the app can tell "link not valid" from "disconnected".
	badConn, _, err := websocket.DefaultDialer.Dial(wsBase+"/v1/boxes/"+third.ID+"/screencast?t=v1.bad.token", nil)
	if err != nil {
		t.Fatalf("bad token dial must still upgrade: %v", err)
	}
	if _, _, err := badConn.ReadMessage(); !websocket.IsCloseError(err, 4401) {
		t.Fatalf("bad token must close with 4401: %v", err)
	}
	badConn.Close()
	// The pushed list of takeovers waiting: auth first, then a snapshot.
	feed, _, err := websocket.DefaultDialer.Dial(wsBase+"/v1/takeovers", nil)
	if err != nil {
		t.Fatalf("takeover feed dial: %v", err)
	}
	_ = feed.WriteMessage(websocket.TextMessage, []byte(`{"type":"auth","token":"`+key+`"}`))
	_ = feed.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, snap, err := feed.ReadMessage(); err != nil || !strings.Contains(string(snap), `"type":"snapshot"`) || !strings.Contains(string(snap), tk.ID) || !strings.Contains(string(snap), `"sceneUrl":"`+thirdScene+`"`) {
		t.Fatalf("takeover feed snapshot: %s %v", snap, err)
	}
	feed.Close()
	wsURL := wsBase + "/v1/boxes/" + third.ID + "/screencast?t=" + tokenValue
	conn, resp, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("screencast dial: %v %v", err, resp)
	}
	frames, hello := 0, false
	var states []string
	for {
		kind, msg, err := conn.ReadMessage()
		if err != nil {
			break
		}
		if kind == websocket.TextMessage && strings.Contains(string(msg), `"type":"hello"`) && strings.Contains(string(msg), `"sceneUrl":"`+thirdScene+`"`) {
			hello = true
		}
		if kind == websocket.TextMessage && (strings.Contains(string(msg), `"type":"ime"`) || strings.Contains(string(msg), "evil.example")) {
			states = append(states, strings.TrimSpace(string(msg)))
		}
		if kind == websocket.BinaryMessage && strings.HasPrefix(string(msg), "\xff\xd8frame") {
			frames++
		}
	}
	conn.Close()
	if frames != 3 || !hello {
		t.Fatalf("expected hello and 3 relayed frames, got hello=%v frames=%d", hello, frames)
	}
	// The takeover stream asks the box whether the field can be typed in; the app gets only the rebuilt ime state.
	h.boxd.mu.Lock()
	asked := append([]bool(nil), h.boxd.screencastIME...)
	h.boxd.mu.Unlock()
	if len(asked) == 0 || !asked[len(asked)-1] {
		t.Fatalf("takeover screencast must ask the box for ime state: %v", asked)
	}
	if len(states) != 1 || states[0] != `{"editable":true,"type":"ime"}` {
		t.Fatalf("relayed box states = %q, want only the rebuilt ime state", states)
	}
	if code, body := h.call(h.rest, "POST", "/v1/boxes/"+third.ID+"/input?t="+url.QueryEscape(tokenValue), "", []byte(`{"kind":"click","nx":0.5,"ny":0.5,"button":1}`), nil); code != 204 {
		t.Fatalf("input: %d %s", code, body)
	}
	if len(h.boxd.inputs) != 1 {
		t.Fatalf("input not relayed: %v", h.boxd.inputs)
	}
	if code, _ := h.call(h.rest, "POST", "/v1/boxes/"+third.ID+"/input?t=v1.bad.token", "", []byte(`{}`), nil); code != 401 {
		t.Fatalf("bad token must be 401: %d", code)
	}
	if act, _ := h.store.GetTakeover(ctx, tk.ID); act.Status != TakeoverActive || act.TakenAt == nil {
		t.Fatalf("connecting must activate the takeover: %+v", act)
	}
	code, body := h.call(h.rest, "GET", "/v1/takeovers", key, nil, nil)
	if code != 200 || !strings.Contains(body, tk.ID) || !strings.Contains(body, "?t=") || !strings.Contains(body, `"sceneUrl":"`+thirdScene+`"`) {
		t.Fatalf("takeover list: %d %s", code, body)
	}
	// A takeover page that is not signed in hands back with the takeover token (closing the relay's connections after that: TestRelayClosesStreamsAcrossTasks).
	if code, body := h.call(h.rest, "POST", "/v1/takeovers/"+tk.ID+"/return", tokenValue, []byte(`{"note":"logged in, go on"}`), nil); code != 200 || !strings.Contains(body, `"returnedAt"`) {
		t.Fatalf("return: %d %s", code, body)
	}
	select {
	case done := <-waited:
		if done.ReturnNote != "logged in, go on" || done.Status != TakeoverReturned {
			t.Fatalf("returned takeover: %+v", done)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("sandbox_takeover did not wake up after return")
	}
	if cur, _ := h.store.Get(ctx, third.ID); cur.Status != StatusReady {
		t.Fatalf("box must be ready after return, got %s", cur.Status)
	}
	if code, body := h.call(h.rest, "POST", "/v1/takeovers/"+tk.ID+"/return", key, []byte(`{}`), nil); code != 409 || !strings.Contains(body, "already_returned") {
		t.Fatalf("second return must be 409 already_returned, got %d %s", code, body)
	}

	// Spot reclaim: an EventBridge event → interrupted, open takeovers cancelled, and every later call returns InterruptedError.
	tk2, _ := h.svc.RequestTakeover(ctx, third, "again", false)
	waitErr := make(chan error, 1)
	go func() { _, err := h.svc.WaitTakeover(ctx, tk2.ID, nil); waitErr <- err }()
	event := fmt.Sprintf(`{"detail-type":"EC2 Spot Instance Interruption Warning","source":"aws.ec2","time":"2026-09-16T04:00:00Z","detail":{"instance-id":%q,"instance-action":"terminate"}}`, third.InstanceID)
	if code, body := h.call(h.internal, "POST", "/v1/internal/events", "", []byte(event), map[string]string{"X-Event-Token": "wrong"}); code != 401 {
		t.Fatalf("bad event token: %d %s", code, body)
	}
	if code, body := h.call(h.internal, "POST", "/v1/internal/events", "", []byte(event), map[string]string{"X-Event-Token": "event-token"}); code != 200 || !strings.Contains(body, "interrupted") {
		t.Fatalf("event: %d %s", code, body)
	}
	interrupted, _ := h.store.Get(ctx, third.ID)
	if interrupted.Status != StatusInterrupted || !strings.HasPrefix(interrupted.StatusReason, "spot interruption") || interrupted.TerminatedAt == nil {
		t.Fatalf("interrupted box: %+v", interrupted)
	}
	select {
	case err := <-waitErr:
		if !errors.Is(err, ErrTakeoverCancelled) {
			t.Fatalf("takeover on an interrupted box must be cancelled: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("takeover wait did not end after interruption")
	}
	var ie *InterruptedError
	if _, err := h.svc.Exec(ctx, interrupted, ExecRequest{Cmd: "true"}); !errors.As(err, &ie) {
		t.Fatalf("exec on interrupted box: %v", err)
	}
	if view := h.svc.Status(ctx, interrupted); view.Interrupted == nil || view.Status != StatusInterrupted {
		t.Fatalf("status must report interruption: %+v", view)
	}
	if !contains(h.ec2.terminated, third.InstanceID) {
		t.Fatal("interrupted instance must be terminated")
	}

	// A heartbeat with interrupted counts too (boxd saw it from IMDS itself).
	hb, _ := json.Marshal(Health{OK: true, State: "interrupted", Interrupted: &Interruption{Reason: "spot terminate", At: time.Now()}})
	if code, body := h.call(h.internal, "POST", "/v1/internal/boxes/"+cold.ID+"/heartbeat", h.signer.BootToken(cold.ID), hb, nil); code != 200 || !strings.Contains(body, "interrupted") {
		t.Fatalf("heartbeat interrupted: %d %s", code, body)
	}
	if cur, _ := h.store.Get(ctx, cold.ID); cur.Status != StatusInterrupted {
		t.Fatalf("heartbeat must interrupt: %s", cur.Status)
	}

	// Stopping: sandbox_stop → boxd shutdown, the machine terminated, the status terminated; stopping again does nothing.
	if err := h.svc.Stop(ctx, b, "sandbox_stop"); err != nil {
		t.Fatal(err)
	}
	stopped, _ := h.store.Get(ctx, b.ID)
	if stopped.Status != StatusTerminated || stopped.TerminatedAt == nil || !contains(h.ec2.terminated, b.InstanceID) || h.boxd.shutdowns == 0 {
		t.Fatalf("stopped box: %+v terminated=%v shutdowns=%d", stopped, h.ec2.terminated, h.boxd.shutdowns)
	}
	if err := h.svc.Stop(ctx, stopped, "again"); err != nil {
		t.Fatalf("stopping a terminated box must be a no-op: %v", err)
	}
	if n, _ := h.store.CountActiveByTenant(ctx, free.TenantID); n != 0 {
		t.Fatalf("active after all stopped: %d", n)
	}

	// REST: listing final states needs all=1; signed in with an API key.
	if code, body := h.call(h.rest, "GET", "/v1/boxes", key, nil, nil); code != 200 || strings.Contains(body, b.ID) {
		t.Fatalf("active list must not contain stopped boxes: %d %s", code, body)
	}
	if code, body := h.call(h.rest, "GET", "/v1/boxes?all=1", key, nil, nil); code != 200 || !strings.Contains(body, b.ID) {
		t.Fatalf("full list: %d %s", code, body)
	}
	if code, _ := h.call(h.rest, "GET", "/v1/boxes", "psk_wrong", nil, nil); code != 401 {
		t.Fatalf("bad key: %d", code)
	}
	if code, body := h.call(h.rest, "GET", "/v1/secrets", key, nil, nil); code != 200 || !strings.Contains(body, "API_TOKEN") || strings.Contains(body, "s3cr3t") {
		t.Fatalf("secrets list: %d %s", code, body)
	}
	verify := []byte(`{"key":"` + key + `"}`)
	if code, body := h.call(h.internal, "POST", "/internal/api-keys/verify", "", verify, map[string]string{"X-Internal-Token": "internal-token"}); code != 403 {
		t.Fatalf("verify key takes only the log service's secret, not X-Internal-Token: %d %s", code, body)
	}
	if code, body := h.call(h.internal, "POST", "/internal/api-keys/verify", "", verify, map[string]string{"X-Log-Service-Token": "wrong"}); code != 403 {
		t.Fatalf("verify key, wrong secret: %d %s", code, body)
	}
	if code, body := h.call(h.internal, "POST", "/internal/api-keys/verify", "", []byte(`{"key":"psbx_nope"}`), map[string]string{"X-Log-Service-Token": "log-service-token"}); code != 401 {
		t.Fatalf("verify key, unknown key: %d %s", code, body)
	}
	if code, body := h.call(h.internal, "POST", "/internal/api-keys/verify", "", verify, map[string]string{"X-Log-Service-Token": "log-service-token"}); code != 200 || !strings.Contains(body, `"tenant":"tenant-a"`) || strings.Contains(body, "member") {
		t.Fatalf("verify key (no member when none is linked): %d %s", code, body)
	}
	if _, err := h.pool.Exec(`INSERT INTO member_bindings (tenant_id, member_id) VALUES ('tenant-a', 'dev:42')`); err != nil {
		t.Fatal(err)
	}
	if code, body := h.call(h.internal, "POST", "/internal/api-keys/verify", "", verify, map[string]string{"X-Log-Service-Token": "log-service-token"}); code != 200 || !strings.Contains(body, `"member":"dev:42"`) {
		t.Fatalf("verify key returns the linked member as it is: %d %s", code, body)
	}
	unset := gin.New()
	NewInternalAPI(h.svc, fakeKeyAuth{}, "event-token", "internal-token").Register(unset)
	if code, body := h.call(unset, "POST", "/internal/api-keys/verify", "", verify, map[string]string{"X-Log-Service-Token": ""}); code != 403 {
		t.Fatalf("without LOG_SERVICE_TOKEN everything is refused: %d %s", code, body)
	}
}

func TestClaimRejectedByBoxReleasesSpare(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	free, _ := seedTenant(t, h.pool, "tenant-c", PlanFree, 1003)
	spare := h.spare()
	h.boxd.rejectAll = true
	_, err := h.svc.Start(ctx, free, StartRequest{Services: []ServiceSpec{{Name: "api", Port: 3000}}})
	var ue *UserError
	if !errors.As(err, &ue) || ue.Status != 400 || !strings.Contains(ue.Msg, "port 3000 busy") {
		t.Fatalf("rejected claim must surface the box error: %v", err)
	}
	cur, _ := h.store.Get(ctx, spare.ID)
	if cur.Status != StatusSpare || cur.TenantID != "" || cur.BoxToken != h.signer.BootToken(spare.ID) || len(cur.Services) != 0 {
		t.Fatalf("spare must be released: %+v", cur)
	}
	if n, _ := h.store.CountActiveByTenant(ctx, free.TenantID); n != 0 {
		t.Fatalf("no active box expected, got %d", n)
	}
}

// Until its boxd reports, a cold-started EC2 box has not reported in. If InsertCold filled last_used_at and SetInstance private_ip,
// Reported() would be true as soon as the machine starts: the reaper would claim it before boxd listens, stop the still booting box after three failed connections (sandbox_start gets a 502),
// and the boot deadline would never apply to cold-started boxes.
func TestColdBoxWaitsForBoxdReport(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, _ := seedTenant(t, h.pool, "tenant-coldboot", PlanPro, 5001)
	// boxd is not listening yet: nobody answers on the port this control uses for the box.
	down := httptest.NewServer(http.NotFoundHandler())
	du, _ := url.Parse(down.URL)
	downPort, _ := strconv.Atoi(du.Port())
	down.Close()
	h.svc.boxd = NewBoxdClient(downPort, downPort)

	setAge := func(id string, age time.Duration) {
		t.Helper()
		if _, err := h.pool.Exec(`UPDATE boxes SET created_at = now() - $2 * interval '1 second' WHERE id = $1`, id, age.Seconds()); err != nil {
			t.Fatal(err)
		}
	}
	// Writing to the table in startCold's order: claimed first, instance and IP once the machine is up.
	cold := func(instanceID string) *Box {
		t.Helper()
		id, sceneKey := NewBoxID(), NewSceneKey()
		b := &Box{ID: id, TenantID: tenant.TenantID, Status: StatusClaimed, StartedFrom: StartedFromCold, Lifecycle: LifecycleSpot, SceneKey: sceneKey, SceneHost: SceneHost(id, sceneKey, h.svc.Domain()),
			BoxToken: NewBoxToken(), Services: []ServiceSpec{}, SecretNames: []string{}, Toolchains: []string{}, Size: 1}
		if err := h.store.InsertCold(ctx, b); err != nil {
			t.Fatal(err)
		}
		if err := h.store.SetInstance(ctx, id, instanceID, "r8id.large", "ap-northeast-1a", "127.0.0.1", LifecycleSpot, ""); err != nil {
			t.Fatal(err)
		}
		h.ec2.described = append(h.ec2.described, InstanceInfo{InstanceID: instanceID, BoxID: id, State: "running", LaunchTime: time.Now().Add(-bootDeadline)})
		return b
	}
	lease := func(id string) *time.Time {
		t.Helper()
		var until *time.Time
		if err := h.pool.QueryRow(`SELECT claim_lease_until FROM boxes WHERE id = $1`, id).Scan(&until); err != nil {
			t.Fatal(err)
		}
		return until
	}
	reaper := NewReaper(h.svc)

	booting := cold("i-coldboot01")
	if cur, _ := h.store.Get(ctx, booting.ID); cur.Reported() {
		t.Fatalf("boxd has not reported, so the cold-started box must not count as reported: lastUsedAt=%v privateIp=%s", cur.LastUsedAt, cur.PrivateIP)
	}
	// The same just after boot and close to the boot deadline: the reaper does not claim it (a claim takes its place as soon as it begins), and the box stays.
	for _, age := range []time.Duration{time.Minute, bootDeadline - 10*time.Second} {
		setAge(booting.ID, age)
		reaper.Once(ctx)
		for deadline := time.Now().Add(300 * time.Millisecond); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
			if l := lease(booting.ID); l != nil {
				t.Fatalf("%s after boot, boxd not reported: the reaper must not claim it (boxd does not listen yet, and three failed connections stop the box)", age)
			}
		}
		if cur, _ := h.store.Get(ctx, booting.ID); cur.Status != StatusClaimed {
			t.Fatalf("%s after boot is within the deadline, the box must stay: %s %s", age, cur.Status, cur.StatusReason)
		}
	}

	// boxd is up and reports: only now is it claimed, and the box is ready.
	h.svc.boxd = NewBoxdClient(h.port, h.port)
	h.boxd.mu.Lock()
	h.boxd.boxID, h.boxd.state, h.boxd.claim = booting.ID, "spare", nil
	h.boxd.mu.Unlock()
	rep, _ := json.Marshal(Report{Identity: Identity{InstanceID: "i-coldboot01", PrivateIP: "127.0.0.1", AZ: "ap-northeast-1a", InstanceType: "r8id.large"}, BoxdVersion: "test", APIPort: h.port, ScenePort: h.port})
	if code, body := h.call(h.internal, "POST", "/v1/internal/boxes/"+booting.ID+"/report", h.signer.BootToken(booting.ID), rep, nil); code != 200 {
		t.Fatalf("report: %d %s", code, body)
	}
	waitStatus(t, h.store, booting.ID, StatusReady)
	h.boxd.mu.Lock()
	claim := h.boxd.claim
	h.boxd.mu.Unlock()
	if claim == nil || claim.BoxToken != booting.BoxToken || claim.TenantID != tenant.TenantID {
		t.Fatalf("after reporting it must be claimed with this box's claim token: %+v", claim)
	}

	// A cold-started box that never reports is stopped only after the boot deadline, and its machine with it.
	never := cold("i-coldboot02")
	setAge(never.ID, bootDeadline+time.Minute)
	reaper.Once(ctx)
	gone, _ := h.store.Get(ctx, never.ID)
	if gone.Status != StatusTerminated || !strings.Contains(gone.StatusReason, "boot timeout") || !contains(h.ec2.terminated, "i-coldboot02") {
		t.Fatalf("a cold-started box not reported by the boot deadline must be stopped: %s %q terminated=%v", gone.Status, gone.StatusReason, h.ec2.terminated)
	}
	if cur, _ := h.store.Get(ctx, booting.ID); cur.Status != StatusReady {
		t.Fatalf("the boot deadline does not apply to a box that has reported: %s", cur.Status)
	}
}

// A box stopped in the middle of a call (out of credits): the agent must see why it was stopped, not "did not respond".
func TestUnreachableBoxSaysWhyItStopped(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, _ := seedTenant(t, h.pool, "tenant-unreach", PlanPro, 5201)
	h.spare()
	b, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.svc.mapBoxdError(ctx, b, ErrBoxUnreachable); !strings.Contains(err.Error(), "did not respond") {
		t.Fatalf("a box that is on but cannot be reached still answers as not responding: %v", err)
	}
	h.svc.StopAllForTenant(ctx, tenant.TenantID, "credits exhausted")
	err = h.svc.mapBoxdError(ctx, b, ErrBoxUnreachable)
	var ue *UserError
	if !errors.As(err, &ue) || !strings.Contains(ue.Msg, "credits exhausted") {
		t.Fatalf("a stopped box must answer with why it was stopped: %v", err)
	}
}

// Deleting an account (or credits at zero) stops all of a tenant's boxes: they are gone and their devices are returned at once (without waiting for the reaper), other tenants are not affected;
// calling it again has nothing to do and does not fail (a retried deletion).
func TestStopAllForTenantStopsBoxesAndReleasesDevices(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	gone, _ := seedTenant(t, h.pool, "tenant-leaving", PlanPro, 5301)
	stays, _ := seedTenant(t, h.pool, "tenant-staying", PlanPro, 5302)
	h.spare()
	b, err := h.svc.Start(ctx, gone, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.store.UpsertDeviceHost(ctx, "dh-test", DeviceHostReportInput{Kind: DeviceHostMetal, Address: "10.0.0.9", SSHUser: "psbxdev", Platforms: []string{"android"}, SlotsTotal: 4}); err != nil {
		t.Fatal(err)
	}
	d := &Device{ID: "devstopall01", TenantID: gone.TenantID, BoxID: b.ID, Platform: "android"}
	if err := h.store.ClaimDeviceSlot(ctx, d); err != nil {
		t.Fatal(err)
	}
	if err := h.store.MarkDeviceReady(ctx, d.ID, "emulator-6000", "15", "pixel_9", "", 6001); err != nil {
		t.Fatal(err)
	}
	h.spare()
	other, err := h.svc.Start(ctx, stays, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}

	for i := 0; i < 2; i++ {
		if err := h.svc.StopAllForTenant(ctx, gone.TenantID, "account deleted"); err != nil {
			t.Fatalf("stop number %d: %v", i+1, err)
		}
	}
	if cur, _ := h.store.Get(ctx, b.ID); cur.Status != StatusTerminated || cur.StatusReason != "account deleted" {
		t.Fatalf("the box must be stopped, with the reason: %s %q", cur.Status, cur.StatusReason)
	}
	if got, _ := h.store.GetDevice(ctx, d.ID); got.Status != DeviceReleased {
		t.Fatalf("the device must be returned at once: %s", got.Status)
	}
	if host, _ := h.store.GetDeviceHost(ctx, "dh-test"); host.SlotsUsed != 0 {
		t.Fatalf("the slot must be returned: slots_used=%d", host.SlotsUsed)
	}
	if cur, _ := h.store.Get(ctx, other.ID); cur.Status != StatusReady {
		t.Fatalf("another tenant's box must not be touched: %s", cur.Status)
	}
}

// When credits have run out and the grace period is over, StopEmployeeBoxes stops only boxes an AI employee started; boxes a person started run on.
func TestStopEmployeeBoxesLeavesHumanBoxesAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, _ := seedTenant(t, h.pool, "tenant-mixed", PlanPro, 5303)
	h.spare()
	human, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	tenant.Employee = true
	h.spare()
	employee, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if n, err := h.store.CountActiveEmployeeByTenant(ctx, tenant.TenantID); err != nil || n != 1 {
		t.Fatalf("must count 1 box started by an employee: %d %v", n, err)
	}
	if err := h.svc.StopEmployeeBoxes(ctx, tenant.TenantID, "credits ran out"); err != nil {
		t.Fatal(err)
	}
	if cur, _ := h.store.Get(ctx, employee.ID); cur.Status != StatusTerminated {
		t.Fatalf("the employee's box must be stopped: %s", cur.Status)
	}
	if cur, _ := h.store.Get(ctx, human.ID); cur.Status != StatusReady {
		t.Fatalf("the person's box must not be touched: %s", cur.Status)
	}
	if n, err := h.store.CountActiveEmployeeByTenant(ctx, tenant.TenantID); err != nil || n != 0 {
		t.Fatalf("no employee box is left: %d %v", n, err)
	}
}

func TestStartValidation(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	free, _ := seedTenant(t, h.pool, "tenant-d", PlanFree, 1004)
	cases := []StartRequest{
		{Services: []ServiceSpec{{Name: "Bad Name", Port: 1}}},
		{ExternalBaseURL: "ftp://x"},
		{SecretNames: []string{"MISSING"}},
		{SecretNames: []string{"lower"}},
		{IdleTimeoutMin: -1},
	}
	for i, req := range cases {
		_, err := h.svc.Start(ctx, free, req)
		var ue *UserError
		if !errors.As(err, &ue) || ue.Status != 400 {
			t.Errorf("case %d must be a 400: %v", i, err)
		}
	}
}

func waitStatus(t *testing.T, store *Store, id, want string) *Box {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		b, err := store.Get(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		if b.Status == want {
			return b
		}
		time.Sleep(100 * time.Millisecond)
	}
	b, _ := store.Get(context.Background(), id)
	t.Fatalf("box %s never reached %s (now %s: %s)", id, want, b.Status, b.StatusReason)
	return nil
}

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

// boxd restarts during a takeover (the heartbeat says spare, control claims again with ClaimReported): once boxd's /claim succeeds, marking ready leaves a takeover as it is,
// which counts as success, not as an error that stops the taken-over box after three tries.
func TestReclaimDuringTakeoverKeepsBox(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, _ := seedTenant(t, h.pool, "tenant-takeover-restart", PlanPro, 1005)
	h.spare()
	b, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil || b.Status != StatusReady {
		t.Fatalf("start: %+v %v", b, err)
	}
	if _, err := h.svc.RequestTakeover(ctx, b, "please log in", false); err != nil {
		t.Fatal(err)
	}
	// boxd restarted: the claim is gone
	h.boxd.mu.Lock()
	h.boxd.state, h.boxd.claim = "spare", nil
	claimsBefore := h.boxd.claims
	h.boxd.mu.Unlock()
	cur, _ := h.store.Get(ctx, b.ID)
	if cur.Status != StatusTakeover {
		t.Fatalf("before the new claim the box should be in takeover: %s", cur.Status)
	}
	h.svc.claimReported(ctx, cur)
	after, _ := h.store.Get(ctx, b.ID)
	h.boxd.mu.Lock()
	claims, claim := h.boxd.claims-claimsBefore, h.boxd.claim
	h.boxd.mu.Unlock()
	if after.Status != StatusTakeover || claims != 1 || claim == nil || claim.BoxToken != b.BoxToken || contains(h.ec2.terminated, b.InstanceID) {
		t.Fatalf("after one successful claim the box must stay in takeover, not be stopped: %s %q claims=%d claim=%+v terminated=%v",
			after.Status, after.StatusReason, claims, claim, h.ec2.terminated)
	}
	if open, err := h.store.GetOpenTakeoverByBox(ctx, b.ID); err != nil || !open.Open() {
		t.Fatalf("the takeover is still open: %+v %v", open, err)
	}
}

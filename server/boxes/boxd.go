package boxes

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/gorilla/websocket"

	"github.com/parallel-preview/parallelpreview/server/tunnel"
	"github.com/parallel-preview/parallelpreview/twin/screen"
)

// boxd.go: control's client to the box; the interface follows box/boxd-api.md.
// The API port (9095) takes a Bearer token: the boot token only reaches /health, /claim and /shutdown, the claim token the rest.
// /_sbx/screencast and /_sbx/input on the scene port (80) take the claim token, for the takeover relay.

type ClaimRequest struct {
	Orientation     string            `json:"orientation,omitempty"`
	BoxID           string            `json:"boxId"`
	BoxToken        string            `json:"boxToken"`
	TakeoverKey     string            `json:"takeoverKey"`
	TenantID        string            `json:"tenantId"`
	SceneHost       string            `json:"sceneHost"`
	Services        []ServiceSpec     `json:"services"`
	ExternalBaseURL string            `json:"externalBaseUrl,omitempty"`
	Secrets         map[string]string `json:"secrets,omitempty"`
	IdleTimeoutMin  int               `json:"idleTimeoutMin,omitempty"`
	Registry        *RegistryLogin    `json:"registry,omitempty"`
	Toolchains      []string          `json:"toolchains,omitempty"`
	// Env is every service's settings in the attached environment (service name → environment variables); boxd writes them to /work/.sbx/env/<service>.env and .sh.
	Env map[string]map[string]string `json:"env,omitempty"`
	// Endpoints are the private addresses the box may reach through the customer's connector: boxd resolves these names to this machine inside the box, accepts the connections and sends them on through control.
	Endpoints []PrivateEndpoint `json:"endpoints,omitempty"`
	// AWS is the role the environment gives the box: boxd serves a credentials endpoint like ECS's in the box, so SDKs fetch and renew temporary credentials themselves.
	AWS *BoxAWSRole `json:"aws,omitempty"`
}

type BoxAWSRole struct {
	RoleARN string `json:"roleArn"`
	Region  string `json:"region"`
}

type PrivateEndpoint struct {
	Host string `json:"host"`
	Port int    `json:"port"`
}

type RegistryLogin struct {
	Server    string `json:"server"`
	Username  string `json:"username"`
	Password  string `json:"password"`
	ExpiresAt string `json:"expiresAt,omitempty"`
}

type WiredService struct {
	Name string `json:"name"`
	Port int    `json:"port"`
	// TargetPort is the port it really listens on in the box; Address is the name's address in the box (none for address-range services). Older boxd returns neither.
	TargetPort int    `json:"targetPort,omitempty"`
	Address    string `json:"address,omitempty"`
	Mode       string `json:"mode"`
	Web        bool   `json:"web,omitempty"`
}

type WiringTable struct {
	ExternalBaseURL string         `json:"externalBaseUrl"`
	Entry           string         `json:"entry"`
	Services        []WiredService `json:"services"`
}

type Interruption struct {
	Reason     string    `json:"reason"`
	At         time.Time `json:"at"`
	DeadlineAt string    `json:"deadlineAt,omitempty"`
}

type TakeoverStatus struct {
	Active  bool       `json:"active"`
	Viewers int        `json:"viewers"`
	Since   *time.Time `json:"since,omitempty"`
}

type RecordingStatus struct {
	Active    bool       `json:"active"`
	StartedAt *time.Time `json:"startedAt,omitempty"`
	File      string     `json:"file,omitempty"`
}

type ProcSummary struct {
	Running int `json:"running"`
	Total   int `json:"total"`
	// Foreground is the number of foreground commands still running. Older boxes do not return it, so it is 0.
	Foreground int `json:"foreground"`
}

type Identity struct {
	InstanceID   string `json:"instanceId"`
	PrivateIP    string `json:"privateIp"`
	PublicIP     string `json:"publicIp"`
	AZ           string `json:"az"`
	InstanceType string `json:"instanceType"`
}

// Health is boxd's /health answer, and the heartbeat's body.
type Health struct {
	OK             bool            `json:"ok"`
	State          string          `json:"state"`
	BoxID          string          `json:"boxId"`
	TenantID       string          `json:"tenantId,omitempty"`
	SceneHost      string          `json:"sceneHost,omitempty"`
	Identity       Identity        `json:"identity"`
	BoxdVersion    string          `json:"boxdVersion"`
	BootedAt       time.Time       `json:"bootedAt"`
	ClaimedAt      *time.Time      `json:"claimedAt,omitempty"`
	Reported       bool            `json:"reported"`
	UptimeSec      int             `json:"uptimeSec"`
	IdleSec        int             `json:"idleSec"`
	IdleTimeoutMin int             `json:"idleTimeoutMin"`
	Wiring         *WiringTable    `json:"wiring,omitempty"`
	Takeover       TakeoverStatus  `json:"takeover"`
	Recording      RecordingStatus `json:"recording"`
	Procs          ProcSummary     `json:"procs"`
	Display        bool            `json:"display"`
	// ScreenInUse: whether there is anything to see on the virtual screen now (an attached phone, or a window on X).
	ScreenInUse bool `json:"screenInUse"`
	// ScreenStillSec is how many seconds the virtual screen has not changed (boxd compares a thumbnail every 10 seconds); nil from an older boxd or with no screen.
	ScreenStillSec *int          `json:"screenStillSec,omitempty"`
	Interrupted    *Interruption `json:"interrupted,omitempty"`
	StopReason     string        `json:"stopReason,omitempty"`
	// PrivateEndpoints: where each of the environment's private addresses listens in the box, how many connections it has, and why the last one failed.
	PrivateEndpoints []PrivateEndpointStatus `json:"privateEndpoints,omitempty"`
	// Features are what this boxd can do (targetport, addr-per-name); older ones send none.
	Features []string `json:"features,omitempty"`
	// ServedLinks is how many connections other boxes have open into this box through links; while there are any, it is not frozen.
	ServedLinks int `json:"servedLinks,omitempty"`
	// SceneErrors are why boxd could not pass on scene URLs in the last 30 minutes (the last failure of each target); older boxd sends none.
	SceneErrors []SceneProxyError `json:"sceneErrors,omitempty"`
	// Devices is how many seconds each attached phone has been idle (0 while psbx-ios runs or someone has the screen open); only a boxd with FeatureIOSPark reports it.
	Devices []DeviceUse `json:"devices,omitempty"`
}

// DeviceUse is how long an attached phone has been unused (device_wake.go).
type DeviceUse struct {
	ID      string `json:"id"`
	IdleSec int    `json:"idleSec"`
}

// SceneProxyError is the last failure of one target boxd passes scene URLs to: cannot connect, timed out, the service answered 5xx, or no service matches the URL.
// Port is the targetPort in the box (0 for external and for no matching service).
type SceneProxyError struct {
	Target string    `json:"target"`
	Port   int       `json:"port,omitempty"`
	At     time.Time `json:"at"`
	Status int       `json:"status"`
	Error  string    `json:"error"`
	Count  int       `json:"count"`
}

type PrivateEndpointStatus struct {
	Host    string `json:"host"`
	Port    int    `json:"port"`
	LocalIP string `json:"localIp"`
	// LocalPort is the port of the tunnel entrance boxd opened for it (newer boxd does not listen on the real port); older ones do not return it.
	LocalPort int    `json:"localPort,omitempty"`
	Active    int    `json:"active"`
	Opened    int    `json:"opened"`
	Failed    int    `json:"failed"`
	LastError string `json:"lastError,omitempty"`
}

// Report is the body boxd reports with when it starts.
type Report struct {
	Identity
	BoxdVersion string    `json:"boxdVersion"`
	BootedAt    time.Time `json:"bootedAt"`
	APIPort     int       `json:"apiPort"`
	ScenePort   int       `json:"scenePort"`
	// Features are what this boxd can do; older ones send none, taken as empty.
	Features []string `json:"features,omitempty"`
}

type ExecRequest struct {
	Cmd        string            `json:"cmd"`
	Cwd        string            `json:"cwd,omitempty"`
	Env        map[string]string `json:"env,omitempty"`
	TimeoutSec int               `json:"timeoutSec,omitempty"`
	Background bool              `json:"background,omitempty"`
	// Note is what this step is doing, in the agent's plain words, only for people to read. It goes into the box because only the box knows what is still running:
	// the note stays with its command and stops being "what it is doing now" when the command ends.
	Note string `json:"note,omitempty"`
	// Capture is decided by control (media.go), whatever the caller sends.
	Capture bool `json:"capture,omitempty"`
	// Strict puts set -eo pipefail before the command (feature exec-strict; for an older boxd, Service.Exec puts it there itself).
	Strict bool `json:"strict,omitempty"`
	// User is who runs it: empty is root, "tester" is the box's non-root user (feature exec-user).
	User string `json:"user,omitempty"`
	// ID numbers this command (feature exec-id): when the result never reached the caller, sandbox_procs finds it by this number, still running or finished.
	// A numbered foreground command does not end with the caller's connection: it runs until it finishes or timeoutSec is up.
	ID string `json:"id,omitempty"`
	// TailBytes keeps the last bytes of a foreground command's stdout and of its stderr (feature exec-tail).
	TailBytes int `json:"tailBytes,omitempty"`
	// ReadOnly is a foreground command that does not touch the screen (feature exec-readonly): no DISPLAY, no screen recording, and it runs during a takeover too.
	ReadOnly bool `json:"readOnly,omitempty"`
	// Owner is the conversation that gave the command (agent id): on a shared box sandbox_procs tells which are its own (feature proc-owner).
	Owner string `json:"owner,omitempty"`
	// ReadyPort, ReadyLog: when a background command counts as ready (feature proc-ready).
	ReadyPort int    `json:"readyPort,omitempty"`
	ReadyLog  string `json:"readyLog,omitempty"`
	// ReturnBy is the latest a foreground command answers the caller (not sent to the box). Still running by then, it answers StillRunning and the command runs on in the box (Service.Exec).
	ReturnBy time.Time `json:"-"`
}

type ExecResult struct {
	Stdout     string `json:"stdout"`
	Stderr     string `json:"stderr"`
	ExitCode   int    `json:"exitCode"`
	Truncated  bool   `json:"truncated"`
	DurationMs int64  `json:"durationMs"`
	TimedOut   bool   `json:"timedOut"`
	BgID       string `json:"bgId,omitempty"`
	LogPath    string `json:"logPath,omitempty"`
	// Signal is the name of the signal that ended the command; At is the box's own clock (UTC). The box fills both.
	Signal string `json:"signal,omitempty"`
	At     string `json:"at,omitempty"`
	// OutputPath is set only when truncated: the whole output stays in this file on the box (relative to /work).
	OutputPath string `json:"outputPath,omitempty"`
	// Capture is the box saying this step had something on screen and the pictures can be fetched (POST /capture/upload); control fetches them and clears it, so the caller never sees it.
	Capture *StepCaptureRef `json:"capture,omitempty"`
	// LeftoverChildren: processes the shell started with & or setsid were still running when it ended; the call did not wait for them.
	LeftoverChildren bool `json:"leftoverChildren,omitempty"`
	// Cmd is the command with secret values masked, present only when something was masked: the step is recorded with it, not with the original.
	Cmd string `json:"cmd,omitempty"`
	// PrivateEndpointErrors are why connections to environment addresses or links failed while this foreground command ran (the box fills it; the program itself only sees a reset).
	PrivateEndpointErrors []PrivateEndpointError `json:"privateEndpointErrors,omitempty"`
	// ExecID is this foreground command's number (feature exec-id); EndReason says who ended it when a signal did (not a timeout).
	ExecID    string `json:"execId,omitempty"`
	EndReason string `json:"endReason,omitempty"`
	// StillRunning: the command had not ended by ExecRequest.ReturnBy, so this call answered first; only ExecID is set, and sandbox_procs gets the result.
	StillRunning bool `json:"-"`
}

// PrivateEndpointError sums up the failures of one address in that time: the last reason and how many.
type PrivateEndpointError struct {
	Target string `json:"target"`
	Error  string `json:"error"`
	Count  int    `json:"count"`
}

type StepCaptureRef struct {
	ID string `json:"id"`
}

// CaptureUploadResult is what the box answers after uploading a step's pictures; neither is set when the screen never changed.
type CaptureUploadResult struct {
	Video *CapturedFile `json:"video,omitempty"`
	Shot  *CapturedFile `json:"shot,omitempty"`
	Error string        `json:"error,omitempty"`
}

type CapturedFile struct {
	Bytes       int64 `json:"bytes"`
	DurationSec int   `json:"durationSec,omitempty"`
}

type SyncResult struct {
	OK   bool   `json:"ok"`
	Dest string `json:"dest"`
	// Changed is how many files boxd really wrote into dest (unchanged ones are not touched); the adapter shows the agent how much this sync changed.
	Changed int `json:"changed"`
}

type UploadResult struct {
	Uploaded    bool   `json:"uploaded"`
	Archive     bool   `json:"archive"`
	Bytes       int64  `json:"bytes"`
	ContentType string `json:"contentType"`
	Name        string `json:"name"`
	DurationSec int    `json:"durationSec"`
	Width       int    `json:"width"`
	Height      int    `json:"height"`
	// ChangedWhileReading are the files tar reported as "file changed as we read it" while boxd packed the directory (older boxd does not return it).
	ChangedWhileReading []string `json:"changedWhileReading,omitempty"`
}

type RecordResult struct {
	Recording   bool   `json:"recording"`
	File        string `json:"file"`
	Uploaded    bool   `json:"uploaded"`
	Bytes       int64  `json:"bytes"`
	DurationSec int    `json:"durationSec"`
	ContentType string `json:"contentType"`
	// Note and Steps come only with stop (feature record-steps): what the agent said this recording tests, and each step psbx-mark noted during it (selftest.go).
	Note  string         `json:"note,omitempty"`
	Steps []RecordedStep `json:"steps,omitempty"`
	// Width, Height, Viewport and Tab come only with start on target=tab: how large the video is and which page is recorded (boxd's tabrecord.go).
	Width    int             `json:"width,omitempty"`
	Height   int             `json:"height,omitempty"`
	Viewport json.RawMessage `json:"viewport,omitempty"`
	Tab      json.RawMessage `json:"tab,omitempty"`
}

// RecordedStep is one step boxd returns when recording stops: its place in the video, when it was noted, its note; a screenshot of the recording's frame there (JPEG) comes with the upload.
type RecordedStep struct {
	AtMs     int64     `json:"atMs"`
	MarkedAt time.Time `json:"markedAt"`
	Note     string    `json:"note"`
	Image    []byte    `json:"image,omitempty"`
	Width    int       `json:"width,omitempty"`
	Height   int       `json:"height,omitempty"`
}

// RecordRequest is the body of /shot/record: stop carries UploadURL; start carries what to record (target=tab takes the same fields as a tab screenshot) and what the recording tests (Note).
type RecordRequest struct {
	Action            string  `json:"action"`
	UploadURL         string  `json:"uploadUrl,omitempty"`
	Note              string  `json:"note,omitempty"`
	Target            string  `json:"target,omitempty"`
	Tab               string  `json:"tab,omitempty"`
	Port              int     `json:"port,omitempty"`
	Width             int     `json:"width,omitempty"`
	Height            int     `json:"height,omitempty"`
	DeviceScaleFactor float64 `json:"deviceScaleFactor,omitempty"`
	Mobile            bool    `json:"mobile,omitempty"`
}

type WireResult struct {
	Wiring WiringTable       `json:"wiring"`
	DNS    map[string]string `json:"dns"`
}

// BoxdError is a non-2xx answer from boxd: 423 means a person has taken over the box, 409 that its state does not allow this.
type BoxdError struct {
	Status   int
	Message  string
	Takeover bool
}

func (e *BoxdError) Error() string {
	return fmt.Sprintf("boxd HTTP %d: %s", e.Status, e.Message)
}

var ErrBoxUnreachable = errors.New("box did not respond")

type BoxdClient struct {
	http     *http.Client
	longHTTP *http.Client
	// deviceHTTP is for /device/attach: boxd itself waits up to 20 seconds for the tunnel and 30 for adb to see the device, then starts scrcpy;
	// the usual 30-second timeout would give up while boxd is still waiting as it should.
	deviceHTTP *http.Client
	apiPort    int
	scenePort  int
	// watch gives a long call (exec, sync, get…) a ctx that is cancelled when the box will not answer again (interrupted, stopped, frozen); Service sets it (spot_rescue.go).
	watch func(ctx context.Context, boxID string) (context.Context, func())
}

// long is the ctx of calls that go over longHTTP: cancelled when the box will not answer again, instead of waiting for the connection to break (a reclaimed spot machine just drops packets).
func (c *BoxdClient) long(ctx context.Context, b *Box) (context.Context, func()) {
	if c.watch == nil || b == nil {
		return ctx, func() {}
	}
	return c.watch(ctx, b.ID)
}

// boxTransport connects to boxes and closes each connection after use instead of keeping it in the pool. A microVM box's endpoint is the host's IP plus a port computed from its slot,
// and a slot goes to another box once it is free (frozen, or stopped and started anew); the pool is keyed by IP:port, so reusing a keep-alive connection
// left by the previous box sends packets into the new box's netns, which has no such connection and answers RST: the call becomes "box did not respond"
// (a box thawed into a slot just freed would answer its first exec with 502 every time, and work on the retry).
// A new connection inside the VPC takes under a millisecond.
var boxTransport = func() *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.DisableKeepAlives = true
	return t
}()

func NewBoxdClient(apiPort, scenePort int) *BoxdClient {
	return &BoxdClient{
		http:       &http.Client{Timeout: 30 * time.Second, Transport: boxTransport},
		longHTTP:   &http.Client{Timeout: 65 * time.Minute, Transport: boxTransport},
		deviceHTTP: &http.Client{Timeout: deviceAttachTimeout, Transport: boxTransport},
		apiPort:    apiPort,
		scenePort:  scenePort,
	}
}

// The endpoint's ports come from the boxes table (each microVM slot has its own); where none is recorded, control's configured default applies (9095 and 80 on EC2).
func (c *BoxdClient) apiURL(b *Box, path string) string {
	port := b.BoxdPort
	if port == 0 {
		port = c.apiPort
	}
	return "http://" + b.PrivateIP + ":" + strconv.Itoa(port) + path
}

func (c *BoxdClient) sceneURL(b *Box, path string) string {
	port := b.ScenePort
	if port == 0 {
		port = c.scenePort
	}
	return "http://" + b.PrivateIP + ":" + strconv.Itoa(port) + path
}

func (c *BoxdClient) do(ctx context.Context, client *http.Client, method, target, token string, body io.Reader, contentType string, out any) error {
	req, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrBoxUnreachable, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return boxdError(resp)
	}
	if out == nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil
	}
	if raw, ok := out.(*[]byte); ok {
		data, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
		if err != nil {
			return err
		}
		*raw = data
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

func boxdError(resp *http.Response) error {
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	var body struct {
		Error    string `json:"error"`
		Takeover bool   `json:"takeover"`
	}
	_ = json.Unmarshal(raw, &body)
	msg := body.Error
	if msg == "" {
		msg = strings.TrimSpace(string(raw))
	}
	return &BoxdError{Status: resp.StatusCode, Message: msg, Takeover: body.Takeover || resp.StatusCode == http.StatusLocked}
}

func (c *BoxdClient) postJSON(ctx context.Context, b *Box, token, path string, in, out any) error {
	buf, err := json.Marshal(in)
	if err != nil {
		return err
	}
	return c.do(ctx, c.http, http.MethodPost, c.apiURL(b, path), token, bytes.NewReader(buf), "application/json", out)
}

func (c *BoxdClient) Health(ctx context.Context, b *Box, token string) (Health, error) {
	var h Health
	err := c.do(ctx, c.http, http.MethodGet, c.apiURL(b, "/health"), token, nil, "", &h)
	return h, err
}

func (c *BoxdClient) Claim(ctx context.Context, b *Box, bootToken string, req ClaimRequest) (Health, error) {
	var h Health
	err := c.postJSON(ctx, b, bootToken, "/claim", req, &h)
	return h, err
}

func (c *BoxdClient) Shutdown(ctx context.Context, b *Box, token, reason string) error {
	return c.postJSON(ctx, b, token, "/shutdown", map[string]string{"reason": reason}, nil)
}

func (c *BoxdClient) Registry(ctx context.Context, b *Box, token string, login RegistryLogin) error {
	return c.postJSON(ctx, b, token, "/registry", login, nil)
}

// Exec foreground commands run up to 3600 seconds, so this uses the client with the long timeout.
func (c *BoxdClient) Exec(ctx context.Context, b *Box, token string, req ExecRequest) (ExecResult, error) {
	return c.exec(ctx, b, token, req, false)
}

// ExecHuman is a command the person gave in the app: allowed during a takeover too (exec is blocked to hold back the agent, not the person at the screen).
func (c *BoxdClient) ExecHuman(ctx context.Context, b *Box, token string, req ExecRequest) (ExecResult, error) {
	return c.exec(ctx, b, token, req, true)
}

func (c *BoxdClient) exec(ctx context.Context, b *Box, token string, req ExecRequest, human bool) (ExecResult, error) {
	ctx, done := c.long(ctx, b)
	defer done()
	var res ExecResult
	buf, err := json.Marshal(req)
	if err != nil {
		return res, err
	}
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, c.apiURL(b, "/exec"), bytes.NewReader(buf))
	if err != nil {
		return res, err
	}
	r.Header.Set("Authorization", "Bearer "+token)
	r.Header.Set("Content-Type", "application/json")
	if human {
		r.Header.Set("X-Psbx-Human", "1")
	}
	resp, err := c.longHTTP.Do(r)
	if err != nil {
		// The caller left first (its connection broke, or it was time to answer): the box is fine and a numbered command runs on. The cancellation stays in the error chain,
		// so the step is recorded as closed by the caller or still running, not as the box not answering. Only a cancellation because the box will not answer again (errBoxGone) is about the box.
		if errors.Is(ctx.Err(), context.Canceled) && !errors.Is(context.Cause(ctx), errBoxGone) {
			return res, err
		}
		return res, fmt.Errorf("%w: %v", ErrBoxUnreachable, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return res, boxdError(resp)
	}
	return res, json.NewDecoder(resp.Body).Decode(&res)
}

func (c *BoxdClient) Sync(ctx context.Context, b *Box, token, dest string, archive io.Reader) (SyncResult, error) {
	ctx, done := c.long(ctx, b)
	defer done()
	var res SyncResult
	err := c.do(ctx, c.longHTTP, http.MethodPost, c.apiURL(b, "/sync?dest="+url.QueryEscape(dest)), token, archive, "application/gzip", &res)
	return res, err
}

func (c *BoxdClient) Get(ctx context.Context, b *Box, token, path, uploadURL string) (UploadResult, error) {
	ctx, done := c.long(ctx, b)
	defer done()
	var res UploadResult
	buf, _ := json.Marshal(map[string]string{"path": path, "uploadUrl": uploadURL})
	err := c.do(ctx, c.longHTTP, http.MethodPost, c.apiURL(b, "/get"), token, bytes.NewReader(buf), "application/json", &res)
	return res, err
}

// Wire switches where a service goes (mode) or declares one later (port, targetPort). A non-nil web also marks (or unmarks) it as web:
// only a boxd that reports web-mark knows it, so the caller checks the feature first; an older one ignores it without a word. An empty mode is not sent (when only marking web).
func (c *BoxdClient) Wire(ctx context.Context, b *Box, token, service, mode string, port, targetPort int, web *bool) (WireResult, error) {
	var res WireResult
	body := map[string]any{"service": service}
	if mode != "" {
		body["mode"] = mode
	}
	if port > 0 {
		body["port"] = port
	}
	if targetPort > 0 {
		body["targetPort"] = targetPort
	}
	if web != nil {
		body["web"] = *web
	}
	err := c.postJSON(ctx, b, token, "/wire", body, &res)
	return res, err
}

// WireTakeOver declares a service later (port, targetPort); when name:port is a link or an environment address now, the service in the box takes it over at the same address
// (only a boxd that reports take-over). web as in Wire.
func (c *BoxdClient) WireTakeOver(ctx context.Context, b *Box, token, service string, port, targetPort int, web *bool) (WireResult, error) {
	var res WireResult
	body := map[string]any{"service": service, "port": port, "takeOver": true}
	if targetPort > 0 {
		body["targetPort"] = targetPort
	}
	if web != nil {
		body["web"] = *web
	}
	err := c.postJSON(ctx, b, token, "/wire", body, &res)
	return res, err
}

// ScenePaths sets the path prefixes on the scene URL that go to externalBaseUrl; an empty array removes them all.
func (c *BoxdClient) ScenePaths(ctx context.Context, b *Box, token string, paths []string) (WireResult, error) {
	var res WireResult
	if paths == nil {
		paths = []string{}
	}
	err := c.postJSON(ctx, b, token, "/wire", map[string]any{"setScenePaths": true, "scenePaths": paths}, &res)
	return res, err
}

// Link opens a WebSocket to box b's GET /link?port=N (with b's box token): b's boxd first connects to its own 127.0.0.1:N,
// and when that fails answers before upgrading, with an HTTP status and {"error"} (a *BoxdError here); it upgrades only once connected. The net.Conn returned half-closes properly.
func (c *BoxdClient) Link(ctx context.Context, b *Box, token string, port int) (net.Conn, error) {
	u := strings.Replace(c.apiURL(b, "/link?port="+strconv.Itoa(port)), "http://", "ws://", 1)
	d := websocket.Dialer{HandshakeTimeout: 15 * time.Second, ReadBufferSize: 32 << 10, WriteBufferSize: 32 << 10}
	h := http.Header{}
	h.Set("Authorization", "Bearer "+token)
	ws, resp, err := d.DialContext(ctx, u, h)
	if err != nil {
		if resp != nil {
			defer resp.Body.Close()
			return nil, boxdError(resp)
		}
		return nil, fmt.Errorf("%w: %v", ErrBoxUnreachable, err)
	}
	return tunnel.NewConn(ws, 30*time.Second), nil
}

// Endpoints adds private addresses to a running box (a link added later); it returns the state of all of them.
func (c *BoxdClient) Endpoints(ctx context.Context, b *Box, token string, eps []PrivateEndpoint) ([]PrivateEndpointStatus, error) {
	var res struct {
		PrivateEndpoints []PrivateEndpointStatus `json:"privateEndpoints"`
	}
	err := c.postJSON(ctx, b, token, "/endpoints", map[string]any{"endpoints": eps}, &res)
	return res.PrivateEndpoints, err
}

// SceneAction runs JS on the page the person is looking at (the scene bridge).
func (c *BoxdClient) SceneAction(ctx context.Context, b *Box, token, js string, timeoutSec int) (SceneResult, error) {
	ctx, done := c.long(ctx, b)
	defer done()
	var res SceneResult
	err := c.do(ctx, c.longHTTP, http.MethodPost, c.apiURL(b, "/scene/action"), token,
		bytes.NewReader(mustJSON(map[string]any{"js": js, "timeoutSec": timeoutSec})), "application/json", &res)
	return res, err
}

type SceneResult struct {
	Result json.RawMessage `json:"result"`
	Pages  int             `json:"pages"`
}

func mustJSON(v any) []byte {
	raw, _ := json.Marshal(v)
	return raw
}

// Secrets adds secrets to a box that is already running (the values are only in this request and are not stored).
func (c *BoxdClient) Secrets(ctx context.Context, b *Box, token string, secrets map[string]string) ([]string, error) {
	var res struct {
		Secrets []string `json:"secrets"`
	}
	err := c.postJSON(ctx, b, token, "/secrets", map[string]any{"secrets": secrets}, &res)
	return res.Secrets, err
}

func (c *BoxdClient) WireTable(ctx context.Context, b *Box, token string) (WireResult, error) {
	var res WireResult
	err := c.do(ctx, c.http, http.MethodGet, c.apiURL(b, "/wire"), token, nil, "", &res)
	return res, err
}

// Shot takes a PNG and returns its bytes (without uploadUrl boxd answers with the picture). target is screen, window, url or tab.
// window also returns X-Sbx-Window: the window's place and size on the screen; adding it to a point in the picture gives the screen point to click.
// ShotURLs has the box take several URLs at once; the pictures are written in the box and each one's relative path is returned.
func (c *BoxdClient) ShotURLs(ctx context.Context, b *Box, token string, req ShotRequest) ([]ShotFile, error) {
	ctx, done := c.long(ctx, b)
	defer done()
	body := shotBody(req)
	body["target"], body["urls"] = "url", req.URLs
	delete(body, "url")
	var out struct {
		Files []ShotFile `json:"files"`
	}
	buf, _ := json.Marshal(body)
	err := c.do(ctx, c.longHTTP, http.MethodPost, c.apiURL(b, "/shot"), token, bytes.NewReader(buf), "application/json", &out)
	return out.Files, err
}

// shotBody is the body of POST /shot: fields that were not given are not sent, so an older boxd sees what it always did.
// width and height are sent independently: giving only width is normal, since fullPage does not use height.
func shotBody(req ShotRequest) map[string]any {
	body := map[string]any{"target": req.Target, "url": req.URL}
	for k, v := range map[string]int{"width": req.Width, "height": req.Height, "stableMs": req.StableMs, "port": req.Port} {
		if v > 0 {
			body[k] = v
		}
	}
	for k, v := range map[string]bool{"fullPage": req.FullPage, "mobile": req.Mobile, "reset": req.Reset} {
		if v {
			body[k] = true
		}
	}
	for k, v := range map[string]string{"waitFor": req.WaitFor, "tab": req.Tab} {
		if v != "" {
			body[k] = v
		}
	}
	if req.DeviceScaleFactor > 0 {
		body["deviceScaleFactor"] = req.DeviceScaleFactor
	}
	return body
}

// ShotReply is one picture from boxd: Window is X-Sbx-Window, Info is X-Sbx-Shot (when it was taken, the viewport, what it waited for; older ones send none).
type ShotReply struct {
	PNG    []byte
	Window string
	Info   map[string]any
}

// Shot has the box take one picture. w, h and fullPage matter only for target=url: 0 for w and h means the virtual screen's size.
func (c *BoxdClient) Shot(ctx context.Context, b *Box, token, target, pageURL string, w, h int, fullPage bool) ([]byte, string, error) {
	r, err := c.ShotWith(ctx, b, token, ShotRequest{Target: target, URL: pageURL, Width: w, Height: h, FullPage: fullPage})
	return r.PNG, r.Window, err
}

// ShotWith has the box take one picture as req says.
func (c *BoxdClient) ShotWith(ctx context.Context, b *Box, token string, sr ShotRequest) (ShotReply, error) {
	ctx, done := c.long(ctx, b)
	defer done()
	buf, _ := json.Marshal(shotBody(sr))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.apiURL(b, "/shot"), bytes.NewReader(buf))
	if err != nil {
		return ShotReply{}, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.longHTTP.Do(req)
	if err != nil {
		return ShotReply{}, fmt.Errorf("%w: %v", ErrBoxUnreachable, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return ShotReply{}, boxdError(resp)
	}
	png, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	out := ShotReply{PNG: png, Window: resp.Header.Get("X-Sbx-Window")}
	if raw, derr := base64.StdEncoding.DecodeString(resp.Header.Get("X-Sbx-Shot")); derr == nil && len(raw) > 0 {
		_ = json.Unmarshal(raw, &out.Info)
	}
	return out, err
}

// Record starts or ends a recording; stop carries uploadUrl for boxd to PUT the mp4 to.
func (c *BoxdClient) Record(ctx context.Context, b *Box, token string, req RecordRequest) (RecordResult, error) {
	ctx, done := c.long(ctx, b)
	defer done()
	var res RecordResult
	buf, _ := json.Marshal(req)
	err := c.do(ctx, c.longHTTP, http.MethodPost, c.apiURL(b, "/shot/record"), token, bytes.NewReader(buf), "application/json", &res)
	return res, err
}

// CaptureUpload has the box PUT a step's recording and its last picture to presigned URLs. The box waits for the step to settle (up to 45 seconds), so this uses the long connection.
func (c *BoxdClient) CaptureUpload(ctx context.Context, b *Box, token, id, videoURL, shotURL string) (CaptureUploadResult, error) {
	ctx, done := c.long(ctx, b)
	defer done()
	var res CaptureUploadResult
	buf, _ := json.Marshal(map[string]string{"id": id, "videoUrl": videoURL, "shotUrl": shotURL})
	err := c.do(ctx, c.longHTTP, http.MethodPost, c.apiURL(b, "/capture/upload"), token, bytes.NewReader(buf), "application/json", &res)
	return res, err
}

// ReplayRenderRequest, ReplayJob: have the box play the review toolbar's replay into a video (boxd's replay_render.go).
type ReplayRenderRequest struct {
	ID             string `json:"id"`
	ReplayURL      string `json:"replayUrl,omitempty"`
	AudioURL       string `json:"audioUrl,omitempty"`
	StartedAt      int64  `json:"startedAt,omitempty"`
	MaxDurationSec int    `json:"maxDurationSec,omitempty"`
	// The fields below come only from the public API (replay_renders.go) and are sent only to a boxd that reports FeatureReplayRenderAPI. ReplayURLs or ReplayURL, not both.
	ReplayURLs    []string          `json:"replayUrls,omitempty"`
	AssetRewrite  map[string]string `json:"assetRewrite,omitempty"`
	BlurSelectors []string          `json:"blurSelectors,omitempty"`
	Overlays      []ReplayOverlay   `json:"overlays,omitempty"`
	SkipInactive  bool              `json:"skipInactive,omitempty"`
}

type ReplayJob struct {
	ID    string `json:"id"`
	State string `json:"state"` // running、done、failed
	Error string `json:"error,omitempty"`
	Bytes int64  `json:"bytes,omitempty"`
	// DurationSec is how long the result is (newer boxd only).
	DurationSec float64 `json:"durationSec,omitempty"`
}

func (c *BoxdClient) ReplayRender(ctx context.Context, b *Box, token string, req ReplayRenderRequest) (ReplayJob, error) {
	var job ReplayJob
	buf, _ := json.Marshal(req)
	err := c.do(ctx, c.http, http.MethodPost, c.apiURL(b, "/replay/render"), token, bytes.NewReader(buf), "application/json", &job)
	return job, err
}

func (c *BoxdClient) ReplayStatus(ctx context.Context, b *Box, token, id string) (ReplayJob, error) {
	var job ReplayJob
	err := c.do(ctx, c.http, http.MethodGet, c.apiURL(b, "/replay/render/"+url.PathEscape(id)), token, nil, "", &job)
	return job, err
}

func (c *BoxdClient) ReplayUpload(ctx context.Context, b *Box, token, id, videoURL string) error {
	ctx, done := c.long(ctx, b)
	defer done()
	buf, _ := json.Marshal(map[string]string{"id": id, "videoUrl": videoURL})
	return c.do(ctx, c.longHTTP, http.MethodPost, c.apiURL(b, "/replay/upload"), token, bytes.NewReader(buf), "application/json", nil)
}

func (c *BoxdClient) TakeoverEnd(ctx context.Context, b *Box, token string) error {
	return c.do(ctx, c.http, http.MethodPost, c.apiURL(b, "/takeover/end"), token, nil, "", nil)
}

// OpenScreencast opens the scene port's MJPEG stream (multipart/x-mixed-replace); the caller reads it and closes Body.
// ScreencastOptions: watch only looks on (the box does not enter takeover and exec is not paused); scale and fps save bandwidth for the list page's thumbnails.
type ScreencastOptions struct {
	Watch bool
	Scale int
	FPS   string
	// Codec is the encoding the client can decode: h264, or empty (the box's default, mjpeg).
	Codec string
	// Source is where the picture comes from: device takes the H.264 the attached phone puts out, empty is the box's virtual screen.
	Source string
	// IME asks the box to put "is what was clicked a field you can type in" between the frames (an application/json part). A box that does not know it sends only frames.
	IME bool
}

func (o ScreencastOptions) query() string {
	q := url.Values{}
	if o.Watch {
		q.Set("watch", "1")
	}
	if o.Scale > 1 {
		q.Set("scale", strconv.Itoa(o.Scale))
	}
	if o.FPS != "" {
		q.Set("fps", o.FPS)
	}
	if o.Codec != "" {
		q.Set("codec", o.Codec)
	}
	if o.Source != "" {
		q.Set("source", o.Source)
	}
	if o.IME {
		q.Set("ime", "1")
	}
	if len(q) == 0 {
		return ""
	}
	return "?" + q.Encode()
}

func (c *BoxdClient) OpenScreencast(ctx context.Context, b *Box, token string, opts ScreencastOptions) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.sceneURL(b, "/_sbx/screencast")+opts.query(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := (&http.Client{Transport: boxTransport}).Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrBoxUnreachable, err)
	}
	if resp.StatusCode != http.StatusOK {
		defer resp.Body.Close()
		return nil, boxdError(resp)
	}
	return resp, nil
}

// Input sends one mouse or keyboard event into the box; with source device it goes to the attached phone, not the box's virtual screen.
func (c *BoxdClient) Input(ctx context.Context, b *Box, token string, event json.RawMessage, source string) error {
	path := "/_sbx/input"
	if source == "device" {
		path += "?source=device"
	}
	return c.do(ctx, c.http, http.MethodPost, c.sceneURL(b, path), token, bytes.NewReader(event), "application/json", nil)
}

// DeviceAttachRequest is all control must tell the box to attach a remote device.
// SSHKey is this lease's own private key; it appears only in this request, and control forgets it once the box has written the file.
type DeviceAttachRequest struct {
	DeviceID   string `json:"deviceId"`
	Platform   string `json:"platform"`
	Host       string `json:"host"`
	SSHUser    string `json:"sshUser"`
	SSHKey     string `json:"sshKey"`
	RemotePort int    `json:"remotePort"`
	LocalPort  int    `json:"localPort"`
	Serial     string `json:"serial"`
}

type DeviceAttachResult struct {
	DeviceID  string `json:"deviceId"`
	Serial    string `json:"serial"`
	LocalPort int    `json:"localPort"`
	Screen    bool   `json:"screen"`
}

// DeviceAttach has the box open an SSH tunnel that brings the emulator on the device host to a local port,
// then start scrcpy, which draws it into Xvfb: screenshots, recordings and takeover all read that Xvfb, so the device's screen shows up in each of them.
const deviceAttachTimeout = 2 * time.Minute

func (c *BoxdClient) DeviceAttach(ctx context.Context, b *Box, token string, req DeviceAttachRequest) (DeviceAttachResult, error) {
	var out DeviceAttachResult
	buf, err := json.Marshal(req)
	if err != nil {
		return out, err
	}
	err = c.do(ctx, c.deviceHTTP, http.MethodPost, c.apiURL(b, "/device/attach"), token, bytes.NewReader(buf), "application/json", &out)
	return out, err
}

func (c *BoxdClient) DeviceDetach(ctx context.Context, b *Box, token, deviceID string) error {
	return c.postJSON(ctx, b, token, "/device/detach", map[string]string{"deviceId": deviceID}, nil)
}

// FeatureDeviceState: boxd has GET /device/state and POST /device/reconnect (older ones answer 404).
const FeatureDeviceState = "device-state"

// BoxDeviceState is a device as the box sees it: ADB is its state in the box's adb devices (device, offline; missing when not listed;
// empty for iOS, which has no adb), Tunnel is whether Android's SSH tunnel is still up.
type BoxDeviceState struct {
	DeviceID string `json:"deviceId"`
	Platform string `json:"platform"`
	Serial   string `json:"serial"`
	ADB      string `json:"adb"`
	Tunnel   bool   `json:"tunnel"`
	// The fields below come only from a boxd with device-restart: whether it is reconnecting (or restarting), how often it reconnected by itself after adb dropped, when last, and why it is not back yet.
	Reconnecting       bool       `json:"reconnecting,omitempty"`
	AutoReconnects     int        `json:"autoReconnects,omitempty"`
	LastReconnectAt    *time.Time `json:"lastReconnectAt,omitempty"`
	LastReconnectError string     `json:"lastReconnectError,omitempty"`
}

func (c *BoxdClient) DeviceStates(ctx context.Context, b *Box, token string) ([]BoxDeviceState, error) {
	var out struct {
		Devices []BoxDeviceState `json:"devices"`
	}
	err := c.do(ctx, c.http, http.MethodGet, c.apiURL(b, "/device/state"), token, nil, "", &out)
	return out.Devices, err
}

// DeviceReconnect has the box attach a device again (a new tunnel, reporting to adb again, scrcpy restarted); like attach, it may take tens of seconds.
func (c *BoxdClient) DeviceReconnect(ctx context.Context, b *Box, token, deviceID string) (DeviceAttachResult, error) {
	var out DeviceAttachResult
	buf, err := json.Marshal(map[string]string{"deviceId": deviceID})
	if err != nil {
		return out, err
	}
	err = c.do(ctx, c.deviceHTTP, http.MethodPost, c.apiURL(b, "/device/reconnect"), token, bytes.NewReader(buf), "application/json", &out)
	return out, err
}

// FeatureDeviceRestart: boxd has POST /device/restart, and /device/state tells of its own reconnects (older ones have neither).
const FeatureDeviceRestart = "device-restart"

// deviceRestartTimeout: Android reboots, reconnects and finishes booting, or an iPhone shuts down and boots; boxd itself waits up to 3 minutes.
const deviceRestartTimeout = 4 * time.Minute

// DeviceRestart has the box restart an attached phone (the same phone and serial, apps and data kept) and answers once it is up.
func (c *BoxdClient) DeviceRestart(ctx context.Context, b *Box, token, deviceID string) (DeviceAttachResult, error) {
	var out DeviceAttachResult
	buf, err := json.Marshal(map[string]string{"deviceId": deviceID})
	if err != nil {
		return out, err
	}
	ctx, cancel := context.WithTimeout(ctx, deviceRestartTimeout)
	defer cancel()
	err = c.do(ctx, c.longHTTP, http.MethodPost, c.apiURL(b, "/device/restart"), token, bytes.NewReader(buf), "application/json", &out)
	return out, err
}

// ---- Reusing build results (build.go) ----

type BuildFingerprintResult struct {
	Fingerprint string `json:"fingerprint"`
	Files       int    `json:"files"`
	Bytes       int64  `json:"bytes"`
	MS          int64  `json:"ms"`
	// GoModKey is go.sum's fingerprint (only when the build uses go): the Go module cache is stored by it, see build.go.
	GoModKey string `json:"goModKey,omitempty"`
}

type BuildFetchResult struct {
	Restored bool  `json:"restored"`
	Bytes    int64 `json:"bytes"`
	Files    int   `json:"files"`
	MS       int64 `json:"ms"`
}

type BuildRunResult struct {
	RC       int    `json:"rc"`
	MS       int64  `json:"ms"`
	Stdout   string `json:"stdout"`
	Stderr   string `json:"stderr"`
	TimedOut bool   `json:"timedOut"`
	Packed   bool   `json:"packed"`
	Bytes    int64  `json:"bytes"`
	// The Go module cache: goMod is restored (unpacked before the build), present (the box already had it), saved (packed and uploaded after the build) or empty; a failure does not stop the build.
	GoMod      string `json:"goMod,omitempty"`
	GoModBytes int64  `json:"goModBytes,omitempty"`
	GoModError string `json:"goModError,omitempty"`
}

// All three use longHTTP: fingerprinting a large directory, fetching hundreds of MB of output and running a real build can each take far longer than the usual 30 seconds.
func (c *BoxdClient) postBuild(ctx context.Context, b *Box, token, path string, in, out any) error {
	ctx, done := c.long(ctx, b)
	defer done()
	buf, err := json.Marshal(in)
	if err != nil {
		return err
	}
	return c.do(ctx, c.longHTTP, http.MethodPost, c.apiURL(b, path), token, bytes.NewReader(buf), "application/json", out)
}

func (c *BoxdClient) BuildFingerprint(ctx context.Context, b *Box, token string, req BuildRequest) (BuildFingerprintResult, error) {
	var out BuildFingerprintResult
	in := map[string]any{"dir": req.Dir, "cmd": req.Cmd, "env": req.Env, "out": req.Out, "exclude": req.Exclude}
	return out, c.postBuild(ctx, b, token, "/build/fingerprint", in, &out)
}

func (c *BoxdClient) BuildFetch(ctx context.Context, b *Box, token, dir, url string) (BuildFetchResult, error) {
	var out BuildFetchResult
	return out, c.postBuild(ctx, b, token, "/build/fetch", map[string]any{"dir": dir, "url": url}, &out)
}

func (c *BoxdClient) BuildRun(ctx context.Context, b *Box, token string, req BuildRequest, uploadURL string) (BuildRunResult, error) {
	var out BuildRunResult
	in := map[string]any{"dir": req.Dir, "cmd": req.Cmd, "env": req.Env, "out": req.Out,
		"timeoutSec": req.TimeoutSec, "uploadUrl": uploadURL}
	if req.goModKey != "" {
		in["goModKey"], in["goModUrl"], in["goModUploadUrl"] = req.goModKey, req.goModURL, req.goModUploadURL
	}
	return out, c.postBuild(ctx, b, token, "/build/run", in, &out)
}

// ProcStatus is boxd's GET /procs/{bgId}: whether a background command still runs, its exit code and the end of its log,
// with the agent's note, the command and when it started (with several of them, a bgId alone does not say which is vite and which is Chromium).
// The box has masked secret values in logTail and cmd.
type ProcStatus struct {
	Cwd       string `json:"cwd,omitempty"`
	User      string `json:"user,omitempty"`
	BgID      string `json:"bgId"`
	Note      string `json:"note,omitempty"`
	Cmd       string `json:"cmd,omitempty"`
	StartedAt string `json:"startedAt,omitempty"`
	Running   bool   `json:"running"`
	ExitCode  int    `json:"exitCode"`
	LogTail   string `json:"logTail"`
	LogPath   string `json:"logPath"`
	// Only newer boxd returns the fields below (zero values from older ones). Foreground: a foreground command looked up by execId.
	Foreground bool   `json:"foreground,omitempty"`
	Owner      string `json:"owner,omitempty"`
	Signal     string `json:"signal,omitempty"`
	// EndReason says why the exit code is not the command's own: stopped, out of memory, or ended while boxd restarted (code unknown).
	EndReason  string   `json:"endReason,omitempty"`
	FinishedAt string   `json:"finishedAt,omitempty"`
	CPU        *float64 `json:"cpu,omitempty"`
	ReadyWhen  string   `json:"readyWhen,omitempty"`
	Ready      bool     `json:"ready,omitempty"`
	ReadyAt    string   `json:"readyAt,omitempty"`
	// Steps are the steps the command ran with psbx-step; Result is what a finished foreground command returned.
	Steps  []JobStep   `json:"steps,omitempty"`
	Result *ExecResult `json:"result,omitempty"`
}

// JobStep is one step psbx-step recorded: exitCode is absent while it runs.
type JobStep struct {
	Name      string `json:"name"`
	Running   bool   `json:"running,omitempty"`
	ExitCode  *int   `json:"exitCode,omitempty"`
	Ms        int64  `json:"ms,omitempty"`
	StartedAt string `json:"startedAt,omitempty"`
}

// ProcQuery is what to look up a command with: Tail is how many bytes of logTail (0 is boxd's default, 16 KB);
// ReadyPort and ReadyLog, when given, become its readiness condition (feature proc-ready).
type ProcQuery struct {
	Tail      int
	ReadyPort int
	ReadyLog  string
}

// Proc looks up a command: a background bgId, or a foreground command's execId (feature exec-id).
// When boxd does not know the id (an older boxd restarted, or an old image) it is a *BoxdError with 404.
func (c *BoxdClient) Proc(ctx context.Context, b *Box, token, bgID string, q ProcQuery) (ProcStatus, error) {
	var out ProcStatus
	v := url.Values{"tail": {strconv.Itoa(q.Tail)}}
	if q.ReadyPort > 0 {
		v.Set("readyPort", strconv.Itoa(q.ReadyPort))
	}
	if q.ReadyLog != "" {
		v.Set("readyLog", q.ReadyLog)
	}
	err := c.do(ctx, c.http, http.MethodGet, c.apiURL(b, "/procs/"+url.PathEscape(bgID)+"?"+v.Encode()), token, nil, "", &out)
	return out, err
}

// Procs lists all background commands in the box (boxd's GET /procs) and the foreground commands running now (newer boxd only).
// tail is how many bytes of logTail each carries, -1 for none (an older boxd does not know tail and sends 16 KB each; the caller drops it).
func (c *BoxdClient) Procs(ctx context.Context, b *Box, token string, tail int) ([]ProcStatus, []ProcStatus, error) {
	var out struct {
		Procs      []ProcStatus `json:"procs"`
		Foreground []ProcStatus `json:"foreground"`
	}
	err := c.do(ctx, c.http, http.MethodGet, c.apiURL(b, "/procs?tail="+strconv.Itoa(tail)), token, nil, "", &out)
	return out.Procs, out.Foreground, err
}

// KillProc stops a background command (boxd's DELETE /procs/{bgId}) with its whole process group,
// so no child stays behind (the node under an npx, anything setsid started).
func (c *BoxdClient) KillProc(ctx context.Context, b *Box, token, bgID string) error {
	return c.do(ctx, c.http, http.MethodDelete, c.apiURL(b, "/procs/"+url.PathEscape(bgID)), token, nil, "", nil)
}

// ---- What is running now (boxd's /activity) ----

type RunningProc struct {
	PID     int     `json:"pid"`
	CPU     float64 `json:"cpu"`
	MemMB   int     `json:"memMb"`
	Elapsed string  `json:"elapsed"`
	Cmd     string  `json:"cmd"`
	Dir     string  `json:"dir,omitempty"` // the project under /work it runs in
	// BgID is the command this process belongs to (a background bgId or a foreground execId); Owner is the conversation that gave the command, turned into Mine before it goes to an agent.
	BgID  string `json:"bgId,omitempty"`
	Owner string `json:"owner,omitempty"`
	Mine  *bool  `json:"mine,omitempty"`
}

type ActivityReport struct {
	// Foreground is what the box says is running in the foreground now, each with the agent's note for that step.
	Foreground []map[string]any `json:"foreground"`
	Background []map[string]any `json:"background"`
	Top        []RunningProc    `json:"top"`
	Load1      float64          `json:"load1"`
	Cpus       int              `json:"cpus"` // number of cores: load says nothing about how busy it is without it
	At         string           `json:"at"`
	// Containers are the containers running in the box (test databases and such): name, image, state and ports.
	Containers []map[string]any `json:"containers,omitempty"`
}

// Disk is boxd's GET /disk: how full the disk and /dev/shm are, the size of each directory under /work and of the package caches, docker system df.
// boxd only measures and cleans nothing; control hands it to sandbox_status's disk as it is. An older boxd has no such endpoint (404).
func (c *BoxdClient) Disk(ctx context.Context, b *Box, token string) (json.RawMessage, error) {
	var raw []byte
	if err := c.do(ctx, c.http, http.MethodGet, c.apiURL(b, "/disk"), token, nil, "", &raw); err != nil {
		return nil, err
	}
	if !json.Valid(raw) {
		return nil, fmt.Errorf("boxd /disk returned invalid JSON")
	}
	return json.RawMessage(raw), nil
}

// markMine turns the owner boxd returns (the agent id of the conversation that gave the command) into mine: other conversations' ids never go out, only whether it is this one's.
// For a caller without an agent id (the app) it is always false.
func (a *ActivityReport) markMine(agentID string) {
	for _, list := range [][]map[string]any{a.Foreground, a.Background} {
		for _, p := range list {
			o, ok := p["owner"].(string)
			delete(p, "owner")
			if ok && o != "" {
				p["mine"] = agentID != "" && o == agentID
			}
		}
	}
	for i := range a.Top {
		if a.Top[i].Owner != "" {
			mine := agentID != "" && a.Top[i].Owner == agentID
			a.Top[i].Mine = &mine
		}
		a.Top[i].Owner = ""
	}
}

// Activity returns what the box is running now. background holds only what still runs: boxd sends no log here
// and there is no exit code yet, so both fields are taken out; logPath leads to the output.
func (c *BoxdClient) Activity(ctx context.Context, b *Box, token string) (ActivityReport, error) {
	var out ActivityReport
	err := c.do(ctx, c.http, http.MethodGet, c.apiURL(b, "/activity"), token, nil, "", &out)
	for _, p := range out.Background {
		delete(p, "logTail")
		delete(p, "exitCode")
	}
	return out, err
}

// FeatureTesterScreens: this boxd has testers' screens (POST /screens). AI testers and the review twin need it; on a
// box without it they do not run, and say the box needs the current image.
const FeatureTesterScreens = "tester-screens"

// FeatureTesterMic: the testers' browser has a microphone, and a product that records hears a voice clip on a loop
// (twin.MicNote tells the AI).
const FeatureTesterMic = "tester-mic"

// OpenTesterScreen opens a tester's screen and takes the first shot (Chromium takes over ten seconds in a cold box,
// hence the long timeout).
func (c *BoxdClient) OpenTesterScreen(ctx context.Context, b *Box, token string, req screen.OpenRequest) (*screen.Shot, error) {
	ctx, done := c.long(ctx, b)
	defer done()
	var out screen.Shot
	buf, _ := json.Marshal(req)
	err := c.do(ctx, c.longHTTP, http.MethodPost, c.apiURL(b, "/screens"), token, bytes.NewReader(buf), "application/json", &out)
	return &out, err
}

// TesterAct does one step on a tester's screen, waits for it to settle and returns the shot.
func (c *BoxdClient) TesterAct(ctx context.Context, b *Box, token, id string, step screen.Step) (*screen.Shot, error) {
	ctx, done := c.long(ctx, b)
	defer done()
	var out screen.Shot
	buf, _ := json.Marshal(step)
	err := c.do(ctx, c.longHTTP, http.MethodPost, c.apiURL(b, "/screens/"+url.PathEscape(id)), token, bytes.NewReader(buf), "application/json", &out)
	return &out, err
}

// CloseTesterScreen closes a tester's screen (its browser and that browser's data).
func (c *BoxdClient) CloseTesterScreen(ctx context.Context, b *Box, token, id string) error {
	return c.do(ctx, c.http, http.MethodDelete, c.apiURL(b, "/screens/"+url.PathEscape(id)), token, nil, "", nil)
}

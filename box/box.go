package box

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/parallel-preview/parallelpreview/twin/screen"
)

// box.go — the core of boxd: at boot it reads user-data and reports to control, waits as a spare box to be claimed,
// receives the tenant config and secrets only at claim, then takes control's commands (exec, sync, get, wire, shot,
// record, shutdown) and sends its health back to control as a periodic heartbeat.

const (
	heartbeatInterval = 30 * time.Second
	spotPollInterval  = 5 * time.Second
	idlePollInterval  = 15 * time.Second
	// thawGap is how much later than expected a tick must be to count as having been frozen. The idle poll runs every
	// 15 seconds and normal jitter never reaches a minute; a freeze lasts several minutes at least.
	thawGap = 60 * time.Second
)

type Config struct {
	WorkDir   string
	HostsPath string
	APIPort   int
	ScenePort int
	Version   string
	Display   bool
}

type Deps struct {
	IMDS        IMDS
	DNSReload   func() error
	DockerLogin func(server, username, password string) error
	Now         func() time.Time
	// NetOps binds local addresses and applies forwarding rules (name addresses, service and environment forwarding); defaults to real ip/iptables.
	NetOps NetOps
	// PrivateTunnel opens connections to private endpoints; by default each connection is one WebSocket to control carrying the claim token.
	PrivateTunnel PrivateTunnel
}

type RegistryLogin struct {
	Server    string `json:"server"`
	Username  string `json:"username"`
	Password  string `json:"password"`
	ExpiresAt string `json:"expiresAt,omitempty"`
}

// ClaimRequest is the full tenant config control sends when it claims this box. Before the claim the box knows nothing.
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
	// Toolchains are the ids of preinstalled toolchains to enable for this claim (see /etc/sbx/toolchains.json), e.g. ["java-21","android"].
	Toolchains []string `json:"toolchains,omitempty"`
	// Env is the full config of each service in the connected environment, written as /work/.sbx/env/<service>.env and .sh (see envfiles.go).
	Env map[string]map[string]string `json:"env,omitempty"`
	// AWS is the role the environment grants the box: boxd serves an ECS-style credentials endpoint and SDKs in the box fetch temporary credentials from it (see awscreds.go).
	AWS *AWSRole `json:"aws,omitempty"`
	// Endpoints are the private addresses the environment allows; connections to them from the box go through control and the customer's connector (see private.go).
	Endpoints []PrivateEndpoint `json:"endpoints,omitempty"`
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

type Health struct {
	OK             bool            `json:"ok"`
	State          State           `json:"state"`
	Watchers       int             `json:"watchers,omitempty"` // number of read-only viewers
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
	// ScreenInUse reports whether the screen has anything to look at right now: a phone is attached, or X has windows.
	// A box with no windows (running builds or tests) is false, so the person's list does not show an all-black thumbnail.
	ScreenInUse bool `json:"screenInUse"`
	// ScreenStillSec is the seconds since the last visible change on screen; omitted with no screen (screenInUse false) or before the first measurement.
	// screenInUse also counts a window untouched all afternoon; control uses this to tell boxes where the AI is active and the screen really changes (see screenwatch.go).
	ScreenStillSec *int          `json:"screenStillSec,omitempty"`
	Interrupted    *Interruption `json:"interrupted,omitempty"`
	StopReason     string        `json:"stopReason,omitempty"`
	// PrivateEndpoints has, per private endpoint of the environment, the connection count and the last connection failure reason.
	PrivateEndpoints []PrivateEndpointStatus `json:"privateEndpoints,omitempty"`
	// Features lists what this boxd build can do (see Features); control uses it to decide whether it may send newer fields.
	Features []string `json:"features,omitempty"`
	// ServedLinks is the number of open connections other boxes made in through link (while any exist the box is not idle and control does not freeze it).
	ServedLinks int `json:"servedLinks,omitempty"`
	// SceneErrors are the reasons scene URLs failed to proxy in the last 30 minutes (sceneerrors.go), the latest per target.
	SceneErrors []SceneError `json:"sceneErrors,omitempty"`
	// Devices is how many seconds each attached iPhone has been idle (device_park.go); control freezes those unused for too long.
	Devices []DeviceUse `json:"devices,omitempty"`
}

// Features lists what this boxd build can do that older builds cannot; it goes to control with the boot report and
// every heartbeat. Older boxd silently ignores fields it does not know, so control sends a field only to a box that
// lists the matching feature:
//
//	targetport     services[].targetPort: others call name:port while the tenant's program listens on targetPort.
//	addr-per-name  each name has its own address in the box and boxd holds none of the tenant's ports (port 80
//	               environment addresses and external services depend on it).
//	scene-ports    web services (and the first service) get their own scene URL <id>-<key>-<targetPort>; boxd finds
//	               the service by Host.
//	link           GET /link: another box of the same tenant connects to a program in this box through control (link.go).
//	endpoints      POST /endpoints: add private endpoints to a running box (the outgoing side of a link is one).
//	take-over      POST /wire with port and takeOver: when name:port is a link or environment address, switch it to the
//	               service in the box, keeping the address (TakeOver).
//	capture        exec with capture: record the screen if this step changes it and take a shot at the end; control
//	               fetches it with POST /capture/upload (capture.go).
//	web-mark       POST /wire with web: mark (or unmark) a service of a running box as web, which gives it its own
//	               scene URL; mode may be omitted (routing unchanged).
//	review-hello   the /_sbx/review.js injected into scene HTML waits for ParallelPreview's preview page to say hello
//	               (postMessage) before loading review-capture.js from the ParallelPreview domain (review.go). Older
//	               images report review-bar instead: their loader only recognizes psbx-review in the URL fragment, and
//	               control uses it to tell the app whether to append the fragment to the product URL.
//	exec-strict    exec with strict: prepend set -eo pipefail to the command. Without this feature control prepends it itself.
//	exec-user      exec with user: "tester": run as a non-root user (execuser.go). Older builds would run it as root,
//	               so control refuses.
//	device-state   GET /device/state returns the attached device's state in the box (adb offline or not, tunnel up or
//	               not); POST /device/reconnect reattaches one (the device itself is untouched).
//	shot-wait      POST /shot accepts waitFor (url, tab: wait for a condition before the shot) and stableMs (screen,
//	               window: wait for the screen to settle) and returns X-Sbx-Shot.
//	shot-tab       POST /shot with target=tab: capture an open browser tab, with boxd holding the phone viewport (tab.go).
//	device-restart POST /device/restart restarts the attached phone (same device, same serial, apps and data kept);
//	               GET /device/state also returns reconnecting and how many times boxd reattached adb itself (devicewatch.go).
//	exec-id        POST /exec takes a caller-given id: the foreground result stays in /work/.sbx/logs/<id>.result.json,
//	               GET /procs/{id} reads it and DELETE stops it; a foreground command with an id is not stopped
//	               when the caller's connection closes (procs_state.go).
//	exec-tail      POST /exec tailBytes: keep only the last bytes of each stream.
//	exec-readonly  POST /exec readOnly: no DISPLAY, no screen recording, allowed during takeover (foreground only).
//	proc-ready     readyPort/readyLog for background commands; GET /procs/{id} returns readyWhen, ready, readyAt, and
//	               the condition can be set afterwards.
//	proc-owner     exec's owner is stored on the command; procs and activity return owner and per-process-group cpu.
//	input-press    POST /input accepts down/up (press, release) and move while pressed: xdotool mousedown/mouseup on
//	               the desktop, one finger held down on a phone (long press, drag). Older builds drop these, so the
//	               takeover view switches to sending them only when this is listed.
//	replay-render-api  POST /replay/render accepts the public API's (/v1/replay-renders) replayUrls (several joined
//	               in order), assetRewrite, blurSelectors, overlays, skipInactive, and progress includes durationSec
//	               (replay_render.go).
//	record-tab     POST /shot/record with target=tab: record one browser page only, rendered at its viewport and
//	               deviceScaleFactor (tabrecord.go). Older builds would record the whole screen.
//	ios-park       psbx-ios stays when an iPhone is detached; running it while the iPhone is frozen asks control to
//	               bring it back and runs once it is ready; the heartbeat's devices has each iPhone's idle seconds
//	               (device_park.go). Without this, psbx-ios breaks after detach, so control freezes iPhones of an
//	               awake box only when this is listed.
//	tester-screens POST /screens, POST /screens/{id}, DELETE /screens/{id}: a phone-sized headless browser each for
//	               the AI tester and review stand-ins, one action per step, returning a screenshot and numbered
//	               clickable elements (testerscreen.go). control dispatches AI testers only when this is listed.
//	tester-mic     the browser above has a microphone: a product that records hears a short voice clip on a loop.
//	               control tells the AI about that clip only when this is listed.
//	record-steps   during recording, psbx-mark in the box marks each self-test step; POST /shot/record start takes
//	               note and stop returns steps (each step's position in the video and description, with that frame's
//	               screenshot attached on upload, recsteps.go). control teaches the agent to mark steps only when this is listed.
var Features = []string{"targetport", "addr-per-name", "scene-ports", "link", "endpoints", "take-over", "capture", "web-mark", "screen-orientation", "review-hello", "replay-render", "exec-strict", "exec-user", "device-state", "shot-wait", "shot-tab", "device-restart", "exec-id", "exec-tail", "exec-readonly", "proc-ready", "proc-owner", "input-press", "replay-render-api", "record-tab", "ios-park", "record-steps", "tester-screens", "tester-mic"}

type Box struct {
	cfg      Config
	deps     Deps
	boot     BootConfig
	ident    Identity
	ctrl     *ControlClient
	dns      *DNS
	router   *Router
	private  *PrivateNet
	links    *linkServer
	awsCreds *AWSCreds
	procs    *ProcManager
	recorder *Recorder
	captures captureSet // per-step screen captures not yet fetched by control (capture.go)
	replays  replayJobs // videos rendered from the review toolbar's replays, not yet fetched by control (replay_render.go)
	devices  *deviceSet
	bootedAt time.Time
	wheel    wheelCarry
	// typer sends text typed during takeover to the screen (typetext.go).
	typer textTyper
	// screen tracks the last visible change on screen (screenwatch.go); it has its own lock, so sampling runs external programs without holding b.mu.
	screen screenWatch
	// tabs is the CDP connection holding the viewport for sandbox_shot target=tab (tab.go).
	tabs tabKeeper
	// testers are the screens of the AI tester and the review stand-ins (testerscreen.go).
	testers *screen.Manager
	// disk is the disk usage for sandbox_status, cached for 30 seconds per measurement (disk.go).
	disk diskCache

	mu            sync.Mutex
	state         State
	reported      bool
	claim         *ClaimRequest
	wiring        *Wiring
	bridge        *Bridge
	boxToken      string
	secrets       map[string]string
	sessions      *sessionStore
	claimedAt     time.Time
	lastActive    time.Time
	interrupted   *Interruption
	stopReason    string
	viewers       int
	watchers      int // number of read-only viewers: does not affect state or pause exec
	takeoverSince time.Time
	proxies       map[string]http.Handler
	sceneErrs     *sceneErrors

	notify   chan struct{}
	done     chan struct{}
	doneOnce sync.Once
	// reloading: a boxd replacement was requested from inside the box; exit once foreground commands finish (reload.go).
	reloading atomic.Bool
}

func New(ctx context.Context, cfg Config, deps Deps) (*Box, error) {
	if deps.IMDS == nil {
		return nil, errors.New("deps.IMDS required")
	}
	if deps.Now == nil {
		deps.Now = time.Now
	}
	if deps.DNSReload == nil {
		deps.DNSReload = ReloadDnsmasq
	}
	if deps.DockerLogin == nil {
		deps.DockerLogin = DockerLogin
	}
	if deps.NetOps == nil {
		deps.NetOps = HostNetOps()
	}
	boot, err := LoadBootConfig(ctx, deps.IMDS)
	if err != nil {
		return nil, err
	}
	ident, err := LoadIdentity(ctx, deps.IMDS)
	if err != nil {
		return nil, err
	}
	for _, d := range []string{"logs", "rec", "tmp", "steps"} {
		if err := os.MkdirAll(filepath.Join(cfg.WorkDir, ".sbx", d), 0o755); err != nil {
			return nil, err
		}
	}
	if err := os.MkdirAll(filepath.Dir(cfg.HostsPath), 0o755); err != nil {
		return nil, err
	}
	now := deps.Now()
	b := &Box{
		cfg: cfg, deps: deps, boot: boot, ident: ident,
		ctrl:     NewControlClient(boot.ControlURL, boot.BoxID, boot.BootToken),
		dns:      NewDNS(cfg.HostsPath, deps.DNSReload),
		recorder: &Recorder{},
		devices:  newDeviceSet(),
		testers:  newTesterScreens(cfg.WorkDir),
		bootedAt: now, state: StateBooting, lastActive: now,
		proxies:   map[string]http.Handler{},
		sceneErrs: newSceneErrors(deps.Now),
		bridge:    NewBridge(),
		links:     newLinkServer(),
		notify:    make(chan struct{}, 1), done: make(chan struct{}),
	}
	b.procs, err = NewProcManager(cfg.WorkDir, b.execEnv)
	if err != nil {
		return nil, err
	}
	b.procs.secrets = b.maskValues
	tunnel := deps.PrivateTunnel
	if tunnel == nil {
		tunnel = ControlTunnel(boot.ControlURL, boot.BoxID, b.claimToken)
	}
	b.router = NewRouter(deps.NetOps)
	b.private = NewPrivateNet(tunnel, filepath.Join(cfg.WorkDir, ".sbx", "logs", "private-endpoints.log"))
	b.awsCreds = NewAWSCreds(deps.NetOps, b.ctrl.AWSIdentity, boot.BoxID)
	if err := b.dns.Clear(); err != nil {
		return nil, err
	}
	return b, nil
}

func (b *Box) BoxID() string      { return b.boot.BoxID }
func (b *Box) Identity() Identity { return b.ident }

func (b *Box) claimToken() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.boxToken
}

func (b *Box) envDir() string { return filepath.Join(b.cfg.WorkDir, ".sbx", "env") }

func (b *Box) now() time.Time { return b.deps.Now() }

// execEnv is the environment for every exec command: the machine environment plus box info, and secrets after claim.
func (b *Box) execEnv() []string {
	env := append(os.Environ(),
		"DISPLAY="+displayNum,
		"SBX_BOX_ID="+b.boot.BoxID,
		"SBX_WORK_DIR="+b.cfg.WorkDir,
	)
	if b.cfg.Display {
		env = append(env, imEnv()...)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.claim != nil {
		env = append(env, "SBX_SCENE_HOST="+b.claim.SceneHost)
	}
	if uri := b.awsCreds.URI(); uri != "" {
		env = append(env, "AWS_CONTAINER_CREDENTIALS_FULL_URI="+uri)
		if region := b.awsCreds.Region(); region != "" {
			env = append(env, "AWS_REGION="+region, "AWS_DEFAULT_REGION="+region)
		}
	}
	keys := make([]string, 0, len(b.secrets))
	for k := range b.secrets {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		env = append(env, k+"="+b.secrets[k])
	}
	return env
}

// maskValues are the values masked in returned output (redact.go): injected secrets plus values from the environment config.
func (b *Box) maskValues() []maskValue {
	b.mu.Lock()
	vals := make([]maskValue, 0, len(b.secrets))
	for _, v := range b.secrets {
		vals = append(vals, maskValue{text: v, secret: true})
	}
	b.mu.Unlock()
	return append(vals, envFileValues(b.envDir())...)
}

func (b *Box) touch() {
	b.mu.Lock()
	b.lastActive = b.now()
	b.mu.Unlock()
}

func (b *Box) poke() {
	select {
	case b.notify <- struct{}{}:
	default:
	}
}

func (b *Box) State() State {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.stateLocked()
}

func (b *Box) stateLocked() State {
	if b.state == StateReady && b.viewers > 0 {
		return StateTakeover
	}
	return b.state
}

func (b *Box) transitionLocked(ev Event) error {
	next, err := Next(b.state, ev)
	if err != nil {
		return err
	}
	if next != b.state {
		log.Printf("[boxd] state %s -> %s (%s)", b.state, next, ev)
		b.state = next
	}
	return nil
}

func (b *Box) Health() Health {
	// Ask for the screen state before taking b.mu: screenInUse execs xdotool, and running an external program while holding the lock would stall the whole box.
	screen := screenInUse(b.AttachedScreen(), b.cfg.Display)
	uses := b.DeviceUses(false)
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.now()
	h := Health{
		OK: true, State: b.stateLocked(), BoxID: b.boot.BoxID, Identity: b.ident, BoxdVersion: b.cfg.Version,
		BootedAt: b.bootedAt, Reported: b.reported,
		UptimeSec: int(now.Sub(b.bootedAt).Seconds()), IdleSec: int(now.Sub(b.lastActive).Seconds()),
		Recording: b.recorder.Status(), Procs: b.procs.Summary(), Display: b.displayReady(), ScreenInUse: screen,
		Interrupted: b.interrupted, StopReason: b.stopReason, Features: Features, ServedLinks: b.links.Active(),
	}
	// Use the same screenInUse result for the seconds: sampling runs only every 10 seconds and still holds the previous frame right after the screen closes, so it must not be reported then.
	if screen {
		h.ScreenStillSec = b.screen.stillSec(now)
	}
	if b.claim != nil {
		h.TenantID = b.claim.TenantID
		h.SceneHost = b.claim.SceneHost
		h.IdleTimeoutMin = b.claim.IdleTimeoutMin
		t := b.claimedAt
		h.ClaimedAt = &t
	}
	if b.wiring != nil {
		t := b.wiring.Table()
		h.Wiring = &t
	}
	// Someone has the screen open or it is recording: the box's screen is the iPhone, so it counts as in use
	if len(uses) > 0 && (b.viewers > 0 || h.Recording.Active) {
		for i := range uses {
			uses[i].IdleSec = 0
		}
	}
	h.Devices = uses
	if b.viewers > 0 {
		since := b.takeoverSince
		h.Takeover = TakeoverStatus{Active: true, Viewers: b.viewers, Since: &since}
	}
	h.Watchers = b.watchers
	if st := b.private.Status(); len(st) > 0 {
		h.PrivateEndpoints = st
	}
	h.SceneErrors = b.sceneErrs.list()
	return h
}

func (b *Box) displayReady() bool {
	if !b.cfg.Display {
		return false
	}
	return DisplayReady()
}

type ClaimError struct {
	Status int
	Err    error
}

func (e *ClaimError) Error() string { return e.Err.Error() }
func (e *ClaimError) Unwrap() error { return e.Err }

func claimErr(status int, err error) *ClaimError { return &ClaimError{Status: status, Err: err} }

// Claim validates the whole config, logs in to the registry, assigns each name an address and applies forwarding rules
// (services, environment private endpoints) and starts the external forwarder. Only when everything succeeds does the
// box become ready; any failure returns it to spare, left clean. Claiming a ready box again with the same boxToken is
// treated as a retry and returns the current state.
func (b *Box) Claim(req ClaimRequest) (Health, error) {
	if req.Orientation != "" && req.Orientation != "portrait" && req.Orientation != "landscape" {
		return Health{}, claimErr(http.StatusBadRequest, errors.New("orientation must be portrait or landscape"))
	}

	if req.BoxID != b.boot.BoxID {
		return Health{}, claimErr(http.StatusBadRequest, fmt.Errorf("boxId %q is not this box (%s)", req.BoxID, b.boot.BoxID))
	}
	if len(req.BoxToken) < 16 {
		return Health{}, claimErr(http.StatusBadRequest, errors.New("boxToken must be at least 16 characters"))
	}
	if req.TenantID == "" || req.SceneHost == "" {
		return Health{}, claimErr(http.StatusBadRequest, errors.New("tenantId and sceneHost are required"))
	}
	key, err := DecodeTakeoverKey(req.TakeoverKey)
	if err != nil {
		return Health{}, claimErr(http.StatusBadRequest, err)
	}
	if req.IdleTimeoutMin < 0 {
		return Health{}, claimErr(http.StatusBadRequest, errors.New("idleTimeoutMin must not be negative"))
	}
	for k := range req.Secrets {
		if k == "" || !envNameRe.MatchString(k) {
			return Health{}, claimErr(http.StatusBadRequest, fmt.Errorf("secret name %q is not a valid environment variable name", k))
		}
	}
	if req.Registry != nil && (req.Registry.Server == "" || req.Registry.Username == "" || req.Registry.Password == "") {
		return Health{}, claimErr(http.StatusBadRequest, errors.New("registry needs server, username and password"))
	}
	// Preinstalled toolchains: reject unknown ones with 400 up front (not halfway through); expand implies for known ones, written to profile.d later.
	var resolvedToolchains []string
	var toolchainCatalog map[string]toolchainSpec
	if len(req.Toolchains) > 0 {
		toolchainCatalog, err = loadToolchainCatalog(toolchainsCatalogPath)
		if err != nil {
			return Health{}, claimErr(http.StatusInternalServerError, fmt.Errorf("read the toolchain catalog: %w", err))
		}
		resolvedToolchains, err = resolveToolchains(req.Toolchains, toolchainCatalog)
		if err != nil {
			return Health{}, claimErr(http.StatusBadRequest, err)
		}
	}
	wiring, err := NewWiring(req.Services, req.ExternalBaseURL)
	if err != nil {
		return Health{}, claimErr(http.StatusBadRequest, err)
	}
	if err := ValidatePrivateEndpoints(req.Endpoints, req.Services); err != nil {
		return Health{}, claimErr(http.StatusBadRequest, err)
	}
	if err := ValidateEnvSettings(req.Env); err != nil {
		return Health{}, claimErr(http.StatusBadRequest, err)
	}

	b.mu.Lock()
	if b.state == StateReady {
		same := b.boxToken == req.BoxToken
		b.mu.Unlock()
		if same {
			return b.Health(), nil
		}
		return Health{}, claimErr(http.StatusConflict, errors.New("the box is already claimed"))
	}
	if !Claimable(b.state) {
		st := b.state
		b.mu.Unlock()
		return Health{}, claimErr(http.StatusConflict, fmt.Errorf("the box is %s and cannot be claimed", st))
	}
	_ = b.transitionLocked(EvClaim)
	b.mu.Unlock()
	b.poke()

	fail := func(status int, err error) (Health, error) {
		wiring.Stop()
		b.private.Stop()
		b.router.Reset()
		b.awsCreds.Stop()
		_ = os.RemoveAll(b.envDir())
		_ = b.dns.Clear()
		b.mu.Lock()
		_ = b.transitionLocked(EvApplyFailed)
		b.mu.Unlock()
		b.poke()
		return Health{}, claimErr(status, err)
	}
	if req.Registry != nil {
		if err := b.deps.DockerLogin(req.Registry.Server, req.Registry.Username, req.Registry.Password); err != nil {
			return fail(http.StatusBadGateway, err)
		}
	}
	if err := wiring.Start(b.router, b.ident.PrivateIP); err != nil {
		return fail(http.StatusInternalServerError, err)
	}
	if err := b.dns.SetServices(wiring.DNS()); err != nil {
		return fail(http.StatusInternalServerError, err)
	}
	hosts, err := b.private.Start(req.Endpoints, b.router)
	if err != nil {
		return fail(http.StatusInternalServerError, err)
	}
	if err := b.dns.SetPrivate(hosts); err != nil {
		return fail(http.StatusInternalServerError, err)
	}
	credsURI := ""
	if req.AWS != nil && req.AWS.RoleARN != "" {
		credsURI, err = b.awsCreds.Start(*req.AWS)
		if err != nil {
			return fail(http.StatusInternalServerError, fmt.Errorf("start the AWS credentials endpoint: %w", err))
		}
	}
	envHosts := EnvironmentHosts(req.Endpoints, req.ExternalBaseURL, req.Services)
	if err := WriteEnvFiles(b.envDir(), withAWSCredsEnv(req.Env, credsURI, b.awsCreds.Region()), envHosts); err != nil {
		return fail(http.StatusInternalServerError, fmt.Errorf("write the service settings: %w", err))
	}
	// Selected toolchains go into /etc/profile.d, which sandbox_exec's bash -l sources; with none selected the file is removed (clean default).
	if len(resolvedToolchains) > 0 {
		body := buildToolchainProfile(resolvedToolchains, toolchainCatalog)
		if err := os.WriteFile(toolchainsProfilePath, []byte(body), 0o644); err != nil {
			return fail(http.StatusInternalServerError, fmt.Errorf("write the toolchain profile: %w", err))
		}
	} else {
		_ = os.Remove(toolchainsProfilePath)
	}

	if req.Orientation != "" && b.displayReady() {
		w, h := orientationDimensions(req.Orientation)
		refreshDisplayMaximum()
		if fw, fh := fitScreen(w, h); fw != w || fh != h {
			return fail(http.StatusConflict, errors.New("this image's display is too small; start a box with the newer image"))
		}
		if _, _, err := setScreenSize(w, h); err != nil {
			return fail(http.StatusInternalServerError, err)
		}
	}
	b.mu.Lock()
	if b.state != StateClaimed {
		st := b.state
		b.mu.Unlock()
		wiring.Stop()
		b.private.Stop()
		b.router.Reset()
		b.awsCreds.Stop()
		_ = os.RemoveAll(b.envDir())
		_ = b.dns.Clear()
		return Health{}, claimErr(http.StatusConflict, fmt.Errorf("the box became %s while it was being claimed", st))
	}
	reqCopy := req
	reqCopy.Secrets = nil
	reqCopy.Env = nil
	reqCopy.Registry = nil
	reqCopy.TakeoverKey = ""
	b.claim = &reqCopy
	b.wiring = wiring
	b.boxToken = req.BoxToken
	b.secrets = make(map[string]string, len(req.Secrets))
	for k, v := range req.Secrets {
		b.secrets[k] = v
	}
	b.sessions = newSessionStore(key, b.boot.BoxID)
	b.claimedAt = b.now()
	b.lastActive = b.claimedAt
	b.proxies = map[string]http.Handler{}
	_ = b.transitionLocked(EvApplied)
	b.mu.Unlock()
	b.poke()
	log.Printf("[boxd] claimed by tenant=%s scene=%s services=%v external=%q idleMin=%d privateEndpoints=%d envServices=%d", req.TenantID, req.SceneHost, wiring.Names(), req.ExternalBaseURL, req.IdleTimeoutMin, len(req.Endpoints), len(req.Env))
	return b.Health(), nil
}

func (b *Box) Wire(name string, mode ServiceMode) (WiringTable, error) {
	b.mu.Lock()
	w := b.wiring
	b.mu.Unlock()
	if w == nil {
		return WiringTable{}, errNotClaimed
	}
	b.touch()
	return w.Wire(name, mode)
}

// SetWeb marks whether a service is web (has its own scene URL) without changing its routing. See Wiring.SetWeb.
func (b *Box) SetWeb(name string, web bool) (WiringTable, error) {
	b.mu.Lock()
	w := b.wiring
	b.mu.Unlock()
	if w == nil {
		return WiringTable{}, errNotClaimed
	}
	b.touch()
	return w.SetWeb(name, web)
}

// AddSecrets adds secrets to a running box. Otherwise a key obtained after the claim could only be synced in as a file,
// which would stay in /work and is riskier than an environment variable. baseEnv rereads this table every time, so the
// next command sees the new secrets.
func (b *Box) AddSecrets(secrets map[string]string) ([]string, error) {
	for k := range secrets {
		if k == "" || !envNameRe.MatchString(k) {
			return nil, fmt.Errorf("secret name %q is not a valid environment variable name", k)
		}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.secrets == nil {
		b.secrets = map[string]string{}
	}
	for k, v := range secrets {
		b.secrets[k] = v
	}
	names := make([]string, 0, len(b.secrets))
	for k := range b.secrets {
		names = append(names, k)
	}
	sort.Strings(names)
	return names, nil
}

// AddService adds a service declaration to a running box; the name immediately resolves to its own address in the box.
// Address range declarations are accepted only at box start: they forward a whole block of the tenant's private
// network and are set together with the environment.
func (b *Box) AddService(spec ServiceSpec) (WiringTable, error) {
	if rng, _, _ := ParseServiceAddrRange(spec.Name); rng != nil {
		return WiringTable{}, errors.New("address ranges can only be declared when the box starts (sandbox_start services)")
	}
	b.mu.Lock()
	w := b.wiring
	b.mu.Unlock()
	if w == nil {
		return WiringTable{}, errNotClaimed
	}
	table, err := w.Add(spec)
	if err != nil {
		return table, err
	}
	if err := b.dns.SetServices(w.DNS()); err != nil {
		return table, err
	}
	b.touch()
	return table, nil
}

// TakeOver handles sandbox_wire with a port (take-over): when name:port is currently a private endpoint (a link or an
// environment address), it is switched to the service in the box and the name keeps its address (DNS cached by
// programs still connects, now reaching targetPort); connections in progress through that address are dropped, and
// programs reconnect to the copy in the box. When it is not a private endpoint this is the same as AddService.
// It is refused when the name goes through the connector or a link on another port: a name cannot be a service on
// one port and go out on another (DNS would have the name on both sides and connections would silently still go out).
func (b *Box) TakeOver(spec ServiceSpec) (WiringTable, error) {
	if err := validateService("service", spec); err != nil {
		return WiringTable{}, err
	}
	ports := b.private.Has(spec.Name)
	if len(ports) == 0 {
		return b.AddService(spec)
	}
	if !slices.Contains(ports, spec.Port) {
		return WiringTable{}, fmt.Errorf("%s is reached through the connector or a link on port %v; a name cannot be a service in the box on port %d and go out on another", spec.Name, ports, spec.Port)
	}
	b.mu.Lock()
	w := b.wiring
	b.mu.Unlock()
	if w == nil {
		return WiringTable{}, errNotClaimed
	}
	ip, hosts, err := b.private.Detach(spec.Name, spec.Port)
	if err != nil {
		return w.Table(), err
	}
	table, err := w.AddAt(spec, ip)
	if err != nil {
		// The service could not be added: restore the private endpoint (with a new address) and return the detached one to router
		b.router.Release(ip)
		if back, aerr := b.private.Add([]PrivateEndpoint{{Host: spec.Name, Port: spec.Port}}); aerr == nil {
			_ = b.dns.SetPrivate(back)
		} else {
			log.Printf("[boxd] could not put %s:%d back as a private endpoint: %v", spec.Name, spec.Port, aerr)
		}
		return table, err
	}
	// Add the name to the services set first (same address), then remove it from the private set: in between both point to the same address, so the name always resolves
	if err := b.dns.SetServices(w.DNS()); err != nil {
		return table, err
	}
	if err := b.dns.SetPrivate(hosts); err != nil {
		return table, err
	}
	b.touch()
	log.Printf("[boxd] %s:%d taken over by a service in the box: it now reaches port %d, on the same address %s", spec.Name, spec.Port, spec.target(), ip)
	return table, nil
}

var errNotClaimed = errors.New("the box is not claimed yet, so it has no wiring table")

// AddEndpoints adds private endpoints to a running box: on the outgoing side a link is one host:port, where name:port
// reaches another box of the same tenant through control. Existing host:port entries are left alone (retries are
// harmless), with the same checks as at box start: a total limit, and no name shared with a service in the box.
// Returns the status of all private endpoints.
func (b *Box) AddEndpoints(eps []PrivateEndpoint) ([]PrivateEndpointStatus, error) {
	b.mu.Lock()
	w := b.wiring
	b.mu.Unlock()
	if w == nil {
		return nil, errNotClaimed
	}
	all := b.private.Endpoints()
	seen := map[string]bool{}
	for _, e := range all {
		seen[net.JoinHostPort(e.Host, strconv.Itoa(e.Port))] = true
	}
	for _, e := range eps {
		if k := net.JoinHostPort(e.Host, strconv.Itoa(e.Port)); !seen[k] {
			seen[k] = true
			all = append(all, e)
		}
	}
	if err := ValidatePrivateEndpoints(all, w.Specs()); err != nil {
		return nil, err
	}
	hosts, err := b.private.Add(eps)
	if err != nil {
		return nil, err
	}
	if err := b.dns.SetPrivate(hosts); err != nil {
		return nil, err
	}
	b.touch()
	return b.private.Status(), nil
}

// Shutdown is triggered by control's /shutdown or the idle timeout: it finishes the recording, kills background
// commands, tears down the forwarder and DNS, then stays in terminated until control stops the machine.
func (b *Box) Shutdown(reason string) {
	b.mu.Lock()
	if err := b.transitionLocked(EvShutdown); err != nil {
		b.mu.Unlock()
		return
	}
	if b.stopReason == "" {
		b.stopReason = reason
	}
	b.mu.Unlock()
	b.poke()
	log.Printf("[boxd] shutdown: %s", reason)
	b.cleanup()
	b.mu.Lock()
	_ = b.transitionLocked(EvCleaned)
	b.mu.Unlock()
	b.poke()
	b.doneOnce.Do(func() { close(b.done) })
}

// Interrupt handles a spot reclaim: the machine disappears within two minutes. It saves the recording, switches to
// interrupted and heartbeats immediately; everything else keeps running so the agent has a chance to wrap up.
func (b *Box) Interrupt(reason, deadline string) {
	b.mu.Lock()
	if b.interrupted != nil {
		b.mu.Unlock()
		return
	}
	b.interrupted = &Interruption{Reason: reason, At: b.now(), DeadlineAt: deadline}
	_ = b.transitionLocked(EvInterrupt)
	b.mu.Unlock()
	if b.recorder.Status().Active {
		_, _, _ = b.recorder.Stop()
	}
	log.Printf("[boxd] interrupted: %s (deadline %s)", reason, deadline)
	b.poke()
}

func (b *Box) cleanup() {
	if b.recorder.Status().Active {
		_, _, _ = b.recorder.Stop()
	}
	b.procs.KillAll()
	b.mu.Lock()
	w := b.wiring
	s := b.sessions
	b.mu.Unlock()
	if s != nil {
		s.EndAll()
	}
	if w != nil {
		w.Stop()
	}
	b.private.Stop()
	b.links.CloseAll()
	b.router.Reset()
	b.awsCreds.Stop()
	_ = os.RemoveAll(b.envDir())
	if err := b.dns.Clear(); err != nil {
		log.Printf("[boxd] dns clear: %v", err)
	}
}

func (b *Box) Done() <-chan struct{} { return b.done }

// Run starts the API and scene HTTP servers and runs five loops (boot report, heartbeat, spot, idle, screen sampling),
// plus the warm screen stream and the input method focus watcher, until ctx ends.
func (b *Box) Run(ctx context.Context) error {
	// Clear forwarding rules left by the previous boxd (before a restart on the same machine): its forwarder and
	// tunnel entry points are gone, and control reapplies the same config when it re-claims.
	if err := b.deps.NetOps.SetDNAT(nil); err != nil {
		log.Printf("[boxd] clear leftover routing rules: %v", err)
	}
	api := &http.Server{Addr: ":" + strconv.Itoa(b.cfg.APIPort), Handler: b.APIHandler()}
	scene := &http.Server{Addr: ":" + strconv.Itoa(b.cfg.ScenePort), Handler: b.SceneHandler()}
	errCh := make(chan error, 2)
	for _, s := range []*http.Server{api, scene} {
		ln, err := net.Listen("tcp", s.Addr)
		if err != nil {
			return fmt.Errorf("listen %s: %w", s.Addr, err)
		}
		go func(s *http.Server, ln net.Listener) {
			if err := s.Serve(ln); err != nil && err != http.ErrServerClosed {
				errCh <- fmt.Errorf("http %s: %w", s.Addr, err)
			}
		}(s, ln)
	}
	log.Printf("[boxd] id=%s api=:%d scene=:%d instance=%s ip=%s public=%s control=%s", b.boot.BoxID, b.cfg.APIPort, b.cfg.ScenePort, b.ident.InstanceID, b.ident.PrivateIP, b.ident.PublicIP, b.boot.ControlURL)
	go b.reportLoop(ctx)
	go b.heartbeatLoop(ctx)
	go b.spotLoop(ctx)
	go b.idleLoop(ctx)
	go b.screenWatchLoop(ctx)
	go b.deviceWatchLoop(ctx)
	go b.parkWatchLoop(ctx)
	go b.warmScreencast(ctx)
	go b.testers.SweepLoop(ctx)
	go b.watchIME(ctx)
	var err error
	select {
	case <-ctx.Done():
	case err = <-errCh:
	}
	sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = api.Shutdown(sctx)
	_ = scene.Shutdown(sctx)
	return err
}

func (b *Box) reportBody() ReportBody {
	return ReportBody{Identity: b.ident, BoxdVersion: b.cfg.Version, BootedAt: b.bootedAt, APIPort: b.cfg.APIPort, ScenePort: b.cfg.ScenePort, Features: Features}
}

func (b *Box) reportLoop(ctx context.Context) {
	delay := time.Second
	for {
		err := b.ctrl.Report(ctx, b.reportBody())
		if err == nil {
			b.mu.Lock()
			b.reported = true
			_ = b.transitionLocked(EvReported)
			b.mu.Unlock()
			log.Printf("[boxd] reported to control")
			b.poke()
			return
		}
		log.Printf("[boxd] report failed, retry in %s: %v", delay, err)
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
		if delay < 30*time.Second {
			delay *= 2
		}
	}
}

func (b *Box) heartbeatLoop(ctx context.Context) {
	t := time.NewTicker(heartbeatInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-b.notify:
		}
		if err := b.ctrl.Heartbeat(ctx, b.Health()); err != nil {
			log.Printf("[boxd] heartbeat: %v", err)
		}
	}
}

func (b *Box) spotLoop(ctx context.Context) {
	t := time.NewTicker(spotPollInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		a, err := SpotInstanceAction(ctx, b.deps.IMDS)
		if err != nil || a == nil {
			continue
		}
		b.Interrupt("spot "+a.Action, a.Time)
		return
	}
}

func (b *Box) idleLoop(ctx context.Context) {
	t := time.NewTicker(idlePollInterval)
	defer t.Stop()
	last := b.now()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		// A frozen box pauses the whole VM, and after waking the wall clock jumps ahead in one go.
		// Nothing tells the box it was just thawed; this jump is the only signal.
		now := b.now()
		if gap := now.Sub(last); gap > thawGap {
			b.afterThaw(gap)
		}
		last = now
		if b.CheckIdle() {
			return
		}
	}
}

// afterThaw cleans up after a thaw: it closes private connections that broke during the freeze so programs in the box
// reconnect immediately instead of holding a socket that will never get a reply.
func (b *Box) afterThaw(gap time.Duration) {
	// Only connections opened before the freeze are broken: the freeze happened within idlePollInterval after the last
	// tick, and connections opened after the thaw are left alone (the link that woke the box, private endpoints
	// connected right after the thaw).
	before := time.Now().Add(-gap).Add(idlePollInterval)
	dropped := 0
	if b.private != nil {
		dropped = b.private.DropStale(before)
	}
	if b.links != nil {
		dropped += b.links.CloseStale(before)
	}
	log.Printf("[boxd] woke up (paused for %s), closed %d private connections from the freeze", gap.Round(time.Second), dropped)
	b.touch()
}

// CheckIdle runs one idle check: if the box is ready, nobody is taking over, and the idleTimeoutMin set at claim has passed, it shuts the box down.
func (b *Box) CheckIdle() bool {
	b.mu.Lock()
	timeout := 0
	if b.claim != nil {
		timeout = b.claim.IdleTimeoutMin
	}
	idle := b.now().Sub(b.lastActive)
	ready := b.state == StateReady && b.viewers == 0
	b.mu.Unlock()
	// A running command means not idle: a long build makes no tool calls along the way, and going by lastActive alone
	// would shut the box down halfway through, losing /work with it.
	if b.procs != nil && b.procs.Busy() {
		return false
	}
	// Another box connected through link (e.g. its frontend calling this box's API) also means not idle.
	if b.links != nil && b.links.Active() > 0 {
		return false
	}
	if ready && timeout > 0 && idle >= time.Duration(timeout)*time.Minute {
		b.Shutdown(fmt.Sprintf("idle %s over %d min", idle.Round(time.Second), timeout))
		return true
	}
	return false
}

package boxes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/http/httptrace"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/parallel-preview/parallelpreview/drafts"
	"github.com/parallel-preview/parallelpreview/server/ai"
	"github.com/parallel-preview/parallelpreview/server/placement"
)

// service.go — box workflows: sandbox_start's claim or cold start, operations on boxd, stopping, spot interruption, pinned versions, secrets.
// The boxes table is the only source of truth; boxd reports arrive through internal_api.go and also update the table before acting.

const (
	spareClaimAttempts = 3
	coldReadyWait      = 150 * time.Second
	spareReadyWait     = 60 * time.Second
	presignPutTTL      = 15 * time.Minute
	presignGetTTL      = time.Hour
	registryRefresh    = 10 * time.Hour
	// registryReuse: a claim reuses the ECR token the same tenant just got if it has this much validity beyond registryRefresh (tokens last 12 hours, so about 1 hour of reuse).
	registryReuse = time.Hour
	// A claim holds its slot for claimLease and runs at most claimTimeout, so it always ends before the slot expires and no other task re-takes it mid-claim.
	claimLease   = 3 * time.Minute
	claimTimeout = 2 * time.Minute
)

type Service struct {
	store     *Store
	boxd      *BoxdClient
	launcher  BoxLauncher
	registry  ImageRegistry
	artifacts Artifacts
	boxFiles  Artifacts
	signer    *Signer
	cipher    *Cipher
	domain    string
	boxPages  PageAddress
	// domainAliases are other box domain suffixes also accepted (Deps.DomainAliases); boxes opened earlier keep the one they were created with.
	domainAliases []string
	appURL        string
	// filesBaseURL is the start of the short download URLs given to agents (the control's public URL, file_link.go); empty means S3 presigned URLs.
	filesBaseURL string
	// publicAPIURL is the control URL that feedback cards call back: the one registered with third-party consoles (config.PublicAPIURL).
	publicAPIURL string
	now          func() time.Time
	// canStartBox is the credit gate (credits.Ledger.WorkGate): employee means the box was opened by a host-app employee; when the billing provider says no, no new box starts and none is woken.
	// Direct-use boxes are free and pass the gate until direct use starts charging (credits.DirectCharge), then follow the same rule (main's startGate). Called through creditGate.
	canStartBox         func(ctx context.Context, tenantID string, employee bool) (CreditGate, error)
	onTakeoverRequested func(ctx context.Context, b *Box, t *Takeover, takeoverURL string)
	onReviewRequested   func(ctx context.Context, b *Box, r *Review)
	iosDevicesEnabled   bool
	deviceHostPower     DeviceHostPower // wakes device hosts that power off when idle; nil means device hosts are never powered off (no idle power-off)
	microVMOnly         bool
	dockerArch          string
	microvm             *MicroVM
	warm                WarmConfig // which sizes have warm boxes to claim (MICROVM_WARM); the WarmPool on the leader refills them
	freezeAfter         time.Duration
	frozenRetention     time.Duration
	dedicatedIdleStop   time.Duration
	deviceIdleRelease   time.Duration
	backgroundBusy      time.Duration
	urlBusy             time.Duration
	dedicatedURLBusy    time.Duration
	reviewFreezeAfter   time.Duration
	egressIdleRelease   time.Duration
	meterFrozen         FreezeMeter
	meterFrozenDevice   DeviceFreezeMeter
	environments        EnvironmentSource
	oidc                TokenIssuer

	registryMu   sync.Mutex
	registryTime map[string]time.Time

	// wantMu: this task runs only one WakeWantedDevices at a time (see device_wake.go); other tasks are kept apart by ClaimDeviceThaw's row lock.
	wantMu sync.Mutex

	// calls are this task's long calls waiting on a box (spot_rescue.go): cancelled when the box will never answer again.
	calls boxCalls
	// egress is the EC2 address API for fixed egress IPs (egress.go); nil means this control cannot open egress: dedicated boxes.
	egress *egressNet
	// gatewayPools are the per-region egress gateway pools (RegisterGatewayPool); absent means not configured, and a full gateway only logs an ALERT.
	gatewayPools map[string]GatewayChecker

	// designRenderer draws screen drafts (designs.go).
	designRenderer DesignRenderer

	// recordingViews asks the hosted version to capture images of review recordings for the AI (recording_view.go); nil means none, and reports only carry the file URLs.
	recordingViews RecordingViewer
	// recordingViewEvery: how far apart a recording that is still rendering is asked for.
	recordingViewEvery time.Duration

	// ai calls the models of the review twin, the AI testers and the sorting of testers' reports; nil: this server has
	// no model and none of those run.
	ai ai.Client
	// memberOf is Deps.Member.
	memberOf func(ctx context.Context, tenantID string) (string, error)
	// publish moves the points testers are rewarded with (publish.go); nil: points cannot be given.
	publish PublishBackend
	// shortLinks makes the short links given to people (short_links.go); nil means people get the long link itself.
	shortLinks ShortLinks
}

type Deps struct {
	Store     *Store
	Boxd      *BoxdClient
	Launcher  BoxLauncher   // nil: no EC2 cold starts (microVM hosts only)
	Registry  ImageRegistry // nil: boxes do not log in to a tenant registry
	Artifacts Artifacts
	// BoxFiles signs the file URLs a box itself opens (uploads of its screenshots and recordings, build caches,
	// persistent folders, replays) when a box reaches the store at another address than people do. Nil: Artifacts.
	BoxFiles Artifacts
	Signer   *Signer
	Cipher   *Cipher
	Domain   string
	// BoxPages is where people open box pages, when that is not https on the usual port.
	BoxPages PageAddress
	// DomainAliases are other box domain suffixes served by this deployment (BOX_DOMAIN_ALIASES): a box created under one of them keeps using it.
	DomainAliases []string
	AppURL        string
	// FilesBaseURL: download URLs returned by sandbox_get and sandbox_shot are <FilesBaseURL>/v1/files/<token>, without temporary S3 credentials (file_link.go).
	FilesBaseURL string
	// PublicAPIURL: the control URL feedback cards call back from the conversation (PUBLIC_API_URL, see config.PublicAPIURL).
	PublicAPIURL string
	Now          func() time.Time
	CanStartBox  func(ctx context.Context, tenantID string, employee bool) (CreditGate, error)
	// OnTakeoverRequested is called (in its own goroutine) after a new takeover is opened: pushes to the tenant's phone app.
	OnTakeoverRequested func(ctx context.Context, b *Box, t *Takeover, takeoverURL string)
	// OnReviewRequested is called (in its own goroutine) after the agent hands over a version and it is queued for review: pushes to the tenant's phone app.
	OnReviewRequested func(ctx context.Context, b *Box, r *Review)
	// When IOSDevicesEnabled is off, sandbox_device attach ios replies "not available yet" without creating a lease.
	IOSDevicesEnabled bool
	// DeviceHostPower: set when device hosts power off when idle; used to wake the host on attach or when resuming a frozen phone.
	DeviceHostPower DeviceHostPower
	// MicroVMOnly: boxes go on microVM hosts only, never claiming EC2 spares or cold-starting EC2 (BOX_EC2_FALLBACK=false, prod).
	// When nothing fits it returns 503 and records the waiting box (capacity_waits); the host pool's next round adds hosts for the waiting slots.
	MicroVMOnly bool
	// DockerArch: every box is a container on one machine's Docker (package dockerhost) of this CPU architecture, as Go spells it. Such a box has no Docker of its own,
	// no phones and no fixed IP, is deleted when it stops, and no other machine starts when this one is full; the tool texts and errors say so. "": boxes are VMs.
	DockerArch string
	// MicroVM is the second placement (nil means EC2 only); FreezeAfter is how long an idle microVM box waits before freezing, 0 never.
	MicroVM     *MicroVM
	FreezeAfter time.Duration
	// Warm is MICROVM_WARM: which sizes claim a warm box first (ParseWarmConfig). Empty means no warm boxes.
	Warm WarmConfig
	// Idle policy, all applied by the reaper loop: FrozenRetention is how long a frozen box without idleTimeoutMin is kept at most (0 forever);
	// DedicatedIdleStop is how long an idle EC2 box (which cannot freeze) runs before stopping (0 never); DeviceIdleRelease is how long an idle box keeps its device (0 forever).
	FrozenRetention   time.Duration
	DedicatedIdleStop time.Duration
	DeviceIdleRelease time.Duration
	// BackgroundBusy is how long after the last call a background command still counts as the box being busy (0 always).
	BackgroundBusy time.Duration
	// URLBusy is how long requests through the box URL (boxd's idleSec) count as activity after the last call or wake (0 always);
	// DedicatedURLBusy is the same for EC2 boxes (they cannot freeze and stop when it passes, so it is longer).
	URLBusy          time.Duration
	DedicatedURLBusy time.Duration
	// ReviewFreezeAfter: a microVM box with a version waiting for review freezes this long after the handover or last use (whichever is later) if nobody opens it in the app;
	// background commands, URL requests and recordings do not keep it up (0 disables this rule). See reviewFreezeAt.
	ReviewFreezeAfter time.Duration
	// EgressIdleRelease: an account's fixed egress IP not bound to a box for this long is returned to AWS (0 keeps it). See ReleaseIdleEgressIPs.
	EgressIdleRelease time.Duration
	// MeterFrozen meters, inside the freeze transaction, the runtime not yet metered before freezing (usage.Meter.MeterUntilFrozen); on resume the watermark jumps to that moment.
	MeterFrozen FreezeMeter
	// MeterFrozenDevice meters, inside the phone-frozen transaction, the time not yet metered before freezing (usage.Meter.MeterDeviceUntilFrozen).
	MeterFrozenDevice DeviceFreezeMeter
	// Environments are the tenant's environments (envs package); nil means this control does not support sandbox_start { environment }.
	Environments EnvironmentSource
	// OIDC signs box identity tokens that boxes exchange for temporary credentials of the customer's AWS role; nil means this control does not sign.
	OIDC TokenIssuer
	// Addresses is the EC2 API used for fixed egress IPs (allocate and release Elastic IPs, bind them to the egress gateway ENI's private IPs); nil means egress: dedicated is unavailable.
	// EgressProxySecret is the key for issuing egress credentials (EGRESS_PROXY_SECRET); empty means none can be issued (POST /v1/egress-ip/proxy and dedicated boxes return 503).
	// Stage is tagged on allocated Elastic IPs (psbx:stage) so dev and prod in the same AWS account stay apart.
	Addresses         AddressAPI
	Region            string
	EgressRegions     []string
	Stage             string
	EgressProxySecret []byte
	// RecordingViews is the hosted version's billing service (over the cross-account bridge): it captures the review recording's thumbnails and the full-size frames at laser-pointer and click moments (recording_view.go).
	RecordingViews RecordingViewer
	// AI is the model the review twin, the AI testers and the sorting of testers' reports use; nil: none of them run.
	AI ai.Client
	// Member is whose account a tenant's model calls, points and short links are for, "" when the tenant has none
	// (Store.TenantMember); nil: the tenant's own id.
	Member func(ctx context.Context, tenantID string) (string, error)
	// Publish moves the points testers are rewarded with (publish.go); nil: tests give no points.
	Publish PublishBackend
	// ShortLinks makes the short links given to people (the hosted link shortener over the cross-account bridge, short_links.go).
	ShortLinks ShortLinks
}

// CreditGate is the credit gate's result before starting a new box or waking one (main passes it from credits.Ledger.WorkGate): whether it is allowed and, if not, the wording (Message),
// both decided solely by the billing provider's credit check. When not allowed, KeptUntil is the earliest time this account's credit-frozen boxes get reclaimed
// (creditsFrozenRetention after freezing, filled in by Service.creditGate); zero means there are no such boxes.
type CreditGate struct {
	Allowed   bool
	Message   string
	KeptUntil time.Time
}

// noCreditsFallback is the opening used when the billing provider gives no wording (older billing providers).
const noCreditsFallback = "INSUFFICIENT_CREDITS: not enough credits, so no new box can start and frozen boxes cannot be woken."

// NoCreditsMessage explains a refused start or wake for lack of credits (402, returned verbatim to the agent over MCP and REST): the billing provider's wording,
// plus how long the boxes frozen for credits are kept.
func NoCreditsMessage(g CreditGate) string {
	head := g.Message
	if head == "" {
		head = noCreditsFallback
	}
	if !g.KeptUntil.IsZero() {
		return head + " Its boxes frozen for credits keep /work intact until " + g.KeptUntil.UTC().Format(time.RFC3339) +
			" (24 hours after they froze) and are reclaimed then unless credits are added and they are used again."
	}
	return head
}

// creditGate asks the credit gate (canStartBox; allowed if not connected); when refused it adds how long the credit-frozen boxes are kept.
// System work the hosted version does for members (system, not an employee) is always free and never asked.
func (s *Service) creditGate(ctx context.Context, tenantID string, employee, system bool) (CreditGate, error) {
	if s.canStartBox == nil || (system && !employee) {
		return CreditGate{Allowed: true}, nil
	}
	g, err := s.canStartBox(ctx, tenantID, employee)
	if err != nil || g.Allowed {
		return g, err
	}
	g.KeptUntil = s.creditsKeptUntil(ctx, tenantID)
	return g, nil
}

// creditsKeptUntil is the earliest reclaim time (StopsAt) among this account's credit-frozen boxes; zero if there are none or it cannot be read.
func (s *Service) creditsKeptUntil(ctx context.Context, tenantID string) time.Time {
	list, err := s.store.ListByTenant(ctx, tenantID, true)
	if err != nil {
		log.Printf("[boxes] list boxes of %s for the credits message: %v", tenantID, err)
		return time.Time{}
	}
	var earliest time.Time
	for _, b := range list {
		if !creditsFrozen(b) {
			continue
		}
		if at := s.StopsAt(b); !at.IsZero() && (earliest.IsZero() || at.Before(earliest)) {
			earliest = at
		}
	}
	return earliest
}

// TokenIssuer is implemented by the oidc package.
type TokenIssuer interface {
	Mint(ctx context.Context, subject, boxID string) (string, time.Time, error)
	URL() string
}

func NewService(d Deps) *Service {
	if d.Now == nil {
		d.Now = time.Now
	}
	if d.BoxFiles == nil {
		d.BoxFiles = d.Artifacts
	}
	s := &Service{
		store: d.Store, boxd: d.Boxd, launcher: d.Launcher, registry: d.Registry, artifacts: d.Artifacts, boxFiles: d.BoxFiles,
		signer: d.Signer, cipher: d.Cipher, domain: d.Domain, boxPages: d.BoxPages, domainAliases: d.DomainAliases, appURL: d.AppURL, filesBaseURL: strings.TrimRight(d.FilesBaseURL, "/"), publicAPIURL: strings.TrimRight(d.PublicAPIURL, "/"), now: d.Now, canStartBox: d.CanStartBox,
		onTakeoverRequested: d.OnTakeoverRequested, onReviewRequested: d.OnReviewRequested, iosDevicesEnabled: d.IOSDevicesEnabled, deviceHostPower: d.DeviceHostPower, microVMOnly: d.MicroVMOnly, dockerArch: d.DockerArch, microvm: d.MicroVM, warm: d.Warm, freezeAfter: d.FreezeAfter,
		frozenRetention: d.FrozenRetention, dedicatedIdleStop: d.DedicatedIdleStop, deviceIdleRelease: d.DeviceIdleRelease, backgroundBusy: d.BackgroundBusy,
		urlBusy: d.URLBusy, dedicatedURLBusy: d.DedicatedURLBusy, reviewFreezeAfter: d.ReviewFreezeAfter, egressIdleRelease: d.EgressIdleRelease, meterFrozen: d.MeterFrozen, meterFrozenDevice: d.MeterFrozenDevice, environments: d.Environments, oidc: d.OIDC, registryTime: map[string]time.Time{},
		recordingViews: d.RecordingViews, recordingViewEvery: recordingViewAskEvery,
		ai:             d.AI,
		memberOf:       d.Member,
		publish:        d.Publish,
		designRenderer: drafts.New(drafts.DefaultScript(), 1),
		shortLinks:     d.ShortLinks,
	}
	if s.boxd != nil {
		s.boxd.watch = s.watchBoxCall
	}
	if d.Addresses != nil {
		s.egress = newEgressNet(d.Addresses, d.Stage, d.Region, d.EgressRegions, d.EgressProxySecret)
	}
	return s
}

// member is the account a tenant's model calls, points and short links are for.
func (s *Service) member(ctx context.Context, tenantID string) (string, error) {
	if s.memberOf == nil {
		return tenantID, nil
	}
	member, err := s.memberOf(ctx, tenantID)
	if err == nil && member == "" {
		err = userErr(http.StatusConflict, "this account is not linked to a member account")
	}
	return member, err
}

func (s *Service) Store() *Store         { return s.store }
func (s *Service) Signer() *Signer       { return s.signer }
func (s *Service) Boxd() *BoxdClient     { return s.boxd }
func (s *Service) Launcher() BoxLauncher { return s.launcher }
func (s *Service) MicroVM() *MicroVM     { return s.microvm }
func (s *Service) Domain() string        { return s.domain }

// DockerArch is Deps.DockerArch: the CPU architecture of boxes that are containers, "" when they are VMs.
func (s *Service) DockerArch() string {
	if s == nil {
		return ""
	}
	return s.dockerArch
}

// dockerFull is what to do when this machine's Docker has no room for another box (DockerArch).
const dockerFull = "this machine has no room for another box. Close one that is done (sandbox_list shows them, sandbox_stop closes one), or give boxes more of the machine with PARALLELPREVIEW_SLOTS"

// SceneHost and SceneURL are built from the box id and scene key (scene.go); boxd gets the same value at claim time as people do.
func (s *Service) SceneHost(b *Box) string { return SceneHost(b.ID, b.SceneKey, s.boxDomain(b)) }
func (s *Service) SceneURL(b *Box) string  { return s.boxPages.URL(s.SceneHost(b)) }

// serviceURL is the own URL of the box's web service listening on port (ServiceHost); "" if there is none.
func (s *Service) serviceURL(b *Box, port int) string {
	return s.boxPages.URL(ServiceHost(b.ID, b.SceneKey, port, s.boxDomain(b)))
}

// boxDomain is the suffix this box's URLs use: that of the scene host recorded at creation (scene_host), else the current BOX_DOMAIN_SUFFIX.
// After the box domain changes, boxes opened earlier keep the old one: boxd only accepts the suffix it got when claimed,
// and would treat an <id>-<key>-<port> URL on another domain as a different box and return 404; only new boxes use the new domain.
// Only known suffixes (BOX_DOMAIN_SUFFIX or BOX_DOMAIN_ALIASES) are kept; anything else (old data, tests) uses the current suffix.
func (s *Service) boxDomain(b *Box) string {
	if _, d, ok := strings.Cut(strings.ToLower(b.SceneHost), "."); ok && slices.Contains(s.domainAliases, d) {
		return d
	}
	return s.domain
}

// ServiceViews returns each declared service with its own URL, plus webUrl (what a person opens to use it: the first service marked web).
// Only services marked web have URLs: the first service gets the scene URL; others get <id>-<key>-<targetPort> only once the box's boxd reported scene-ports,
// since an older boxd's scene entry ignores Host and would always open the first service. Services not marked web have no URL and are not webUrl.
func (s *Service) ServiceViews(b *Box) ([]ServiceView, string) {
	if b.Services == nil {
		return nil, ""
	}
	ports := slices.Contains(b.BoxdFeatures, FeatureScenePorts)
	views := make([]ServiceView, len(b.Services))
	webURL := ""
	for i, spec := range b.Services {
		views[i] = ServiceView{ServiceSpec: spec, Run: baseRunView(spec)}
		if !spec.Web {
			continue
		}
		switch {
		case i == 0:
			views[i].URL = s.SceneURL(b)
		case ports:
			views[i].URL = s.serviceURL(b, spec.Target())
		}
		if webURL == "" {
			webURL = views[i].URL
		}
	}
	return views, webURL
}

// IdlePolicy is the reaper loop's idle rules; the MCP descriptions quote these numbers (0 means that rule is off).
// Dedicated: whether new boxes can land on EC2 (BOX_EC2_FALLBACK); if not, the EC2 rules are not described, as prod has no such boxes.
type IdlePolicy struct {
	FreezeAfter, FrozenRetention, DedicatedIdleStop, DeviceIdleRelease, BackgroundBusy time.Duration
	URLBusy, DedicatedURLBusy, ReviewFreezeAfter                                       time.Duration
	Dedicated                                                                          bool
}

func (s *Service) IdlePolicy() IdlePolicy {
	if s == nil {
		return IdlePolicy{}
	}
	return IdlePolicy{FreezeAfter: s.freezeAfter, FrozenRetention: s.frozenRetention, DedicatedIdleStop: s.dedicatedIdleStop, DeviceIdleRelease: s.deviceIdleRelease,
		BackgroundBusy: s.backgroundBusy, URLBusy: s.urlBusy, DedicatedURLBusy: s.dedicatedURLBusy, ReviewFreezeAfter: s.reviewFreezeAfter, Dedicated: s.ec2Fallback()}
}

// BoxPageURL is this box's page in the app, where the signed-in tenant can watch the screen and take over at any time.
func (s *Service) BoxPageURL(b *Box) string { return s.appURL + "/box/" + b.ID }

// UserError is an error the tenant caused (invalid input, quota full, wrong box state), returned verbatim over MCP and REST.
type UserError struct {
	Status int
	Msg    string
}

func (e *UserError) Error() string { return e.Msg }

func userErr(status int, format string, a ...any) error {
	return &UserError{Status: status, Msg: fmt.Sprintf(format, a...)}
}

// InterruptedError means the box was reclaimed by spot or its machine vanished: every operation on it returns this so the agent knows to start again.
// RestartHint, as for terminated boxes, gives the parameters to restart with (restartHint): the control already has them.
// WorkSavedAt not nil: /work was saved before the host was reclaimed (spot_rescue.go), and sandbox_get / sandbox_pull of /work return that copy.
type InterruptedError struct {
	BoxID       string
	Reason      string
	RestartHint string
	WorkSavedAt *time.Time
}

func (e *InterruptedError) Error() string {
	msg := fmt.Sprintf("box %s is interrupted (%s): the machine is gone, start a new box and rerun", e.BoxID, e.Reason)
	if e.RestartHint != "" {
		msg = fmt.Sprintf("box %s is interrupted (%s): the machine is gone. %s", e.BoxID, e.Reason, e.RestartHint)
	}
	if e.WorkSavedAt != nil {
		msg += fmt.Sprintf(". Its /work was saved at %s, before the machine went away (without node_modules, caches and files over 64 MiB; changes after that time are lost): "+
			"sandbox_pull or sandbox_get with path /work returns it as work.tar.gz", e.WorkSavedAt.UTC().Format(time.RFC3339))
	}
	return msg
}

// interruptedErr is the error returned for operations on an interrupted box, with the restart parameters.
func interruptedErr(b *Box) *InterruptedError {
	return &InterruptedError{BoxID: b.ID, Reason: b.StatusReason, RestartHint: restartHint(b)}
}

type StartRequest struct {
	Orientation     string
	Services        []ServiceSpec
	ExternalBaseURL string
	SecretNames     []string
	IdleTimeoutMin  int
	Size            Size     // slots the box takes (0.5, 1, 2, 4); one slot is 2 vCPU + 8 GiB; 0 or omitted means 1
	Toolchains      []string // ids of preinstalled toolchains to enable (java-21, android…); empty is the clean default
	Name            string   // name shown to people ("Refund page"); the list uses it as the title; empty falls back to the repo label or id
	ClientName      string   // which agent opened it; carried by the MCP handshake, people need not fill it
	OriginURL       string   // address of the AI side that opened the box (X-Psbx-Origin-Url); Start accepts it via CleanOriginURL, invalid ones count as absent
	Environment     string   // which of the tenant's environments to attach (by name); unchanged services, private addresses and service settings follow it
	Goal            string   // what this box should produce; an agent taking over uses it with the steps already done to continue
	Project         string   // which product line the box belongs to (project.go); empty means unspecified
	EgressID        string
	Egress          string   // egress: "" or "shared" is shared (the host's IP), "dedicated" is the account's fixed IP (egress.go)
	Persist         []string // account persistent folders mounted at /persist/<name> when the box opens (persist.go)
}

// boxNameMax is the name limit; the title is one line, and longer names just get cut.
const boxNameMax = 60

func cleanBoxName(name string) string {
	name = strings.TrimSpace(name)
	name = strings.Map(func(r rune) rune {
		if r == '\n' || r == '\r' || r == '\t' {
			return ' '
		}
		return r
	}, name)
	if len([]rune(name)) > boxNameMax {
		name = string([]rune(name)[:boxNameMax])
	}
	return name
}

// goalMax is the goal limit: a sentence or two saying what to produce, not a spec.
const goalMax = 500

func cleanGoal(goal string) string {
	goal = strings.TrimSpace(goal)
	if len([]rune(goal)) > goalMax {
		goal = string([]rune(goal)[:goalMax])
	}
	return goal
}

// Start is sandbox_start: validate input, check quota, claim a spare first, otherwise cold start; the returned box may not be ready yet (cold start exceeded the wait).
func (s *Service) Start(ctx context.Context, p Principal, req StartRequest) (*Box, error) {
	if req.Orientation == "" {
		if err := s.store.db.QueryRowContext(ctx, `SELECT screen_orientation FROM tenants WHERE id=$1`, p.TenantID).Scan(&req.Orientation); err != nil {
			return nil, err
		}
		if req.Orientation == "" {
			req.Orientation = "portrait"
		}
	}
	if !validOrientation(req.Orientation) {
		return nil, userErr(400, "orientation must be portrait or landscape")
	}
	// Portrait was asked but the box's boxd cannot rotate: claimOnBox falls back to landscape and the response explains it via OrientationNote (not-yet-ready boxes: see orientation in sandbox_status).
	noted := func(b *Box, err error) (*Box, error) {
		if err == nil && b != nil && b.Status == StatusReady && req.Orientation == "portrait" && b.Orientation != "portrait" {
			b.OrientationNote = landscapeFallbackNote
		}
		return b, err
	}

	// Published versions (F2): resolve to version id and image and pick targetPort before validation (port-80 versions get their targetPort here).
	versions, err := s.resolveVersions(ctx, p.TenantID, req.Services)
	if err != nil {
		return nil, err
	}
	req.Services = versions
	if err := ValidateServices(req.Services); err != nil {
		return nil, userErr(400, "%v", err)
	}
	// link (F1): the other side must be a live box of the same tenant; a missing fromPort is filled from its service of the same name and saved in this box's services.
	links, err := s.resolveLinks(ctx, p.TenantID, "", req.Services)
	if err != nil {
		return nil, err
	}
	req.Services = links
	ext, err := ValidateExternalBaseURL(req.ExternalBaseURL)
	if err != nil {
		return nil, userErr(400, "%v", err)
	}
	req.ExternalBaseURL = ext
	if req.IdleTimeoutMin < 0 {
		return nil, userErr(400, "idleTimeoutMin must not be negative")
	}
	if req.IdleTimeoutMin > MaxIdleTimeoutMin {
		req.IdleTimeoutMin = MaxIdleTimeoutMin
	}
	environmentID := ""
	if name := strings.TrimSpace(req.Environment); name != "" {
		if s.environments == nil {
			return nil, userErr(400, "environments are not available on this control plane")
		}
		id, base, err := s.environments.Resolve(ctx, p.TenantID, name)
		if err != nil {
			return nil, err
		}
		environmentID = id
		if req.ExternalBaseURL == "" {
			req.ExternalBaseURL = base
		}
	}
	req.Size = req.Size.OrOne()
	if !ValidSize(req.Size) {
		return nil, userErr(400, "size must be one of %s; 4 is the largest (one unit is 2 vCPU and 8 GiB; 0.5 is 1 vCPU and 2 GiB)", sizesText())
	}
	if err := ValidateSecretNames(req.SecretNames); err != nil {
		return nil, userErr(400, "%v", err)
	}
	if req.Services == nil {
		req.Services = []ServiceSpec{}
	}
	if req.SecretNames == nil {
		req.SecretNames = []string{}
	}
	if req.Toolchains == nil {
		req.Toolchains = []string{} // the toolchains column is NOT NULL; nil through pq.Array becomes NULL and violates it
	}
	if len(req.SecretNames) > 0 {
		have, err := s.store.GetSecrets(ctx, p.TenantID, req.SecretNames)
		if err != nil {
			return nil, err
		}
		var missing []string
		for _, n := range req.SecretNames {
			if _, ok := have[n]; !ok {
				missing = append(missing, n)
			}
		}
		if len(missing) > 0 {
			return nil, s.missingSecretsError(ctx, p.TenantID, missing)
		}
	}
	egress, err := CleanEgress(req.Egress)
	if err != nil {
		return nil, userErr(400, "%v", err)
	}
	persist, err := CleanPersist(req.Persist)
	if err != nil {
		return nil, userErr(400, "%v", err)
	}
	// A persistent folder goes to one box at a time: check before opening, rather than let a half-opened box collide with it
	if err := s.checkPersistFree(ctx, p.TenantID, persist); err != nil {
		return nil, err
	}
	gate, err := s.creditGate(ctx, p.TenantID, p.Employee, p.System)
	if err != nil {
		return nil, err
	}
	if !gate.Allowed {
		return nil, userErr(402, "%s", NoCreditsMessage(gate))
	}
	// attach the account's fixed IP to a gateway first (all boxes of an account can use it); an account without one is refused here
	if egress == EgressDedicated {
		if err := s.prepareEgress(ctx, p.TenantID, normalizedEgressID(req.EgressID)); err != nil {
			return nil, err
		}
	}
	project, err := s.store.projectSpelling(ctx, p.TenantID, cleanProject(req.Project))
	if err != nil {
		return nil, err
	}

	params := ClaimParams{TenantID: p.TenantID, Services: req.Services, ExternalBaseURL: req.ExternalBaseURL, SecretNames: req.SecretNames, IdleTimeoutMin: req.IdleTimeoutMin, Size: req.Size, Toolchains: req.Toolchains, Name: cleanBoxName(req.Name), ClientName: cleanBoxName(req.ClientName), OriginURL: CleanOriginURL(req.OriginURL), EnvironmentID: environmentID,
		Orientation: req.Orientation, Goal: cleanGoal(req.Goal), Project: project, AgentID: AgentIDFrom(ctx), Employee: p.Employee, System: p.System, RequiredFeatures: requiredBoxFeatures(req.Services, req.Orientation),
		Egress: egress, EgressID: normalizedEgressID(req.EgressID), Persist: persist}
	if egress == EgressDedicated {
		e, err := s.TenantEgressResource(ctx, p.TenantID, normalizedEgressID(req.EgressID))
		if err != nil {
			return nil, err
		}
		if e == nil {
			return nil, userErr(409, "the selected fixed IP is unavailable")
		}
		params.EgressAllocationID = e.AllocationID
	}
	if egress == EgressDedicated {
		params.egressTries = &egressTries{}
	}
	// Started: drop the wait recorded when this request did not fit, so the host pool stops adding hosts for it
	placed := func(b *Box, err error) (*Box, error) {
		if err == nil {
			if cerr := s.store.ClearWait(ctx, startWaitKey(params)); cerr != nil {
				log.Printf("[boxes] clear the wait of a started box: %v", cerr)
			}
		}
		return noted(b, err)
	}
	// Warm boxes: claim one first if this size is kept warm (the claim is only the table write and sending config into the box, no restore wait). Otherwise an EC2 spare or a cold start.
	if b, err, handled := s.startWarm(ctx, params); handled {
		return placed(b, err)
	}
	if s.launcher != nil {
		params.ImageID = s.launcher.ImageID()
	}
	// Spares are fixed-size EC2, so only size-1 boxes can claim them; larger ones cold start directly. With microVM only (MicroVMOnly) never claim;
	// a fixed egress needs the microVM host's hostd to attach the gateway, so EC2 boxes are not claimed
	for range spareClaimAttempts {
		if req.Size != SizeOne || s.microVMOnly || params.Egress == EgressDedicated {
			break
		}
		params.BoxToken = NewBoxToken()
		b, err := s.store.ClaimSpare(ctx, params)
		if errors.Is(err, ErrNotFound) {
			break
		}
		if err != nil {
			return nil, err
		}
		// Spares opened before migration 048 have no key: add one at claim so the tenant's scene URL stays unguessable
		if b.SceneKey == "" {
			key := NewSceneKey()
			if err := s.store.SetSceneKey(ctx, b.ID, key, SceneHost(b.ID, key, s.domain)); err != nil {
				return nil, err
			}
			b.SceneKey, b.SceneHost = key, SceneHost(b.ID, key, s.domain)
		}
		if err := s.claimOnBox(ctx, b); err != nil {
			if errors.Is(err, errClaimSuperseded) {
				continue
			}
			var re *boxResourceError
			if errors.As(err, &re) {
				s.retire(ctx, b, "claim failed: "+err.Error())
				return nil, resourceUserErr(re)
			}
			var fe *BoxdFeatureError
			if errors.As(err, &fe) {
				if rerr := s.store.Release(ctx, b.ID, s.signer.BootToken(b.ID)); rerr != nil {
					log.Printf("[boxes] release %s after claim failure: %v", b.ID, rerr)
				}
				return nil, userErr(409, "%v", err)
			}
			var be *BoxdError
			if errors.As(err, &be) && be.Status >= 400 && be.Status < 500 {
				if rerr := s.store.Release(ctx, b.ID, s.signer.BootToken(b.ID)); rerr != nil {
					log.Printf("[boxes] release %s after claim failure: %v", b.ID, rerr)
				}
				return nil, userErr(400, "box rejected the configuration: %s", be.Message)
			}
			log.Printf("[boxes] spare %s unusable at claim, retiring it: %v", b.ID, err)
			s.retire(ctx, b, "claim failed: "+err.Error())
			continue
		}
		return placed(s.waitReady(ctx, b.ID, spareReadyWait))
	}
	return placed(s.startCold(ctx, p, params))
}

func (s *Service) startCold(ctx context.Context, p Principal, params ClaimParams) (*Box, error) {
	if s.microvm != nil && s.microvm.HasCapacity(ctx, params.Size, requiredHostFeatures(params.Egress)...) {
		b, err := s.startSnapshot(ctx, p, params)
		capacity := errors.Is(err, placement.ErrNoCapacity) || errors.Is(err, placement.ErrGoldenNotReady)
		switch {
		case err == nil:
			return b, nil
		case capacity && s.ec2Fallback() && params.Egress != EgressDedicated:
			log.Printf("[boxes] microvm has no capacity right now (%v); cold starting a machine instead", err)
		case capacity && len(params.excludedHosts()) > 0:
			// Every remaining host with room is one this fixed egress already failed to connect on: return that failure, not lack of room
			return nil, params.egressTries.failure()
		case capacity:
			return nil, s.noCapacity(ctx, startWaitKey(params), params.Size, requiredHostFeatures(params.Egress), err)
		default:
			return nil, err
		}
	} else if !s.ec2Fallback() || params.Egress == EgressDedicated {
		cause := errors.New("no ready host has room")
		if s.microvm == nil {
			cause = errors.New("microVM placement is not configured")
		}
		return nil, s.noCapacity(ctx, startWaitKey(params), params.Size, requiredHostFeatures(params.Egress), cause)
	}
	if s.launcher == nil {
		return nil, userErr(503, "no spare box is available and cold start is not configured on this control plane")
	}
	id, key := NewBoxID(), NewSceneKey()
	b := &Box{
		ID: id, TenantID: p.TenantID, Status: StatusClaimed, StartedFrom: StartedFromCold, Lifecycle: LifecycleSpot,
		SceneKey: key, SceneHost: SceneHost(id, key, s.domain), BoxToken: NewBoxToken(), Services: params.Services, ExternalBaseURL: params.ExternalBaseURL,
		SecretNames: params.SecretNames, Toolchains: params.Toolchains, IdleTimeoutMin: params.IdleTimeoutMin, Size: params.Size, Name: params.Name, ClientName: params.ClientName, OriginURL: params.OriginURL,
		EnvironmentID: params.EnvironmentID, Goal: params.Goal, Project: params.Project, AgentID: params.AgentID, Orientation: params.Orientation, Employee: params.Employee, System: params.System,
		Egress: params.Egress, EgressID: params.EgressID, EgressAllocationID: params.EgressAllocationID, Persist: params.Persist,
	}
	if err := s.store.InsertCold(ctx, b); err != nil {
		return nil, err
	}
	launched, err := s.launcher.Launch(ctx, id, params.Size)
	if err != nil {
		if _, terr := s.store.Transition(ctx, id, EvStop, "launch failed: "+err.Error()); terr == nil {
			_, _ = s.store.Transition(ctx, id, EvTerminated, "")
		}
		return nil, userErr(503, "could not start a machine: %v", err)
	}
	if err := s.store.SetInstance(ctx, id, launched.InstanceID, launched.InstanceType, launched.AvailabilityZone, launched.PrivateIP, launched.Lifecycle, launched.ImageID); err != nil {
		return nil, err
	}
	log.Printf("[boxes] cold start box=%s tenant=%s instance=%s type=%s lifecycle=%s", id, p.TenantID, launched.InstanceID, launched.InstanceType, launched.Lifecycle)
	return s.waitReady(ctx, id, coldReadyWait)
}

// ec2Fallback: whether to open EC2 when microVM has no room. Prod sets BOX_EC2_FALLBACK=false (MicroVMOnly) to forbid it: EC2 boxes cannot freeze,
// and keep billing minute by minute while idle.
func (s *Service) ec2Fallback() bool { return s.launcher != nil && !s.microVMOnly }

// CapacityRetryWait is how long the agent is told to wait before starting again when nothing fits. Measured on prod: a new host from the pool takes about 3.5–4 minutes from boot until a size-1 box fits,
// and the pool checks demand once a minute; after an image change, existing hosts take about 3 minutes to rebuild golden snapshots. Those are built smallest first, so size 4 takes a little longer.
const CapacityRetryWait = "about 5 minutes"

// GoldenRetryWait is how long the agent is told to wait while hosts switch to a new image (rebuilding golden snapshots): about 3 minutes measured, a little longer for size 4.
const GoldenRetryWait = "about 3 minutes"

// noCapacity: no microVM host has room and EC2 fallback is off. Record this box as waiting (capacity_waits, keyed by startWaitKey: size and the host
// features it needs) so the pool's next round adds hosts for the waiting slots; repeated retries of the same box update the same row. Returns 503 saying what it waits for and when to retry.
// Hosts that have room but are switching to a new image (ErrGoldenNotReady) are reported apart from truly having no room,
// so the agent can tell whether it is waiting for a new host to boot or for the image to be ready.
// Host features the box needs (fixed egress) are reported from the hosts' state (capacityGap): if no host can do it, it does not say "every host is full"; if hosts started from the
// current host AMI cannot do it either, the pool does not add hosts, so it says none is starting and retrying is useless, and it is not a waitable error (sandbox_start's waitForCapacitySec does not wait for it).
// Hosts only switching images (golden snapshots not ready) have room within minutes, so no wait is recorded: new hosts must build golden snapshots too and would not be faster.
func (s *Service) noCapacity(ctx context.Context, key string, size Size, features []string, cause error) error {
	if s.dockerArch != "" {
		return &StartWaitError{Kind: WaitForAnother, UserError: &UserError{Status: 503, Msg: "no box capacity right now: " + dockerFull + ". No box was created by this call."}}
	}
	if !errors.Is(cause, placement.ErrGoldenNotReady) {
		if err := s.store.RecordWait(ctx, key, size, features...); err != nil {
			log.Printf("[boxes] record a size-%s box waiting for room: %v", size, err)
		}
	}
	needs := ""
	if len(features) > 0 {
		needs = " that needs " + strings.Join(features, "+")
	}
	log.Printf("[boxes] no microVM room for a size-%s box%s (%v); EC2 fallback is off, asked the host pool for more", size, needs, cause)
	if errors.Is(cause, placement.ErrGoldenNotReady) {
		return &StartWaitError{Kind: WaitImage, UserError: &UserError{Status: 503, Msg: fmt.Sprintf("no box capacity right now: the hosts are switching to a new box image, which takes %s. Try sandbox_start again in %s; a box of size 4 can take a few minutes longer. No box was created by this call.", GoldenRetryWait, GoldenRetryWait)}}
	}
	gap := capacityGap{capable: true}
	if s.microvm != nil {
		gap = s.microvm.featureGap(ctx, features)
	}
	switch note, unsupported := gap.say(features); {
	case unsupported:
		return userErr(503, "no box capacity right now: %s. No box was created by this call.", note)
	case note != "":
		kind := WaitCapacity
		if !gap.capable {
			kind = WaitFeature
		}
		return &StartWaitError{Kind: kind, UserError: &UserError{Status: 503, Msg: fmt.Sprintf("no box capacity right now: %s. Try sandbox_start again in %s; a box of size 4 can take a few minutes longer. No box was created by this call.", note, CapacityRetryWait)}}
	}
	return &StartWaitError{Kind: WaitCapacity, UserError: &UserError{Status: 503, Msg: fmt.Sprintf("no box capacity right now: every host is full and more is being started. Try sandbox_start again in %s; a box of size 4 can take a few minutes longer. No box was created by this call.", CapacityRetryWait)}}
}

// wakeNoRoom: a frozen or archived box does not fit right now (state is frozen or archived, verb is resume or restore). Record it as waiting (keyed by box id,
// with size and the host features it needs) so the pool's next round adds hosts; the wake page says what it waits for: a capable new host is starting (or building golden snapshots of this size),
// the need was just recorded and the pool starts one next round, or hosts started from the current host AMI cannot do it and none is starting (WakeNoCapableHost).
func (s *Service) wakeNoRoom(ctx context.Context, b *Box, features []string, state, verb string) error {
	if s.dockerArch != "" {
		return &ThawWaitError{Reason: WakeNoRoom, UserError: &UserError{Status: 503, Msg: fmt.Sprintf("box %s is %s: %s.", b.ID, state, dockerFull)}}
	}
	if err := s.store.RecordWait(ctx, b.ID, b.Size, features...); err != nil {
		log.Printf("[boxes] record box %s waiting for room: %v", b.ID, err)
	}
	gap := capacityGap{capable: true}
	if s.microvm != nil {
		gap = s.microvm.featureGap(ctx, features)
	}
	note, unsupported := gap.say(features)
	if unsupported {
		return &ThawWaitError{Reason: WakeNoCapableHost, UserError: &UserError{Status: 503,
			Msg: fmt.Sprintf("box %s is %s and no host can %s it right now: %s.", b.ID, state, verb, note)}}
	}
	reason := WakeNoRoom
	if starting, err := s.store.HostStarting(ctx, b.Size, features...); err != nil {
		log.Printf("[boxes] look for a starting host for a size-%s box: %v", b.Size, err)
	} else if starting {
		reason = WakeHostStarting
	}
	msg := fmt.Sprintf("box %s is %s and no host has room to %s it right now; more capacity is being started. Try again in %s.", b.ID, state, verb, CapacityRetryWait)
	if note != "" {
		msg = fmt.Sprintf("box %s is %s and no host has room to %s it right now: %s. Try again in %s.", b.ID, state, verb, note, CapacityRetryWait)
	}
	return &ThawWaitError{Reason: reason, UserError: &UserError{Status: 503, Msg: msg}}
}

// StartWaitError is a sandbox_start that cannot open now but will after a while: every host is full (more being added), hosts are switching to a new image,
// or no host can do what the box needs (capable ones are starting). REST returns it as the UserError (503); MCP's sandbox_start with waitForCapacitySec
// uses Kind to decide whether to wait and retry on the server, so the agent need not time it and call again.
type StartWaitError struct {
	*UserError
	Kind string
}

const (
	WaitCapacity = "capacity" // every host is full; the host pool is adding more
	WaitImage    = "image"    // hosts are switching to a new image (rebuilding golden snapshots)
	WaitFeature  = "feature"  // no ready host can do what the box needs (fixed egress); the pool is starting capable ones
	// WaitForAnother: the one machine boxes run on is full; there is room once another box stops
	WaitForAnother = "another"
)

func (e *StartWaitError) Unwrap() error { return e.UserError }

// startSnapshot opens a slot from a golden snapshot (startSnapshotOnce); when the claim fails because the fixed egress cannot connect on that host (status_reason carries egressHostReason),
// it tries another host, up to egressHostAttempts hosts per start.
func (s *Service) startSnapshot(ctx context.Context, p Principal, params ClaimParams) (*Box, error) {
	for {
		b, err := s.startSnapshotOnce(ctx, p, params)
		if err == nil || params.egressTries == nil || b == nil || b.Status != StatusTerminated || !strings.Contains(b.StatusReason, egressHostReason) {
			return b, err
		}
		host, _, _ := strings.Cut(b.PlacementRef, "/")
		if !params.egressTries.retry(host, errors.New(b.StatusReason)) {
			return nil, params.egressTries.failure()
		}
		log.Printf("[egress] box %s could not connect the dedicated egress IP on host %s; starting another box on a different host", b.ID, host)
	}
}

// startSnapshotOnce opens a slot on a microVM host from a golden snapshot: write the table first; hostd returns the endpoint only once boxd /health answers, and the claim follows the endpoint write.
// boxd may report before hostd returns (the report only records identity, not the endpoint, so it cannot be claimed yet), so a box that already reported is claimed here once the endpoint is written;
// one that has not reported yet is claimed when it reports.
func (s *Service) startSnapshotOnce(ctx context.Context, p Principal, params ClaimParams) (*Box, error) {
	id, key := NewBoxID(), NewSceneKey()
	b := &Box{
		ID: id, TenantID: p.TenantID, Status: StatusClaimed, StartedFrom: StartedFromSnapshot, Lifecycle: LifecycleSpot, PlacementKind: PlacementMicroVM,
		SceneKey: key, SceneHost: SceneHost(id, key, s.domain), BoxToken: NewBoxToken(), Services: params.Services, ExternalBaseURL: params.ExternalBaseURL,
		SecretNames: params.SecretNames, Toolchains: params.Toolchains, IdleTimeoutMin: params.IdleTimeoutMin, Size: params.Size, Name: params.Name, ClientName: params.ClientName, OriginURL: params.OriginURL,
		EnvironmentID: params.EnvironmentID, Goal: params.Goal, Project: params.Project, AgentID: params.AgentID, Orientation: params.Orientation, Employee: params.Employee, System: params.System,
		ImageID: s.microvm.ImageID(), // the box was opened from this image's golden snapshot: sandbox_status returns this imageId, so checking an image change needs no file read in the box
		Egress:  params.Egress, EgressID: params.EgressID, EgressAllocationID: params.EgressAllocationID, Persist: params.Persist,
	}
	if err := s.store.InsertCold(ctx, b); err != nil {
		return nil, err
	}
	row, err := s.microvm.Provision(ctx, b, params.excludedHosts())
	if err != nil {
		// No host has room: the box never opened, so delete its row rather than leave a failed box id in sandbox_list and the app.
		// Only if it cannot be deleted (another table already references it) is it marked ended.
		capacity := errors.Is(err, placement.ErrNoCapacity) || errors.Is(err, placement.ErrGoldenNotReady)
		if !capacity || s.store.DeleteUnplaced(ctx, id) != nil {
			if _, terr := s.store.Transition(ctx, id, EvStop, "microvm provision failed: "+err.Error()); terr == nil {
				_, _ = s.store.Transition(ctx, id, EvTerminated, "")
			}
		}
		if capacity {
			return nil, err
		}
		return nil, userErr(503, "could not start a microVM: %v", err)
	}
	if err := s.store.SetPlacement(ctx, id, row); err != nil {
		return nil, err
	}
	fresh, err := s.store.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if fresh.Reported() && fresh.ReadyAt == nil {
		s.ClaimReported(fresh)
	}
	log.Printf("[boxes] snapshot start box=%s tenant=%s at %s (%s:%d)", id, p.TenantID, row.Ref, row.IP, row.BoxdPort)
	return s.waitReady(ctx, id, spareReadyWait)
}

// terminatePlacement stops a box by placement kind: microVM asks hostd to free the slot, EC2 terminates the machine.
func (s *Service) terminatePlacement(ctx context.Context, b *Box) error {
	if b.PlacementKind == PlacementMicroVM {
		if s.microvm == nil {
			return errors.New("microvm placement is not configured on this control plane")
		}
		return s.microvm.Terminate(ctx, b)
	}
	if s.launcher != nil && b.InstanceID != "" {
		return s.launcher.Terminate(ctx, b.InstanceID)
	}
	return nil
}

// Freeze freezes a microVM box: hostd saves a snapshot and kills Firecracker, status frozen; not while someone is taking over or recording.
// It freezes regardless of idle time; idle freezing goes through freezeIdle, and freezing for lack of credits through SuspendChargedBoxes.
func (s *Service) Freeze(ctx context.Context, b *Box) error {
	return s.freeze(ctx, b, time.Time{}, freezeIdleReason, false)
}

// freezeIdleReason is the reason recorded on the box (status_reason) for an ordinary freeze.
const freezeIdleReason = "idle"

// CreditsFrozenReason is recorded on boxes frozen because the billing provider says credits ran out (status_reason; boxes opened by host-app work, and direct-use boxes after direct use
// started charging): the reaper counts creditsFrozenRetention from the moment of freezing (creditsFrozen). After a wake, a later idle freeze switches back to freezeIdleReason.
const CreditsFrozenReason = "credits exhausted"

// creditsFrozenRetention is how long a credit-frozen box is kept from the moment it froze: the same 24 hours as when credits run out, counted from freezing.
const creditsFrozenRetention = 24 * time.Hour

// creditsFrozen reports a box frozen for credits and not yet woken (only SuspendChargedBoxes records this reason).
func creditsFrozen(b *Box) bool {
	return b.Status == StatusFrozen && b.StatusReason == CreditsFrozenReason && b.FrozenAt != nil
}

// errFreezeSkipped: a call came in after the freeze was decided (or the box is no longer ready, or someone else is freezing it); no freeze this round.
var errFreezeSkipped = errors.New("box was used or changed after the freeze was decided; not freezing it this round")

// freezingTTL is the longest BeginFreeze holds its mark, for the cover shot and saving the folders, and again from CommitFreeze for hostd's snapshot (usually a dozen or so seconds);
// if the control dies mid-freeze, calls resume after this.
var freezingTTL = 5 * time.Minute

// freezeIdle is the reaper's idle freeze: only freeze when no call arrived after idleBefore (Store.BeginFreeze checks it on the same row),
// otherwise a call arriving after the reaper read the list but before the freeze finished would be sent to a box mid-snapshot and get 409 "frozen while this call was running".
func (s *Service) freezeIdle(ctx context.Context, b *Box, idleBefore time.Time) error {
	return s.freeze(ctx, b, idleBefore, freezeIdleReason, false)
}

// freeze goes in two steps. First, with the box still running, its poster is taken and its persistent folders are saved, which takes minutes for a big folder: an idle freeze is called off
// by whoever needs the box meanwhile (awake), who then gets the box as it was (resumeAfterSave). Then CommitFreeze, and hostd pauses the machine and saves its memory:
// nothing may reach the box in that step, so callers wait for it and thaw the box. A freeze that is not for being idle (stopping the box, credits used up) is never called off.
// diskOnly keeps only the data disk on the host, not the memory (HostdClient.Freeze); for boxes that will boot from that disk again.
func (s *Service) freeze(ctx context.Context, b *Box, idleBefore time.Time, reason string, diskOnly bool) error {
	if b.PlacementKind != PlacementMicroVM || s.microvm == nil {
		return userErr(409, "box %s is not a microVM box", b.ID)
	}
	if b.Status != StatusReady {
		return userErr(409, "box %s is %s; only ready boxes freeze", b.ID, b.Status)
	}
	canCallOff := reason == freezeIdleReason
	ok, err := s.store.BeginFreeze(ctx, b.ID, idleBefore, freezingTTL, canCallOff)
	if err != nil {
		return err
	}
	if !ok {
		return errFreezeSkipped
	}
	// Once the mark is held, finish: a caller disconnecting must not stop it halfway (cancelled mid-way on the host, the box stays Paused and never answers). Each step at most as long as the mark.
	base := context.WithoutCancel(ctx)
	saveRound, frozen := "", false
	defer func() {
		if frozen {
			return
		}
		if saveRound != "" {
			s.resumeAfterSave(base, b, saveRound)
		}
		if err := s.store.EndFreeze(base, b.ID); err != nil {
			log.Printf("[boxes] release freeze claim of %s: %v", b.ID, err)
		}
	}()
	ctx, cancel := context.WithTimeout(base, freezingTTL)
	defer cancel()
	if canCallOff {
		s.cancelWhenCalledOff(ctx, b.ID, cancel)
	}
	// Keep a frame before freezing: a frozen box has no stream, so the list and box page would be blank
	// and people could not tell what the box was doing. If the shot fails, so be it; it must not stop the freeze.
	// Nothing on screen (boxes running builds or tests): no shot, as it would only be a black desktop and a cursor; the previous one is cleared too so a stale one is not shown.
	// A box with phones attached freezes its phones first (once detached the screen is empty): the poster is neither cleared nor taken (a shot before freezing phones resets boxd's idle, see parkIdleDevices),
	// and after freezing the table records the screen as in use, since the phones reattach on wake and the screen comes back. Clearing the poster and reporting no screen would make the app treat
	// that phone's handed-over version as "phone offline", neither letting people in nor waking it.
	phones := false
	if frozen, err := s.store.ListFrozenDevicesForBox(ctx, b.ID); err == nil {
		phones = len(frozen) > 0
	}
	switch {
	case b.ScreenInUse:
		s.keepPoster(ctx, b)
	case phones:
	case b.PosterKey != "":
		s.clearPoster(ctx, b)
	}
	// Save persistent folders before freezing: if the frozen box is later reclaimed by idle rules or its host is lost, this copy is what remains. Unchanged ones are not uploaded and no process is stopped;
	// changed ones first have the processes holding their files exit before saving (browser databases and LevelDB corrupt if copied file by file while open); they restart themselves after waking if needed.
	// Save what the database has attached (including later REST attaches), not the caller's b.Persist. A box that does not answer is frozen without saving: waiting would use up the freeze time.
	if s.canSavePersist(ctx, b) {
		saveRound = NewID()
		s.savePersistAll(ctx, b, persistSaveMode{quiesce: true, ifChanged: true, round: saveRound})
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		// A failure, not a skip: after a few in a row the reaper waits before it stops the box's programs for another try (freezeFailed)
		return fmt.Errorf("saving the folders of box %s did not finish within %s", b.ID, freezingTTL)
	}
	cancel()
	ctx, cancel = context.WithTimeout(base, freezingTTL)
	defer cancel()
	// Not frozen if someone called it off, or stopped it while it saved (a stop begun before the lock was taken, not waiting for this freeze): the stopping side finishes it; frozen, the save they queued
	// in the box would never answer, and they would wait until persistStopLimit
	ok, err = s.store.CommitFreeze(ctx, b.ID, freezingTTL)
	if err != nil {
		return err
	}
	if !ok {
		log.Printf("[boxes] box %s not frozen: it was needed, or stopped, while its folders were being saved", b.ID)
		return errFreezeSkipped
	}
	if err := s.microvm.Freeze(ctx, b, diskOnly); err != nil {
		return err
	}
	// No heartbeats once frozen, so what is written here stays until it wakes
	if phones && !b.ScreenInUse {
		if err := s.store.SetScreenInUse(ctx, b.ID, true); err != nil {
			log.Printf("[boxes] box %s frozen with its phones: mark its screen: %v", b.ID, err)
		}
	}
	if _, err = s.store.Freeze(ctx, b.ID, reason, s.meterFrozen); err != nil {
		log.Printf("[boxes] box %s frozen on its host but not recorded as frozen: %v", b.ID, err)
		return err
	}
	frozen = true
	// Mark the caller's copy frozen too: the reaper's same round retries resuming phones from the same list (retryFrozenDevices), and reading ready would resume the phones just frozen
	// which then cannot attach to the frozen box and get reclaimed, leaving a handed-over version showing only "phone offline".
	b.Status = StatusFrozen
	log.Printf("[boxes] box %s frozen", b.ID)
	return nil
}

// cancelWhenCalledOff calls cancel once someone calls off the freeze holding this box (Store.CallOffFreeze, maybe on another control task); it looks until ctx ends.
func (s *Service) cancelWhenCalledOff(ctx context.Context, id string, cancel context.CancelFunc) {
	tick := time.NewTicker(freezingPollEvery)
	go func() {
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			}
			if off, err := s.store.FreezeCalledOff(ctx, id); err == nil && off {
				cancel()
				return
			}
		}
	}()
}

// keepPoster takes a shot and keeps it as the box's poster. The app only shows the latest: after recording the new one, delete the previous,
// or every freeze adds another image counted against the user's storage. Only boxes.poster_key references posters, so nothing else reads old ones.
func (s *Service) keepPoster(ctx context.Context, b *Box) {
	pctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	png, _, err := s.boxd.Shot(pctx, b, b.BoxToken, "screen", "", 0, 0, false)
	if err != nil || len(png) == 0 {
		return
	}
	key := ArtifactKey(b.TenantID, b.ID, "poster", NewID()+".png")
	if err := s.artifacts.Put(pctx, key, "image/png", png); err != nil {
		log.Printf("[boxes] box %s save poster: %v", b.ID, err)
		return
	}
	old, err := s.store.SetPoster(pctx, b.ID, key)
	if err != nil {
		log.Printf("[boxes] box %s record poster: %v", b.ID, err)
		_ = s.artifacts.Delete(pctx, key)
		return
	}
	s.dropOldPoster(pctx, b.ID, old, key)
	b.PosterKey = key
}

// clearPoster handles an empty screen before freezing: clear the table's poster and delete the image.
func (s *Service) clearPoster(ctx context.Context, b *Box) {
	old, err := s.store.SetPoster(ctx, b.ID, "")
	if err != nil {
		log.Printf("[boxes] box %s clear poster: %v", b.ID, err)
		return
	}
	s.dropOldPoster(ctx, b.ID, old, "")
	b.PosterKey = ""
}

// dropOldPoster deletes the replaced poster. Only under this box's own poster prefix, and not when it is the same key as the new one.
func (s *Service) dropOldPoster(ctx context.Context, boxID, old, current string) {
	if old == "" || old == current || !strings.Contains(old, "/boxes/"+boxID+"/poster/") {
		return
	}
	if err := s.artifacts.Delete(ctx, old); err != nil {
		log.Printf("[boxes] box %s delete old poster: %v", boxID, err)
	}
}

// PosterURL returns the download URL of the box's poster; empty when there is none or the screen was empty before freezing (the poster would only be a black desktop).
func (s *Service) PosterURL(ctx context.Context, b *Box) string {
	if b.PosterKey == "" || !b.ScreenInUse {
		return ""
	}
	url, err := s.artifacts.PresignGet(ctx, b.PosterKey, presignGetTTL)
	if err != nil {
		return ""
	}
	return url
}

// thawClaimTTL: the longest a resume runs (a host move exports and downloads); if the control dies mid-way the mark releases itself after this.
const thawClaimTTL = 20 * time.Minute

// thawWaitEvery: while another request resumes the same box, how often to check whether it is done.
var thawWaitEvery = time.Second

// Thaw resumes a frozen box and returns its new state; every tenant operation that meets frozen goes through here first.
// Only one resume of a box runs at a time (across control tasks): later ones wait for the first and take its result; if the first fails, a later one takes over and retries.
func (s *Service) Thaw(ctx context.Context, b *Box) (*Box, error) {
	if b.Status != StatusFrozen {
		return b, nil
	}
	if s.microvm == nil {
		return nil, errors.New("microvm placement is not configured on this control plane")
	}
	for {
		claimed, err := s.store.ClaimThaw(ctx, b.ID, thawClaimTTL)
		if err != nil {
			return nil, err
		}
		if claimed {
			break
		}
		cur, err := s.store.Get(ctx, b.ID)
		if err != nil {
			return nil, err
		}
		// stopping: whoever holds it is archiving it (rescueThaw, reaper.reclaimFrozen); how that ends decides what the caller does next (awake)
		if cur.Status != StatusFrozen && cur.Status != StatusStopping {
			return cur, nil
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("thaw %s: another request is still thawing it: %w", b.ID, ctx.Err())
		case <-time.After(thawWaitEvery):
		}
	}
	defer func() {
		if err := s.store.ReleaseThaw(context.WithoutCancel(ctx), b.ID); err != nil {
			log.Printf("[boxes] release thaw claim of %s: %v", b.ID, err)
		}
	}()
	// Re-read once held: the export location may have just been recorded by a background export, or a previous resume already finished
	cur, err := s.store.Get(ctx, b.ID)
	if err != nil {
		return nil, err
	}
	if cur.Status != StatusFrozen {
		return cur, nil
	}
	// A host move takes minutes: finish even if the caller disconnects, or the box gets stuck between two hosts
	tctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), thawClaimTTL-time.Minute)
	defer cancel()
	row, err := s.microvm.Thaw(tctx, cur)
	if errors.Is(err, ErrFrozenCopyLost) {
		// The host no longer has this box and this frozen copy was never exported: bring it back from an earlier export on S3 if there is one; without one it is marked
		// interrupted, so every later operation returns the same error (with restart parameters) instead of staying frozen and having the agent keep hitting "hostd: box not found".
		back, lerr := s.lostOnHost(tctx, cur, err.Error())
		if lerr != nil {
			return nil, fmt.Errorf("thaw %s: %w", b.ID, lerr)
		}
		if back.Status != StatusFrozen {
			return nil, interruptedErr(back)
		}
		cur = back
		row, err = s.microvm.Thaw(tctx, cur)
	}
	if err != nil {
		if errors.Is(err, ErrNoHostForSnapshot) {
			// Frozen on an instance type the host pool no longer starts, and those hosts have no room: cold start from the data disk on another host (cold.go)
			fresh, err := s.thawFromDisk(tctx, cur, err)
			if at, ok := lostCopyAt(cur); ok && err == nil {
				return nil, lostCopyNotice(b.ID, at)
			}
			return fresh, err
		}
		if errors.Is(err, placement.ErrNoCapacity) {
			// The original host is full and no other host fits
			return nil, s.wakeNoRoom(tctx, cur, requiredHostFeatures(cur.Egress), "frozen", "resume")
		}
		var broken *thawBrokenError
		if errors.As(err, &broken) {
			// The parked copy on the original host cannot resume and other hosts failed too (broken on the host side, not lack of room or connectivity): retrying changes nothing, so do not stay frozen.
			// Cold boot the same box from /work taken from the parked copy, or mark it interrupted if that fails (thaw_rescue.go)
			return s.rescueThaw(ctx, cur, err)
		}
		return nil, fmt.Errorf("thaw %s: %w", b.ID, err)
	}
	if row.Kind != "" {
		if err := s.store.MoveThawed(tctx, b.ID, row); err != nil {
			return nil, fmt.Errorf("thaw %s: record new placement: %w", b.ID, err)
		}
		if row.Ref != cur.PlacementRef {
			log.Printf("[boxes] box %s thawed at %s (was %s)", b.ID, row.Ref, cur.PlacementRef)
		}
	}
	if row.ExportInUse {
		// The data disk may still be reading on demand from the export (hostd lazyDisk): delete none of it. The host waits for it to fill before freezing,
		// and it is deleted when the next freeze writes a new export or the box is reclaimed (dropFrozenExports)
		log.Printf("[boxes] box %s may read its data disk from %s while it hydrates; the export stays", b.ID, cur.ParkedURI)
	} else {
		s.dropFrozenExports(tctx, b.ID, "")
	}
	// Woken right after the reaper took a cold snapshot but before archiving: the box runs again, so that cold snapshot is unused (the next archive takes a new one)
	if cur.ColdURI != "" {
		s.dropCold(tctx, cur, "thawed before it was archived", "")
	}
	// Phones frozen with the box: reserve their slots on the original host before the box turns ready (see claimFrozenDevices), and wait for them to resume and attach after.
	claims := s.claimFrozenDevices(tctx, cur)
	// The box already runs on the host: record it ready too, rather than leave it frozen because the caller disconnected first (an edge wake waits only 10 seconds),
	// or it would only be fixed on the next wake
	copyAt, fromCopy := lostCopyAt(cur)
	thawed := ""
	if fromCopy {
		thawed = "resumed from the copy saved to S3 at " + copyAt.Format(time.RFC3339)
	}
	fresh, err := s.store.Transition(tctx, b.ID, EvThaw, thawed)
	if err != nil {
		// The box did not turn ready: reserved phones could not attach when resumed, so reclaim them, or they keep holding slots and billing
		for _, c := range claims {
			if rerr := s.store.MarkDeviceFailed(context.WithoutCancel(ctx), c.device.ID, "the box failed to resume; attach a new one"); rerr != nil && !errors.Is(rerr, ErrNotFound) {
				log.Printf("[devices] reclaim %s failed: %v", c.device.ID, rerr)
			}
		}
		return nil, err
	}
	log.Printf("[boxes] box %s thawed", b.ID)
	if err := s.store.ClearWait(tctx, b.ID); err != nil {
		log.Printf("[boxes] clear the wait of box %s: %v", b.ID, err)
	}
	// Fixed egress: on the same host hostd reattached it from the record before resuming; a box moved to another host has outbound connections blocked, so the new host attaches the gateway here
	if err := s.connectEgress(tctx, fresh); err != nil {
		log.Printf("[egress] box %s after thaw: %v (retried on its next call)", b.ID, err)
	}
	// Frozen for long (ECR tokens expire after 12 hours, frozen boxes are kept 24): renew docker login before returning, so versions started by sandbox_wire
	// and the agent's own docker pull can pull. A failure is only logged and does not block this operation (the routine refresh every 10 hours retries).
	if s.registryDue(fresh) {
		if err := s.refreshRegistry(ctx, fresh); err != nil {
			log.Printf("[boxes] registry refresh on %s after thaw: %v", fresh.ID, err)
		}
	}
	// This call gets the box with its phones attached. Phones that fail to resume do not block the box (no room: stay frozen; broken: reclaimed).
	s.finishDeviceThaws(tctx, fresh, claims)
	if fromCopy {
		// The box runs fine, but it is not what the caller thinks it is: say so first and let them decide whether to send the command again (as rescueThaw does)
		return nil, lostCopyNotice(b.ID, copyAt)
	}
	return fresh, nil
}

// frozenStore is the S3 holding exported frozen boxes (the artifacts bucket, under frozen/); test fake artifacts without it skip deletion.
type frozenStore interface {
	Bucket() string
	DeletePrefix(ctx context.Context, prefix string) error
	ListFolders(ctx context.Context, prefix string) ([]string, error)
}

// dropFrozenExports deletes exports this box no longer needs: frozen/<box>/ holds one folder per freeze; all but keep (the one the box still uses, empty for none)
// are deleted, leaving /work saved before spot reclaim (SavedWorkKey) alone. Call it when the box will not read them again: fully resumed (not reading on demand),
// a new export written (the host waits for the data disk to fill before freezing, so nobody reads the old one), or the box reclaimed. Failures are fine; the bucket's lifecycle rule cleans up within days.
func (s *Service) dropFrozenExports(ctx context.Context, boxID, keep string) {
	fs, ok := s.artifacts.(frozenStore)
	if !ok || boxID == "" {
		return
	}
	base := "frozen/" + boxID + "/"
	if keep != "" {
		prefix, ok := strings.CutPrefix(keep, "s3://"+fs.Bucket()+"/")
		if !ok || !strings.HasPrefix(prefix, base) || !strings.HasSuffix(prefix, "/") || strings.Count(prefix, "/") != 3 {
			log.Printf("[boxes] not deleting frozen exports of %s: unexpected export to keep %q", boxID, keep)
			return
		}
		keep = prefix
	}
	folders, err := fs.ListFolders(ctx, base)
	if err != nil {
		log.Printf("[boxes] list frozen exports of %s: %v", boxID, err)
		return
	}
	work := path.Dir(SavedWorkKey(boxID)) + "/"
	for _, prefix := range folders {
		if prefix == keep || prefix == work || !strings.HasPrefix(prefix, base) || strings.Count(prefix, "/") != 3 {
			continue
		}
		if err := fs.DeletePrefix(ctx, prefix); err != nil {
			log.Printf("[boxes] delete frozen export %s of %s: %v", prefix, boxID, err)
		}
	}
}

// Wake resumes and records a use: boxd does not count a box only being watched as activity, so without recording, the next reaper round freezes it again.
func (s *Service) Wake(ctx context.Context, b *Box) error {
	if err := s.ready(ctx, b); err != nil {
		return err
	}
	return s.store.Touch(ctx, b.ID)
}

// ready is the entry of every tenant operation: wake the box (awake), then make sure its fixed egress is attached (ensureEgress).
func (s *Service) ready(ctx context.Context, b *Box) error {
	if err := s.awake(ctx, b); err != nil {
		return err
	}
	return s.ensureEgress(ctx, b)
}

// awake: resume if frozen, then the usual operable checks. Changing a box's egress goes only this far (SetBoxEgressResource): the one being replaced need not be attached first.
// Tool calls that count as use (WithToolCall) record a use first (Store.BeginUse): the reaper recounts idle from this moment, so a running call is never frozen.
// If the reaper is already freezing it (BeginFreeze held, not done), call the freeze off while it is only saving folders and use the box as it is, its phones back from frozen;
// when the machine itself is being saved, wait for that and then resume, rather than send the call into a box mid-snapshot.
// The reaper itself (phones still idle) and people's actions in the app do not record use and leave the AI's state unchanged.
func (s *Service) awake(ctx context.Context, b *Box) error {
	calledOff := false
	for {
		// Archived (or being restored from a cold snapshot): restore first, then continue as an ordinary box (cold.go).
		// A frozen box can be archived while the thaw below waits for its turn, so this is looked at every time round.
		if b.Archived() || b.RestoringCold() {
			fresh, err := s.restoreCold(ctx, b)
			if err != nil {
				return err
			}
			*b = *fresh
		}
		if b.Status == StatusFrozen {
			// A frozen box must be woken to act, and waking starts billing: boxes charged by credits (opened by host-app work, or direct use after charging started) may not wake when the billing provider says credits ran out, or running out of credits would mean nothing.
			gate, err := s.creditGate(ctx, b.TenantID, b.Employee, b.System)
			if err != nil {
				return err
			}
			if !gate.Allowed {
				return userErr(402, "box %s stays frozen with /work intact. %s", b.ID, NoCreditsMessage(gate))
			}
			fresh, err := s.Thaw(ctx, b)
			if err != nil {
				return err
			}
			*b = *fresh
			if b.Archived() || b.RestoringCold() {
				continue
			}
		}
		if b.Status != StatusReady && b.Status != StatusTakeover {
			break
		}
		used, err := s.store.BeginUse(ctx, b.ID, IsToolCall(ctx))
		if err != nil {
			return err
		}
		if used {
			break
		}
		off, err := s.store.CallOffFreeze(ctx, b.ID)
		if err != nil {
			return err
		}
		calledOff = calledOff || off
		fresh, err := s.waitFreezing(ctx, b.ID)
		if err != nil {
			return err
		}
		*b = *fresh
	}
	if calledOff && b.Status == StatusReady {
		// Its phones froze before it did (parkIdleDevices). As in Thaw: finished even if the caller leaves, and this call gets the box with its phones attached.
		dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), deviceThawTimeout+time.Minute)
		s.thawDevices(dctx, b)
		cancel()
	}
	if err := s.operable(b); err != nil {
		return s.withSavedWork(ctx, b, err)
	}
	return nil
}

type toolCallKey struct{}

// WithToolCall marks a tool call that counts as "use" (exec, sync, get, shot, scene, wire, secrets, build, procs; SKILL rule 6):
// ready() records a use at the start. Calls that do not count, like sandbox_review and sandbox_device, leave it off and only wake a frozen box first.
func WithToolCall(ctx context.Context) context.Context {
	return context.WithValue(ctx, toolCallKey{}, true)
}

// IsToolCall: whether this context is a tool call that counts as use (WithToolCall).
func IsToolCall(ctx context.Context) bool {
	v, _ := ctx.Value(toolCallKey{}).(bool)
	return v
}

// freezingPollEvery: how often a call that meets a freezing box checks whether it is frozen (hostd's snapshot usually takes a dozen or so seconds).
var freezingPollEvery = time.Second

// waitFreezing waits for the reaper to finish freezing (or give up, or let go after the freeze was called off) and returns the re-read box; called when BeginUse did not record.
// Returns at once when the box is no longer ready (frozen, stopped), and also when the mark expired (the control died mid-freeze).
func (s *Service) waitFreezing(ctx context.Context, id string) (*Box, error) {
	for {
		// check the lock before reading the box: the other way round, a freeze finishing between the two reads would return the copy from before it froze
		freezing, err := s.store.Freezing(ctx, id)
		if err != nil {
			return nil, err
		}
		b, err := s.store.Get(ctx, id)
		if err != nil {
			return nil, err
		}
		if b.Status != StatusReady || !freezing {
			return b, nil
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("box %s is being frozen for being idle; call again in a moment and it resumes: %w", id, ctx.Err())
		case <-time.After(freezingPollEvery):
		}
	}
}

// waitReady checks the box every 2 seconds, returning when ready, terminal or past wait; on timeout it returns the current state (claimed) and the tenant checks again with sandbox_status.
func (s *Service) waitReady(ctx context.Context, id string, wait time.Duration) (*Box, error) {
	deadline := s.now().Add(wait)
	for {
		b, err := s.store.Get(ctx, id)
		if err != nil {
			return nil, err
		}
		switch {
		case b.Status == StatusReady:
			return b, nil
		case b.Status == StatusInterrupted:
			return b, interruptedErr(b)
		case b.Status == StatusTerminated:
			return b, userErr(502, "box %s failed to start: %s", b.ID, b.StatusReason)
		case b.Status == StatusSpare:
			return b, userErr(400, "box %s rejected the configuration: %s", b.ID, b.StatusReason)
		}
		if !s.now().Before(deadline) {
			return b, nil
		}
		// Poll every 200 ms for the first 15 seconds: warm box claims are often won by the background re-claim and done within a few hundred milliseconds, no need to wait 2 seconds.
		poll := 2 * time.Second
		if s.now().Sub(deadline.Add(-wait)) < 15*time.Second {
			poll = 200 * time.Millisecond
		}
		select {
		case <-ctx.Done():
			return b, ctx.Err()
		case <-time.After(poll):
		}
	}
}

// errClaimSuperseded: the box is no longer the claim the caller got (box_token changed, returned to spare, or reclaimed); neither claim it nor reclaim the box.
var errClaimSuperseded = errors.New("box is no longer the claim this call was made for")

// claimOnBox sends tenant config, decrypted secrets and registry credentials to boxd, then marks the box ready.
// Only one runs per box at a time, across control tasks too (database lease): if someone else is claiming, return and let that one finish.
// b was read before taking the lease: after taking it, re-read and send the re-read config to boxd; if the box is no longer b's claim, return errClaimSuperseded.
// Marking ready also checks box_token, so a box returned to spare or claimed by someone else mid-claim is not marked.
func (s *Service) claimOnBox(ctx context.Context, b *Box) error {
	lease, err := s.store.AcquireClaim(ctx, b.ID, claimLease)
	if err != nil {
		return fmt.Errorf("claim lease: %w", err)
	}
	if lease == nil {
		return nil
	}
	defer func() {
		if err := s.store.ReleaseClaim(context.WithoutCancel(ctx), b.ID, *lease); err != nil {
			log.Printf("[boxes] release claim lease of %s: %v", b.ID, err)
		}
	}()
	ctx, cancel := context.WithTimeout(ctx, claimTimeout)
	defer cancel()

	cur, err := s.store.Get(ctx, b.ID)
	if err != nil {
		return err
	}
	if cur.BoxToken != b.BoxToken || (cur.Status != StatusClaimed && !Operable(cur.Status)) {
		return errClaimSuperseded
	}
	b = cur
	// An older boxd silently ignores targetPort: the name still points at port while the program listens on targetPort, and the scene may even loop back to boxd itself.
	// Better not to send it and let the claim fail with a clear reason. Features that can degrade (portrait) do, see degradableFeatures.
	missing := MissingFeatures(requiredBoxFeatures(b.Services, b.Orientation), b.BoxdFeatures)
	if hard := hardFeatures(missing); len(hard) > 0 {
		return &BoxdFeatureError{BoxID: b.ID, BoxdVersion: b.BoxdVersion, Missing: hard}
	}
	orientation := b.Orientation
	if slices.Contains(missing, featureScreenOrientation) {
		if err := s.fallBackToLandscape(ctx, b); err != nil {
			return err
		}
		orientation = "" // this boxd does not know the field, so it is not sent; it is landscape anyway
	}
	secrets, err := s.decryptSecrets(ctx, b.TenantID, b.SecretNames)
	if err != nil {
		return &claimPrepError{err}
	}
	// A link (F1) is not a service in the box: to boxd it is a private address (name:port reaching another box through the control), given even without an environment.
	services, links := splitLinks(b.Services)
	req := ClaimRequest{
		BoxID: b.ID, BoxToken: b.BoxToken, TakeoverKey: s.signer.BoxTakeoverKeyBase64(b.ID), TenantID: b.TenantID,
		SceneHost: s.SceneHost(b), Services: services, ExternalBaseURL: b.ExternalBaseURL, Secrets: secrets, IdleTimeoutMin: b.IdleTimeoutMin, Toolchains: b.Toolchains,
		Endpoints: linkEndpoints(nil, links), Orientation: orientation,
	}
	if b.EnvironmentID != "" && s.environments != nil {
		env, endpoints, err := s.environments.ForClaim(ctx, b.TenantID, b.EnvironmentID)
		if err != nil {
			return &claimPrepError{fmt.Errorf("environment of %s: %w", b.ID, err)}
		}
		req.Env, req.Endpoints = env, linkEndpoints(withoutServiceHosts(endpoints, services), links)
		roleARN, region, err := s.environments.AWSRole(ctx, b.TenantID, b.EnvironmentID)
		if err != nil {
			return &claimPrepError{fmt.Errorf("environment of %s: %w", b.ID, err)}
		}
		if roleARN != "" && s.oidc != nil {
			req.AWS = &BoxAWSRole{RoleARN: roleARN, Region: region}
		}
	}
	ct, _ := ctx.Value(claimTimingsKey{}).(*claimTimings)
	if s.registry != nil {
		t0 := time.Now()
		login, err := s.registry.ClaimLogin(ctx, b.TenantID, registryRefresh+registryReuse)
		if ct != nil {
			ct.registry = time.Since(t0)
		}
		if err != nil {
			return &claimPrepError{fmt.Errorf("tenant registry login: %w", err)}
		}
		req.Registry = &login
	}
	// A warm box is already up and the claim only sends config: after 15 seconds without an answer move on to the next warm box rather than wait the full 60.
	boxdWait := 60 * time.Second
	if b.PlacementKind == PlacementMicroVM && b.StartedFrom == StartedFromSpare {
		boxdWait = warmClaimTimeout
	}
	cctx, cancel := context.WithTimeout(ctx, boxdWait)
	defer cancel()
	t1 := time.Now()
	_, err = s.boxd.Claim(cctx, b, s.signer.BootToken(b.ID), req)
	if ct != nil {
		ct.boxd = time.Since(t1)
	}
	if err != nil {
		return err
	}
	// Fixed egress and persistent folders are attached before turning ready: the moment the box is handed out, /persist is restored and outbound traffic leaves from the fixed IP
	if err := s.attachBoxResources(ctx, b); err != nil {
		return err
	}
	s.registryMu.Lock()
	s.registryTime[b.ID] = s.now()
	s.registryMu.Unlock()
	readyBox, err := s.store.MarkReady(ctx, b.ID, b.BoxToken)
	if err != nil {
		if errors.Is(err, ErrBoxChanged) {
			return errClaimSuperseded
		}
		return err
	}
	// Published versions (F2): started in the background once the box is ready, once per claim (runs already recorded are not restarted; containers keep running when boxd restarts and re-claims).
	s.startVersions(ctx, readyBox)
	log.Printf("[boxes] box %s ready for tenant %s (%s)", b.ID, b.TenantID, b.StartedFrom)
	return nil
}

// missingSecretsError says which names do not exist, which ones the account has (names only), and where values come from:
// keys held by the person (build-time VITE_* too) go into the app's Settings → Secrets, so values never pass through the conversation.
func (s *Service) missingSecretsError(ctx context.Context, tenantID string, missing []string) *UserError {
	have := "this account has no secrets yet"
	if list, err := s.store.ListSecrets(ctx, tenantID); err == nil && len(list) > 0 {
		names := make([]string, 0, len(list))
		for _, m := range list {
			names = append(names, m.Name)
		}
		have = "this account has: " + strings.Join(names, ", ")
	}
	return &UserError{Status: 400, Msg: fmt.Sprintf("secrets not found: %s (%s). Names are case-sensitive. When the value is in the person's hands, ask them to add it at %s under Settings → Secrets (the value never passes through this conversation), or store it with PUT /v1/secrets/{name}; then pass the name again. Build-time keys such as VITE_* go the same way: the build reads $NAME, so no key file lands in /work",
		strings.Join(missing, ", "), have, strings.TrimPrefix(s.appURL, "https://"))}
}

func (s *Service) decryptSecrets(ctx context.Context, tenantID string, names []string) (map[string]string, error) {
	if len(names) == 0 {
		return nil, nil
	}
	rows, err := s.store.GetSecrets(ctx, tenantID, names)
	if err != nil {
		return nil, err
	}
	out := make(map[string]string, len(rows))
	for name, ct := range rows {
		v, err := s.cipher.Decrypt(ct)
		if err != nil {
			return nil, fmt.Errorf("secret %s: %w", name, err)
		}
		out[name] = v
	}
	return out, nil
}

// ClaimReported re-claims a cold-started box after it reports, or after boxd restarts: runs in the background (claimReported).
func (s *Service) ClaimReported(b *Box) {
	go s.claimReported(context.Background(), b)
}

// claimReported re-claims, retiring the box after three failed attempts; retiring is conditioned on the box_token of the last attempt,
// so a box returned to spare or claimed by someone else meanwhile (token changed) is left alone, never retiring the next tenant's fresh claim of the same machine.
func (s *Service) claimReported(ctx context.Context, b *Box) {
	var last error
	var token string
	for attempt := 1; attempt <= 3; attempt++ {
		fresh, err := s.store.Get(ctx, b.ID)
		if err != nil || fresh.Status != StatusClaimed && !Operable(fresh.Status) {
			return
		}
		token = fresh.BoxToken
		if err := s.claimOnBox(ctx, fresh); err == nil || errors.Is(err, errClaimSuperseded) {
			return
		} else {
			last = err
			var be *BoxdError
			var fe *BoxdFeatureError
			if errors.As(err, &be) && be.Status >= 400 && be.Status < 500 && !be.Takeover || errors.As(err, &fe) {
				break
			}
			// A fresh box whose fixed egress cannot connect on this host: do not retry on the same host; retire it so the starter tries another host (startSnapshot);
			// boxes that already ran (re-claim after a boxd restart) still retry
			if errors.As(err, new(*egressHostError)) && fresh.ReadyAt == nil {
				break
			}
		}
		time.Sleep(time.Duration(attempt*2) * time.Second)
	}
	if fresh, gerr := s.store.Get(ctx, b.ID); gerr == nil && fresh.RestoringCold() && fresh.BoxToken == token {
		// A box restored from a cold snapshot failed to claim: return it to archived, keeping the cold snapshot and reviews, and retry on the next open
		s.coldRestoreFailed(ctx, fresh, "claim failed: "+last.Error())
		return
	}
	_, err := s.store.StopClaimed(ctx, b.ID, token, "claim failed: "+last.Error())
	if errors.Is(err, ErrBoxChanged) {
		log.Printf("[boxes] claim of %s failed (%v), but the box has been claimed again since; leaving it", b.ID, last)
		return
	}
	log.Printf("[boxes] claim of %s failed, retiring it: %v", b.ID, last)
	if err == nil {
		_, _ = s.store.Transition(ctx, b.ID, EvTerminated, "")
	}
	s.releaseRetired(ctx, b, "claim failed: "+last.Error())
}

// retire reclaims a machine no longer needed: status → stopping → terminated (spares go straight to terminated).
func (s *Service) retire(ctx context.Context, b *Box, reason string) {
	if b.Status == StatusSpare {
		// Spares and warm boxes are retired only while still spare, never one just claimed. Tearing down the machine on the state transition regardless of its outcome
		// would let the reaper's boot deadline tear down a box someone else just claimed.
		ok, err := s.store.RetireSpareIfUnclaimed(ctx, b.ID, reason)
		if err != nil {
			log.Printf("[boxes] retire spare %s: %v", b.ID, err)
			return
		}
		if !ok {
			return
		}
	} else {
		if _, err := s.store.Transition(ctx, b.ID, EvStop, reason); err == nil {
			_, _ = s.store.Transition(ctx, b.ID, EvTerminated, "")
		}
	}
	s.releaseRetired(ctx, b, reason)
}

// releaseRetired is the second half of reclaiming a box: cancel takeovers, return devices, release the machine. The box failed to start or is no longer needed, so reviews are voided as by the platform (why is the reason).
func (s *Service) releaseRetired(ctx context.Context, b *Box, why string) {
	if _, err := s.store.CancelOpenTakeoversByBox(ctx, b.ID); err != nil {
		log.Printf("[boxes] cancel takeovers of %s: %v", b.ID, err)
	}
	if err := s.store.CancelWaitingReviewsByBox(ctx, b.ID, ReviewClosedByPlatform, why); err != nil {
		log.Printf("[boxes] cancel reviews of %s: %v", b.ID, err)
	}
	// The box is gone, so emulators it borrowed go back to the device pool, or those slots stay occupied.
	s.ReleaseDevicesForBox(ctx, b.ID)
	if err := s.terminatePlacement(ctx, b); err != nil {
		log.Printf("[boxes] terminate %s (%s): %v", b.ID, b.PlacementRef, err)
	}
	s.releaseEgress(ctx, b)
	s.detachPersistAll(ctx, b)
}

// Stop is reclaiming a box someone asked to stop, deleting everything: account deletion, the hosted version stopping employee boxes, internal boxes, boxes the hosted worker client stops,
// and manual stops that cannot be archived (StopAndArchive, stop.go); boxd shutting itself down and EC2 idle timeouts go through reclaim. Ask boxd to wrap up, then release the machine; a frozen box's S3 export is deleted too.
// Frozen boxes reclaimed by idle rules do not come here, see stopIdle and archive (cold.go). Stopping an archived box (cold snapshot still there) deletes the cold snapshot and voids its reviews.
func (s *Service) Stop(ctx context.Context, b *Box, reason string) error {
	if b.Archived() {
		s.discardArchived(ctx, b, reason)
		return nil
	}
	return s.stop(ctx, b, reason, stopDiscard)
}

// stopMode is how S3 data and reviews waiting for a person are handled when reclaiming a box.
type stopMode int

const (
	stopDiscard    stopMode = iota // Stop (account deletion, stopping employee boxes, worker client stops, manual stops that cannot archive): frozen export deleted, reviews voided as stopped by someone
	stopReclaim                    // reclaim (boxd shut itself down, EC2 idle timeout): frozen export deleted, reviews voided by the platform
	stopKeepExport                 // reclaimed by idle rules without a cold snapshot (older hosts): frozen export kept for restoreWindow for restore, reviews voided by the platform
	stopArchive                    // reclaimed by idle rules or stopped by someone with a cold snapshot taken: frozen export deleted (replaced by the cold snapshot), reviews stay waiting and opening one restores from the cold snapshot
)

// reviewsClosedBy is who is recorded as voiding waiting reviews for this kind of reclaim; archiving voids none and returns "".
func (m stopMode) reviewsClosedBy() string {
	switch m {
	case stopDiscard:
		return ReviewClosedByStop
	case stopReclaim, stopKeepExport:
		return ReviewClosedByPlatform
	}
	return ""
}

// reclaim is the platform reclaiming boxes that will not come back (boxd shut itself down, EC2 idle timeout): deletes everything like Stop, reviews voided by the platform, and the handing-over conversation is told (FeedbackClosures).
func (s *Service) reclaim(ctx context.Context, b *Box, reason string) error {
	return s.stop(ctx, b, reason, stopReclaim)
}

// stopIdle is idle rules reclaiming a frozen box (reaper.reclaimFrozen): reclaimed like Stop, but the S3 export is kept for restoreWindow,
// during which sandbox_start { restore } gets the same box back (/work intact); the reaper deletes it when it expires (dropExpiredRestores).
// Agents often return hours later to find the box reclaimed; without the kept export, /work would be gone and could only be rebuilt from the conversation.
func (s *Service) stopIdle(ctx context.Context, b *Box, reason string) error {
	return s.stop(ctx, b, reason, stopKeepExport)
}

func (s *Service) stop(ctx context.Context, b *Box, reason string, mode stopMode) error {
	s.recordNow(ctx, b, eventFields{Kind: EventStop, Summary: reason})
	if b.Status == StatusReady {
		// if it is being frozen, wait until frozen (or given up) before stopping: a save asked for now would stall with the machine and never answer; a frozen box was saved before freezing
		fresh, err := s.waitFreezing(ctx, b.ID)
		if err != nil {
			return err
		}
		b = fresh
	}
	if Final(b.Status) {
		return nil
	}
	if b.Status == StatusSpare {
		return userErr(409, "box %s is a spare, not yours", b.ID)
	}
	// persistent folders: if the box is still running, save first (a frozen box was saved before freezing and cannot save here); whether it can save is asked before turning stopping (canSavePersist)
	running := b.Reported() && b.Status != StatusFrozen
	save := running && s.canSavePersist(ctx, b)
	fresh, err := s.store.Transition(ctx, b.ID, EvStop, reason)
	if fresh != nil && Final(fresh.Status) {
		// someone else reclaimed it while we asked (stopped, marked interrupted): nothing to stop
		return nil
	}
	if err != nil {
		return err
	}
	// The export location follows the table at the moment of turning stopping: a background export may have been recorded after the caller read the box
	parked := fresh.ParkedURI
	if running {
		if save {
			s.savePersistBeforeStop(ctx, b)
		}
		sctx, cancel := context.WithTimeout(ctx, 8*time.Second)
		if err := s.boxd.Shutdown(sctx, b, b.BoxToken, reason); err != nil {
			log.Printf("[boxes] shutdown %s: %v", b.ID, err)
		}
		cancel()
	}
	if err := s.terminatePlacement(ctx, b); err != nil {
		return fmt.Errorf("terminate %s: %w", b.ID, err)
	}
	s.releaseEgress(ctx, b)
	s.detachPersistAll(ctx, b)
	// The machine is released and nothing reads the exports: delete all but the one kept for restore (including old exports left from on-demand reading)
	keep := ""
	if mode == stopKeepExport {
		keep = parked
	}
	s.dropFrozenExports(ctx, b.ID, keep)
	if parked != "" && keep == "" {
		// Clear it in the table too: a remaining parked_uri means "still restorable" (RestorableUntil)
		if err := s.store.ClearParkedURI(ctx, b.ID); err != nil {
			log.Printf("[boxes] clear the frozen export of %s: %v", b.ID, err)
		}
	}
	if _, err := s.store.CancelOpenTakeoversByBox(ctx, b.ID); err != nil {
		log.Printf("[boxes] cancel takeovers of %s: %v", b.ID, err)
	}
	// An archived box comes back when opened: its waiting review stays, and clicking the review link restores from the cold snapshot (ones stopped by someone were voided at StopAndArchive)
	if by := mode.reviewsClosedBy(); by != "" {
		if err := s.store.CancelWaitingReviewsByBox(ctx, b.ID, by, reason); err != nil {
			log.Printf("[boxes] cancel reviews of %s: %v", b.ID, err)
		}
	}
	_, err = s.store.Transition(ctx, b.ID, EvTerminated, "")
	log.Printf("[boxes] box %s stopped: %s", b.ID, reason)
	return err
}

// SuspendChargedBoxes handles the billing provider saying this work cannot continue (the balance hit the floor during a piece of work), touching only boxes charged by credits:
// boxes opened by host-app work, and direct-use boxes when direct is true (direct use started charging, credits.DirectCharge); before charging starts direct use
// is free and keeps running, and system work the hosted version does for members (System) is always free and keeps running. Boxes that can freeze are frozen (no billing, /work intact, resumable after topping up) and marked as frozen for credits (CreditsFrozenReason),
// kept creditsFrozenRetention from the moment of freezing and then reclaimed by the reaper (idleStopAt); those that cannot freeze (EC2, being taken over, recording) keep running and charging,
// and are frozen again at the next settlement if the billing provider still says no. Stopping outright would throw away the containers, caches and unretrieved files in /work.
func (s *Service) SuspendChargedBoxes(ctx context.Context, tenantID, reason string, direct bool) error {
	list, err := s.store.ListByTenant(ctx, tenantID, true)
	if err != nil {
		return fmt.Errorf("list boxes of %s: %w", tenantID, err)
	}
	var errs []error
	for _, b := range list {
		if (!b.Employee && (!direct || b.System)) || b.Status == StatusFrozen {
			continue
		}
		if err := s.freeze(ctx, b, time.Time{}, CreditsFrozenReason, false); err != nil {
			log.Printf("[boxes] box %s not frozen (%s), keeps running until the next settlement: %v", b.ID, reason, err)
			continue
		}
		log.Printf("[boxes] box %s frozen (%s)", b.ID, reason)
	}
	if err := s.releaseEndedDevices(ctx, tenantID); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// StopAllForTenant stops every running box of the tenant (account deletion), then returns devices on the tenant's ended boxes:
// Stop itself does not return devices and normally the reaper's next round does; here it does not wait, so emulators are not billed for that gap.
// Persistent folders are detached first: they are deleted with the account next, so stopping need not save another copy.
// Returns errors for boxes not stopped or devices not returned (account deletion needs to know it finished); boxes that cannot stop stay stopping and a second call retries.
func (s *Service) StopAllForTenant(ctx context.Context, tenantID, reason string) error {
	if err := s.store.DetachTenantPersist(ctx, tenantID); err != nil {
		return fmt.Errorf("detach the persistent folders of %s: %w", tenantID, err)
	}
	return s.stopTenantBoxes(ctx, tenantID, reason, false)
}

// StopEmployeeBoxes is StopAllForTenant for boxes opened by host-app employees only.
func (s *Service) StopEmployeeBoxes(ctx context.Context, tenantID, reason string) error {
	return s.stopTenantBoxes(ctx, tenantID, reason, true)
}

func (s *Service) stopTenantBoxes(ctx context.Context, tenantID, reason string, employeeOnly bool) error {
	list, err := s.store.ListByTenant(ctx, tenantID, true)
	if err != nil {
		log.Printf("[boxes] list boxes of %s: %v", tenantID, err)
		return fmt.Errorf("list boxes of %s: %w", tenantID, err)
	}
	// Archived boxes are stopped too: delete their cold snapshots (account deletion must not keep them, and stopped employee boxes must not come back later)
	archived, err := s.store.ListArchivedByTenant(ctx, tenantID)
	if err != nil {
		return fmt.Errorf("list archived boxes of %s: %w", tenantID, err)
	}
	list = append(list, archived...)
	var errs []error
	for _, b := range list {
		if employeeOnly && !b.Employee {
			continue
		}
		if err := s.Stop(ctx, b, reason); err != nil {
			log.Printf("[boxes] stop %s (%s): %v", b.ID, reason, err)
			errs = append(errs, fmt.Errorf("stop %s: %w", b.ID, err))
		}
	}
	if err := s.releaseEndedDevices(ctx, tenantID); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// FinishStop reclaims a box stuck in stopping: if the box still answers, its persistent folders are saved first (a stop whose control went away had not finished saving), then releasing the machine is tried once more
// and it is marked terminated either way. A machine still alive does not become an orphan: the host's next report lists it as unknown to the control, and hostd reclaims it itself.
func (s *Service) FinishStop(ctx context.Context, b *Box) {
	if b.Reported() && s.canSavePersist(ctx, b) {
		s.savePersistBeforeStop(ctx, b)
	}
	tctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	err := s.terminatePlacement(tctx, b)
	cancel()
	if err != nil {
		log.Printf("[boxes] box %s machine could not be released (%v); marking it terminated anyway", b.ID, err)
	}
	if _, err := s.store.CancelOpenTakeoversByBox(ctx, b.ID); err != nil {
		log.Printf("[boxes] cancel takeovers of %s: %v", b.ID, err)
	}
	if err := s.store.CancelWaitingReviewsByBox(ctx, b.ID, ReviewClosedByStop, b.StatusReason); err != nil {
		log.Printf("[boxes] cancel reviews of %s: %v", b.ID, err)
	}
	s.ReleaseDevicesForBox(ctx, b.ID)
	s.releaseEgress(ctx, b)
	s.detachPersistAll(ctx, b)
	if _, err := s.store.Transition(ctx, b.ID, EvTerminated, ""); err != nil {
		log.Printf("[boxes] box %s mark terminated: %v", b.ID, err)
	}
}

// MarkInterrupted handles spot reclaim or a vanished machine: status interrupted, cancel takeovers, release the machine (machines already gone are skipped).
func (s *Service) MarkInterrupted(ctx context.Context, b *Box, reason string) error {
	if Final(b.Status) {
		return nil
	}
	if _, err := s.store.Transition(ctx, b.ID, EvInterrupt, reason); err != nil {
		return err
	}
	// Calls waiting on it (exec, sync…) return interrupted at once rather than wait for the connection to drop (those on other tasks are cancelled by boxCalls via the table)
	s.cancelBoxCalls(b.ID)
	if _, err := s.store.CancelOpenTakeoversByBox(ctx, b.ID); err != nil {
		log.Printf("[boxes] cancel takeovers of %s: %v", b.ID, err)
	}
	if err := s.store.CancelWaitingReviewsByBox(ctx, b.ID, ReviewClosedByPlatform, "interrupted: "+reason); err != nil {
		log.Printf("[boxes] cancel reviews of %s: %v", b.ID, err)
	}
	if err := s.terminatePlacement(ctx, b); err != nil {
		log.Printf("[boxes] terminate interrupted %s: %v", b.ID, err)
	}
	s.releaseEgress(ctx, b)
	s.detachPersistAll(ctx, b)
	log.Printf("[boxes] box %s interrupted: %s", b.ID, reason)
	return nil
}

// restartHint tells the caller how to start the same box again.
//
// Agents that get "box is terminated" have usually come back after a while: /work is gone,
// so they must restart, resync and reinstall dependencies, and the restart parameters (name, size, environment) are
// in their own conversation from hours ago, slow to dig up. The control already has them, so it gives them.
func restartHint(b *Box) string {
	args := []string{fmt.Sprintf("%q: %q", "name", b.Name)}
	if b.Size.OrOne() != SizeOne {
		args = append(args, fmt.Sprintf("%q: %s", "size", b.Size.OrOne()))
	}
	// Environments are recorded by id only, with names in the environments table; rather than an extra DB read for a hint,
	// just mention that one was attached and let the caller pick from sandbox_environments.
	if b.EnvironmentID != "" {
		args = append(args, `"environment": "<the one you used; sandbox_environments lists them>"`)
	}
	if len(b.Toolchains) > 0 {
		args = append(args, fmt.Sprintf("%q: [%q]", "toolchains", strings.Join(b.Toolchains, `", "`)))
	}
	hint := fmt.Sprintf("Start it again with sandbox_start {%s}, then sync your code and re-run the setup: /work went with it.", strings.Join(args, ", "))
	if b.LastUsedAt != nil {
		hint += fmt.Sprintf(" It was last used at %s.", b.LastUsedAt.UTC().Format(time.RFC3339))
	}
	return hint
}

// Operable checks whether the box can be operated, returning an error the tenant understands if not.
func (s *Service) operable(b *Box) error {
	switch {
	case b.Status == StatusInterrupted:
		return interruptedErr(b)
	case b.Archived():
		return userErr(409, "box %s is archived (%s); the next call on it restores it from its archived copy", b.ID, b.StatusReason)
	case b.Status == StatusTerminated:
		return userErr(409, "box %s is terminated (%s). %s", b.ID, b.StatusReason, s.terminatedHint(b))
	case b.RestoringCold():
		return userErr(409, "box %s is being restored from its archived copy; call again in a minute", b.ID)
	case b.Status == StatusClaimed:
		return userErr(409, "box %s is still starting; wait for sandbox_status to report ready", b.ID)
	case b.Status == StatusStopping && b.StatusReason != "":
		return userErr(409, "box %s is stopping (%s)", b.ID, b.StatusReason)
	case b.Status == StatusStopping:
		return userErr(409, "box %s is stopping", b.ID)
	case !Operable(b.Status) || !b.Reported():
		return userErr(409, "box %s is not ready (%s)", b.ID, b.Status)
	}
	return nil
}

func (s *Service) mapBoxdError(ctx context.Context, b *Box, err error) error {
	var be *BoxdError
	if errors.As(err, &be) {
		if be.Takeover {
			return s.takeoverLocked(ctx, b)
		}
		return userErr(502, "box %s: %s", b.ID, be.Message)
	}
	if errors.Is(err, ErrBoxUnreachable) || errors.Is(err, context.Canceled) {
		// If the box was stopped mid-call (credits ran out, spot reclaim, a person pressed stop), return why it was stopped.
		readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if fresh, gerr := s.store.Get(readCtx, b.ID); gerr == nil {
			if fresh.Status == StatusFrozen {
				// A spot rescue or idle freeze froze it mid-call, or its VM died and only its disk is left: /work remains either way, its processes may not
				return userErr(409, "box %s was frozen while this call was running (%s); /work is kept. "+
					"Call again and it comes back, on another host if this one is going away; sandbox_procs lists what is still running in it", b.ID, fresh.StatusReason)
			}
			if oerr := s.operable(fresh); oerr != nil {
				return s.withSavedWork(readCtx, fresh, oerr)
			}
		}
		return userErr(502, "box %s did not respond; check sandbox_status", b.ID)
	}
	return err
}

// takeoverLocked is the error for the agent when an old-image box is in a person's hands (boxd returns 423); new-image boxd does not block while someone is on screen.
// It says since when and why the person has it, when it comes back,
// and what can be done meanwhile, so the agent does not open another box and reinstall dependencies for lack of knowing how long to wait.
func (s *Service) takeoverLocked(ctx context.Context, b *Box) error {
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	msg := fmt.Sprintf("box %s is being operated by a person right now", b.ID)
	if t, err := s.store.GetOpenTakeoverByBox(rctx, b.ID); err == nil {
		why := "they took it over themselves in the app"
		if !t.ByHuman {
			why = "a sandbox_takeover asked them to"
		}
		msg += fmt.Sprintf(" (since %s: %s); it comes back when they hand it back, or at %s at the latest", t.CreatedAt.UTC().Format(time.RFC3339), why, t.ExpiresAt.UTC().Format(time.RFC3339))
	} else if r, err := s.store.GetWaitingReviewByBox(rctx, b.ID); err == nil && r.Screen {
		msg += " (trying the review you handed over on this box's screen); it comes back when they leave that screen"
	} else {
		msg += "; it comes back when they hand it back"
	}
	// No need to idle during a takeover: reading still works (new images), so say which calls do.
	meanwhile := "Until then sandbox_exec, sandbox_sync and sandbox_shot answer 423; sandbox_procs, sandbox_status and sandbox_say keep working."
	if slices.Contains(b.BoxdFeatures, FeatureExecReadOnly) {
		meanwhile = "Until then sandbox_sync answers 423, and so does sandbox_exec unless you pass readOnly: true, which runs foreground commands that do not touch the screen (logs, files, status); sandbox_get, sandbox_procs, sandbox_shot of the screen, a window or a URL, sandbox_status and sandbox_say keep working."
	}
	return userErr(423, "%s. %s To keep working on the code meanwhile, start another box and sync it there.", msg, meanwhile)
}

// ExecHuman is a command a person issues from the app: it runs even during a takeover, and the activity log marks it as theirs.
func (s *Service) ExecHuman(ctx context.Context, b *Box, req ExecRequest) (ExecResult, error) {
	if b.Status == StatusFrozen {
		fresh, err := s.Thaw(ctx, b)
		if err != nil {
			return ExecResult{}, err
		}
		*b = *fresh
	}
	if err := s.operable(b); err != nil {
		return ExecResult{}, err
	}
	started := s.now()
	res, err := s.boxd.ExecHuman(ctx, b, b.BoxToken, req)
	s.record(ctx, b, eventFields{Kind: EventExec, Summary: stepCmd(req.Cmd, res, err), Note: req.Note, Actor: ActorHuman, Detail: execDetail(req)}, started, err)
	if err != nil {
		return ExecResult{}, s.mapBoxdError(ctx, b, err)
	}
	_ = s.store.Touch(ctx, b.ID)
	return res, nil
}

func (s *Service) Exec(ctx context.Context, b *Box, req ExecRequest) (ExecResult, error) {
	if req.User != "" && req.User != "root" && !slices.Contains(b.BoxdFeatures, FeatureExecUser) {
		return ExecResult{}, userErr(409, "box %s runs an older image that cannot switch users, so user %q would silently run as root; start a new box for it", b.ID, req.User)
	}
	if req.ReadOnly && req.Background {
		return ExecResult{}, userErr(400, "readOnly is for foreground commands that only read (logs, files, status); start background commands without it")
	}
	if req.ReadyPort != 0 || req.ReadyLog != "" {
		if !req.Background {
			return ExecResult{}, userErr(400, "readyPort and readyLog go with background: true")
		}
		if req.ReadyPort < 0 || req.ReadyPort > 65535 {
			return ExecResult{}, userErr(400, "readyPort must be 1 to 65535")
		}
		if req.ReadyLog != "" {
			if _, err := regexp.Compile(req.ReadyLog); err != nil {
				return ExecResult{}, userErr(400, "readyLog is not a valid regular expression: %v", err)
			}
		}
	}
	if err := s.ready(ctx, b); err != nil {
		return ExecResult{}, err
	}
	has := func(f string) bool { return slices.Contains(b.BoxdFeatures, f) }
	if (req.ReadyPort != 0 || req.ReadyLog != "") && !has(FeatureProcReady) {
		return ExecResult{}, userErr(409, "box %s runs an older image that cannot watch for readiness; start it without readyPort and readyLog and wait for the port or log line yourself, or start a new box", b.ID)
	}
	req.Owner = AgentIDFrom(ctx)
	// Every foreground command gets an id: if the result is lost on the way, sandbox_procs gets it back (old-image boxes cannot, so none is given).
	if has(FeatureExecID) {
		if !execIDRe.MatchString(req.ID) {
			req.ID = NewID()
		}
	} else {
		req.ID = ""
	}
	wantTail := req.TailBytes
	if !has(FeatureExecTail) {
		req.TailBytes = 0
	}
	req.Capture = wantsCapture(b, req) && !req.ReadOnly
	cmd := req.Cmd
	// An older boxd does not know strict and silently ignores it: prepend the line to the command (on the same line, so error line numbers still match).
	if req.Strict && !has(FeatureExecStrict) {
		req.Cmd, req.Strict = "set -eo pipefail; "+req.Cmd, false
	}
	if req.ReadOnly && !has(FeatureExecReadOnly) {
		req.Cmd = "unset DISPLAY WAYLAND_DISPLAY; " + req.Cmd
	}
	started := s.now()
	callCtx, stopWaiting := execCallContext(ctx, req)
	res, err := s.boxd.Exec(callCtx, b, b.BoxToken, req)
	if err != nil && ctx.Err() == nil && errors.Is(context.Cause(callCtx), errExecReturnBy) {
		// Still running when it was time to return to the caller: not an error; the command finishes on the box and the result is fetched by execId
		res, err = ExecResult{ExecID: req.ID, StillRunning: true}, nil
	}
	stopWaiting()
	f := eventFields{Kind: EventExec, Summary: stepCmd(cmd, res, err), Note: req.Note, Detail: execDetail(req)}
	f.setOutcome(req, res, err)
	id := s.record(ctx, b, f, started, err)
	if err != nil {
		var be *BoxdError
		if req.ReadOnly && !has(FeatureExecReadOnly) && errors.As(err, &be) && be.Takeover {
			return ExecResult{}, userErr(423, "box %s is being operated by a person right now, and it runs an older image where readOnly commands wait for them too; wait for them to hand it back (sandbox_procs still works)", b.ID)
		}
		return ExecResult{}, s.mapBoxdError(ctx, b, err)
	}
	if res.StillRunning {
		_ = s.store.Touch(ctx, b.ID)
		return res, nil
	}
	if res.Capture != nil {
		go s.collectStepCapture(*b, id, res.Capture.ID)
		res.Capture = nil
	}
	// Old images do not know tailBytes: cut here (a full-output URL exists only when the box itself truncated).
	if wantTail > 0 && req.TailBytes == 0 && (len(res.Stdout) > wantTail || len(res.Stderr) > wantTail) {
		res.Stdout, res.Stderr, res.Truncated = keepTail(res.Stdout, wantTail), keepTail(res.Stderr, wantTail), true
	}
	_ = s.store.Touch(ctx, b.ID)
	return res, nil
}

// errExecReturnBy is why this side cancels a foreground command at ExecRequest.ReturnBy: the caller gets "still running" first and the command finishes on the box.
var errExecReturnBy = errors.New("the time this call had to return came while the command was still running")

// execSentGrace: after the whole command is sent, wait at least this long before returning early, so immediate refusals by the box (taken over, duplicate id) come back as errors, not as still running.
var execSentGrace = 3 * time.Second

// execCallContext is the ctx for sending a foreground command to the box: with ReturnBy and an id (result retrievable), it is cancelled at that time (errExecReturnBy).
// The clock starts once the whole command is sent: cancelling before it arrives leaves the box unaware of the command and the execId nonexistent (this happens when a thaw or
// a cold-snapshot restore used up most of the round). Once arrived, a command with an id is not reaped by the box along with the connection.
func execCallContext(ctx context.Context, req ExecRequest) (context.Context, func()) {
	if req.ReturnBy.IsZero() || req.Background || req.ID == "" {
		return ctx, func() {}
	}
	cctx, cancel := context.WithCancelCause(ctx)
	var mu sync.Mutex
	var timer *time.Timer
	done := false
	sent := func(info httptrace.WroteRequestInfo) {
		mu.Lock()
		defer mu.Unlock()
		if info.Err == nil && timer == nil && !done {
			timer = time.AfterFunc(max(time.Until(req.ReturnBy), execSentGrace), func() { cancel(errExecReturnBy) })
		}
	}
	return httptrace.WithClientTrace(cctx, &httptrace.ClientTrace{WroteRequest: sent}), func() {
		mu.Lock()
		done = true
		if timer != nil {
			timer.Stop()
		}
		mu.Unlock()
		cancel(nil)
	}
}

// keepTail keeps the last n bytes of s (without a broken half character).
func keepTail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return strings.ToValidUTF8(s[len(s)-n:], "")
}

// execIDRe is the shape of an execId the adapter gives in advance (boxd accepts 6–32 lowercase alphanumerics); others get one from the control.
var execIDRe = regexp.MustCompile(`^[a-z0-9]{6,32}$`)

// FeatureExecStrict / FeatureExecUser: boxd knows exec's strict and user (older versions silently ignore those fields).
// FeatureExecID: foreground commands have ids and results stay on the box, retrievable via GET /procs/{execId}; FeatureExecTail: tailBytes;
// FeatureExecReadOnly: readOnly (no DISPLAY, no screen recording, runs during a takeover).
const (
	FeatureExecStrict   = "exec-strict"
	FeatureExecUser     = "exec-user"
	FeatureExecID       = "exec-id"
	FeatureExecTail     = "exec-tail"
	FeatureExecReadOnly = "exec-readonly"
)

// stepCmd is the command in the step log (visible in the app and sandbox_status): the box's version with secret values masked, if any.
func stepCmd(cmd string, res ExecResult, err error) string {
	if err == nil && res.Cmd != "" {
		return res.Cmd
	}
	return cmd
}

func (s *Service) Sync(ctx context.Context, b *Box, dest, repo string, archive interface{ Read([]byte) (int, error) }) (SyncResult, error) {
	if err := s.ready(ctx, b); err != nil {
		return SyncResult{}, err
	}
	started := s.now()
	res, err := s.boxd.Sync(ctx, b, b.BoxToken, dest, archive)
	s.record(ctx, b, eventFields{Kind: EventSync, Summary: dest, Target: topDir(dest), Repo: repo}, started, err)
	if err != nil {
		return SyncResult{}, s.mapBoxdError(ctx, b, err)
	}
	_ = s.store.Touch(ctx, b.ID)
	return res, nil
}

type Download struct {
	URL         string `json:"url"`
	Name        string `json:"name"`
	Bytes       int64  `json:"bytes"`
	ContentType string `json:"contentType"`
	Archive     bool   `json:"archive"`
	ExpiresAt   string `json:"expiresAt"`
	// ChangedWhileReading: files still being written while the folder was packed (the box hands over the whole archive anyway; these may be half-written).
	ChangedWhileReading []string `json:"changedWhileReading,omitempty"`
	// Inline is the image content, only when small enough: the caller sees it directly without downloading the URL again.
	Inline []byte `json:"-"`
}

// expiringPresigner is offered by S3Artifacts: when a signed URL really stops working (the temporary signing credentials expiring first take precedence).
type expiringPresigner interface {
	PresignGetUntil(ctx context.Context, key string, ttl time.Duration) (string, time.Time, error)
}

// presignGetUntil signs a download URL and returns its real expiry; test Artifacts without that method get now+ttl.
func (s *Service) presignGetUntil(ctx context.Context, key string, ttl time.Duration) (string, time.Time, error) {
	if p, ok := s.artifacts.(expiringPresigner); ok {
		return p.PresignGetUntil(ctx, key, ttl)
	}
	url, err := s.artifacts.PresignGet(ctx, key, ttl)
	return url, s.now().Add(ttl), err
}

// Get is sandbox_get: sign a PUT URL for the box to upload to, then return a one-hour download URL.
// The file is only a temporary transfer to the AI (TransferKey): not counted in the user's storage, and the bucket deletes it after a day.
func (s *Service) Get(ctx context.Context, b *Box, filePath string) (Download, error) {
	// /work saved before spot took the host (spot_rescue.go): an interrupted box returns that copy for the whole /work
	if b.Status == StatusInterrupted && isWorkRoot(filePath) {
		if d, ok := s.savedWorkDownload(ctx, b); ok {
			return d, nil
		}
	}
	if err := s.ready(ctx, b); err != nil {
		return Download{}, err
	}
	name := path.Base(strings.TrimRight(filePath, "/"))
	key := TransferKey(b.TenantID, b.ID, name)
	putURL, err := s.boxFiles.PresignPut(ctx, key, presignPutTTL)
	if err != nil {
		return Download{}, err
	}
	res, err := s.boxd.Get(ctx, b, b.BoxToken, filePath, putURL)
	if err != nil {
		return Download{}, s.mapBoxdError(ctx, b, err)
	}
	_ = s.store.Touch(ctx, b.ID)
	getURL, until, err := s.handOverURL(ctx, key, presignGetTTL)
	if err != nil {
		return Download{}, err
	}
	d := Download{URL: getURL, Name: res.Name, Bytes: res.Bytes, ContentType: res.ContentType, Archive: res.Archive,
		ExpiresAt: until.UTC().Format(time.RFC3339), ChangedWhileReading: res.ChangedWhileReading}
	// Images also bring back their content: a caller wanting a screenshot should not have to take a long URL and download it again.
	// Large ones get only the URL: they would not fit in one tool response and are usually not meant to be viewed directly.
	if isInlineImage(res.ContentType) && res.Bytes > 0 && res.Bytes <= maxInlineImageBytes {
		if png, err := s.artifacts.Get(ctx, key); err == nil {
			d.Inline = png
		} else {
			log.Printf("[boxes] box %s fetching content of %s failed (URL only): %v", b.ID, filePath, err)
		}
	}
	return d, nil
}

// maxInlineImageBytes is the limit for returning an image directly to the caller.
const maxInlineImageBytes = 4 << 20

func isInlineImage(contentType string) bool {
	switch contentType {
	case "image/png", "image/jpeg", "image/webp", "image/gif":
		return true
	}
	return false
}

// SceneAction is sandbox_scene: run JS on the page a person opened at the scene URL.
// When a person uses the version, the page renders on their own device (native touch, no latency),
// not on the box's virtual screen, so the xdotool takeover path cannot reach it; this path can.
func (s *Service) SceneAction(ctx context.Context, b *Box, js string, timeoutSec int) (SceneResult, error) {
	if err := s.ready(ctx, b); err != nil {
		return SceneResult{}, err
	}
	res, err := s.boxd.SceneAction(ctx, b, b.BoxToken, js, timeoutSec)
	if err != nil {
		return SceneResult{}, s.mapBoxdError(ctx, b, err)
	}
	_ = s.store.Touch(ctx, b.ID)
	return res, nil
}

// AddSecrets gives a running box secrets the tenant already stored. Keys created after the claim could otherwise only be synced in as files.
func (s *Service) AddSecrets(ctx context.Context, b *Box, names []string) ([]string, error) {
	if err := s.ready(ctx, b); err != nil {
		return nil, err
	}
	secrets, err := s.decryptSecrets(ctx, b.TenantID, names)
	if err != nil {
		return nil, err
	}
	var missing []string
	for _, n := range names {
		if _, ok := secrets[n]; !ok {
			missing = append(missing, n)
		}
	}
	if len(missing) > 0 {
		e := s.missingSecretsError(ctx, b.TenantID, missing)
		e.Status = 404
		return nil, e
	}
	out, err := s.boxd.Secrets(ctx, b, b.BoxToken, secrets)
	if err != nil {
		return nil, s.mapBoxdError(ctx, b, err)
	}
	if err := s.store.AddSecretNames(ctx, b.ID, names); err != nil {
		log.Printf("[boxes] record secret names of box %s: %v", b.ID, err)
	}
	_ = s.store.Touch(ctx, b.ID)
	return out, nil
}

// Wire switches where a service goes (box / external), or declares a service on a running box (port > 0; targetPort is the port it really listens on in the box).
// Declared services are recorded in boxes.services, so when boxd restarts and the control re-claims they come along rather than vanish.
// A non-nil web also sets whether people can open this service in a browser to see the product: for when showing it comes up after the box is running,
// without a full restart; sandbox_review handing over web marks that port through here too. Only web (no mode, port) changes just the mark, not the routing.
// Marked web must really open: a boxd that reported web-mark takes it too (the scene URL <id>-<key>-<targetPort> opens at once);
// an older boxd does not know it, so the control's record changes only when it already opens (webOpensOnOldBoxd), otherwise 409 says what makes it open.
func (s *Service) Wire(ctx context.Context, b *Box, service, mode string, port, targetPort int, web *bool) (WireResult, error) {
	detail := mode
	if web != nil {
		detail = strings.TrimSpace(detail + " web=" + strconv.FormatBool(*web))
	}
	defer func() { s.recordNow(ctx, b, eventFields{Kind: EventWire, Summary: service, Detail: detail}) }()
	if err := s.ready(ctx, b); err != nil {
		return WireResult{}, err
	}
	webOnly := web != nil && mode == "" && port <= 0 && targetPort <= 0
	// With port and a boxd that can take-over: if name:port is a link or environment address, a service in the box takes it over (same address, the link's connections drop).
	// Old images that cannot: a link's name is refused, since overwriting the link record would leave boxd still routing name:port through the control to the environment's connector,
	// silently sending the name back to dev. Switching mode is always refused: a link has no box / external.
	takeOver := port > 0 && slices.Contains(b.BoxdFeatures, FeatureTakeOver)
	for _, other := range b.Services {
		if other.Name != service || !other.IsLink() {
			continue
		}
		if webOnly {
			return WireResult{}, userErr(409, "%s is a link in this box: its page is served by box %s, so mark the service web in box %s, "+
				"or pass port (and targetPort) to run the service in this box instead", service, other.FromBox, other.FromBox)
		}
		if port <= 0 {
			return WireResult{}, userErr(409, "%s is a link in this box, which has no box or external mode. "+
				"Wire it again with fromBox or fromPort to change where it goes, or pass port (and targetPort) to run the service in the box instead", service)
		}
		if !takeOver {
			return WireResult{}, userErr(409, "%s is a link in this box, and box %s runs boxd %s, which cannot turn a link into a service in the box. "+
				"Wire it again with fromBox or fromPort to change where it goes, or start a new box that declares the service", service, b.ID, b.BoxdVersion)
		}
	}
	// cur is the already-declared service of the same name (not a link).
	var cur *ServiceSpec
	for i := range b.Services {
		if b.Services[i].Name == service && !b.Services[i].IsLink() {
			cur = &b.Services[i]
		}
	}
	spec := ServiceSpec{Name: service, Port: port, TargetPort: targetPort}
	switch {
	case web != nil:
		spec.Web = *web
	case cur != nil:
		// Redeclaring port without web keeps the existing mark, so a URL people could open does not disappear.
		spec.Web = cur.Web
	}
	switch {
	case port > 0:
		if err := validateService("service", spec); err != nil {
			return WireResult{}, userErr(400, "%v", err)
		}
		if rng, _, _ := ParseServiceAddrRange(service); rng != nil {
			return WireResult{}, userErr(400, "address ranges can only be declared when the box starts (sandbox_start services)")
		}
		if missing := MissingFeatures(RequiredFeatures([]ServiceSpec{spec}), b.BoxdFeatures); len(missing) > 0 {
			return WireResult{}, userErr(409, "%v", &BoxdFeatureError{BoxID: b.ID, BoxdVersion: b.BoxdVersion, Missing: missing})
		}
	case targetPort > 0:
		return WireResult{}, userErr(400, "targetPort goes with port: pass both to declare a service, or neither to switch its mode")
	case webOnly:
		if cur == nil {
			return WireResult{}, userErr(404, "%s is not a service of this box (%s): pass port (and targetPort) with web to declare it", service, declaredServices(b))
		}
		if rng, _, _ := ParseServiceAddrRange(service); rng != nil && *web {
			return WireResult{}, userErr(400, "%s is an address range, not one service a person can open; mark a service declared with a name and port", service)
		}
	case mode != "box" && mode != "external":
		return WireResult{}, userErr(400, "mode must be box or external: it is where %s goes. To only mark whether a person opens it in a browser, pass web without mode", service)
	}
	if web != nil && port <= 0 && cur == nil {
		return WireResult{}, userErr(404, "%s is not a service of this box (%s): pass port (and targetPort) with web to declare it", service, declaredServices(b))
	}
	// An older boxd does not know web (extra fields are silently ignored): do not send it, and change the control's record only when it already opens.
	sendWeb := web
	if web != nil && !slices.Contains(b.BoxdFeatures, FeatureWebMark) {
		sendWeb = nil
		target := spec.Target()
		if cur != nil && port <= 0 {
			target = cur.Target()
		}
		if *web {
			ok, first := webOpensOnOldBoxd(b, service, target, s.boxdWebTargets(ctx, b))
			if !ok {
				return WireResult{}, userErr(409, "%s", oldBoxdWebMsg(b, service, first))
			}
		}
	}
	var res WireResult
	var err error
	switch {
	case webOnly && sendWeb == nil:
		// Nothing to change on the older boxd (what opens already opens): return its current wiring table; the mark is added below
		res, err = s.boxd.WireTable(ctx, b, b.BoxToken)
	case takeOver:
		res, err = s.boxd.WireTakeOver(ctx, b, b.BoxToken, service, port, targetPort, sendWeb)
	default:
		res, err = s.boxd.Wire(ctx, b, b.BoxToken, service, mode, port, targetPort, sendWeb)
	}
	if err != nil {
		return WireResult{}, s.mapBoxdError(ctx, b, err)
	}
	if port > 0 {
		if err := s.store.UpsertService(ctx, b.ID, spec); err != nil {
			log.Printf("[boxes] record service declared on box %s: %s: %v", b.ID, service, err)
		}
	}
	if web != nil {
		// Change only the mark (port and targetPort stay). UpsertService cannot clear a mark: web is omitempty, so merging false leaves the old true.
		if err := s.store.SetServiceWeb(ctx, b.ID, service, *web); err != nil {
			log.Printf("[boxes] record web mark of box %s service %s: %v", b.ID, service, err)
		}
		res.Wiring.Services = markWeb(res.Wiring.Services, service, *web)
	}
	_ = s.store.Touch(ctx, b.ID)
	return res, nil
}

// declaredServices lists the box's declared service names (links excluded) for error messages.
func declaredServices(b *Box) string {
	var names []string
	for _, sv := range b.Services {
		if !sv.IsLink() {
			names = append(names, sv.Name)
		}
	}
	if len(names) == 0 {
		return "it has no services yet"
	}
	return "its services: " + strings.Join(names, ", ")
}

// webOpensOnOldBoxd: for a boxd that did not report web-mark (it does not know web marked while running), whether the URL people get would open once marked.
// An older boxd's scene entry opens the first service; one that reported scene-ports also opens a targetPort equal to a service marked web at claim time (or the first service).
// webTargets are the targetPorts boxd has marked web (boxdWebTargets, asked only when needed).
// The second return value is the first service's name (empty if none), for the error message.
func webOpensOnOldBoxd(b *Box, service string, target int, webTargets func() map[int]bool) (bool, string) {
	ports := slices.Contains(b.BoxdFeatures, FeatureScenePorts)
	first := -1
	for i, sv := range b.Services {
		if !sv.IsLink() {
			first = i
			break
		}
	}
	if first < 0 {
		// No services yet: the one being declared becomes boxd's first service
		return len(b.Services) == 0 || ports, ""
	}
	name := b.Services[first].Name
	if name == service {
		return first == 0 || ports, name
	}
	if !ports {
		return false, name
	}
	return b.Services[first].Target() == target || webTargets()[target], name
}

// boxdWebTargets returns a function that asks boxd's wiring table (once): which targetPorts have services boxd considers web.
// If it cannot ask, assume none (better to have it start a new box than hand out a URL that does not open).
func (s *Service) boxdWebTargets(ctx context.Context, b *Box) func() map[int]bool {
	var once sync.Once
	var out map[int]bool
	return func() map[int]bool {
		once.Do(func() {
			out = map[int]bool{}
			hctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			res, err := s.boxd.WireTable(hctx, b, b.BoxToken)
			if err != nil {
				log.Printf("[boxes] box %s wiring table: %v", b.ID, err)
				return
			}
			for _, w := range res.Wiring.Services {
				t := w.TargetPort
				if t == 0 {
					t = w.Port
				}
				if w.Web {
					out[t] = true
				}
			}
		})
		return out
	}
}

// oldBoxdWebMsg is the reply when an older boxd cannot open this service: following it always works.
func oldBoxdWebMsg(b *Box, service, first string) string {
	version := b.BoxdVersion
	if version == "" {
		version = "an older version"
	}
	msg := fmt.Sprintf("box %s runs boxd %s, which can only open a page for its first service and for services marked web when the box started, "+
		"so a person could not open %s from this box. To let them open it, start a new box with sandbox_start and declare %s in services with web: true", b.ID, version, service, service)
	if first != "" && first != service {
		msg += fmt.Sprintf("; or, if the page they should see is %s, mark that one with sandbox_wire {service: %q, web: true}", first, first)
	}
	return msg
}

// markWeb reflects the just-changed mark in the wiring table returned to the caller (boxd does not handle web; that is the control's business).
func markWeb(list []WiredService, name string, web bool) []WiredService {
	for i := range list {
		if list[i].Name == name {
			list[i].Web = web
		}
	}
	return list
}

// WireLink adds a link (F1) on a running box, or points an existing link at another box or port.
// A link with the same name and port changes only the control side (B's boxd already routes name:port through the control); a new name:port needs B's boxd to add a private address.
// Links are recorded in boxes.services: the tunnel finds its way by them, and so does re-claiming after B's boxd restarts.
func (s *Service) WireLink(ctx context.Context, b *Box, spec ServiceSpec) (LinkWireResult, error) {
	defer func() {
		s.recordNow(ctx, b, eventFields{Kind: EventWire, Summary: spec.Name, Detail: "link to " + spec.FromBox})
	}()
	if err := s.ready(ctx, b); err != nil {
		return LinkWireResult{}, err
	}
	if err := validateService("service", spec); err != nil {
		return LinkWireResult{}, userErr(400, "%v", err)
	}
	same := false
	for _, other := range b.Services {
		switch {
		case other.Name == spec.Name && !other.IsLink():
			return LinkWireResult{}, userErr(409, "%s is already a service in this box; a link needs a name of its own", spec.Name)
		case other.Name == spec.Name && other.Port == spec.Port:
			same = true
		}
	}
	resolved, err := s.resolveLinks(ctx, b.TenantID, b.ID, []ServiceSpec{spec})
	if err != nil {
		return LinkWireResult{}, err
	}
	spec = resolved[0]
	if !same {
		if missing := MissingFeatures([]string{FeatureEndpoints}, b.BoxdFeatures); len(missing) > 0 {
			return LinkWireResult{}, userErr(409, "box %s runs boxd %s, which cannot add a link while it runs; declare the link at sandbox_start on a new box", b.ID, b.BoxdVersion)
		}
		if _, err := s.boxd.Endpoints(ctx, b, b.BoxToken, []PrivateEndpoint{{Host: spec.Name, Port: spec.Port}}); err != nil {
			return LinkWireResult{}, s.mapBoxdError(ctx, b, err)
		}
	}
	if err := s.store.UpsertService(ctx, b.ID, spec); err != nil {
		return LinkWireResult{}, err
	}
	_ = s.store.Touch(ctx, b.ID)
	res := LinkWireResult{Links: []LinkView{}}
	if fresh, err := s.store.Get(ctx, b.ID); err == nil {
		res.Links = s.linkViews(ctx, fresh, nil)
	}
	return res, nil
}

// LinkWireResult is the result of sandbox_wire adding or changing a link: all of this box's links and the state of the box each points to.
type LinkWireResult struct {
	Links []LinkView `json:"links"`
}

// ScenePaths sets the path prefixes on the scene URL forwarded to externalBaseUrl.
// Pages calling the environment's API from the scene URL are then same-origin, so the box domain need not be added to the API's CORS allowlist
// (which would open it to the whole box domain, reachable from any tenant's box).
func (s *Service) ScenePaths(ctx context.Context, b *Box, paths []string) (WireResult, error) {
	defer func() {
		s.recordNow(ctx, b, eventFields{Kind: EventWire, Summary: "scenePaths", Detail: strings.Join(paths, " ")})
	}()
	if err := s.ready(ctx, b); err != nil {
		return WireResult{}, err
	}
	res, err := s.boxd.ScenePaths(ctx, b, b.BoxToken, paths)
	if err != nil {
		return WireResult{}, s.mapBoxdError(ctx, b, err)
	}
	_ = s.store.Touch(ctx, b.ID)
	return res, nil
}

type Shot struct {
	URL   string `json:"url"`
	PNG   []byte `json:"-"`
	Bytes int    `json:"bytes"`
	// Window is the window's x,y,w,h on screen for target=window. Image coordinates plus x,y are screen coordinates you can click.
	Window    string `json:"window,omitempty"`
	ExpiresAt string `json:"expiresAt"`
	// Info is what boxd attaches (capturedAt, viewport, tab, waitFor, stable, clipped…), passed to the agent as is.
	// Older boxd has none, so capturedAt is the time the control received the image.
	Info map[string]any `json:"-"`
}

// Shot is sandbox_shot's screenshot: boxd returns PNG directly, the control stores it in S3 and signs a download URL; the PNG is returned too so MCP can attach it.
// ShotRequest is the parameters of one shot. Width, Height, FullPage, DeviceScaleFactor, Mobile, WaitFor are for target=url and tab,
// URLs only for url, StableMs for screen and window, Tab, Port, Reset only for tab.
type ShotRequest struct {
	Target            string
	URL               string
	URLs              []string
	Width             int
	Height            int
	FullPage          bool
	DeviceScaleFactor float64
	Mobile            bool
	WaitFor           string
	StableMs          int
	Tab               string
	Port              int
	Reset             bool
}

// FeatureShotWait: boxd's /shot knows waitFor and stableMs and returns X-Sbx-Shot. Old images silently ignore those fields and capture,
// so the agent would think it waited when it did not; boxes that did not report it are refused first.
// FeatureShotTab: boxd's /shot has target=tab, and url also knows mobile and deviceScaleFactor (old images silently ignore them too).
const (
	FeatureShotWait = "shot-wait"
	FeatureShotTab  = "shot-tab"
)

// checkShotFeatures refuses screenshot parameters this box's boxd cannot do, saying the image is too old and how to work around it.
func checkShotFeatures(b *Box, req ShotRequest) error {
	if (req.WaitFor != "" || req.StableMs > 0) && !slices.Contains(b.BoxdFeatures, FeatureShotWait) {
		return userErr(409, "this box's image predates waitFor and stableMs (it would ignore them and capture at once); start a new box for them, or wait with sandbox_exec before the screenshot")
	}
	if (req.Target == "tab" || req.Mobile || req.DeviceScaleFactor > 0 || req.Reset || req.Tab != "" || req.Port > 0) && !slices.Contains(b.BoxdFeatures, FeatureShotTab) {
		return userErr(409, "this box's image predates target tab, mobile and deviceScaleFactor; start a new box for them")
	}
	return nil
}

// fillURLViewport: when target=url gives only width or height, the other uses this box's default screen size.
// An older boxd needs both (width alone gets the whole pair replaced by the screen size), so fill it in here so old images get the wanted width too.
func fillURLViewport(b *Box, req *ShotRequest) {
	if (req.Width > 0) == (req.Height > 0) {
		return
	}
	w, h := orientationSize(b.Orientation)
	if req.Width <= 0 {
		req.Width = w
	}
	if req.Height <= 0 {
		req.Height = h
	}
}

// ShotFile is one image of a batch URL capture written in the box: which URL, where under /work, how big, and what boxd attached.
type ShotFile struct {
	URL        string         `json:"url"`
	Path       string         `json:"path"`
	Bytes      int            `json:"bytes"`
	CapturedAt string         `json:"capturedAt,omitempty"`
	Viewport   map[string]any `json:"viewport,omitempty"`
	WaitFor    map[string]any `json:"waitFor,omitempty"`
	LoadError  string         `json:"loadError,omitempty"`
	// PageErrors are errors the page itself reported (console, exceptions, failed resources), only when boxd received any.
	PageErrors map[string]any `json:"pageErrors,omitempty"`
}

// ShotURLs captures several URLs at once, leaving the images in the box (/work/.sbx/shots) and returning each relative path.
// The images are not returned to the caller: a batch does not fit in one tool response and is usually meant to be combined or compared in the box.
func (s *Service) ShotURLs(ctx context.Context, b *Box, req ShotRequest) ([]ShotFile, error) {
	if err := s.ready(ctx, b); err != nil {
		return nil, err
	}
	for _, u := range req.URLs {
		if u == "" {
			return nil, userErr(400, "urls must not contain an empty string")
		}
	}
	req.Target = "url"
	if err := checkShotFeatures(b, req); err != nil {
		return nil, err
	}
	fillURLViewport(b, &req)
	files, err := s.boxd.ShotURLs(ctx, b, b.BoxToken, req)
	if err != nil {
		return nil, s.mapBoxdError(ctx, b, err)
	}
	// Counts as one use like a single shot: otherwise an agent capturing URLs batch after batch would still let the box idle into a freeze.
	_ = s.store.Touch(ctx, b.ID)
	s.recordNow(ctx, b, eventFields{Kind: EventShot, Summary: fmt.Sprintf("%d urls", len(req.URLs))})
	return files, nil
}

func (s *Service) Shot(ctx context.Context, b *Box, target, pageURL string) (Shot, error) {
	return s.ShotWith(ctx, b, ShotRequest{Target: target, URL: pageURL})
}

func (s *Service) ShotWith(ctx context.Context, b *Box, req ShotRequest) (Shot, error) {
	if err := s.ready(ctx, b); err != nil {
		return Shot{}, err
	}
	if req.Target == "" {
		req.Target = "screen"
	}
	target, pageURL := req.Target, req.URL
	if target != "screen" && target != "window" && target != "url" && target != "tab" {
		return Shot{}, userErr(400, "target must be screen, window, url or tab")
	}
	if target == "url" && pageURL == "" {
		return Shot{}, userErr(400, "url is required when target is url")
	}
	if err := checkShotFeatures(b, req); err != nil {
		return Shot{}, err
	}
	if target == "url" {
		fillURLViewport(b, &req)
	}
	if target == "screen" {
		s.screenPhone(ctx, b) // the box's screen is a frozen iPhone waiting for someone: resume it before the shot
	}
	reply, err := s.boxd.ShotWith(ctx, b, b.BoxToken, req)
	if err != nil {
		return Shot{}, s.mapBoxdError(ctx, b, err)
	}
	png := reply.PNG
	info := reply.Info
	if info == nil {
		info = map[string]any{}
	}
	if _, ok := info["capturedAt"]; !ok {
		info["capturedAt"] = s.now().UTC().Format("2006-01-02T15:04:05.000Z07:00")
	}
	_ = s.store.Touch(ctx, b.ID)
	key := ArtifactKey(b.TenantID, b.ID, "shots", target+"-"+NewID()+".png")
	if err := s.artifacts.Put(ctx, key, "image/png", png); err != nil {
		return Shot{}, err
	}
	// Recorded as a step: people see what the agent itself captured under "Screenshots and recordings".
	summary := target
	if target == "url" {
		summary = pageURL
	}
	if tab, ok := info["tab"].(map[string]any); ok && target == "tab" {
		if u, _ := tab["url"].(string); u != "" {
			summary = u
		}
	}
	s.recordNow(ctx, b, eventFields{Kind: EventShot, Summary: summary, Media: []StepMedia{{Kind: MediaImage, Key: key, Bytes: int64(len(png))}}})
	getURL, until, err := s.handOverURL(ctx, key, presignGetTTL)
	if err != nil {
		return Shot{}, err
	}
	return Shot{URL: getURL, PNG: png, Bytes: len(png), Window: reply.Window, Info: info, ExpiresAt: until.UTC().Format(time.RFC3339)}, nil
}

type Recording struct {
	Recording   bool   `json:"recording"`
	URL         string `json:"url,omitempty"`
	Bytes       int64  `json:"bytes,omitempty"`
	DurationSec int    `json:"durationSec,omitempty"`
	ExpiresAt   string `json:"expiresAt,omitempty"`
	// Note, Steps: stop returns what this segment tests and each step psbx-mark recorded meanwhile; Next: start returns how to mark steps and finish,
	// stop returns how to view the pictures and add the text people read (selftest.go). Pictures are each step's image, attached by MCP after the result for the agent.
	Note     string          `json:"note,omitempty"`
	Steps    []RecordingStep `json:"steps,omitempty"`
	Next     string          `json:"next,omitempty"`
	Pictures []StepPicture   `json:"-"`
	// Width, Height, Viewport, Tab: returned when target=tab recording starts: how large the video is and which page it records.
	Width    int             `json:"width,omitempty"`
	Height   int             `json:"height,omitempty"`
	Viewport json.RawMessage `json:"viewport,omitempty"`
	Tab      json.RawMessage `json:"tab,omitempty"`
}

// RecordOptions is what record=start records: Target empty or screen records the whole screen; tab records one browser page,
// other fields as for a target=tab screenshot (screen ignores them). Note is what this segment tests (the title people see in the app).
type RecordOptions struct {
	Target            string
	Tab               string
	Port              int
	Width, Height     int
	DeviceScaleFactor float64
	Mobile            bool
	Note              string
}

// FeatureRecordTab: boxd's /shot/record knows target=tab. Old images silently record the whole screen, so boxes that did not report it are refused first.
const FeatureRecordTab = "record-tab"

// Record is sandbox_shot's record=start|stop: on stop the box PUTs the mp4 to a presigned URL and a one-hour download URL is returned.
func (s *Service) Record(ctx context.Context, b *Box, action string, opts RecordOptions) (Recording, error) {
	if err := s.ready(ctx, b); err != nil {
		return Recording{}, err
	}
	switch action {
	case "start":
		req := RecordRequest{Action: "start", Note: opts.Note}
		switch opts.Target {
		case "", "screen":
			s.screenPhone(ctx, b) // it records a frozen iPhone waiting for someone: resume it before recording
		case "tab":
			if !slices.Contains(b.BoxdFeatures, FeatureRecordTab) {
				return Recording{}, userErr(409, "this box's image predates recording a tab (it would record the whole screen instead); start a new box to record just the tab")
			}
			req = RecordRequest{Action: "start", Note: opts.Note, Target: "tab", Tab: opts.Tab, Port: opts.Port, Width: opts.Width, Height: opts.Height,
				DeviceScaleFactor: opts.DeviceScaleFactor, Mobile: opts.Mobile}
		default:
			return Recording{}, userErr(400, "record target must be screen (the whole display) or tab (one page in a browser on the box)")
		}
		res, err := s.boxd.Record(ctx, b, b.BoxToken, req)
		if err != nil {
			return Recording{}, s.mapBoxdError(ctx, b, err)
		}
		_ = s.store.Touch(ctx, b.ID)
		return Recording{Recording: true, Width: res.Width, Height: res.Height, Viewport: res.Viewport, Tab: res.Tab, Next: recordStartNext(b)}, nil
	case "stop":
		name := "screen-" + NewID()
		key := ArtifactKey(b.TenantID, b.ID, "recordings", name+".mp4")
		putURL, err := s.boxFiles.PresignPut(ctx, key, presignPutTTL)
		if err != nil {
			return Recording{}, err
		}
		res, err := s.boxd.Record(ctx, b, b.BoxToken, RecordRequest{Action: "stop", UploadURL: putURL})
		if err != nil {
			return Recording{}, s.mapBoxdError(ctx, b, err)
		}
		_ = s.store.Touch(ctx, b.ID)
		stepMedia, steps, pictures := s.keepTestSteps(ctx, b, name, res.Steps)
		s.recordNow(ctx, b, eventFields{Kind: EventShot, Summary: "screen", Detail: DetailRecord, Note: res.Note,
			Media: append([]StepMedia{{Kind: MediaVideo, Key: key, Bytes: res.Bytes, DurationSec: res.DurationSec}}, stepMedia...)})
		getURL, until, err := s.handOverURL(ctx, key, presignGetTTL)
		if err != nil {
			return Recording{}, err
		}
		out := Recording{URL: getURL, Bytes: res.Bytes, DurationSec: res.DurationSec, ExpiresAt: until.UTC().Format(time.RFC3339), Note: res.Note, Steps: steps, Pictures: pictures}
		if len(stepMedia) > 0 {
			out.Next = describeNext
		}
		return out, nil
	}
	return Recording{}, userErr(400, "record must be start or stop")
}

type RegistryInfo struct {
	Server      string `json:"server"`
	Repository  string `json:"repository"`
	ImagePrefix string `json:"imagePrefix"`
}

type TakeoverInfo struct {
	ID        string `json:"id"`
	Status    string `json:"status"`
	Note      string `json:"note"`
	URL       string `json:"url"`
	ExpiresAt string `json:"expiresAt"`
}

type StatusView struct {
	Orientation string `json:"orientation"`
	Name        string `json:"name,omitempty"`
	ClientName  string `json:"clientName,omitempty"`
	// OriginURL is the address of the AI side that opened the box (the AI client's deep link): the app's "back to the conversation" opens it. People arriving by a share link do not see it.
	OriginURL string `json:"originUrl,omitempty"`
	// Goal is what the opening agent said this box should produce; Steps are the recent actions (oldest first, commands and notes only, no output).
	// When the conversation is closed and another agent takes over, these two tell why and how far it got.
	Goal  string     `json:"goal,omitempty"`
	Steps []BoxEvent `json:"steps,omitempty"`
	// Project is the product line the box belongs to (project.go), given at start; absent if not given.
	Project string `json:"project,omitempty"`
	// Agent is the AI's current state (as in the list): check whether another conversation is still using it before taking over.
	Agent *AgentView `json:"agent,omitempty"`

	// Running is what the box is running now. Notes people leave in the app are not here: REST (app wake, box view) does not fetch them,
	// and MCP's sandbox_status gives them via withMessages only to the agent holding the box.
	Running         *ActivityReport `json:"running,omitempty"`
	ID              string          `json:"id"`
	Status          string          `json:"status"`
	StatusReason    string          `json:"statusReason,omitempty"`
	StartedFrom     string          `json:"startedFrom,omitempty"`
	Lifecycle       string          `json:"lifecycle"`
	InstanceType    string          `json:"instanceType,omitempty"`
	SceneURL        string          `json:"sceneUrl"`
	WebURL          string          `json:"webUrl,omitempty"` // the URL people open to use it: the first service marked web (see ServiceViews)
	TakeoverURL     string          `json:"takeoverUrl"`
	Services        []ServiceView   `json:"services"`
	ExternalBaseURL string          `json:"externalBaseUrl,omitempty"`
	Environment     string          `json:"environment,omitempty"`
	SecretNames     []string        `json:"secrets"`
	IdleTimeoutMin  int             `json:"idleTimeoutMin"`
	// OrientationNote is only in the start response: portrait was asked but the box image cannot rotate, so it opened landscape (Box.OrientationNote).
	OrientationNote string `json:"orientationNote,omitempty"`
	// IdleTimeoutNote is only present when the requested idleTimeoutMin exceeded the limit (MaxIdleTimeoutMin): it says the limit was used.
	IdleTimeoutNote string        `json:"idleTimeoutNote,omitempty"`
	Size            Size          `json:"size"`
	VCPUs           int           `json:"vcpus"`
	MemoryGB        int           `json:"memoryGb"`
	Placement       string        `json:"placement,omitempty"`
	FrozenAt        string        `json:"frozenAt,omitempty"`
	CreatedAt       string        `json:"createdAt"`
	ClaimedAt       string        `json:"claimedAt,omitempty"`
	ReadyAt         string        `json:"readyAt,omitempty"`
	LastUsedAt      string        `json:"lastUsedAt,omitempty"`
	TerminatedAt    string        `json:"terminatedAt,omitempty"`
	Interrupted     *Interruption `json:"interrupted,omitempty"`
	Health          *Health       `json:"health,omitempty"`
	HealthError     string        `json:"healthError,omitempty"`
	Wiring          *WiringTable  `json:"wiring,omitempty"`
	Takeover        *TakeoverInfo `json:"takeover,omitempty"`
	Registry        *RegistryInfo `json:"registry,omitempty"`
	// Links are this box's links to other boxes; LinkedFrom are other boxes' links to this one (F1).
	Links      []LinkView `json:"links,omitempty"`
	LinkedFrom []LinkRef  `json:"linkedFrom,omitempty"`

	// StopsAt is the earliest time idle rules reclaim the box for good (/work with it), pushed back by every use; absent if none (retention.go).
	StopsAt string `json:"stopsAt,omitempty"`
	// RestorableUntil is only on boxes reclaimed by idle rules that can still come back: archived ones (Archived) restore automatically when opened before it,
	// and reclaimed ones whose frozen export is still kept come back as the same box via sandbox_start { restore } before it.
	RestorableUntil string `json:"restorableUntil,omitempty"`
	// Archived is an archived box (status archived): when it was archived, how long the cold snapshot is kept, its S3 size (billed as artifact_storage).
	Archived *ArchivedView `json:"archived,omitempty"`
	// Freeze is when idle rules freeze it and what keeps it from freezing now (freeze_outlook.go); only microVM boxes that can freeze have it.
	Freeze *FreezeOutlook `json:"freeze,omitempty"`
	// Resident is a resident box (PUT /v1/boxes/:id/resident): idle rules do not reclaim (archive) it; it still freezes when unused and wakes on open or call.
	Resident bool `json:"resident,omitempty"`

	// BoxdVersion is the box's boxd version: what boxd just reported if reachable (correct across restarts and upgrades), else the one from the last heartbeat.
	// ImageID is the image the box opened from (MICROVM_IMAGE_ID for microVM, AMI for EC2), so checking an image change needs no journalctl or /.psbx-source.json read in the box.
	BoxdVersion string `json:"boxdVersion,omitempty"`
	ImageID     string `json:"imageId,omitempty"`

	// Egress is the box's outbound egress (shared, or dedicated with the account's fixed IP, egress.go); Persist are the mounted account persistent folders (persist.go).
	Egress  *BoxEgressView `json:"egress,omitempty"`
	Persist []PersistView  `json:"persist,omitempty"`

	// Designs is how many drafts this box has ({"draft": n}); Stage is whether the AI's latest submission was a draft or a review (designs.go).
	// Boxes that never drew a draft have neither.
	Designs map[string]int `json:"designs,omitempty"`
	Stage   string         `json:"stage,omitempty"`
}

// ArchivedView is sandbox_status's archived.
type ArchivedView struct {
	At          string `json:"at,omitempty"`
	Until       string `json:"until"`
	StoredBytes int64  `json:"storedBytes"`
}

// MaxIdleTimeoutMin is the limit for idleTimeoutMin (7 days). idleTimeoutMin is how long a box goes without a call before it is reclaimed (/work with it),
// frozen boxes included (reaper.reclaimFrozen); freezing itself still happens after freezeAfter of idling.
// Without a limit a frozen box could stay for months, holding snapshot storage all along. Anything over it uses the limit.
const MaxIdleTimeoutMin = 7 * 24 * 60

// IdleTimeoutCapNote is the sentence returned to the caller when idleTimeoutMin exceeds the limit and the limit is used; "" otherwise.
func IdleTimeoutCapNote(requested int) string {
	if requested <= MaxIdleTimeoutMin {
		return ""
	}
	return fmt.Sprintf("idleTimeoutMin %d is over the limit of %d (7 days), so the box uses %d: it is archived after at most 7 days without a call, frozen or not.", requested, MaxIdleTimeoutMin, MaxIdleTimeoutMin)
}

func fmtTime(t *time.Time) string {
	if t == nil {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

// Status is sandbox_status: the table's state plus boxd's live health (probed only when ready), wiring table, takeover and registry info.
func (s *Service) Status(ctx context.Context, b *Box) StatusView {
	v := StatusView{
		ID: b.ID, Status: PublicStatus(b), StatusReason: b.StatusReason, StartedFrom: b.StartedFrom, Lifecycle: b.Lifecycle,
		InstanceType: b.InstanceType, SceneURL: s.SceneURL(b), TakeoverURL: s.BoxPageURL(b),
		ExternalBaseURL: b.ExternalBaseURL, SecretNames: b.SecretNames, IdleTimeoutMin: b.IdleTimeoutMin,
		Name: b.Name, ClientName: b.ClientName, OriginURL: b.OriginURL, Goal: b.Goal, Project: b.Project, Orientation: b.Orientation, Size: b.Size.OrOne(), VCPUs: b.Size.VCPUs(), MemoryGB: b.Size.MemoryGB(),
		CreatedAt: b.CreatedAt.UTC().Format(time.RFC3339), ClaimedAt: fmtTime(b.ClaimedAt), ReadyAt: fmtTime(b.ReadyAt),
		LastUsedAt: fmtTime(b.LastUsedAt), TerminatedAt: fmtTime(b.TerminatedAt), Resident: b.Resident,
	}
	v.Services, v.WebURL = s.ServiceViews(b)
	v.Placement = b.PlacementKind
	if b.Egress == EgressDedicated {
		v.Egress = s.EgressStatus(ctx, b)
	}
	v.Persist = s.BoxPersist(ctx, b)
	if sums, err := s.store.DesignSummaries(ctx, []string{b.ID}); err != nil {
		log.Printf("[designs] summary %s: %v", b.ID, err)
	} else if sum := sums[b.ID]; sum != nil {
		v.Designs, v.Stage = sum.Counts, sum.Stage
	}
	if b.EnvironmentID != "" && s.environments != nil {
		v.Environment = s.environments.Name(ctx, b.TenantID, b.EnvironmentID)
	}
	if b.FrozenAt != nil {
		v.FrozenAt = fmtTime(b.FrozenAt)
	}
	if at := s.StopsAt(b); !at.IsZero() {
		v.StopsAt = at.UTC().Format(time.RFC3339)
	}
	if until := s.restorableUntil(b); !until.IsZero() {
		v.RestorableUntil = until.UTC().Format(time.RFC3339)
	}
	if b.Archived() {
		v.Archived = &ArchivedView{At: fmtTime(b.ColdAt), Until: ColdUntil(b).UTC().Format(time.RFC3339), StoredBytes: b.ColdBytes}
	}
	if b.Status == StatusInterrupted {
		at := b.CreatedAt
		if b.TerminatedAt != nil {
			at = *b.TerminatedAt
		}
		v.Interrupted = &Interruption{Reason: b.StatusReason, At: at}
	}
	if Operable(b.Status) && b.Reported() {
		hctx, cancel := context.WithTimeout(ctx, 4*time.Second)
		h, err := s.boxd.Health(hctx, b, b.BoxToken)
		cancel()
		if err != nil {
			v.HealthError = err.Error()
		} else {
			v.Health = &h
			v.Wiring = h.Wiring
			if h.Interrupted != nil {
				v.Interrupted = h.Interrupted
			}
		}
	}
	attachProxyErrors(v.Services, v.Health)
	v.BoxdVersion, v.ImageID = b.BoxdVersion, b.ImageID
	if v.Health != nil && v.Health.BoxdVersion != "" {
		v.BoxdVersion = v.Health.BoxdVersion
	}
	if Operable(b.Status) && b.Reported() {
		actx, cancel := context.WithTimeout(ctx, 4*time.Second)
		if act, err := s.boxd.Activity(actx, b, b.BoxToken); err == nil {
			act.markMine(AgentIDFrom(ctx))
			annotateContainers(act.Containers)
			v.Running = &act
		}
		cancel()
	}
	v.Freeze = s.freezeOutlook(ctx, b, v.Health)
	// Published versions (F2): ask the box how they are while it runs; when it is not running they cannot be seen, so "starting" becomes unknown.
	if Operable(b.Status) && b.Reported() {
		runs := s.runViews(ctx, b, v.Running)
		for i := range v.Services {
			if r, ok := runs[v.Services[i].Name]; ok {
				v.Services[i].Run = r
			}
		}
	} else {
		for i := range v.Services {
			if r := v.Services[i].Run; r != nil && r.State == "starting" {
				r.State = "unknown"
			}
		}
	}
	v.Steps = s.Steps(ctx, b)
	v.Agent = s.AgentStates(ctx, b.TenantID, []*Box{b})[b.ID]
	// link (F1): outgoing links (the other box's state plus boxd's connection counts and reasons) and incoming ones (live boxes of the same tenant).
	v.Links = s.linkViews(ctx, b, v.Health)
	if b.TenantID != "" {
		if from, err := s.store.LinkedFrom(ctx, b.TenantID, b.ID); err == nil && len(from) > 0 {
			v.LinkedFrom = from
		}
	}
	if t, err := s.store.GetOpenTakeoverByBox(ctx, b.ID); err == nil {
		v.Takeover = s.takeoverInfo(ctx, b, t)
	}
	if s.registry != nil && b.TenantID != "" {
		v.Registry = &RegistryInfo{Server: s.registry.Server(), Repository: TenantRepository(b.TenantID), ImagePrefix: s.registry.ImagePrefix(b.TenantID)}
	}
	return v
}

// attachProxyErrors puts the scene URL forwarding failures boxd reported into the matching service's lastProxyError by targetPort (so a scene URL 502 while curl in the box
// gets 200 shows which hop failed). When one port has several names, each gets it.
func attachProxyErrors(services []ServiceView, h *Health) {
	if h == nil {
		return
	}
	for _, e := range h.SceneErrors {
		if e.Port == 0 {
			continue
		}
		for i := range services {
			port := services[i].TargetPort
			if port == 0 {
				port = services[i].Port
			}
			if port == e.Port && services[i].FromBox == "" {
				pe := e
				services[i].LastProxyError = &pe
			}
		}
	}
}

// RefreshRegistryLogins pushes new ECR tokens into running boxes every 10 hours (ECR tokens expire after 12 hours).
func (s *Service) RefreshRegistryLogins(ctx context.Context, live []*Box) {
	if s.registry == nil {
		return
	}
	for _, b := range live {
		if !Operable(b.Status) || !b.Reported() || !s.registryDue(b) {
			continue
		}
		if err := s.refreshRegistry(ctx, b); err != nil {
			log.Printf("[boxes] registry refresh on %s: %v", b.ID, err)
		}
	}
}

// registryDue reports whether this box's docker login needs renewing: last renewed over registryRefresh ago (counted from the claim if this control never recorded one).
func (s *Service) registryDue(b *Box) bool {
	if s.registry == nil || b.ClaimedAt == nil {
		return false
	}
	s.registryMu.Lock()
	last, ok := s.registryTime[b.ID]
	s.registryMu.Unlock()
	if !ok {
		last = *b.ClaimedAt
	}
	return s.now().Sub(last) >= registryRefresh
}

// refreshRegistry renews a box's docker login: get a new 12-hour token for the tenant, send it into boxd, record the time.
func (s *Service) refreshRegistry(ctx context.Context, b *Box) error {
	login, err := s.registry.Login(ctx, b.TenantID)
	if err != nil {
		return fmt.Errorf("registry login: %w", err)
	}
	if err := s.boxd.Registry(ctx, b, b.BoxToken, login); err != nil {
		return err
	}
	s.registryMu.Lock()
	s.registryTime[b.ID] = s.now()
	s.registryMu.Unlock()
	return nil
}

// ---- pinned versions ----

func (s *Service) PublishVersion(ctx context.Context, tenantID string, v *Version) error {
	v.Service, v.Label, v.Image = strings.TrimSpace(v.Service), strings.TrimSpace(v.Label), strings.TrimSpace(v.Image)
	if v.Service == "" || v.Label == "" || v.Image == "" {
		return userErr(400, "service, label and image are required")
	}
	if s.registry == nil {
		return userErr(503, "tenant registry is not configured on this control plane")
	}
	prefix := s.registry.ImagePrefix(tenantID)
	if !strings.HasPrefix(v.Image, prefix) {
		return userErr(400, "image must be inside your registry namespace: %s<tag> (push it from the box first)", prefix)
	}
	v.ID = NewID()
	v.TenantID = tenantID
	if err := s.store.InsertVersion(ctx, v); err != nil {
		if strings.Contains(err.Error(), "already exists") {
			return userErr(409, "%v", err)
		}
		return err
	}
	return nil
}

// ---- secrets ----

func (s *Service) SetSecret(ctx context.Context, tenantID, name, value string) error {
	if !SecretNameRe.MatchString(name) {
		return userErr(400, "secret name must match %s", SecretNameRe.String())
	}
	if value == "" {
		return userErr(400, "value is required")
	}
	if len(value) > 64<<10 {
		return userErr(400, "value must be at most 64 KB")
	}
	ct, err := s.cipher.Encrypt(value)
	if err != nil {
		return err
	}
	return s.store.UpsertSecret(ctx, tenantID, name, ct)
}

// BoxdDisk asks a running box for disk usage (sandbox_status's disk). When several agents share a box and the disk is nearly full,
// nobody dares clean up without seeing how much /work, caches and /dev/shm each use and whose they are.
// Only for MCP's sandbox_status: boxd has to run du (up to about 5 seconds, cached 30 seconds), a cost the app's polled REST need not pay.
// Returns nil when not running, an older boxd (no /disk) or unmeasurable, and the caller omits the field.
func (s *Service) BoxdDisk(ctx context.Context, b *Box) json.RawMessage {
	if !Operable(b.Status) || !b.Reported() {
		return nil
	}
	dctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	raw, err := s.boxd.Disk(dctx, b, b.BoxToken)
	if err != nil {
		return nil
	}
	return raw
}

// BoxdActivity asks what the box is running now (for the app's "running").
func (s *Service) BoxdActivity(ctx context.Context, b *Box) (ActivityReport, error) {
	if err := s.operable(b); err != nil {
		return ActivityReport{}, err
	}
	act, err := s.boxd.Activity(ctx, b, b.BoxToken)
	if err != nil {
		return ActivityReport{}, s.mapBoxdError(ctx, b, err)
	}
	act.markMine(AgentIDFrom(ctx))
	return act, nil
}

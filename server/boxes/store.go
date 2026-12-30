package boxes

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/lib/pq"
)

// store.go reads and writes boxes, box_versions, secrets, takeovers and relay_viewers, plus read-only queries on api_keys and tenants.
// Status changes only through Transition; timestamps follow the status.

var ErrNotFound = errors.New("not found")

type ServiceSpec struct {
	Name string `json:"name"`
	Port int    `json:"port"`
	// TargetPort is the port the tenant's program actually listens on inside the box; 0 means the same as port. Others still dial name:port.
	// Ports 80 and 9095 belong to boxd, so a service declared on either must set it. Only sent to boxd that reported the targetport feature.
	TargetPort int `json:"targetPort,omitempty"`
	// Web means "a person can open this in a browser and see the product itself".
	// The app's "open and use" only appears for boxes with this flag: a box that only declares an API opens to a page of JSON, not the product.
	// The agent declares it rather than the system guessing: it knows best what it is running this time.
	Web bool `json:"web,omitempty"`
	// A non-empty FromBox makes this a link (F1): inside the box this name points at another box of the same tenant; name:port is routed by control to
	// that box's fromPort (default: the same-named service's targetPort there, or port if there is none). A link has no web or targetPort.
	FromBox  string `json:"fromBox,omitempty"`
	FromPort int    `json:"fromPort,omitempty"`
	// A non-empty Version means "run a published version when the box starts" (F2): it holds the resolved version id, and Image is that version's image;
	// ContainerPort is the port the program in the container listens on (0 means use the image's EXPOSE). Run is the background command control starts for it in the box.
	// Image and Run are filled by control only: values sent by the agent are always dropped.
	Version       string      `json:"version,omitempty"`
	Image         string      `json:"image,omitempty"`
	ContainerPort int         `json:"containerPort,omitempty"`
	Run           *ServiceRun `json:"run,omitempty"`
	// Env only goes with version: extra environment variables for the version's container, appended after the environment's file (--env-file); same names override it.
	// E.g. turn off this copy's queue consumers and schedules, or tag Sentry as psbx. Shown in sandbox_status, so no secrets.
	Env map[string]string `json:"env,omitempty"`
}

// ServiceRun records how a published version was started in the box (kept in the services JSON; started once per claim):
// Label and EnvService are the resolved label and the version's registered service name; BgID and LogPath are its background command; Error is why it could not even start.
type ServiceRun struct {
	Label      string `json:"label,omitempty"`
	EnvService string `json:"envService,omitempty"`
	BgID       string `json:"bgId,omitempty"`
	LogPath    string `json:"logPath,omitempty"`
	StartedAt  string `json:"startedAt,omitempty"`
	Error      string `json:"error,omitempty"`
}

// started reports whether this claim has already started (or tried to start) it.
func (r *ServiceRun) started() bool { return r != nil && (r.BgID != "" || r.Error != "") }

// IsLink reports whether this entry is a link (the name points at another box).
func (s ServiceSpec) IsLink() bool { return s.FromBox != "" }

// Target is the port this service actually listens on inside the box.
func (s ServiceSpec) Target() int {
	if s.TargetPort > 0 {
		return s.TargetPort
	}
	return s.Port
}

type Box struct {
	Orientation        string
	OrientationNote    string // not stored; only in Start's response: portrait was asked for but the box's boxd cannot rotate, so it opened landscape (landscapeFallbackNote)
	ID                 string
	Name               string // name the agent gave the box at start; the list page uses it as the title
	ClientName         string // which agent is using it (claude-code, codex…), as reported in the MCP handshake
	OriginURL          string // address of the AI client that opened the box (its deep link), recorded once at start; the app's "back to the AI" opens it (origin.go)
	EnvironmentID      string // environment attached via sandbox_start { environment }; empty means none
	ImageID            string // AMI used to boot EC2; for microVM boxes the box image id at start (MICROVM_IMAGE_ID); empty for boxes opened before either was recorded
	TenantID           string
	Status             string
	StatusReason       string
	StartedFrom        string
	InstanceID         string
	InstanceType       string
	Lifecycle          string
	AvailabilityZone   string
	PrivateIP          string
	PublicIP           string
	SceneHost          string
	SceneKey           string // key of the scene URL <id>-<key> (scene.go); empty for boxes opened before migration 048
	PosterKey          string // last frame kept before freezing (migration 052); empty if none
	BoxToken           string
	Services           []ServiceSpec
	ExternalBaseURL    string
	SecretNames        []string
	Toolchains         []string
	IdleTimeoutMin     int
	MeteredUntil       *time.Time
	EgressBytesMetered int64
	CreatedAt          time.Time
	ClaimedAt          *time.Time
	ReadyAt            *time.Time
	LastUsedAt         *time.Time
	TerminatedAt       *time.Time
	UpdatedAt          time.Time

	// Placement layer: ec2 or microvm; Ref is the ec2 instance id or the microvm "<hostId>/<slot>"; control and edge reach the box at PrivateIP plus these ports,
	// port 0 meaning EC2's fixed ports (control's BOX_API_PORT / BOX_SCENE_PORT).
	PlacementKind string
	PlacementRef  string
	BoxdPort      int
	ScenePort     int
	RateKey       string
	FrozenAt      *time.Time
	Size          Size // slots used (0.5, 1, 2, 4); one slot is 2 vCPU + 8 GiB; EC2 placement always boots a one-slot machine
	// ParkedURI is the S3 prefix a frozen box was exported to (migration 073); empty means it is only on the host (or not frozen).
	// A frozen box with this survives losing its host: the next resume imports it from here onto a host with a free slot.
	ParkedURI string

	// BoxdVersion and BoxdFeatures are the version and capabilities boxd reports at check-in and on heartbeats (migration 055);
	// old boxd does not report features, so it is empty. New fields (targetPort) are only sent to boxes that reported the matching feature.
	BoxdVersion  string
	BoxdFeatures []string

	// ScreenInUse is the heartbeat's "is there anything to see on the virtual screen" (an attached phone, or a window on X).
	// The app uses it to tell boxes where the AI is driving a screen apart from headless hosts.
	ScreenInUse bool

	// Goal is the purpose the agent stated at start (migration 058); an agent taking over learns what to build from it plus the steps done so far.
	Goal string
	// Project is the product line the box belongs to (migration 128, optional in sandbox_start): the app's home groups cards by it; empty means unspecified.
	Project string
	// AgentID is the last agent that used this box (the adapter's X-Psbx-Agent); empty means unknown.
	AgentID string
	// Employee marks a box opened by one of the hosted version's AI employees (migration 078, Principal.Employee at start): always charged, credit-gated, frozen when credits run out.
	// Boxes the person opens directly are free until direct-use charging starts, then follow the same rules (migration 138, credits.DirectCharge).
	Employee bool
	// System marks a box opened by the hosted version for system work on the member's behalf (migration 138, Principal.System: demo screenshots, reading public pages, post checks):
	// not the member's own use, so always free; not charged or credit-gated even after direct-use charging starts.
	System bool
	// ScreenChangedAt is the heartbeat's "last time the virtual screen changed"; nil means boxd did not report it (old version or no screen).
	ScreenChangedAt *time.Time
	// Egress is the outbound exit (migration 086): empty is shared (the host's IP); EgressDedicated is the account's fixed IP (egress.go).
	Egress             string
	EgressAllocationID string
	EgressID           string
	// Persist lists the account's persistent folders mounted at /persist/<name> at start (migration 086, persist.go).
	Persist []string
	// PersonSeenAt is the last time a person had this box open in the app (box page, review, open and use, takeover; migration 095): within personSeenFor it counts as in use,
	// and the reaper does not freeze it. Separate from LastUsedAt, which is the AI's last use: a person watching does not mean the AI is working.
	PersonSeenAt *time.Time
	// Resident marks a resident box (migration 096, PUT /v1/boxes/:id/resident): idle rules do not reclaim (archive) it; it still freezes when unused and wakes when opened or called.
	Resident bool
	// WokenAheadAt is when a frozen box awaiting review was woken ahead because a person opened the app (migration 107, wake_ahead.go); nobody has used it since, and it has not refrozen.
	WokenAheadAt *time.Time
	// WokenAheadUntil is how long a woken-ahead box stays awake waiting for the person (migration 133): wakeAheadFor after waking when the app woke it,
	// or that round's hold_until for wake-all (review_wake.go). Until someone uses it the reaper does not freeze it; cleared once used or refrozen.
	WokenAheadUntil *time.Time
	// KeptFrozenAt is when the box was frozen before being woken ahead (migration 107): waking ahead is not use, so reclaim counts from this, not the refrozen FrozenAt. Cleared once used.
	KeptFrozenAt *time.Time
	// ColdURI is the cold snapshot prefix (migration 109, cold.go): a box reclaimed by idle rules (terminated) with this is archived, and opening it cold-boots it back.
	ColdURI string
	// ColdBytes is the compressed size of the cold snapshot on S3 (billed on it); ColdAt is when it was taken and archived.
	ColdBytes int64
	ColdAt    *time.Time
	// ColdRestoreAt is set while restoring from the cold snapshot: the start time (the reaper's boot deadline counts from it); nil once restored or failed.
	ColdRestoreAt *time.Time
	// StopRequestedAt is when someone stopped this box (migration 110, StopAndArchive): the box stays frozen until the reaper archives it; cleared if it wakes again.
	StopRequestedAt *time.Time
	// Freezing means the reaper was freezing it when this row was read (freezingNow): status is still ready, but the snapshot is half written and it cannot take requests (Asleep).
	Freezing bool
}

const (
	PlacementEC2     = "ec2"
	PlacementMicroVM = "microvm"
)

// Reported reports whether boxd has checked in: only then does control know public_ip, and only then is last_used_at filled.
func (b *Box) Reported() bool { return b.LastUsedAt != nil && b.PrivateIP != "" }

// Asleep means the box must be woken before use: frozen, or being frozen by the reaper (outwardStatus). Waking for a person, URL, link or port uses it to decide on thawShared.
func (b *Box) Asleep() bool { return outwardStatus(b.Status, b.Freezing) == StatusFrozen }

type Version struct {
	ID        string
	TenantID  string
	Service   string
	Label     string
	Image     string
	GitSha    string
	Note      string
	CreatedAt time.Time
}

type SecretMeta struct {
	Name      string
	CreatedAt time.Time
	UpdatedAt time.Time
}

const (
	TakeoverWaiting   = "waiting"
	TakeoverActive    = "active"
	TakeoverReturned  = "returned"
	TakeoverExpired   = "expired"
	TakeoverCancelled = "cancelled"
)

type Takeover struct {
	ID         string
	BoxID      string
	TenantID   string
	Status     string
	Note       string
	ReturnNote string
	ByHuman    bool // a person pressed take over in the app; false means the agent asked for one with sandbox_takeover
	// ReturnCheck is a bash command run in the box when the person presses hand back (given when the takeover was opened); empty means no check. See Service.ReturnTakeover.
	ReturnCheck string
	ExpiresAt   time.Time
	CreatedAt   time.Time
	TakenAt     *time.Time
	ReturnedAt  *time.Time
}

func (t *Takeover) Open() bool { return t.Status == TakeoverWaiting || t.Status == TakeoverActive }

type Store struct {
	db *sql.DB
}

func NewStore(db *sql.DB) *Store { return &Store{db: db} }

// freezingNow: the reaper is freezing this box (BeginFreeze's hold has not expired), by the database clock.
const freezingNow = `COALESCE(freezing_until > now(), false)`

const boxCols = `id, tenant_id, status, status_reason, started_from, instance_id, instance_type, lifecycle, availability_zone,
	private_ip, public_ip, scene_host, box_token, services, external_base_url, secret_names, idle_timeout_min, metered_until,
	egress_bytes_metered, created_at, claimed_at, ready_at, last_used_at, terminated_at, updated_at,
	placement_kind, placement_ref, boxd_port, scene_port, rate_key, frozen_at, size, toolchains, name, client_name, environment_id, image_id, scene_key, poster_key,
	boxd_version, boxd_features, screen_in_use, goal, agent_id, screen_changed_at, orientation, parked_uri, origin_url, employee, egress, persist,
	person_seen_at, resident, woken_ahead_at, woken_ahead_until, kept_frozen_at, cold_uri, cold_bytes, cold_at, cold_restore_at, stop_requested_at, project,egress_id,egress_allocation_id, system_work, ` + freezingNow

func scanBox(row interface{ Scan(...any) error }) (*Box, error) {
	var b Box
	var tenant, startedFrom, sceneKey sql.NullString
	var services []byte
	var metered, claimed, ready, lastUsed, terminated, frozen, screenChanged, personSeen, wokenAhead, wokenAheadUntil, keptFrozen, coldAt, coldRestore, stopRequested sql.NullTime
	err := row.Scan(&b.ID, &tenant, &b.Status, &b.StatusReason, &startedFrom, &b.InstanceID, &b.InstanceType, &b.Lifecycle,
		&b.AvailabilityZone, &b.PrivateIP, &b.PublicIP, &b.SceneHost, &b.BoxToken, &services, &b.ExternalBaseURL,
		pq.Array(&b.SecretNames), &b.IdleTimeoutMin, &metered, &b.EgressBytesMetered, &b.CreatedAt, &claimed, &ready,
		&lastUsed, &terminated, &b.UpdatedAt, &b.PlacementKind, &b.PlacementRef, &b.BoxdPort, &b.ScenePort, &b.RateKey, &frozen, &b.Size, pq.Array(&b.Toolchains), &b.Name, &b.ClientName, &b.EnvironmentID, &b.ImageID, &sceneKey, &b.PosterKey,
		&b.BoxdVersion, pq.Array(&b.BoxdFeatures), &b.ScreenInUse, &b.Goal, &b.AgentID, &screenChanged, &b.Orientation, &b.ParkedURI, &b.OriginURL, &b.Employee,
		&b.Egress, pq.Array(&b.Persist), &personSeen, &b.Resident, &wokenAhead, &wokenAheadUntil, &keptFrozen, &b.ColdURI, &b.ColdBytes, &coldAt, &coldRestore, &stopRequested, &b.Project, &b.EgressID, &b.EgressAllocationID, &b.System, &b.Freezing)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	b.TenantID = tenant.String
	b.StartedFrom = startedFrom.String
	b.SceneKey = sceneKey.String
	if len(services) > 0 {
		if err := json.Unmarshal(services, &b.Services); err != nil {
			return nil, fmt.Errorf("box %s services: %w", b.ID, err)
		}
	}
	if b.Services == nil {
		b.Services = []ServiceSpec{}
	}
	if b.SecretNames == nil {
		b.SecretNames = []string{}
	}
	if b.Toolchains == nil {
		b.Toolchains = []string{}
	}
	if b.BoxdFeatures == nil {
		b.BoxdFeatures = []string{}
	}
	if b.Persist == nil {
		b.Persist = []string{}
	}
	b.MeteredUntil = nullTime(metered)
	b.ClaimedAt = nullTime(claimed)
	b.ReadyAt = nullTime(ready)
	b.LastUsedAt = nullTime(lastUsed)
	b.TerminatedAt = nullTime(terminated)
	b.FrozenAt = nullTime(frozen)
	b.ScreenChangedAt = nullTime(screenChanged)
	b.PersonSeenAt = nullTime(personSeen)
	b.WokenAheadAt = nullTime(wokenAhead)
	b.WokenAheadUntil = nullTime(wokenAheadUntil)
	b.KeptFrozenAt = nullTime(keptFrozen)
	b.ColdAt = nullTime(coldAt)
	b.ColdRestoreAt = nullTime(coldRestore)
	b.StopRequestedAt = nullTime(stopRequested)
	return &b, nil
}

func nullTime(t sql.NullTime) *time.Time {
	if !t.Valid {
		return nil
	}
	v := t.Time
	return &v
}

func scanBoxes(rows *sql.Rows, err error) ([]*Box, error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Box
	for rows.Next() {
		b, err := scanBox(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// InsertSpare inserts a spare box (machine just booted); box_token is the boot token, and the scene key is fixed now and not changed on claim.
func (s *Store) InsertSpare(ctx context.Context, b *Box) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO boxes (id, status, lifecycle, instance_id, instance_type, availability_zone, private_ip, scene_host, box_token, scene_key)
		VALUES ($1, 'spare', $2, $3, $4, $5, $6, $7, $8, $9)`,
		b.ID, b.Lifecycle, b.InstanceID, b.InstanceType, b.AvailabilityZone, b.PrivateIP, b.SceneHost, b.BoxToken, nullString(b.SceneKey))
	return err
}

// nullString writes an empty string as NULL (a NULL scene_key means a box opened before migration 048, without a key).
func nullString(v string) sql.NullString { return sql.NullString{String: v, Valid: v != ""} }

// InsertCold inserts a cold-started box: the machine boots for this tenant and is claimed as soon as it checks in. box_token is already the claim token.
// last_used_at stays NULL until boxd checks in (Reported): during boot the reaper does not retry the claim, and the boot deadline still applies.
func (s *Store) InsertCold(ctx context.Context, b *Box) error {
	services, err := json.Marshal(b.Services)
	if err != nil {
		return err
	}
	startedFrom := b.StartedFrom
	if startedFrom == "" {
		startedFrom = StartedFromCold
	}
	kind := b.PlacementKind
	if kind == "" {
		kind = PlacementEC2
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO boxes (id, tenant_id, status, started_from, lifecycle, instance_id, instance_type, availability_zone,
		private_ip, scene_host, box_token, services, external_base_url, secret_names, idle_timeout_min, claimed_at,
		placement_kind, placement_ref, boxd_port, scene_port, rate_key, size, toolchains, name, client_name, environment_id, scene_key, goal, agent_id, orientation, origin_url, employee, image_id,
		egress, persist, project,egress_id,egress_allocation_id, system_work)
		VALUES ($1, $2, 'claimed', $14, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, now(), $15, $16, $17, $18, $19, $20, $21, $22, $23, $24, $25, $26, $27, $28, $29, $30, $31, $32, $33, $34,$35,$36,$37)`,
		b.ID, b.TenantID, b.Lifecycle, b.InstanceID, b.InstanceType, b.AvailabilityZone, b.PrivateIP, b.SceneHost, b.BoxToken,
		services, b.ExternalBaseURL, pq.Array(b.SecretNames), b.IdleTimeoutMin, startedFrom, kind, b.PlacementRef, b.BoxdPort, b.ScenePort, b.RateKey, b.Size.OrOne(), pq.Array(b.Toolchains), b.Name, b.ClientName, b.EnvironmentID, nullString(b.SceneKey), b.Goal, b.AgentID, orientationOrLandscape(b.Orientation), b.OriginURL, b.Employee, b.ImageID,
		b.Egress, pq.Array(nonNil(b.Persist)), b.Project, normalizedEgressID(b.EgressID), b.EgressAllocationID, b.System)
	return err
}

func (s *Store) Get(ctx context.Context, id string) (*Box, error) {
	return scanBox(s.db.QueryRowContext(ctx, `SELECT `+boxCols+` FROM boxes WHERE id = $1`, id))
}

func (s *Store) GetByInstance(ctx context.Context, instanceID string) (*Box, error) {
	return scanBox(s.db.QueryRowContext(ctx, `SELECT `+boxCols+` FROM boxes WHERE instance_id = $1 AND instance_id <> ''`, instanceID))
}

func (s *Store) GetBySceneHost(ctx context.Context, host string) (*Box, error) {
	return scanBox(s.db.QueryRowContext(ctx, `SELECT `+boxCols+` FROM boxes WHERE scene_host = $1`, host))
}

// GetOwned returns the tenant's own box; another tenant's box returns ErrNotFound just like a missing one (tenants cannot see each other).
func (s *Store) GetOwned(ctx context.Context, tenantID, id string) (*Box, error) {
	return scanBox(s.db.QueryRowContext(ctx, `SELECT `+boxCols+` FROM boxes WHERE id = $1 AND tenant_id = $2`, id, tenantID))
}

// listByTenantLimit is the most boxes ListByTenant returns (newest first).
const listByTenantLimit = 200

func (s *Store) ListByTenant(ctx context.Context, tenantID string, activeOnly bool) ([]*Box, error) {
	q := `SELECT ` + boxCols + ` FROM boxes WHERE tenant_id = $1`
	if activeOnly {
		q += ` AND status IN ('claimed', 'ready', 'takeover', 'frozen', 'stopping')`
	}
	q += fmt.Sprintf(` ORDER BY created_at DESC LIMIT %d`, listByTenantLimit)
	return scanBoxes(s.db.QueryContext(ctx, q, tenantID))
}

// ListShownByTenant is the box list (app, sandbox_list): everything when all; otherwise live boxes, plus archived ones when archived (cold snapshot kept, opening brings it back).
// With archived, live boxes and boxes whose review still waits are all listed; only the other archived ones are capped at the newest listByTenantLimit:
// old reviews are never pushed off the list, so everything awaiting review shows at once and select-all gets all of it.
func (s *Store) ListShownByTenant(ctx context.Context, tenantID string, all, archived bool) ([]*Box, error) {
	q := `SELECT ` + boxCols + ` FROM boxes WHERE tenant_id = $1`
	switch {
	case all:
		q += fmt.Sprintf(` ORDER BY created_at DESC LIMIT %d`, listByTenantLimit)
	case archived:
		q += fmt.Sprintf(` AND (status IN ('claimed', 'ready', 'takeover', 'frozen', 'stopping') OR (status = 'terminated' AND cold_uri <> '' AND (
			id IN (SELECT box_id FROM reviews WHERE tenant_id = $1 AND status = 'waiting')
			OR id IN (SELECT id FROM boxes WHERE tenant_id = $1 AND status = 'terminated' AND cold_uri <> '' ORDER BY created_at DESC LIMIT %d))))
			ORDER BY created_at DESC`, listByTenantLimit)
	default:
		q += fmt.Sprintf(` AND status IN ('claimed', 'ready', 'takeover', 'frozen', 'stopping') ORDER BY created_at DESC LIMIT %d`, listByTenantLimit)
	}
	return scanBoxes(s.db.QueryContext(ctx, q, tenantID))
}

// ListActiveByEnvironment returns the tenant's live boxes attached to this environment (newest first): who else is using the same dev.
func (s *Store) ListActiveByEnvironment(ctx context.Context, tenantID, environmentID string) ([]*Box, error) {
	return scanBoxes(s.db.QueryContext(ctx, `SELECT `+boxCols+` FROM boxes WHERE tenant_id = $1 AND environment_id = $2
		AND status IN ('claimed', 'ready', 'takeover', 'frozen', 'stopping') ORDER BY created_at DESC LIMIT 50`, tenantID, environmentID))
}

func (s *Store) ListByStatus(ctx context.Context, statuses ...string) ([]*Box, error) {
	return scanBoxes(s.db.QueryContext(ctx, `SELECT `+boxCols+` FROM boxes WHERE status = ANY($1) ORDER BY created_at`, pq.Array(statuses)))
}

// ListLive returns every box still holding a machine: spare and active.
func (s *Store) ListLive(ctx context.Context) ([]*Box, error) {
	return s.ListByStatus(ctx, StatusSpare, StatusClaimed, StatusReady, StatusTakeover, StatusFrozen, StatusStopping)
}

// CountActiveEmployeeByTenant counts this tenant's unstopped boxes opened by AI employees (frozen ones included; the out-of-credits push only goes to people who still have such a box).
func (s *Store) CountActiveEmployeeByTenant(ctx context.Context, tenantID string) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM boxes WHERE tenant_id = $1 AND employee AND status IN ('claimed', 'ready', 'takeover', 'frozen', 'stopping')`, tenantID).Scan(&n)
	return n, err
}

// CountSpare returns the EC2 spare pool: checked in (claimable) and still booting. microVM warm boxes are managed by WarmPool and not counted here.
func (s *Store) CountSpare(ctx context.Context) (reported, booting int, err error) {
	err = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FILTER (WHERE last_used_at IS NOT NULL), COUNT(*) FILTER (WHERE last_used_at IS NULL)
		FROM boxes WHERE status = 'spare' AND placement_kind = 'ec2'`).Scan(&reported, &booting)
	return
}

type ClaimParams struct {
	Orientation     string
	TenantID        string
	BoxToken        string
	Services        []ServiceSpec
	ExternalBaseURL string
	SecretNames     []string
	IdleTimeoutMin  int
	Size            Size     // slots used; spare boxes are always 1 slot, only microVM cold starts use other sizes
	Toolchains      []string // ids of preinstalled toolchains to enable
	Name            string   // name shown to people; if empty the app falls back to the repo or id
	ClientName      string   // which agent opened it (name from the MCP handshake)
	OriginURL       string   // address of the AI client that opened the box (passed through CleanOriginURL); empty means none
	EnvironmentID   string   // attached environment
	Goal            string   // what the agent says this box should produce
	Project         string   // product line of the box (passed through cleanProject, reusing the account's existing spelling); empty means unspecified
	AgentID         string   // agent that opened the box (X-Psbx-Agent); empty means unknown
	Employee        bool     // opened by an AI employee (Principal.Employee); always charged
	System          bool     // opened for system work on the member's behalf (Principal.System); always free
	ImageID         string   // only claim spares booted from this AMI; empty means any
	// RequiredFeatures is what boxd must support for this configuration (RequiredFeatures(services)); only spares that reported them are claimed.
	RequiredFeatures   []string
	EgressAllocationID string
	EgressID           string
	Egress             string   // outbound exit: empty is shared, EgressDedicated is the account's fixed IP
	Persist            []string // account persistent folders mounted at /persist/<name>
	// egressTries: hosts where the fixed exit already failed to attach during this start, not picked again (see egressHostError); nil means do not switch hosts.
	egressTries *egressTries
	// diskMinFree: do not claim warm boxes on hosts with less than this many bytes of free disk (hostdisk.go); 0 ignores disk.
	diskMinFree int64
}

// excludedHosts lists hosts not to pick again during this start.
func (p ClaimParams) excludedHosts() []string {
	if p.egressTries == nil {
		return nil
	}
	return p.egressTries.hosts
}

// ClaimSpare atomically picks a checked-in EC2 spare with a fresh heartbeat for the tenant: status goes to claimed, tenant settings are filled, and the token becomes the claim token. Returns ErrNotFound if none.
// microVM warm boxes go through ClaimWarm (which must pick size, image and host).
func (s *Store) ClaimSpare(ctx context.Context, p ClaimParams) (*Box, error) {
	services, err := json.Marshal(p.Services)
	if err != nil {
		return nil, err
	}
	return scanBox(s.db.QueryRowContext(ctx, `UPDATE boxes SET status = 'claimed', tenant_id = $1, started_from = 'spare', claimed_at = now(),
		last_used_at = now(), updated_at = now(), box_token = $2, services = $3, external_base_url = $4, secret_names = $5, idle_timeout_min = $6, toolchains = $7, name = $8, client_name = $9,
		environment_id = $10, goal = $13, agent_id = $14, orientation = $15, origin_url = $16, employee = $17, egress = $18, persist = $19, project = $20,egress_id=$21,egress_allocation_id=$22, system_work = $23
		WHERE id = (
			SELECT id FROM boxes WHERE status = 'spare' AND placement_kind = 'ec2' AND last_used_at IS NOT NULL AND updated_at > now() - interval '90 seconds'
				AND ($11::text = '' OR image_id = $11) AND boxd_features @> $12::text[]
			ORDER BY created_at LIMIT 1 FOR UPDATE SKIP LOCKED
		) RETURNING `+boxCols,
		p.TenantID, p.BoxToken, services, p.ExternalBaseURL, pq.Array(p.SecretNames), p.IdleTimeoutMin, pq.Array(p.Toolchains), p.Name, p.ClientName, p.EnvironmentID, p.ImageID, pq.Array(nonNil(p.RequiredFeatures)),
		p.Goal, p.AgentID, orientationOrLandscape(p.Orientation), p.OriginURL, p.Employee, p.Egress, pq.Array(nonNil(p.Persist)), p.Project, normalizedEgressID(p.EgressID), p.EgressAllocationID, p.System))
}

// SetSceneKey gives a key to a box that has none (spares opened before migration 048, on claim); boxes with a key are untouched.
func (s *Store) SetSceneKey(ctx context.Context, id, key, sceneHost string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE boxes SET scene_key = $2, scene_host = $3, updated_at = now() WHERE id = $1 AND scene_key IS NULL`, id, key, sceneHost)
	return err
}

// Release returns a box whose claim failed to the spare pool: clears tenant settings and switches box_token back to the boot token.
func (s *Store) Release(ctx context.Context, id, bootToken string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE boxes SET status = 'spare', tenant_id = NULL, started_from = NULL, claimed_at = NULL, ready_at = NULL,
		box_token = $2, services = '[]'::jsonb, external_base_url = '', secret_names = '{}', toolchains = '{}', idle_timeout_min = 0, status_reason = '', name = '', client_name = '', origin_url = '', environment_id = '', goal = '', project = '', agent_id = '', updated_at = now()
		WHERE id = $1 AND status = 'claimed'`, id, bootToken)
	return err
}

func (s *Store) SetInstance(ctx context.Context, id, instanceID, instanceType, az, privateIP, lifecycle, imageID string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE boxes SET instance_id = $2, instance_type = $3, availability_zone = $4, private_ip = $5, lifecycle = $6, image_id = $7, updated_at = now() WHERE id = $1`,
		id, instanceID, instanceType, az, privateIP, lifecycle, imageID)
	return err
}

// Report records boxd's check-in: fills IPs, instance type, boxd version and features; last_used_at marks it as checked in.
func (s *Store) Report(ctx context.Context, id, privateIP, publicIP, az, instanceType, boxdVersion string, features []string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE boxes SET private_ip = $2, public_ip = $3, availability_zone = $4, instance_type = $5,
		boxd_version = $6, boxd_features = $7, last_used_at = COALESCE(last_used_at, now()), updated_at = now() WHERE id = $1`,
		id, privateIP, publicIP, az, instanceType, boxdVersion, pq.Array(nonNil(features)))
	return err
}

// ReportIdentity is a microVM box's check-in: records only public_ip, az, instance type and boxd version and features; the endpoint IP comes from the placement layer and is left alone.
func (s *Store) ReportIdentity(ctx context.Context, id, publicIP, az, instanceType, boxdVersion string, features []string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE boxes SET public_ip = $2, availability_zone = $3, instance_type = $4,
		boxd_version = $5, boxd_features = $6, last_used_at = COALESCE(last_used_at, now()), updated_at = now() WHERE id = $1`,
		id, publicIP, az, instanceType, boxdVersion, pq.Array(nonNil(features)))
	return err
}

// nonNil writes a nil string slice as an empty array (NOT NULL columns; @> against NULL is never true).
func nonNil(v []string) []string {
	if v == nil {
		return []string{}
	}
	return v
}

// PlacementRow is everything the placement layer provides: written to boxes, after which control and edge only trust these endpoints.
type PlacementRow struct {
	Kind         string
	Ref          string
	IP           string
	BoxdPort     int
	ScenePort    int
	RateKey      string
	InstanceID   string
	InstanceType string
	AZ           string
	Lifecycle    string
	// ExportInUse: a restored box's data disk may still be reading its S3 export on demand (hostd returned lazy, or already: the box was running in that slot),
	// so that export must not be deleted; not stored in the database
	ExportInUse bool
}

func (s *Store) SetPlacement(ctx context.Context, id string, p PlacementRow) error {
	_, err := s.db.ExecContext(ctx, `UPDATE boxes SET placement_kind = $2, placement_ref = $3, private_ip = $4, boxd_port = $5, scene_port = $6,
		rate_key = $7, instance_id = $8, instance_type = $9, availability_zone = $10, lifecycle = $11, updated_at = now() WHERE id = $1`,
		id, p.Kind, p.Ref, p.IP, p.BoxdPort, p.ScenePort, p.RateKey, p.InstanceID, p.InstanceType, p.AZ, p.Lifecycle)
	return err
}

// MoveThawed records where a box is after resuming: hostd may have put it in another slot (different ports) or on another host; the S3 export prefix is cleared.
// Leaves updated_at alone (that is boxd's heartbeat time).
func (s *Store) MoveThawed(ctx context.Context, id string, p PlacementRow) error {
	_, err := s.db.ExecContext(ctx, `UPDATE boxes SET placement_ref = $2, private_ip = $3, boxd_port = $4, scene_port = $5,
		rate_key = $6, instance_type = $7, availability_zone = $8, parked_uri = '' WHERE id = $1`,
		id, p.Ref, p.IP, p.BoxdPort, p.ScenePort, p.RateKey, p.InstanceType, p.AZ)
	return err
}

// SetParkedURI records where a frozen box was exported (only while it is still frozen).
func (s *Store) SetParkedURI(ctx context.Context, id, uri string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE boxes SET parked_uri = $2 WHERE id = $1 AND status = 'frozen'`, id, uri)
	return err
}

// ClaimThaw holds this box's resume for ttl: only one resume runs per box at a time, across control tasks too.
// A resume on another host spends minutes exporting and downloading; two in parallel would each move a copy and leave two identical boxes running. Returns false if no longer frozen or held by someone else.
func (s *Store) ClaimThaw(ctx context.Context, id string, ttl time.Duration) (bool, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE boxes SET thaw_claimed_until = now() + $2::interval, thaw_moving = false
		WHERE id = $1 AND status = 'frozen' AND (thaw_claimed_until IS NULL OR thaw_claimed_until < now())`, id, ttl.String())
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

func (s *Store) ReleaseThaw(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE boxes SET thaw_claimed_until = NULL, thaw_moving = false WHERE id = $1`, id)
	return err
}

// MarkThawMoving records that the thaw holding this box is copying its saved state to another host, which takes minutes (WakeState tells whoever is waiting). ReleaseThaw clears it.
func (s *Store) MarkThawMoving(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE boxes SET thaw_moving = true WHERE id = $1 AND thaw_claimed_until > now()`, id)
	return err
}

// How far the freeze holding a box is (boxes.freeze_stage, migration 003).
const (
	freezeStageSaving    = "saving"     // its folders are being saved; whoever needs the box calls the freeze off (CallOffFreeze)
	freezeStageCalledOff = "called_off" // someone did; the box is theirs once the save has stopped (EndFreeze)
)

// BeginFreeze holds a box to be frozen for ttl (migration 081): the box is still ready and nobody else is freezing it; when idleBefore is non-zero,
// its last use must also be earlier (never-used boxes follow the reaper's own check), meaning no call came in after the reaper decided to freeze it. Returns true if held.
// While held, BeginUse records no use. With canCallOff, whoever needs the box calls the freeze off (CallOffFreeze) until CommitFreeze; otherwise, and after CommitFreeze,
// callers wait for the freeze and then thaw. The hold is cleared by the transition to frozen or by EndFreeze.
func (s *Store) BeginFreeze(ctx context.Context, id string, idleBefore time.Time, ttl time.Duration, canCallOff bool) (bool, error) {
	var cutoff any
	if !idleBefore.IsZero() {
		cutoff = idleBefore
	}
	stage := ""
	if canCallOff {
		stage = freezeStageSaving
	}
	return s.updatedOne(ctx, `UPDATE boxes SET freezing_until = now() + $3::interval, freeze_stage = $4
		WHERE id = $1 AND status = 'ready' AND (freezing_until IS NULL OR freezing_until < now())
			AND ($2::timestamptz IS NULL OR last_used_at IS NULL OR last_used_at < $2::timestamptz)`, id, cutoff, ttl.String(), stage)
}

// calledOffTTL is how long the hold of a called-off freeze lasts at most: stopping the save and starting programs again (Service.resumeAfterSave) fits in it;
// if the control task that was freezing the box is gone, whoever called it off gets the box after this.
const calledOffTTL = 90 * time.Second

// CallOffFreeze calls off the freeze of a box whose folders are still being saved, because someone needs the box now. It counts as what waking it from frozen counts as
// (transition): a use, or for a wake-ahead the time the box stays awake for the person; either way the reaper does not start over next round.
// The box stays held until the freeze has let go of it (EndFreeze), at most calledOffTTL.
// Returns false when there is nothing to call off: not being frozen, someone else already did, or the freeze has gone too far (CommitFreeze) and has to be waited for.
func (s *Store) CallOffFreeze(ctx context.Context, id string) (bool, error) {
	used := `last_used_at = now(), woken_ahead_at = NULL, woken_ahead_until = NULL, kept_frozen_at = NULL`
	if wakingAhead(ctx) {
		used = `woken_ahead_at = now(), woken_ahead_until = now() + '` + wakeAheadFor.String() + `'::interval`
	}
	return s.updatedOne(ctx, `UPDATE boxes SET freeze_stage = '`+freezeStageCalledOff+`', freezing_until = LEAST(freezing_until, now() + '`+calledOffTTL.String()+`'::interval), `+used+`
		WHERE id = $1 AND status = 'ready' AND freeze_stage = '`+freezeStageSaving+`' AND `+freezingNow, id)
}

// FreezeCalledOff: someone called off the freeze holding this box.
func (s *Store) FreezeCalledOff(ctx context.Context, id string) (bool, error) {
	var off bool
	err := s.db.QueryRowContext(ctx, `SELECT freeze_stage = '`+freezeStageCalledOff+`' FROM boxes WHERE id = $1`, id).Scan(&off)
	if errors.Is(err, sql.ErrNoRows) {
		return false, ErrNotFound
	}
	return off, err
}

// CommitFreeze is the last look before the machine is paused: from here on nobody calls the freeze off, and the hold lasts ttl again. Returns false when it must not go on:
// someone called it off, someone stopped the box, or the hold ran out.
func (s *Store) CommitFreeze(ctx context.Context, id string, ttl time.Duration) (bool, error) {
	return s.updatedOne(ctx, `UPDATE boxes SET freeze_stage = '', freezing_until = now() + $2::interval
		WHERE id = $1 AND status = 'ready' AND freeze_stage <> '`+freezeStageCalledOff+`' AND `+freezingNow, id, ttl.String())
}

// EndFreeze releases BeginFreeze's hold (when the freeze did not go through; a successful freeze is cleared by transition).
func (s *Store) EndFreeze(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE boxes SET freezing_until = NULL, freeze_stage = '' WHERE id = $1`, id)
	return err
}

// updatedOne runs an UPDATE that takes a box only when its row still matches, and reports whether it did.
func (s *Store) updatedOne(ctx context.Context, q string, args ...any) (bool, error) {
	res, err := s.db.ExecContext(ctx, q, args...)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// Freezing: the reaper is freezing this box (BeginFreeze's hold has not expired).
func (s *Store) Freezing(ctx context.Context, id string) (bool, error) {
	var freezing bool
	err := s.db.QueryRowContext(ctx, `SELECT `+freezingNow+` FROM boxes WHERE id = $1`, id).Scan(&freezing)
	if errors.Is(err, sql.ErrNoRows) {
		return false, ErrNotFound
	}
	return freezing, err
}

// BeginUse checks at the start of an operation that the box is not being frozen; with touch (an agent's tool call) it also records a use (last_used_at and agent,
// like Touch after the operation): the reaper recounts idle time from this moment and will not freeze the box mid-call. If the box is being frozen (BeginFreeze holds it)
// or is no longer ready or takeover, it records nothing and returns false; the caller rereads the box: thaw it if frozen, or wait if still freezing.
// Recording a use also clears the wake-ahead fields (woken_ahead_at, woken_ahead_until, kept_frozen_at), same as Touch.
func (s *Store) BeginUse(ctx context.Context, id string, touch bool) (bool, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE boxes SET last_used_at = CASE WHEN $3 THEN now() ELSE last_used_at END,
		updated_at = CASE WHEN $3 THEN now() ELSE updated_at END,
		agent_id = CASE WHEN $3 AND $2 <> '' THEN $2 ELSE agent_id END,
		woken_ahead_at = CASE WHEN $3 THEN NULL ELSE woken_ahead_at END,
		woken_ahead_until = CASE WHEN $3 THEN NULL ELSE woken_ahead_until END,
		kept_frozen_at = CASE WHEN $3 THEN NULL ELSE kept_frozen_at END
		WHERE id = $1 AND status IN ('ready', 'takeover') AND (freezing_until IS NULL OR freezing_until < now())`, id, AgentIDFrom(ctx), touch)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// Heartbeat only bumps updated_at, used as the heartbeat time. Not for a stopping box: updated_at stays at the moment the stop began, which the reaper uses to see how long it has been stopping (stopDeadline).
func (s *Store) Heartbeat(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE boxes SET updated_at = now() WHERE id = $1 AND status <> 'stopping'`, id)
	return err
}

// HeartbeatBoxd is boxd's own heartbeat: bumps updated_at (not for a stopping box, as Heartbeat) and records the version and features it reports
// (boxes that checked in before a control upgrade get them on the next beat; a boxd restart on a new version updates them too).
// screenStillSec is how many seconds the virtual screen has been unchanged; nil means boxd did not report (old version, no screen), and screen_changed_at is set to NULL = unknown.
func (s *Store) HeartbeatBoxd(ctx context.Context, id, boxdVersion string, features []string, screenInUse bool, screenStillSec *int) error {
	var changed sql.NullInt64
	if screenStillSec != nil {
		changed = sql.NullInt64{Int64: int64(max(*screenStillSec, 0)), Valid: true}
	}
	_, err := s.db.ExecContext(ctx, `UPDATE boxes SET updated_at = now(), boxd_version = $2, boxd_features = $3, screen_in_use = $4,
		screen_changed_at = now() - $5::bigint * interval '1 second' WHERE id = $1 AND status <> 'stopping'`,
		id, boxdVersion, pq.Array(nonNil(features)), screenInUse, changed)
	return err
}

// Statuses returns the current status of each box in ids; missing ones are not in the map.
func (s *Store) Statuses(ctx context.Context, ids []string) (map[string]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, status FROM boxes WHERE id = ANY($1)`, pq.Array(ids))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]string, len(ids))
	for rows.Next() {
		var id, status string
		if err := rows.Scan(&id, &status); err != nil {
			return nil, err
		}
		out[id] = status
	}
	return out, rows.Err()
}

// SeePerson records that a person has this box open in the app right now (POST /v1/boxes/:id/wake). Leaves last_used_at (AI use) and updated_at (heartbeat) alone.
func (s *Store) SeePerson(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE boxes SET person_seen_at = now() WHERE id = $1`, id)
	return err
}

// SetResident toggles resident (PUT /v1/boxes/:id/resident). Leaves last_used_at and updated_at alone: toggling is neither use nor a heartbeat.
func (s *Store) SetResident(ctx context.Context, id string, on bool) error {
	_, err := s.db.ExecContext(ctx, `UPDATE boxes SET resident = $2 WHERE id = $1`, id, on)
	return err
}

// SetScreenInUse sets the table's "is anything on the screen"; normally heartbeats write it. Control writes it itself where waiting for one (up to 30 seconds) would have the app say there is no screen: a frozen box, which has no heartbeat;
// a phone frozen with a box that just came back; and a hand-over or takeover of the screen (screenShowsSomething).
func (s *Store) SetScreenInUse(ctx context.Context, id string, inUse bool) error {
	_, err := s.db.ExecContext(ctx, `UPDATE boxes SET screen_in_use = $2 WHERE id = $1`, id, inUse)
	return err
}

// WakeState is how far a box a person opened has woken.
type WakeState struct {
	// Status is the box status; a box being frozen reads as frozen (outwardStatus): it is not awake.
	Status string
	// Freezing: the box is on its way to sleep and cannot be called back any more (CommitFreeze, or a freeze that is not called off): it wakes after that.
	Freezing bool
	// Thawing: the resume hold is still there (ClaimThaw until Thaw finishes, including waiting for the phone to reattach).
	Thawing bool
	// Moving: that resume is copying the box to another host (MarkThawMoving).
	Moving bool
	// Phone is the platform of a phone not yet back (empty if none): frozen or thawing, or already ready with the reattach hold still there (attach_claimed_until),
	// i.e. the one reattaching to the box (there are seconds between deviced reporting ready and boxd attaching, whether from resume, reaper retry or open-on-demand; without it the
	// box's screen is not the phone yet during those seconds); plus a missing review phone being replaced (phone_restore, from dialing the phone to reinstalling and opening the app).
	Phone string
}

// WakeState reads the table, not memory: freezes, resumes and phone replacement may run on another control task.
func (s *Store) WakeState(ctx context.Context, id string) (WakeState, error) {
	var w WakeState
	var freezing bool
	var stage string
	// An iPhone that only opens on demand (device_wake.go's parkedOnDemand) does not count as "phone still coming back" while frozen: it will not open unless someone wants it.
	err := s.db.QueryRowContext(ctx, `SELECT b.status, COALESCE(b.thaw_claimed_until > now(), false), b.thaw_moving,
		COALESCE((SELECT d.platform FROM devices d WHERE d.box_id = b.id
			AND (d.status IN ('frozen', 'thawing') OR (d.status = 'ready' AND d.attach_claimed_until > now()))
			AND NOT (d.status = 'frozen' AND d.wanted_at IS NULL AND d.platform = 'ios' AND d.kind = 'phone' AND $2 = ANY(b.boxd_features))
			ORDER BY d.created_at LIMIT 1),
			CASE WHEN b.phone_restore_until > now() THEN NULLIF(b.phone_restore, '') END, ''), `+freezingNow+`, b.freeze_stage
		FROM boxes b WHERE b.id = $1`, id, FeatureIOSPark).Scan(&w.Status, &w.Thawing, &w.Moving, &w.Phone, &freezing, &stage)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrNotFound
	}
	w.Freezing = freezing && w.Status == StatusReady && stage == ""
	w.Moving = w.Moving && w.Thawing
	w.Status = outwardStatus(w.Status, freezing)
	return w, err
}

// Touch bumps last_used_at; if the context carries an agent id (X-Psbx-Agent) it also records which agent touched it;
// without one (app, old adapter) the existing value is kept, so an agent taking over owns the box as soon as it touches it.
// A woken-ahead box (wake_ahead.go) has been used: that period ends and reclaim counts from this use (woken_ahead_at, woken_ahead_until, kept_frozen_at cleared).
// Not updated_at for a stopping box (as Heartbeat): calls running from before the stop finish only now.
func (s *Store) Touch(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE boxes SET last_used_at = now(), updated_at = CASE WHEN status = 'stopping' THEN updated_at ELSE now() END,
		agent_id = CASE WHEN $2 = '' THEN agent_id ELSE $2 END, woken_ahead_at = NULL, woken_ahead_until = NULL, kept_frozen_at = NULL WHERE id = $1`, id, AgentIDFrom(ctx))
	return err
}

// CountWokenAhead counts this account's boxes woken ahead within the window and still awake and unused, excluding except (the cap in wake_ahead.go).
func (s *Store) CountWokenAhead(ctx context.Context, tenantID, except string, within time.Duration) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM boxes WHERE tenant_id = $1 AND id <> $2
		AND status IN ('ready', 'takeover') AND woken_ahead_at > now() - $3::interval`, tenantID, except, within.String()).Scan(&n)
	return n, err
}

// ErrBoxChanged: the box's box_token is no longer the one the caller claimed with (returned to the pool or claimed by someone else mid-claim); nothing is changed.
var ErrBoxChanged = errors.New("box token changed")

// FreezeMeter, inside the freeze transaction (row locked, frozen_at written), meters runtime not yet billed up to frozen_at (usage.Meter.MeterUntilFrozen).
type FreezeMeter func(ctx context.Context, tx *sql.Tx, boxID string) error

// Transition locks a box in a transaction, applies the state machine and writes back the status and matching timestamps. An event already reached returns the current state without changes.
func (s *Store) Transition(ctx context.Context, id string, ev Event, reason string) (*Box, error) {
	return s.transition(ctx, id, ev, reason, "", nil)
}

// MarkReady is a successful boxd claim (EvReady): only transitions if box_token is still the one sent to boxd; otherwise returns ErrBoxChanged without changes.
func (s *Store) MarkReady(ctx context.Context, id, boxToken string) (*Box, error) {
	return s.transition(ctx, id, EvReady, "", boxToken, nil)
}

// StopClaimed is the first step of cleaning up a failed claim (EvStop): only transitions if box_token is still the claim token; otherwise returns ErrBoxChanged without changes.
func (s *Store) StopClaimed(ctx context.Context, id, boxToken, reason string) (*Box, error) {
	return s.transition(ctx, id, EvStop, reason, boxToken, nil)
}

// Freeze is EvFreeze; when meter is not nil, runtime not yet billed before freezing is metered in the same transaction.
func (s *Store) Freeze(ctx context.Context, id, reason string, meter FreezeMeter) (*Box, error) {
	return s.transition(ctx, id, EvFreeze, reason, "", meter)
}

func (s *Store) transition(ctx context.Context, id string, ev Event, reason, boxToken string, meter FreezeMeter) (*Box, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	b, err := scanBox(tx.QueryRowContext(ctx, `SELECT `+boxCols+` FROM boxes WHERE id = $1 FOR UPDATE`, id))
	if err != nil {
		return nil, err
	}
	if boxToken != "" && b.BoxToken != boxToken {
		return b, ErrBoxChanged
	}
	next, err := Next(b.Status, ev)
	if err != nil {
		return b, err
	}
	if next == b.Status {
		return b, nil
	}
	q := `UPDATE boxes SET status = $2, status_reason = CASE WHEN $3 = '' THEN status_reason ELSE $3 END, updated_at = now()`
	switch next {
	case StatusReady:
		switch {
		case b.Status == StatusFrozen && wakingAhead(ctx):
			// Woken ahead because a person opened the app (wake_ahead.go): not a use, so last_used_at stays; reclaim counts from the freeze before waking ahead.
			// Stays awake for the person for wakeAheadFor; after a wake-all round wakes it, extended to that round's hold_until (review_wake.go)
			q += `, ready_at = COALESCE(ready_at, now()), frozen_at = NULL, woken_ahead_at = now(),
				woken_ahead_until = now() + '` + wakeAheadFor.String() + `'::interval, kept_frozen_at = COALESCE(kept_frozen_at, frozen_at)`
		case b.Status == StatusFrozen:
			q += `, ready_at = COALESCE(ready_at, now()), last_used_at = now(), frozen_at = NULL, woken_ahead_at = NULL, woken_ahead_until = NULL, kept_frozen_at = NULL`
		default:
			q += `, ready_at = COALESCE(ready_at, now()), last_used_at = now(), woken_ahead_at = NULL, woken_ahead_until = NULL, kept_frozen_at = NULL`
		}
		// Awake again: the earlier freeze-to-stop no longer counts (StopAndArchive)
		q += `, stop_requested_at = NULL`
	case StatusFrozen:
		// Frozen: clear BeginFreeze's hold so waiting calls see frozen and thaw. The wake-ahead period ends (kept_frozen_at stays for reclaim)
		q += `, frozen_at = now(), freezing_until = NULL, freeze_stage = '', woken_ahead_at = NULL, woken_ahead_until = NULL`
	case StatusTerminated, StatusInterrupted:
		q += `, terminated_at = COALESCE(terminated_at, now())`
	}
	if b.Status == StatusFrozen {
		// Frozen time is not billed: on leaving frozen (resume, stop, interrupt) the meter jumps to now
		q += `, metered_until = now()`
	}
	q += ` WHERE id = $1`
	if _, err := tx.ExecContext(ctx, q, id, next, reason); err != nil {
		return nil, err
	}
	if meter != nil {
		if err := meter(ctx, tx, id); err != nil {
			return nil, fmt.Errorf("meter runtime until frozen: %w", err)
		}
	}
	b, err = scanBox(tx.QueryRowContext(ctx, `SELECT `+boxCols+` FROM boxes WHERE id = $1`, id))
	if err != nil {
		return nil, err
	}
	return b, tx.Commit()
}

// ---- box_versions ----

const versionCols = `id, tenant_id, service, label, image, git_sha, note, created_at`

func scanVersion(row interface{ Scan(...any) error }) (*Version, error) {
	var v Version
	err := row.Scan(&v.ID, &v.TenantID, &v.Service, &v.Label, &v.Image, &v.GitSha, &v.Note, &v.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &v, nil
}

// InsertVersion takes the same tenant lock as DeleteVersion (lockVersions): between deleting a version checking "no other version uses this image" and deleting the registry tag,
// no new version can register the same image only to have it disappear.
func (s *Store) InsertVersion(ctx context.Context, v *Version) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := lockVersions(ctx, tx, v.TenantID); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO box_versions (id, tenant_id, service, label, image, git_sha, note) VALUES ($1, $2, $3, $4, $5, $6, $7)`,
		v.ID, v.TenantID, v.Service, v.Label, v.Image, v.GitSha, v.Note)
	if pqErr, ok := err.(*pq.Error); ok && pqErr.Code == "23505" {
		return fmt.Errorf("version %s/%s already exists", v.Service, v.Label)
	}
	if err != nil {
		return err
	}
	return tx.Commit()
}

// lockVersions is the transaction lock shared by registering and deleting a tenant's versions.
func lockVersions(ctx context.Context, tx *sql.Tx, tenantID string) error {
	_, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended(current_schema() || '/versions/' || $1, 0))`, tenantID)
	return err
}

func (s *Store) ListVersions(ctx context.Context, tenantID, service string) ([]*Version, error) {
	q := `SELECT ` + versionCols + ` FROM box_versions WHERE tenant_id = $1`
	args := []any{tenantID}
	if service != "" {
		q += ` AND service = $2`
		args = append(args, service)
	}
	q += ` ORDER BY created_at DESC LIMIT 500`
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Version
	for rows.Next() {
		v, err := scanVersion(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// ---- secrets ----

func (s *Store) UpsertSecret(ctx context.Context, tenantID, name string, ciphertext []byte) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO secrets (tenant_id, name, ciphertext) VALUES ($1, $2, $3)
		ON CONFLICT (tenant_id, name) DO UPDATE SET ciphertext = EXCLUDED.ciphertext, updated_at = now()`, tenantID, name, ciphertext)
	return err
}

func (s *Store) DeleteSecret(ctx context.Context, tenantID, name string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM secrets WHERE tenant_id = $1 AND name = $2`, tenantID, name)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) ListSecrets(ctx context.Context, tenantID string) ([]SecretMeta, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT name, created_at, updated_at FROM secrets WHERE tenant_id = $1 ORDER BY name`, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []SecretMeta{}
	for rows.Next() {
		var m SecretMeta
		if err := rows.Scan(&m.Name, &m.CreatedAt, &m.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// GetSecrets returns ciphertexts for the given names; missing names are not in the map and are left to the caller.
func (s *Store) GetSecrets(ctx context.Context, tenantID string, names []string) (map[string][]byte, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT name, ciphertext FROM secrets WHERE tenant_id = $1 AND name = ANY($2)`, tenantID, pq.Array(names))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string][]byte{}
	for rows.Next() {
		var name string
		var ct []byte
		if err := rows.Scan(&name, &ct); err != nil {
			return nil, err
		}
		out[name] = ct
	}
	return out, rows.Err()
}

// ---- takeovers ----

const takeoverCols = `id, box_id, tenant_id, status, note, return_note, by_human, return_check, expires_at, created_at, taken_at, returned_at`

func scanTakeover(row interface{ Scan(...any) error }) (*Takeover, error) {
	var t Takeover
	var taken, returned sql.NullTime
	err := row.Scan(&t.ID, &t.BoxID, &t.TenantID, &t.Status, &t.Note, &t.ReturnNote, &t.ByHuman, &t.ReturnCheck, &t.ExpiresAt, &t.CreatedAt, &taken, &returned)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	t.TakenAt = nullTime(taken)
	t.ReturnedAt = nullTime(returned)
	return &t, nil
}

func scanTakeovers(rows *sql.Rows, err error) ([]*Takeover, error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*Takeover{}
	for rows.Next() {
		t, err := scanTakeover(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

var ErrTakeoverOpen = errors.New("box already has an open takeover")

func (s *Store) InsertTakeover(ctx context.Context, t *Takeover) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO takeovers (id, box_id, tenant_id, status, note, by_human, return_check, expires_at) VALUES ($1, $2, $3, 'waiting', $4, $5, $6, $7)`,
		t.ID, t.BoxID, t.TenantID, t.Note, t.ByHuman, t.ReturnCheck, t.ExpiresAt)
	if pqErr, ok := err.(*pq.Error); ok && pqErr.Code == "23505" {
		return ErrTakeoverOpen
	}
	return err
}

func (s *Store) GetTakeover(ctx context.Context, id string) (*Takeover, error) {
	return scanTakeover(s.db.QueryRowContext(ctx, `SELECT `+takeoverCols+` FROM takeovers WHERE id = $1`, id))
}

func (s *Store) GetOpenTakeoverByBox(ctx context.Context, boxID string) (*Takeover, error) {
	return scanTakeover(s.db.QueryRowContext(ctx, `SELECT `+takeoverCols+` FROM takeovers WHERE box_id = $1 AND status IN ('waiting', 'active')`, boxID))
}

func (s *Store) ListOpenTakeovers(ctx context.Context, tenantID string) ([]*Takeover, error) {
	return scanTakeovers(s.db.QueryContext(ctx, `SELECT `+takeoverCols+` FROM takeovers WHERE tenant_id = $1 AND status IN ('waiting', 'active') ORDER BY created_at DESC`, tenantID))
}

func (s *Store) ListTakeovers(ctx context.Context, tenantID string) ([]*Takeover, error) {
	return scanTakeovers(s.db.QueryContext(ctx, `SELECT `+takeoverCols+` FROM takeovers WHERE tenant_id = $1 ORDER BY created_at DESC LIMIT 200`, tenantID))
}

// SetTakeoverReturnCheck replaces an open takeover's return check (reopening a takeover on the same box reuses the open one, with this check).
func (s *Store) SetTakeoverReturnCheck(ctx context.Context, id, check string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE takeovers SET return_check = $2 WHERE id = $1 AND status IN ('waiting', 'active')`, id, check)
	return err
}

// ActivateTakeover is the person's first connection to the takeover screen: waiting -> active, expiry extended to extendTo (left alone if already later). No-op if already active.
func (s *Store) ActivateTakeover(ctx context.Context, id string, extendTo time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE takeovers SET status = 'active', taken_at = now(), expires_at = GREATEST(expires_at, $2)
		WHERE id = $1 AND status = 'waiting'`, id, extendTo)
	return err
}

// ReturnTakeover is the person handing back: waiting or active -> returned. Returns ErrNotFound if none is open.
func (s *Store) ReturnTakeover(ctx context.Context, id, note string) (*Takeover, error) {
	return scanTakeover(s.db.QueryRowContext(ctx, `UPDATE takeovers SET status = 'returned', return_note = $2, taken_at = COALESCE(taken_at, now()), returned_at = now()
		WHERE id = $1 AND status IN ('waiting', 'active') RETURNING `+takeoverCols, id, note))
}

// CloseTakeover closes an open takeover as expired or cancelled.
func (s *Store) CloseTakeover(ctx context.Context, id, status string) error {
	if status != TakeoverExpired && status != TakeoverCancelled {
		return fmt.Errorf("CloseTakeover: status must be expired or cancelled, got %s", status)
	}
	_, err := s.db.ExecContext(ctx, `UPDATE takeovers SET status = $2 WHERE id = $1 AND status IN ('waiting', 'active')`, id, status)
	return err
}

// CancelOpenTakeoversByBox cancels all open takeovers of a box when it stops or is interrupted, returning the cancelled ids.
func (s *Store) CancelOpenTakeoversByBox(ctx context.Context, boxID string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `UPDATE takeovers SET status = 'cancelled' WHERE box_id = $1 AND status IN ('waiting', 'active') RETURNING id`, boxID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// ExpireTakeovers turns expired, unreturned takeovers to expired and returns them so the caller can move their boxes back to ready.
func (s *Store) ExpireTakeovers(ctx context.Context) ([]*Takeover, error) {
	return scanTakeovers(s.db.QueryContext(ctx, `UPDATE takeovers SET status = 'expired' WHERE status IN ('waiting', 'active') AND expires_at < now() RETURNING `+takeoverCols))
}

// TouchTakeoverViewers records that someone has the screen of these boxes' active takeovers open right now (viewer_seen_at).
func (s *Store) TouchTakeoverViewers(ctx context.Context, boxIDs []string) error {
	if len(boxIDs) == 0 {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `UPDATE takeovers SET viewer_seen_at = now() WHERE box_id = ANY($1) AND status = 'active'`, pq.Array(boxIDs))
	return err
}

// ReturnViewerGoneTakeovers hands back takeovers whose screen has been closed too long: the person connected (active), the last time anyone had the screen open (or since connecting if never recorded)
// is more than gone ago, and there is no fresh screen connection now (seen_at within fresh). The return note is note; returns these takeovers.
func (s *Store) ReturnViewerGoneTakeovers(ctx context.Context, gone, fresh time.Duration, note string) ([]*Takeover, error) {
	return scanTakeovers(s.db.QueryContext(ctx, `UPDATE takeovers t SET status = 'returned', return_note = $3, returned_at = now()
		WHERE t.status = 'active' AND COALESCE(t.viewer_seen_at, t.taken_at, t.created_at) < now() - $1 * interval '1 millisecond'
		  AND NOT EXISTS (SELECT 1 FROM relay_viewers v WHERE v.box_id = t.box_id AND v.seen_at > now() - $2 * interval '1 millisecond')
		RETURNING `+takeoverCols, gone.Milliseconds(), fresh.Milliseconds(), note))
}

// ClosedTakeovers returns how many takeovers of each box were returned or expired (not cancelled: that means the box stopped, and the stream drops by itself).
// The count only grows; the relay compares it with the value at connect time, and an increase means a takeover ended while connected.
func (s *Store) ClosedTakeovers(ctx context.Context, boxIDs []string) (map[string]int, error) {
	out := map[string]int{}
	if len(boxIDs) == 0 {
		return out, nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT box_id, count(*) FROM takeovers
		WHERE box_id = ANY($1) AND status IN ('returned', 'expired') GROUP BY box_id`, pq.Array(boxIDs))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var n int
		if err := rows.Scan(&id, &n); err != nil {
			return nil, err
		}
		out[id] = n
	}
	return out, rows.Err()
}

// ---- takeover relay screen connections (relay_viewers) ----

func (s *Store) AddViewer(ctx context.Context, id, boxID string) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO relay_viewers (id, box_id) VALUES ($1, $2)`, id, boxID)
	return err
}

func (s *Store) RemoveViewer(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM relay_viewers WHERE id = $1`, id)
	return err
}

// TouchViewers bumps seen_at of these screen connections (still connected); viewers maps connection id to box id. Rows already deleted as stale are re-added.
func (s *Store) TouchViewers(ctx context.Context, viewers map[string]string) error {
	if len(viewers) == 0 {
		return nil
	}
	ids := make([]string, 0, len(viewers))
	for id := range viewers {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	boxIDs := make([]string, len(ids))
	for i, id := range ids {
		boxIDs[i] = viewers[id]
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO relay_viewers (id, box_id) SELECT * FROM unnest($1::text[], $2::text[])
		ON CONFLICT (id) DO UPDATE SET seen_at = now()`, pq.Array(ids), pq.Array(boxIDs))
	return err
}

// CountViewers returns how many screen connections each box has; those whose seen_at is older than fresh do not count (that task is gone).
func (s *Store) CountViewers(ctx context.Context, boxIDs []string, fresh time.Duration) (map[string]int, error) {
	out := map[string]int{}
	if len(boxIDs) == 0 {
		return out, nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT box_id, count(*) FROM relay_viewers
		WHERE box_id = ANY($1) AND seen_at > now() - $2 * interval '1 millisecond' GROUP BY box_id`, pq.Array(boxIDs), fresh.Milliseconds())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var n int
		if err := rows.Scan(&id, &n); err != nil {
			return nil, err
		}
		out[id] = n
	}
	return out, rows.Err()
}

// DeleteStaleViewers deletes rows whose seen_at is older than stale (left behind when a task was killed).
func (s *Store) DeleteStaleViewers(ctx context.Context, stale time.Duration) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM relay_viewers WHERE seen_at < now() - $1 * interval '1 millisecond'`, stale.Milliseconds())
	return err
}

// ---- claim lease (boxes.claim_lease_until) ----

// AcquireClaim holds this box's claim for ttl and returns the lease expiry; returns nil if someone else holds it (not yet expired).
func (s *Store) AcquireClaim(ctx context.Context, id string, ttl time.Duration) (*time.Time, error) {
	var until time.Time
	err := s.db.QueryRowContext(ctx, `UPDATE boxes SET claim_lease_until = now() + $2 * interval '1 millisecond'
		WHERE id = $1 AND (claim_lease_until IS NULL OR claim_lease_until < now()) RETURNING claim_lease_until`, id, ttl.Milliseconds()).Scan(&until)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &until, nil
}

// ReleaseClaim releases our own lease; if it expired and someone else took it (a different value), nothing changes.
func (s *Store) ReleaseClaim(ctx context.Context, id string, until time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE boxes SET claim_lease_until = NULL WHERE id = $1 AND claim_lease_until = $2`, id, until)
	return err
}

// ---- tenants (read-only) ----

type Principal struct {
	TenantID string
	Plan     string
	KeyID    string
	// Employee: a member token signed by the hosted worker for an AI employee (with employee: true). Boxes opened with it are always charged.
	Employee bool
	// System: a member token signed by the hosted worker for system work on the member's behalf (with employee: false; tokens from the person's own sign-in lack this field).
	// Boxes opened with it are always free (the worker's browserPurposes); the person's own direct use is charged once charging starts (credits.DirectCharge).
	System bool
	// FixedIP: this request may assign the account the fixed IP its plan includes (POST /v1/egress-ips). Only a token the operator's backend signs after checking
	// the member's plan (fixedIp) is; any other, the person's own sign-in and API key included, can only use one the account already has.
	FixedIP bool
}

// TenantLanguage is the account's chosen language (one of lang.Supported); empty means not chosen yet.
func (s *Store) TenantLanguage(ctx context.Context, tenantID string) (string, error) {
	var language string
	err := s.db.QueryRowContext(ctx, `SELECT language FROM tenants WHERE id = $1`, tenantID).Scan(&language)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	return language, err
}

// TenantMember is the member id bound to the tenant (member_bindings.member_id as is; test-site members start with dev:); empty if unbound.
func (s *Store) TenantMember(ctx context.Context, tenantID string) (string, error) {
	var member string
	err := s.db.QueryRowContext(ctx, `SELECT member_id FROM member_bindings WHERE tenant_id = $1`, tenantID).Scan(&member)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return member, err
}

// TenantMember: see Store.TenantMember.
func (s *Service) TenantMember(ctx context.Context, tenantID string) (string, error) {
	return s.store.TenantMember(ctx, tenantID)
}

// TenantPlan is the tenant's effective plan: the higher of ParallelPreview's own subscription and the member center's plan (billing is merged into the member center).
func (s *Store) TenantPlan(ctx context.Context, tenantID string) (string, error) {
	var plan, memberPlan string
	err := s.db.QueryRowContext(ctx, `SELECT plan, member_plan FROM tenants WHERE id = $1`, tenantID).Scan(&plan, &memberPlan)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	if PlanRank(memberPlan) > PlanRank(plan) {
		plan = memberPlan
	}
	return plan, err
}

// EdgeTarget is the minimal set of fields edge needs: where the box is, its status (StatusArchived if archived), the scene URL key (empty for boxes opened before migration 048),
// and the box URL IP allowlist of the box's account (box_url_access; empty means unrestricted, and spares with no account are empty too).
type EdgeTarget struct {
	BoxID      string
	Status     string
	PrivateIP  string
	ScenePort  int
	SceneKey   string
	AllowedIPs []string
}

// EdgeTarget looks up by box id; edge compares the URL key afterwards (scene hostnames come in two forms, see scene.go).
// The allowlist is LEFT JOINed with the box and expires with edge's lookup cache, so changing it needs no separate notice to edge.
// When edge deploys before control, migrations have not run: no box_url_access table (42P01, migration 076) means no allowlist;
// no scene_key column (42703, migration 048) still queries, treating every box as keyless.
// Edge sees a box the reaper is freezing as frozen (outwardStatus): a person opening the page gets the wake page and it thaws once frozen; background requests get 503 rather than reaching a half-saved box.
func (s *Store) EdgeTarget(ctx context.Context, boxID string) (EdgeTarget, error) {
	var t EdgeTarget
	var key sql.NullString
	var ips pq.StringArray
	var freezing bool
	err := s.db.QueryRowContext(ctx, `SELECT b.id, b.status, b.private_ip, b.scene_port, b.scene_key, COALESCE(a.allowed_ips, '{}'), `+freezingNow+`
		FROM boxes b LEFT JOIN box_url_access a ON a.tenant_id = b.tenant_id WHERE b.id = $1`, boxID).Scan(&t.BoxID, &t.Status, &t.PrivateIP, &t.ScenePort, &key, &ips, &freezing)
	if pqCode(err) == "42P01" {
		err = s.db.QueryRowContext(ctx, `SELECT id, status, private_ip, scene_port, scene_key FROM boxes WHERE id = $1`, boxID).Scan(&t.BoxID, &t.Status, &t.PrivateIP, &t.ScenePort, &key)
	}
	if pqCode(err) == "42703" {
		err = s.db.QueryRowContext(ctx, `SELECT id, status, private_ip, scene_port FROM boxes WHERE id = $1`, boxID).Scan(&t.BoxID, &t.Status, &t.PrivateIP, &t.ScenePort)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return t, ErrNotFound
	}
	t.SceneKey = key.String
	if len(ips) > 0 {
		t.AllowedIPs = ips
	}
	// For a finished box, also ask whether it is archived (cold snapshot kept, cold.go): if so edge sees archived, and opening the URL brings it back from the snapshot.
	// A box being archived (stopping, its snapshot already saved) counts too: it is archived a moment later, not gone.
	// Asked separately with errors ignored: when edge deploys before control there is no cold_uri column yet (migration 109), so it stays finished
	if err == nil && (t.Status == StatusTerminated || t.Status == StatusStopping) {
		var archived bool
		if s.db.QueryRowContext(ctx, `SELECT cold_uri <> '' FROM boxes WHERE id = $1`, boxID).Scan(&archived) == nil && archived {
			t.Status = StatusArchived
		}
	}
	t.Status = outwardStatus(t.Status, freezing)
	return t, err
}

// pqCode returns a Postgres error's SQLSTATE; empty for non-Postgres errors.
func pqCode(err error) pq.ErrorCode {
	var pqErr *pq.Error
	if errors.As(err, &pqErr) {
		return pqErr.Code
	}
	return ""
}

// SceneKeys returns the scene URL keys of these boxes; boxes without a key (opened before migration 048) are not in the result.
func (s *Store) SceneKeys(ctx context.Context, ids []string) (map[string]string, error) {
	out := map[string]string{}
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id, scene_key FROM boxes WHERE id = ANY($1) AND scene_key IS NOT NULL`, pq.Array(ids))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, key string
		if err := rows.Scan(&id, &key); err != nil {
			return nil, err
		}
		out[id] = key
	}
	return out, rows.Err()
}

// AddSecretNames records secrets added to a box in secret_names, so they come along when the box restarts (thaw, resume).
func (s *Store) AddSecretNames(ctx context.Context, boxID string, names []string) error {
	if len(names) == 0 {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `
		UPDATE boxes SET secret_names = (
			SELECT ARRAY(SELECT DISTINCT unnest(secret_names || $2::text[]) ORDER BY 1)
		), updated_at = now() WHERE id = $1`, boxID, pq.Array(names))
	return err
}

// UpsertService records a service declared on a running box (sandbox_wire {port}) in services, so it comes along when control reclaims after a boxd restart.
// A same-named entry gets port and targetPort replaced in place (other fields such as web kept), otherwise it is appended; one UPDATE, so it cannot clobber other updates.
func (s *Store) UpsertService(ctx context.Context, boxID string, spec ServiceSpec) error {
	raw, err := json.Marshal(spec)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `
		UPDATE boxes SET services = CASE
			WHEN EXISTS (SELECT 1 FROM jsonb_array_elements(services) e WHERE e->>'name' = $2)
			THEN (SELECT jsonb_agg(CASE WHEN e->>'name' = $2 THEN (e - 'port' - 'targetPort' - 'fromBox' - 'fromPort' - 'version' - 'image' - 'containerPort' - 'run' - 'env') || $3::jsonb ELSE e END ORDER BY i)
				FROM jsonb_array_elements(services) WITH ORDINALITY AS t(e, i))
			ELSE services || jsonb_build_array($3::jsonb)
		END, updated_at = now() WHERE id = $1`, boxID, spec.Name, string(raw))
	return err
}

// SetServiceRun records how a published version was started for this claim (F2): only that service's run changes, in one UPDATE.
func (s *Store) SetServiceRun(ctx context.Context, boxID, name string, run ServiceRun) error {
	raw, err := json.Marshal(run)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `
		UPDATE boxes SET services = (SELECT jsonb_agg(CASE WHEN e->>'name' = $2 THEN jsonb_set(e, '{run}', $3::jsonb) ELSE e END ORDER BY i)
			FROM jsonb_array_elements(services) WITH ORDINALITY AS t(e, i)), updated_at = now()
		WHERE id = $1 AND EXISTS (SELECT 1 FROM jsonb_array_elements(services) e WHERE e->>'name' = $2)`, boxID, name, string(raw))
	return err
}

// SetServiceWeb changes only one service's web flag. UpsertService cannot be used: web is omitempty, so setting false leaves it out of the JSON,
// the old web: true survives the merge, and clearing the flag would do nothing.
func (s *Store) SetServiceWeb(ctx context.Context, boxID, name string, web bool) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE boxes SET services = (SELECT jsonb_agg(CASE WHEN e->>'name' = $2 AND COALESCE(e->>'fromBox', '') = ''
				THEN CASE WHEN $3 THEN jsonb_set(e, '{web}', 'true'::jsonb) ELSE e - 'web' END ELSE e END ORDER BY i)
			FROM jsonb_array_elements(services) WITH ORDINALITY AS t(e, i)), updated_at = now()
		WHERE id = $1 AND EXISTS (SELECT 1 FROM jsonb_array_elements(services) e WHERE e->>'name' = $2)`, boxID, name, web)
	return err
}

// LinkRef is a link pointing at some box: which box (BoxID) connects with what name and port.
type LinkRef struct {
	BoxID    string `json:"boxId"`
	BoxName  string `json:"boxName,omitempty"`
	Status   string `json:"status"`
	Name     string `json:"name"`
	Port     int    `json:"port"`
	FromPort int    `json:"fromPort"`
}

// LinkedFrom returns the tenant's live boxes with a link pointing at boxID (F1: listed in A's sandbox_status and when stopping A).
func (s *Store) LinkedFrom(ctx context.Context, tenantID, boxID string) ([]LinkRef, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT b.id, b.name, b.status, e->>'name', COALESCE((e->>'port')::int, 0), COALESCE((e->>'fromPort')::int, 0)
		FROM boxes b, jsonb_array_elements(b.services) e
		WHERE b.tenant_id = $1 AND b.status IN ('claimed', 'ready', 'takeover', 'frozen', 'stopping') AND e->>'fromBox' = $2
		ORDER BY b.created_at, e->>'name'`, tenantID, boxID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []LinkRef{}
	for rows.Next() {
		var r LinkRef
		if err := rows.Scan(&r.BoxID, &r.BoxName, &r.Status, &r.Name, &r.Port, &r.FromPort); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// SetPoster records this box's poster S3 key and returns the one it replaced (the caller deletes that image).
// It locks the row before reading the old value: when two freezes swap posters at once, they never get the same old value or delete the other's new image.
// The old value must come from the FROM subquery (read before the update); read from a CTE in RETURNING, the row was already changed by the same statement, so FOR UPDATE skips it and gets NULL.
func (s *Store) SetPoster(ctx context.Context, boxID, key string) (string, error) {
	var old string
	err := s.db.QueryRowContext(ctx, `UPDATE boxes b SET poster_key = $2, updated_at = now()
		FROM (SELECT id, poster_key FROM boxes WHERE id = $1 FOR UPDATE) old
		WHERE b.id = old.id RETURNING old.poster_key`, boxID, key).Scan(&old)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	return old, err
}

// ---- reviews ----

// Review is the agent's "this version is ready to check", with what it wants the person to open: for web the URL of the page at hand-over, for the box screen Screen.
type Review struct {
	ID       string
	BoxID    string
	TenantID string
	// AgentID is the immutable creator of this round, not the box's latest holder.
	AgentID string
	Status  string
	What    string
	ShotKey string
	// Screen means this one opens the box's screen (phone, desktop app), not a web service URL.
	Screen bool
	// URL is the page the agent named for a web review; empty for box-screen reviews.
	URL       string
	CreatedAt time.Time
	ClosedAt  *time.Time
	// OpenedAt is when a person first opened this one, OpenedVia from where (ReviewOpenedLink, ReviewOpenedApp…, migration 103); nil and empty if never opened.
	OpenedAt  *time.Time
	OpenedVia string
	// ShortURL is the review link given to the person (a short URL to the long rv1 URL): created on first hand-over (ReviewShareURL); empty until then.
	ShortURL string
	// OpenNote is not stored: when the agent asked for open: box but the platform found a web version in the box and handed over web instead, tells the agent what changed and why (only in RequestReview's copy).
	OpenNote string
	// ShotPNG is not stored: the shot the platform took cold-opening that page at hand-over (the one on the card), only in RequestReview's copy, so sandbox_review shows the agent where it landed.
	ShotPNG []byte
}

const (
	ReviewWaiting    = "waiting"
	ReviewDone       = "done"
	ReviewSuperseded = "superseded"
	ReviewCancelled  = "cancelled"
)

const reviewCols = `id, box_id, tenant_id, agent_id, status, what, shot_key, screen, url, created_at, closed_at, opened_at, opened_via, short_url`

func scanReview(row interface{ Scan(...any) error }) (*Review, error) {
	var r Review
	var closed, opened sql.NullTime
	err := row.Scan(&r.ID, &r.BoxID, &r.TenantID, &r.AgentID, &r.Status, &r.What, &r.ShotKey, &r.Screen, &r.URL, &r.CreatedAt, &closed, &opened, &r.OpenedVia, &r.ShortURL)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	r.ClosedAt = nullTime(closed)
	r.OpenedAt = nullTime(opened)
	return &r, nil
}

func scanReviews(rows *sql.Rows, err error) ([]*Review, error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*Review{}
	for rows.Next() {
		r, err := scanReview(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// waitingWebReviewsWithoutURL are web reviews waiting since before 074 with no stored URL (filled by BackfillReviewURLs).
func (s *Store) waitingWebReviewsWithoutURL(ctx context.Context) ([]*Review, error) {
	return scanReviews(s.db.QueryContext(ctx, `SELECT `+reviewCols+` FROM reviews WHERE status = 'waiting' AND NOT screen AND url = ''`))
}

// setReviewURL only fills an empty URL, so two controls backfilling at once cannot overwrite each other.
func (s *Store) setReviewURL(ctx context.Context, id, url string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE reviews SET url = $2 WHERE id = $1 AND url = ''`, id, url)
	return err
}

// InsertReview stores a new hand-over and supersedes the box's earlier waiting one:
// the person always checks the newest version, and the list should not show two cards for one box.
// It returns the shot keys of the box's earlier reviews (already cleared in the table) for the caller to delete: the app only shows the newest one's shot
// (the waiting one under review, or the last one for a stopped box), and old ones would only keep counting against the user's storage.
func (s *Store) InsertReview(ctx context.Context, r *Review) ([]string, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `UPDATE reviews SET status = 'superseded', closed_at = now() WHERE box_id = $1 AND status = 'waiting'`, r.BoxID); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO reviews (id, box_id, tenant_id, agent_id, status, what, shot_key, screen, url) VALUES ($1, $2, $3, $4, 'waiting', $5, $6, $7, $8)`,
		r.ID, r.BoxID, r.TenantID, r.AgentID, r.What, r.ShotKey, r.Screen, r.URL); err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT shot_key FROM reviews WHERE box_id = $1 AND id <> $2 AND shot_key <> '' AND shot_key <> $3 FOR UPDATE`, r.BoxID, r.ID, r.ShotKey)
	if err != nil {
		return nil, err
	}
	var old []string
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			rows.Close()
			return nil, err
		}
		old = append(old, k)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(old) > 0 {
		if _, err := tx.ExecContext(ctx, `UPDATE reviews SET shot_key = '' WHERE box_id = $1 AND id <> $2 AND shot_key <> ''`, r.BoxID, r.ID); err != nil {
			return nil, err
		}
	}
	return old, tx.Commit()
}

// LastReviewsByBox returns the newest review of each box (any status): a stopped box's list entry still shows what it last handed over.
func (s *Store) LastReviewsByBox(ctx context.Context, boxIDs []string) (map[string]*Review, error) {
	out := map[string]*Review{}
	if len(boxIDs) == 0 {
		return out, nil
	}
	list, err := scanReviews(s.db.QueryContext(ctx, `SELECT DISTINCT ON (box_id) `+reviewCols+` FROM reviews
		WHERE box_id = ANY($1) ORDER BY box_id, created_at DESC, id DESC`, pq.Array(boxIDs)))
	if err != nil {
		return nil, err
	}
	for _, r := range list {
		out[r.BoxID] = r
	}
	return out, nil
}

// reviewReportedCond means "this round received feedback": someone sent feedback on it (box_messages report.reviewId is it, not the pass recorded by marking it done).
// A done review with feedback was closed by the person sending feedback; without feedback it was closed by the person pressing "done checking".
const reviewReportedCond = `EXISTS (SELECT 1 FROM box_messages m WHERE m.tenant_id=r.tenant_id AND m.box_id=r.box_id
	  AND m.sender='human' AND m.report->>'reviewId'=r.id AND m.report->>'passed' IS NULL)`

// followUpReviewCond means "this round still accepts follow-up feedback": closed when the person sent feedback (done and with feedback),
// and it is the box's newest review (the AI has not handed over the next). While the AI works on this round's feedback, the person can add more, routed back to the original conversation through this round's binding.
const followUpReviewCond = `r.status='done'
	AND NOT EXISTS (SELECT 1 FROM reviews n WHERE n.box_id=r.box_id AND (n.created_at, n.id) > (r.created_at, r.id))
	AND ` + reviewReportedCond

// latestClosedReviewCond means "the round whose review link still opens": the box's newest review already got feedback or was marked done, and the AI has not handed over the next.
// The same link may go to several testers, and one sending does not shut the door on others; once the AI hands over the next, the link follows to it (reviewLinkFollows).
const latestClosedReviewCond = `r.status='done'
	AND NOT EXISTS (SELECT 1 FROM reviews n WHERE n.box_id=r.box_id AND (n.created_at, n.id) > (r.created_at, r.id))`

// FollowUpReviewsByBox returns each box's round that still accepts follow-up feedback (followUpReviewCond); boxes without one are absent.
func (s *Store) FollowUpReviewsByBox(ctx context.Context, tenantID string, boxIDs []string) (map[string]string, error) {
	out := map[string]string{}
	if len(boxIDs) == 0 {
		return out, nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT r.box_id, r.id FROM reviews r
		WHERE r.tenant_id=$1 AND r.box_id = ANY($2) AND `+followUpReviewCond, tenantID, pq.Array(boxIDs))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var boxID, id string
		if err := rows.Scan(&boxID, &id); err != nil {
			return nil, err
		}
		out[boxID] = id
	}
	return out, rows.Err()
}

// PassedReviews returns which of these reviews were closed by the person pressing "done checking" (done with no feedback).
func (s *Store) PassedReviews(ctx context.Context, tenantID string, reviewIDs []string) (map[string]bool, error) {
	out := map[string]bool{}
	if len(reviewIDs) == 0 {
		return out, nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT r.id FROM reviews r
		WHERE r.tenant_id=$1 AND r.id = ANY($2) AND r.status='done' AND NOT `+reviewReportedCond, tenantID, pq.Array(reviewIDs))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = true
	}
	return out, rows.Err()
}

func (s *Store) GetWaitingReviewByBox(ctx context.Context, boxID string) (*Review, error) {
	return scanReview(s.db.QueryRowContext(ctx, `SELECT `+reviewCols+` FROM reviews WHERE box_id = $1 AND status = 'waiting'`, boxID))
}

// LatestClosedReviewByBox is the box's newest review, already closed, with no next one from the AI yet (latestClosedReviewCond); ErrNotFound if none.
func (s *Store) LatestClosedReviewByBox(ctx context.Context, boxID string) (*Review, error) {
	return scanReview(s.db.QueryRowContext(ctx, `SELECT `+reviewCols+` FROM reviews r WHERE r.box_id = $1 AND `+latestClosedReviewCond, boxID))
}

// GetReview reads the exact account-owned round, including a round already completed.
func (s *Store) GetReview(ctx context.Context, tenantID, boxID, reviewID string) (*Review, error) {
	return scanReview(s.db.QueryRowContext(ctx, `SELECT `+reviewCols+` FROM reviews WHERE tenant_id=$1 AND box_id=$2 AND id=$3`, tenantID, boxID, reviewID))
}

func (s *Store) reviewReportID(ctx context.Context, tenantID, boxID, reviewID string) (string, error) {
	var id string
	err := s.db.QueryRowContext(ctx, `SELECT report_id FROM box_messages
		WHERE tenant_id=$1 AND box_id=$2 AND sender='human' AND report->>'reviewId'=$3
		ORDER BY at, id LIMIT 1`, tenantID, boxID, reviewID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return id, err
}

func (s *Store) ListWaitingReviews(ctx context.Context, tenantID string) ([]*Review, error) {
	return scanReviews(s.db.QueryContext(ctx, `SELECT `+reviewCols+` FROM reviews WHERE tenant_id = $1 AND status = 'waiting' ORDER BY created_at DESC`, tenantID))
}

// personClosesReviewSQL is how reviews change after a person used a hand-over (pressed "done checking", sent feedback); both paths share it: the review closes.
// A resident box (boxes.resident) is a demo for one person after another, so its review keeps waiting for the next person.
const personClosesReviewSQL = `UPDATE reviews SET
	status = CASE WHEN (SELECT resident FROM boxes WHERE id = reviews.box_id) THEN 'waiting' ELSE 'done' END,
	closed_at = CASE WHEN (SELECT resident FROM boxes WHERE id = reviews.box_id) THEN NULL ELSE now() END`

// FinishReview is the person pressing "done checking": closes the waiting review (an empty reviewID means the box's waiting one; personClosesReviewSQL) and records the
// pass report (passReport) in the same transaction, which goes back to the review's conversation like feedback. Returns ErrNotFound if nothing is waiting.
func (s *Store) FinishReview(ctx context.Context, b *Box, reviewID, language string, from *ReportSender) (*Review, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	r, err := scanReview(tx.QueryRowContext(ctx, personClosesReviewSQL+`
		WHERE box_id = $1 AND status = 'waiting' AND ($2='' OR id=$2) RETURNING `+reviewCols, b.ID, reviewID))
	if err != nil {
		return nil, err
	}
	report := passReport(r.ID, language, from)
	reportJSON, err := json.Marshal(report)
	if err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO box_messages(tenant_id,box_id,sender,text,images,report,report_id) VALUES($1,$2,'human',$3,'[]',$4,$5)
		ON CONFLICT (tenant_id,box_id,report_id) WHERE report_id IS NOT NULL DO NOTHING`,
		r.TenantID, r.BoxID, reviewPassedText+senderNote(from, r.TenantID), reportJSON, report.ID); err != nil {
		return nil, err
	}
	return r, tx.Commit()
}

// Who closed a review (reviews.closed_by).
const (
	// ReviewClosedByStop: someone stopped the box (the person in the app, the AI's sandbox_stop, an API key, the hosted version stopping an employee box, account deletion): this version will not be checked.
	ReviewClosedByStop = "stop"
	// ReviewClosedByPlatform: the box cannot come back (cold snapshot expired, host gone, interrupted, machine shut itself down, reclaimed when no cold snapshot could be taken):
	// nobody decided not to check it; review conversations bound to a report consumer are told (FeedbackClosures) so they know to hand over again.
	ReviewClosedByPlatform = "platform"
)

// CancelWaitingReviewsByBox closes a box's waiting review when it stops or is interrupted, recording who closed it (by) and why (why):
// the machine is gone, so leaving a "go try it" card on the list would be a lie.
func (s *Store) CancelWaitingReviewsByBox(ctx context.Context, boxID, by, why string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE reviews SET status = 'cancelled', closed_at = now(), closed_by = $2, closed_why = $3
		WHERE box_id = $1 AND status = 'waiting'`, boxID, by, firstLine(why, 300))
	return err
}

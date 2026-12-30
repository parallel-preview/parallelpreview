package boxes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/parallel-preview/parallelpreview/server/placement"
)

// MicroVM is the second placement: a box occupies a slot on a microVM host and every action goes through hostd.
// The host pool lives in the hosts table (written by hostd registration and heartbeats).
// It differs from EC2 only here: start, terminate, freeze, thaw, forwarding spot notices, and liveness checks;
// the boxd contract and MCP are unchanged.
type MicroVM struct {
	store      *Store
	client     *placement.HostdClient
	signer     *Signer
	imageID    string
	hostdPort  int
	controlURL string
	// disk: below this much free host disk, nothing more is placed on the host (hostdisk.go); zero value disables the check
	disk HostDiskLimits
	// hostAMI: the AMI the host pool launches new hosts from (HOST_AMI_ID). When a box does not fit, it tells whether a host
	// that can serve it will be launched (capacityGap); empty means unknown
	hostAMI string
	// hostTypes: the instance types the host pool launches (HOST_INSTANCE_TYPES; the first is the usual one). Placement prefers
	// hosts of these families; a frozen box saved on another family that no host can take is cold-booted from its data disk
	// on another host (ErrNoHostForSnapshot). Empty (hosts launched manually) keeps the default behavior
	hostTypes []string
}

// HostHeartbeatStale: a host whose heartbeat is older than this gets no new boxes; past HostGoneAfter the host is considered gone.
const (
	HostHeartbeatStale = 60 * time.Second
	HostGoneAfter      = 3 * time.Minute
)

func NewMicroVM(store *Store, client *placement.HostdClient, signer *Signer, imageID string, hostdPort int, controlURL string) *MicroVM {
	return &MicroVM{store: store, client: client, signer: signer, imageID: imageID, hostdPort: hostdPort, controlURL: controlURL}
}

func (m *MicroVM) ImageID() string { return m.imageID }

// WithDiskLimits sets the host disk thresholds (HOST_DISK_MIN_FREE_GB, HOST_DISK_OFFLOAD_FREE_GB): starting boxes, warm boxes
// and imports skip hosts without enough disk, and FrozenExporter uses it to offload parked boxes from tight hosts to S3.
func (m *MicroVM) WithDiskLimits(l HostDiskLimits) *MicroVM {
	m.disk = l
	return m
}

// WithHostAMI sets the AMI the host pool launches new hosts from (HOST_AMI_ID, same as the host pool): if hosts launched from it
// cannot provide what a box that does not fit needs, the error says plainly that no such host is being launched (capacityGap).
func (m *MicroVM) WithHostAMI(ami string) *MicroVM {
	m.hostAMI = ami
	return m
}

// WithHostTypes sets the instance types the host pool launches (HOST_INSTANCE_TYPES, same list as the host pool).
func (m *MicroVM) WithHostTypes(types []string) *MicroVM {
	m.hostTypes = types
	return m
}

// current reports whether a host belongs to the current generation (CurrentHost).
func (m *MicroVM) current() func(*Host) bool { return CurrentHost(m.hostAMI, m.hostTypes) }

// launchesFamily: the host pool's usual instance type (first of HOST_INSTANCE_TYPES) is in the same family as t; also true when
// no pool instance types are set (hosts are launched manually, so it cannot be told).
func (m *MicroVM) launchesFamily(t string) bool {
	return len(m.hostTypes) == 0 || sameHostFamily(m.hostTypes[0], t)
}

func placeableHost(h PlaceableHost) *Host { return h.Host }

// CurrentHost returns "is this host the current generation": launched from ami (HOST_AMI_ID) and with an instance family in
// types (HOST_INSTANCE_TYPES). After the host image or instance type changes, new boxes go to the current generation first and
// the host pool retires emptied old hosts first (retireOrder). Returns nil when both are empty: unknown, so no ordering.
func CurrentHost(ami string, types []string) func(*Host) bool {
	if ami == "" && len(types) == 0 {
		return nil
	}
	return func(h *Host) bool {
		if ami != "" && h.AMIID != ami {
			return false
		}
		return len(types) == 0 || slices.ContainsFunc(types, func(t string) bool { return sameHostFamily(t, h.InstanceType) })
	}
}

// currentHostsFirst moves hosts that are not the current generation (CurrentHost: not launched from HOST_AMI_ID, or instance
// family not in HOST_INSTANCE_TYPES) to the end, keeping the given order otherwise (fullest first): after the host image or
// instance type changes, users' boxes go to new hosts, old hosts empty out as their boxes freeze or stop, and the host pool
// retires them first (retireOrder). No-op when current is nil.
func currentHostsFirst[T any](current func(*Host) bool, hosts []T, host func(T) *Host) {
	if current == nil {
		return
	}
	slices.SortStableFunc(hosts, func(a, b T) int {
		ca, cb := current(host(a)), current(host(b))
		switch {
		case ca == cb:
			return 0
		case ca:
			return -1
		default:
			return 1
		}
	})
}

// hostFailed: hostd returned a 5xx (not "no capacity", not "incompatible"). When a start or import fails, hostd has already cleaned
// up that slot or import (a failed provision destroys the slot, a failed vmctl import rolls back), so trying the next host leaves
// no duplicate. Unreachable hosts and timeouts do not count: that host may still be working on it.
func hostFailed(err error) bool {
	var he *placement.HostdError
	return errors.As(err, &he) && he.Status >= 500
}

func (m *MicroVM) Target(h *Host) placement.Target {
	return placement.Target{HostID: h.HostID, BaseURL: "http://" + net.JoinHostPort(h.PrivateIP, strconv.Itoa(m.hostdPort)), Token: m.signer.HostToken(h.HostID)}
}

// HostAnswers asks this host's hostd directly inside the VPC (not through the public ALB): any HTTP response means both the
// machine and hostd are still alive. It asks about a nonexistent box, so a 404 from hostd counts too.
func (m *MicroVM) HostAnswers(ctx context.Context, h *Host) bool {
	if h.PrivateIP == "" {
		return false
	}
	pctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	_, err := m.client.Get(pctx, m.Target(h), "liveness-probe")
	var he *placement.HostdError
	return err == nil || errors.Is(err, placement.ErrNotFound) || errors.Is(err, placement.ErrNoCapacity) ||
		errors.Is(err, placement.ErrGoldenNotReady) || errors.As(err, &he)
}

// HasCapacity reports whether any host can fit a box of size slots (warm boxes can make room, so they count as free);
// features are what the host's hostd must support.
func (m *MicroVM) HasCapacity(ctx context.Context, size Size, features ...string) bool {
	hosts, err := m.store.ListPlaceableHosts(ctx, HostHeartbeatStale, size, features...)
	return err == nil && len(hosts) > 0
}

// featureGap checks, for a box that does not fit, how its required features stand across hosts: whether any ready, non-retiring
// host with a fresh heartbeat supports them, and whether hosts launched from HOST_AMI_ID would. If hosts cannot be listed,
// assume they are supported (report it as all hosts being full).
func (m *MicroVM) featureGap(ctx context.Context, features []string) capacityGap {
	if len(features) == 0 {
		return capacityGap{capable: true}
	}
	hosts, err := m.store.ListHosts(ctx)
	if err != nil {
		log.Printf("[boxes] list hosts for a box that needs %s: %v", strings.Join(features, "+"), err)
		return capacityGap{capable: true}
	}
	g := capacityGap{lacking: HostLacks(hosts, m.hostAMI, features)}
	for _, h := range hosts {
		if h.State == HostReady && h.RetiringAt == nil && h.LastHeartbeatAt != nil && time.Since(*h.LastHeartbeatAt) <= HostHeartbeatStale && h.HasFeatures(features) {
			g.capable = true
		}
	}
	return g
}

// Provision starts a user's box on the fullest ready host that can fit it (the host count follows running boxes; emptier hosts
// can then drain and be retired). If free slots are short, that host's warm boxes make room (evict). If a host has no room,
// its golden image is not ready, or hostd returns a 5xx (e.g. disk full), try the next host; hosts low on disk are skipped
// (hostdisk.go). user-data is the same JSON as EC2. Hosts in exclude are skipped (this start's fixed egress failed to connect there).
func (m *MicroVM) Provision(ctx context.Context, b *Box, exclude []string) (PlacementRow, error) {
	hosts, err := m.store.ListPlaceableHosts(ctx, HostHeartbeatStale, b.Size, requiredHostFeatures(b.Egress)...)
	if err != nil {
		return PlacementRow{}, err
	}
	currentHostsFirst(m.current(), hosts, placeableHost)
	roomierDisksFirst(m.disk, hosts, placeableHost)
	ud := m.userData(b)
	last := error(placement.ErrNoCapacity)
	for _, h := range hosts {
		if slices.Contains(exclude, h.HostID) || m.disk.Low(h.Host) {
			continue
		}
		evict := m.evictFor(ctx, h.HostID, h.FreeSlots(), b.Size.OrOne(), h.Warm, "made room for box "+b.ID)
		p, err := m.client.Provision(ctx, m.Target(h.Host), b.ID, m.imageID, float64(b.Size.OrOne()), ud, evict)
		if errors.Is(err, placement.ErrNoCapacity) && len(evict) == 0 {
			// hostd says no room while the table still shows free slots: the latest heartbeat has not yet counted warm boxes
			// just added to this host. Evict this host's warm boxes as if there were no free slots and retry here, so warm
			// boxes never crowd out a user's box
			if evict = m.evictFor(ctx, h.HostID, 0, b.Size.OrOne(), h.Warm, "made room for box "+b.ID); len(evict) > 0 {
				p, err = m.client.Provision(ctx, m.Target(h.Host), b.ID, m.imageID, float64(b.Size.OrOne()), ud, evict)
			}
		}
		if errors.Is(err, placement.ErrNoCapacity) || errors.Is(err, placement.ErrGoldenNotReady) {
			// A host whose golden image is not ready yet (image rollout) will have room in minutes: return that error so the
			// agent knows it is waiting for the image, not for a new host
			if !errors.Is(last, placement.ErrGoldenNotReady) {
				last = err
			}
			continue
		}
		if hostFailed(err) {
			log.Printf("[boxes] box %s could not start on host %s (%v); trying another host", b.ID, h.HostID, err)
			last = fmt.Errorf("host %s: %w", h.HostID, err)
			continue
		}
		if err != nil {
			return PlacementRow{}, fmt.Errorf("host %s: %w", h.HostID, err)
		}
		logRestored("box", h.Host, b, p)
		return m.placedRow(h.Host, b, p), nil
	}
	return PlacementRow{}, last
}

// ProvisionWarm starts a warm box: it only uses free slots reported by hostd (no eviction: warm boxes never displace other warm
// boxes), and skips hosts in avoid and hosts low on disk.
func (m *MicroVM) ProvisionWarm(ctx context.Context, b *Box, avoid func(hostID string) bool) (PlacementRow, error) {
	hosts, err := m.store.ListReadyHosts(ctx, HostHeartbeatStale, b.Size)
	if err != nil {
		return PlacementRow{}, err
	}
	roomierDisksFirst(m.disk, hosts, func(h *Host) *Host { return h })
	ud := m.userData(b)
	last := error(placement.ErrNoCapacity)
	for _, h := range hosts {
		if (avoid != nil && avoid(h.HostID)) || m.disk.Low(h) {
			continue
		}
		p, err := m.client.Provision(ctx, m.Target(h), b.ID, m.imageID, float64(b.Size.OrOne()), ud, nil)
		if errors.Is(err, placement.ErrNoCapacity) || errors.Is(err, placement.ErrGoldenNotReady) {
			last = err
			continue
		}
		if err != nil {
			return PlacementRow{}, &warmHostError{HostID: h.HostID, Err: err}
		}
		logRestored("warm box", h, b, p)
		return m.placedRow(h, b, p), nil
	}
	return PlacementRow{}, last
}

// warmHostError: a host failed (not "no capacity") while refilling warm boxes; WarmPool avoids it for a while.
type warmHostError struct {
	HostID string
	Err    error
}

func (e *warmHostError) Error() string { return fmt.Sprintf("host %s: %v", e.HostID, e.Err) }
func (e *warmHostError) Unwrap() error { return e.Err }

// logRestored logs how long a restore from the golden snapshot took (hostd timings: restoreMs restore, identityMs identity
// delivery, readyMs waiting for boxd).
func logRestored(kind string, h *Host, b *Box, p placement.Provisioned) {
	timings := string(p.Timings)
	if timings == "" {
		timings = "{}"
	}
	log.Printf("[boxes] %s %s restored on host %s slot %d (size %s) timings %s", kind, b.ID, h.HostID, p.Slot, b.Size.OrOne(), timings)
}

func (m *MicroVM) placedRow(h *Host, b *Box, p placement.Provisioned) PlacementRow {
	return PlacementRow{
		Kind: PlacementMicroVM, Ref: h.HostID + "/" + strconv.Itoa(p.Slot), IP: p.Endpoint.IP, BoxdPort: p.Endpoint.BoxdPort, ScenePort: p.Endpoint.ScenePort,
		RateKey: "microvm/" + h.InstanceType, InstanceID: b.ID, InstanceType: "microvm/" + h.InstanceType, AZ: h.AvailabilityZone, Lifecycle: LifecycleSpot,
	}
}

// evictFor picks this host's warm boxes to evict (free is the host's free slots), retires them in the database (mutually
// exclusive with claiming, so one just claimed is skipped), and returns the retired ids for hostd to tear down. Returns nil if
// free slots already suffice. Sends them even if not enough were retired: hostd computes real free slots under the same lock
// and returns no_capacity if still short, so the next host is tried.
func (m *MicroVM) evictFor(ctx context.Context, hostID string, free, size Size, warm []WarmBox, reason string) []string {
	var out []string
	for _, w := range pickEvictions(free, size, warm) {
		ok, err := m.store.RetireSpareIfUnclaimed(ctx, w.ID, reason)
		if err != nil {
			log.Printf("[boxes] retire warm box %s on %s: %v", w.ID, hostID, err)
			continue
		}
		if ok {
			out = append(out, w.ID)
		}
	}
	if len(out) > 0 {
		log.Printf("[warm] host %s: %d warm boxes make room (%s)", hostID, len(out), reason)
	}
	return out
}

// userData is the box's user-data (same JSON as EC2); bootToken is computed by the signer, so thawing on another host gets an
// identical copy.
func (m *MicroVM) userData(b *Box) []byte {
	ud, _ := json.Marshal(BootConfig{ControlURL: m.controlURL, BoxID: b.ID, BootToken: m.signer.BootToken(b.ID)})
	return ud
}

// hostOf finds the host from placement_ref "<hostId>/<slot>" (retired hosts are found too, with State gone).
func (m *MicroVM) hostOf(ctx context.Context, b *Box) (*Host, error) {
	hostID, _, ok := strings.Cut(b.PlacementRef, "/")
	if !ok || hostID == "" {
		return nil, fmt.Errorf("box %s has no microvm placement ref", b.ID)
	}
	h, err := m.store.GetHost(ctx, hostID)
	if err != nil {
		return nil, fmt.Errorf("host %s: %w", hostID, err)
	}
	return h, nil
}

// HostOf finds the host from placement_ref "<hostId>/<slot>".
func (m *MicroVM) HostOf(ctx context.Context, b *Box) (placement.Target, error) {
	h, err := m.hostOf(ctx, b)
	if err != nil {
		return placement.Target{}, err
	}
	return m.Target(h), nil
}

// Terminate asks the host to remove the box. Skipped when the host is gone: the machine no longer exists, and the box with it;
// the S3 export is deleted by Service.
func (m *MicroVM) Terminate(ctx context.Context, b *Box) error {
	h, err := m.hostOf(ctx, b)
	if err != nil {
		return err
	}
	if h.State == HostGone {
		return nil
	}
	return m.client.Terminate(ctx, m.Target(h), b.ID)
}

// Freeze parks the box on its host; diskOnly keeps only its data disk (HostdClient.Freeze).
func (m *MicroVM) Freeze(ctx context.Context, b *Box, diskOnly bool) error {
	t, err := m.HostOf(ctx, b)
	if err != nil {
		return err
	}
	return m.client.Freeze(ctx, t, b.ID, diskOnly)
}

// exportPollEvery: exports run in the background on hostd while a cross-host thaw waits; poll this often for completion.
var exportPollEvery = 2 * time.Second

// ErrFrozenCopyLost: the frozen box is no longer on its host (host retired, or hostd does not know it) and was never exported to
// S3, so it cannot be recovered. Service.Thaw then looks for the export of an earlier freeze, and only without one marks the box interrupted (lostOnHost).
var ErrFrozenCopyLost = errors.New("frozen copy lost")

// ErrNoHostForSnapshot: frozen snapshots are tied to the CPU; no host of the family it was saved on has room, and the host pool
// does not normally launch that family (boxes frozen on an old instance type after the type changed). Service.Thaw then takes
// a cold snapshot and cold-boots it from the data disk on another host (thawFromDisk), instead of letting the box wait until it
// has been frozen 24 hours and gets archived.
var ErrNoHostForSnapshot = errors.New("no host with the CPU this frozen box was saved on can take it")

// Thaw resumes a frozen box and returns its current placement. hostd puts a parked box into any free slot (the port may change).
// If the original host has no free slot, is draining, is unreachable or is gone, the box is exported to S3 (if not exported
// yet) and imported and resumed on another host of the same instance type with a free slot.
// If the original host is low on disk (hostdisk.go) and the box has an export, it is not tried in place (with a full disk the
// jailer cannot even create its directories); it is imported from S3 on another host directly.
// If the original host does not know the box but an export exists (a box reclaimed by the idle rule and brought back by
// Restore), it is imported from S3, and the original host may take it as well.
// If the in-place thaw fails (hostd 5xx, e.g. vmctl thaw cannot reach the Firecracker API socket; a failed vmctl thaw leaves the
// box untouched in the parking area), it is likewise exported and thawed on another host rather than returning an error that
// leaves the box frozen. If no other host can thaw it either, Service.Thaw cold-boots /work from the parked copy (thaw_rescue.go).
// An empty PlacementRow.Kind means the endpoint did not change (older hostd thaws in place and returns no endpoint).
func (m *MicroVM) Thaw(ctx context.Context, b *Box) (PlacementRow, error) {
	h, err := m.hostOf(ctx, b)
	if err != nil && b.ParkedURI == "" {
		if errors.Is(err, ErrNotFound) {
			return PlacementRow{}, fmt.Errorf("%w: its host is no longer known and the box was never exported", ErrFrozenCopyLost)
		}
		return PlacementRow{}, err
	}
	from := h
	var brokenInPlace error // in-place thaw returned 5xx: if moving fails too, hand off to rescueThaw (thawBrokenError)
	local := h != nil && h.State != HostGone
	if local && h.RetiringAt != nil && b.ParkedURI != "" {
		// The original host is being retired: nothing more goes on it (a box thawed after the final retirement check would be shut
		// down with the machine); a box with an export is imported from S3 on another host
		log.Printf("[boxes] box %s: host %s is being retired; restoring the box from its export on another host", b.ID, h.HostID)
		local = false
	} else if local && m.disk.Low(h) && b.ParkedURI != "" {
		log.Printf("[boxes] box %s: host %s has %s free on its disk; restoring the box from its export on another host", b.ID, h.HostID, gib(*h.DiskFreeBytes))
		local = false
	}
	if local {
		p, err := m.client.Thaw(ctx, m.Target(h), b.ID, nil, nil)
		if errors.Is(err, placement.ErrNoCapacity) {
			// The original host's slots are taken by warm boxes: evict them and retry, rather than moving the box to another host
			// for a warm box's sake (export and download take over ten seconds).
			if evict := m.evictOnHost(ctx, h, b.Size.OrOne(), "made room to thaw box "+b.ID); len(evict) > 0 {
				p, err = m.client.Thaw(ctx, m.Target(h), b.ID, nil, evict)
			}
		}
		if err == nil {
			return m.thawedRow(h, p), nil
		}
		if errors.Is(err, placement.ErrNotFound) && b.ParkedURI == "" {
			return PlacementRow{}, fmt.Errorf("%w: host %s no longer has this box and it was never exported", ErrFrozenCopyLost, h.HostID)
		}
		// hostFailed: the in-place thaw broke but the parked copy is intact (a failed vmctl thaw leaves it alone), so if it
		// can be exported, move to another host
		movable := errors.Is(err, placement.ErrNoCapacity) || hostFailed(err) ||
			(b.ParkedURI != "" && (errors.Is(err, placement.ErrNotFound) || unreachable(err)))
		if !movable {
			return PlacementRow{}, err
		}
		if errors.Is(err, placement.ErrNotFound) {
			// The original host does not have this box: there is no parked copy to drop, and the original host may import
			// from S3 too if it has a free slot
			from = nil
		}
		log.Printf("[boxes] box %s cannot thaw on host %s (%v); moving it to another host", b.ID, h.HostID, err)
		if hostFailed(err) {
			brokenInPlace = err
		}
		if b.ParkedURI == "" {
			m.markMoving(ctx, b)
			uri, err := m.exportAndWait(ctx, h, b)
			if errors.Is(err, placement.ErrNotParked) {
				// The box is actually already running on the original host (a slot just freed up and the previous thaw's
				// response was lost): ask again to get the endpoint
				p, err := m.client.Thaw(ctx, m.Target(h), b.ID, nil, nil)
				if err != nil {
					return PlacementRow{}, err
				}
				return m.thawedRow(h, p), nil
			}
			if err != nil {
				err = fmt.Errorf("export box %s from host %s: %w", b.ID, h.HostID, err)
				if brokenInPlace != nil && hostFailed(err) {
					return PlacementRow{}, &thawBrokenError{host: h.HostID, inPlace: brokenInPlace, err: err}
				}
				return PlacementRow{}, err
			}
			if err := m.store.SetParkedURI(ctx, b.ID, uri); err != nil {
				return PlacementRow{}, err
			}
			b.ParkedURI = uri
		}
	} else if b.ParkedURI == "" {
		return PlacementRow{}, fmt.Errorf("%w: its host is gone and the box was never exported", ErrFrozenCopyLost)
	}
	row, err := m.thawElsewhere(ctx, b, from)
	if err != nil {
		if brokenInPlace != nil && hostFailed(err) {
			return PlacementRow{}, &thawBrokenError{host: h.HostID, inPlace: brokenInPlace, err: err}
		}
		return PlacementRow{}, err
	}
	if from != nil && from.State != HostGone {
		// The parked copy on the original host is no longer needed; if dropping it fails, control will report the box as
		// unknown on that host's next heartbeat and the host drops it itself
		if err := m.client.Terminate(ctx, m.Target(h), b.ID); err != nil {
			log.Printf("[boxes] drop the parked copy of %s on host %s: %v", b.ID, h.HostID, err)
		}
	}
	return row, nil
}

// markMoving lets whoever is waiting for this thaw know that the box is being copied to another host.
func (m *MicroVM) markMoving(ctx context.Context, b *Box) {
	if err := m.store.MarkThawMoving(ctx, b.ID); err != nil {
		log.Printf("[boxes] box %s: record that it is moving to another host: %v", b.ID, err)
	}
}

// thawElsewhere imports from S3 onto another host and resumes there: it picks ready hosts that fit, whose hostd supports import,
// of the same instance family and with enough disk, fullest first. If an import fails on a host (hostd 5xx, e.g. disk full; a
// failed vmctl import cleans up its copy), the next host is tried; the last error is returned only if all fail.
func (m *MicroVM) thawElsewhere(ctx context.Context, b *Box, from *Host) (PlacementRow, error) {
	hosts, err := m.store.ListPlaceableHosts(ctx, HostHeartbeatStale, b.Size, requiredHostFeatures(b.Egress)...)
	if err != nil {
		return PlacementRow{}, err
	}
	currentHostsFirst(m.current(), hosts, placeableHost)
	roomierDisksFirst(m.disk, hosts, placeableHost)
	src := &placement.ThawSource{URI: b.ParkedURI, UserData: m.userData(b), Size: float64(b.Size.OrOne())}
	last := error(placement.ErrNoCapacity)
	otherCPU := "" // instance type of a host that has room but was skipped only because its family differs
	for _, h := range hosts {
		if from != nil && h.HostID == from.HostID {
			continue
		}
		if !h.HasFeature(HostFeatureExportFrozen) || m.disk.Low(h.Host) {
			continue
		}
		// Frozen snapshots are tied to the CPU: hosts of another family cannot resume them (hostd rejects it too; checking
		// here avoids a wasted download). Different sizes of the same family (saved on r8id.4xlarge, resumed on r8id.2xlarge)
		// share the same CPU and can resume: matching only the exact instance type would leave boxes frozen on hosts of an
		// old size impossible to wake after the pool moves to another size.
		if b.InstanceType != "" && !sameHostFamily(b.InstanceType, h.InstanceType) {
			if otherCPU == "" {
				otherCPU = h.InstanceType
			}
			continue
		}
		evict := m.evictFor(ctx, h.HostID, h.FreeSlots(), b.Size.OrOne(), h.Warm, "made room to move box "+b.ID)
		m.markMoving(ctx, b)
		p, err := m.client.Thaw(ctx, m.Target(h.Host), b.ID, src, evict)
		if err == nil {
			log.Printf("[boxes] box %s moved to host %s slot %d", b.ID, h.HostID, p.Slot)
			return m.thawedRow(h.Host, p), nil
		}
		last = err
		if errors.Is(err, placement.ErrNoCapacity) || errors.Is(err, placement.ErrIncompatible) {
			continue
		}
		if hostFailed(err) {
			log.Printf("[boxes] box %s could not be imported on host %s (%v); trying another host", b.ID, h.HostID, err)
			last = fmt.Errorf("host %s: %w", h.HostID, err)
			continue
		}
		return PlacementRow{}, fmt.Errorf("host %s: %w", h.HostID, err)
	}
	// No host of the same family has room, a host of another family does, and the host pool does not normally launch this
	// family: waiting would only end with the box archived after 24 hours frozen
	if otherCPU != "" && (errors.Is(last, placement.ErrNoCapacity) || errors.Is(last, placement.ErrIncompatible)) && !m.launchesFamily(b.InstanceType) {
		return PlacementRow{}, fmt.Errorf("%w: it was frozen on %s, the host pool starts %s, and only hosts like %s have room",
			ErrNoHostForSnapshot, strings.TrimPrefix(b.InstanceType, "microvm/"), m.hostTypes[0], otherCPU)
	}
	return PlacementRow{}, last
}

// evictOnHost makes room for an in-place thaw: retires this host's warm boxes until size slots are free.
func (m *MicroVM) evictOnHost(ctx context.Context, h *Host, size Size, reason string) []string {
	warm, err := m.store.ListWarm(ctx)
	if err != nil {
		return nil
	}
	var mine []WarmBox
	for _, w := range warm {
		if w.HostID == h.HostID {
			mine = append(mine, w)
		}
	}
	sortWarmBySize(mine)
	// hostd just said it does not fit: the table's free slots may be stale, so first assume none are free and evict size slots.
	// When the warm boxes together cannot cover size, evict based on the latest heartbeat's free slots instead: the host pool
	// judges fit as "free slots + warm boxes", so if nothing were evicted here, the pool would think the box fits, never launch
	// a host, and the box could never be thawed (e.g. a 4-slot box whose only host has 2 free slots and 2.5 slots of warm boxes
	// would keep getting 503 "adding a host" while no host is ever launched).
	free := Size(0)
	if pickEvictions(0, size, mine) == nil {
		free = h.FreeSlots()
	}
	return m.evictFor(ctx, h.HostID, free, size, mine, reason)
}

// exportFormat is the export format to use now: 2 only if every host that may read exports understands version 2
// (snapshotV2); a single older hostd means version 1. Hosts that read exports are the ready, non-retiring ones: cross-host thaw
// (ListPlaceableHosts) and cold snapshots from exports (coldSnapHost) only pick those; draining or retiring old hosts will not
// import again, so there is no need to wait for them to go. Older hostd does not recognize format=2 and still writes version 1.
func (m *MicroVM) exportFormat(ctx context.Context) int {
	hosts, err := m.store.ListHosts(ctx)
	if err != nil {
		return 1
	}
	readers := 0
	for _, h := range hosts {
		if h.State != HostReady || h.RetiringAt != nil {
			continue
		}
		if !h.HasFeature(HostFeatureSnapshotV2) {
			return 1
		}
		readers++
	}
	if readers == 0 {
		return 1
	}
	return 2
}

// exportAndWait asks the host to export a parked box to S3 and waits for it to finish, returning the prefix. When hostd reports
// the previous export failed it retries on its own; two consecutive failures give up.
func (m *MicroVM) exportAndWait(ctx context.Context, h *Host, b *Box) (string, error) {
	failures := 0
	format := m.exportFormat(ctx)
	for {
		uri, done, err := m.client.Export(ctx, m.Target(h), b.ID, format)
		if done {
			return uri, nil
		}
		if err != nil {
			var he *placement.HostdError
			if errors.Is(err, placement.ErrNotParked) || errors.Is(err, placement.ErrNotFound) || errors.As(err, &he) || unreachable(err) {
				return "", err
			}
			if failures++; failures >= 2 {
				return "", err
			}
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(exportPollEvery):
		}
	}
}

// ExportStep is for background export: one call (starting the export if not running); when done it records and returns the
// prefix; while still exporting it returns an empty string.
func (m *MicroVM) ExportStep(ctx context.Context, b *Box) (string, error) {
	h, err := m.hostOf(ctx, b)
	if err != nil {
		return "", err
	}
	uri, done, err := m.client.Export(ctx, m.Target(h), b.ID, m.exportFormat(ctx))
	if err != nil || !done {
		return "", err
	}
	return uri, m.store.SetParkedURI(ctx, b.ID, uri)
}

// thawedRow is the placement after a thaw: slot and port as returned by hostd. Older hostd thaws in place and returns no
// endpoint; that yields an empty row (endpoint unchanged).
// When hostd returns already (the box was already running in that slot), treat the export as still in use: the previous S3
// import failed only after the guest came up, so the data disk is most likely still being read on demand; deleting the export
// would leave the data disk incomplete, unread files unreadable, and freezing would wait forever for it to fill in.
func (m *MicroVM) thawedRow(h *Host, p placement.Provisioned) PlacementRow {
	if p.Endpoint.IP == "" || p.Endpoint.BoxdPort == 0 {
		return PlacementRow{}
	}
	return PlacementRow{
		Kind: PlacementMicroVM, Ref: h.HostID + "/" + strconv.Itoa(p.Slot), IP: p.Endpoint.IP, BoxdPort: p.Endpoint.BoxdPort, ScenePort: p.Endpoint.ScenePort,
		RateKey: "microvm/" + h.InstanceType, InstanceType: "microvm/" + h.InstanceType, AZ: h.AvailabilityZone, Lifecycle: LifecycleSpot,
		ExportInUse: p.Lazy || p.Already,
	}
}

// unreachable: the host could not be reached (as opposed to hostd returning an error).
func unreachable(err error) bool {
	var ue *url.Error
	return errors.As(err, &ue)
}

func (m *MicroVM) Interrupt(ctx context.Context, b *Box, deadline time.Time) error {
	t, err := m.HostOf(ctx, b)
	if err != nil {
		return err
	}
	return m.client.Interrupt(ctx, t, b.ID, deadline)
}

// Describe asks the host about the box: ErrNotFound when it does not have it, and when the host is gone (the machine no longer exists, and the box with it).
func (m *MicroVM) Describe(ctx context.Context, b *Box) (placement.BoxStatus, error) {
	h, err := m.hostOf(ctx, b)
	if err != nil {
		return placement.BoxStatus{}, err
	}
	if h.State == HostGone {
		return placement.BoxStatus{}, fmt.Errorf("%w: host %s is gone", placement.ErrNotFound, h.HostID)
	}
	return m.client.Get(ctx, m.Target(h), b.ID)
}

// hostFamily is an instance type's family (same CPU): "microvm/r8id.4xlarge" and "r8id.2xlarge" are both r8id. The microvm/
// prefix is ignored; the family is the part before the first dot.
func hostFamily(t string) string {
	t = strings.TrimPrefix(t, "microvm/")
	if i := strings.IndexByte(t, '.'); i >= 0 {
		t = t[:i]
	}
	return t
}

// sameHostFamily reports whether two host instance types are the same family (hostFamily). Empty counts as different.
func sameHostFamily(a, b string) bool {
	fa, fb := hostFamily(a), hostFamily(b)
	return fa != "" && fa == fb
}

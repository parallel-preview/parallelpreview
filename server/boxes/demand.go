package boxes

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"strings"
	"time"

	"github.com/lib/pq"

	"github.com/parallel-preview/parallelpreview/server/brand"
)

// demand.go — boxes that don't fit on microVMs (the ones that get a 503 when only microVMs are used) get one row each in capacity_waits: boxes being woken or restored from archive
// use the box id, new boxes use a key derived from the start request (startWaitKey), so retries of the same box update the same row; once placed the row is deleted (ClearWait).
// The host pool looks at boxes still waiting within DemandWindow: slots not covered by new hosts that can do what they need (a fixed egress needs egressProxy, a cold snapshot restore needs coldSnapshot,
// see hosts.features) or by hosts reporting free slots after those boxes failed to fit are launched together, converted to hosts by slots per host;
// needs that hosts launched from the current host AMI can't meet trigger no launches (HostLacks) and log [hosts] ALERT.

// DemandWindow: how far back unplaceable boxes are considered. Agents retry a few minutes later as the 503 text says, so they count as still waiting during this window.
const DemandWindow = 10 * time.Minute

// Demand is one kind of recently unplaceable box: slots, plus what it needs hosts to be able to do (sorted, deduplicated; empty if nothing).
type Demand struct {
	Size     Size
	Features []string
}

// Wait is a box waiting for space: waiting since FirstAt, last failed to fit at LastAt.
type Wait struct {
	Key      string
	Size     Size
	Features []string
	FirstAt  time.Time
	LastAt   time.Time
}

// demandFeatures sorts and deduplicates what a box needs from a host, so each set has a single spelling.
func demandFeatures(features []string) []string {
	out := slices.Clone(features)
	slices.Sort(out)
	return nonNil(slices.Compact(out))
}

// RecordWait records a box that didn't fit: key is the box id or startWaitKey, size slots, needing features from the host.
// If the previous failure was more than DemandWindow ago, the wait time restarts from now.
func (s *Store) RecordWait(ctx context.Context, key string, size Size, features ...string) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO capacity_waits (wait_key, size, features) VALUES ($1, $2, $3)
		ON CONFLICT (wait_key) DO UPDATE SET size = EXCLUDED.size, features = EXCLUDED.features, last_at = now(),
			first_at = CASE WHEN capacity_waits.last_at < now() - $4::interval THEN now() ELSE capacity_waits.first_at END`,
		key, size.OrOne(), pq.Array(demandFeatures(features)), DemandWindow.String())
	return err
}

// startWaitKey is the wait key when a new box doesn't fit: the same agent starting again with the same settings is the same box (derived from tenant, agent, name, goal, slots, egress).
func startWaitKey(p ClaimParams) string {
	sum := sha256.Sum256([]byte(strings.Join([]string{p.TenantID, p.AgentID, p.ClientName, p.Name, p.Goal, p.Size.OrOne().String(), p.Egress, p.EgressID}, "\x00")))
	return "start:" + hex.EncodeToString(sum[:12])
}

// ClearWait: this box has been placed and no longer counts as waiting.
func (s *Store) ClearWait(ctx context.Context, key string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM capacity_waits WHERE wait_key = $1`, key)
	return err
}

// PruneWaits deletes waits that haven't failed to fit again within window (no longer waiting).
func (s *Store) PruneWaits(ctx context.Context, window time.Duration) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM capacity_waits WHERE last_at < now() - $1::interval`, window.String())
	return err
}

// RecentWaits returns boxes that failed to fit within window and haven't been placed yet, longest-waiting first.
func (s *Store) RecentWaits(ctx context.Context, window time.Duration) ([]Wait, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT wait_key, size, features, first_at, last_at FROM capacity_waits
		WHERE last_at > now() - $1::interval ORDER BY first_at, wait_key`, window.String())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Wait
	for rows.Next() {
		var w Wait
		var features pq.StringArray
		if err := rows.Scan(&w.Key, &w.Size, &features, &w.FirstAt, &w.LastAt); err != nil {
			return nil, err
		}
		w.Features = nonNil([]string(features))
		out = append(out, w)
	}
	return out, rows.Err()
}

// DemandKinds groups waiting boxes by slots + features, smallest first.
func DemandKinds(waits []Wait) []Demand {
	var out []Demand
	for _, w := range waits {
		if !slices.ContainsFunc(out, func(d Demand) bool { return d.Size == w.Size && slices.Equal(d.Features, w.Features) }) {
			out = append(out, Demand{Size: w.Size, Features: w.Features})
		}
	}
	slices.SortFunc(out, func(a, b Demand) int {
		if c := cmp.Compare(a.Size, b.Size); c != 0 {
			return c
		}
		return strings.Compare(strings.Join(a.Features, ","), strings.Join(b.Features, ","))
	})
	return out
}

// HostStarting: whether a new host is being prepared that will fit a size-slot box needing features: booting (a host that has checked in must report features),
// or already ready, capable and with enough slots, but the donor snapshot for this size isn't made yet (donors are made smallest to largest, 4 slots last). Only hosts launched within HostBootDeadline count:
// long-running hosts also drop back to booting when the image changes, which is a different matter. Used only to explain the reason on the wake page; doesn't affect placement.
func (s *Store) HostStarting(ctx context.Context, size Size, features ...string) (bool, error) {
	var starting bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM hosts WHERE retiring_at IS NULL AND created_at > now() - $1::interval
		AND (state = 'booting' OR (state = 'ready' AND slots_total >= $2::numeric AND NOT $2::numeric = ANY(golden_sizes)))
		AND (last_heartbeat_at IS NULL OR features @> $3::text[]))`,
		HostBootDeadline.String(), size.OrOne(), pq.Array(nonNil(features))).Scan(&starting)
	return starting, err
}

// HostLacks returns the features that hosts launched from ami can't do: a host of this kind has checked in without reporting one, and launching from the same AMI won't add it
// (the capabilities hostd reports follow the hostd in the image, all reported at check-in). If ami is empty (HOST_AMI_ID not set, the launch template's image is used)
// or no host of this kind has checked in yet, it can't be told: not counted as lacking.
func HostLacks(hosts []*Host, ami string, features []string) []string {
	if ami == "" {
		return nil
	}
	var out []string
	for _, f := range features {
		for _, h := range hosts {
			if h.AMIID == ami && h.LastHeartbeatAt != nil && !h.HasFeature(f) {
				out = append(out, f)
				break
			}
		}
	}
	return out
}

// HasFeatures: this host's hostd can do every one of features.
func (h *Host) HasFeatures(features []string) bool {
	for _, f := range features {
		if !h.HasFeature(f) {
			return false
		}
	}
	return true
}

// capacityGap is how hosts stand on what an unplaceable box needs: capable is whether any ready host can do it (if none can, it isn't "every host is full"),
// lacking is what new hosts from the current host AMI can't do either (the host pool launches nothing for it, see HostLacks).
type capacityGap struct {
	capable bool
	lacking []string
}

// say is the sentences about whether hosts can do features when a box doesn't fit (without "retry in how long"); empty features returns "", falling back to the "hosts full, adding more" wording.
// unsupported: hosts from the current host AMI can't do it either, none are being launched, and retrying won't help.
func (g capacityGap) say(features []string) (msg string, unsupported bool) {
	if len(features) == 0 {
		return "", false
	}
	need := "this box needs a host that can " + featureWhat(features)
	switch {
	case len(g.lacking) > 0 && g.capable:
		return need + ". Every host that can is full, and hosts started from the current host image cannot, so none is being started; " +
			"retrying will not help until " + brand.Name + " fixes the host image", true
	case len(g.lacking) > 0:
		return need + ". No host can right now, and hosts started from the current host image cannot either, so none is being started; " +
			"retrying will not help until " + brand.Name + " fixes the host image", true
	case !g.capable:
		return need + ". No running host can yet; one that can is being started", false
	}
	return need + ". Every host that can is full and more are being started", false
}

// featureWhat is how a host capability is phrased in error messages (following "a host that can").
func featureWhat(features []string) string {
	var parts []string
	for _, f := range features {
		switch f {
		case HostFeatureEgressProxy:
			parts = append(parts, "give it a dedicated egress IP (egress: dedicated)")
		case HostFeatureColdSnapshot:
			parts = append(parts, "restore it from its archived copy")
		default:
			parts = append(parts, "do "+f)
		}
	}
	return strings.Join(parts, " and ")
}

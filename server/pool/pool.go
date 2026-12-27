package pool

import (
	"context"
	"fmt"
	"log"
	"time"

	"github.com/parallel-preview/parallelpreview/server/boxes"
)

// pool.go — spare pool: every 30 seconds, top up the count of status=spare boxes (checked in plus still booting) to
// POOL_SPARE_COUNT. Extras (returned after a failed claim, or a lowered setting) are retired starting with the oldest
// checked-in box. A box that fails to launch is marked terminated and replaced next round.
// After the AMI changes (BOX_AMI_ID), spares launched from another AMI are retired and replaced: boxd on the old AMI
// doesn't know the newer claim fields.

const (
	Interval       = 30 * time.Second
	maxLaunchRound = 5
)

// Store is the boxes-table operations the spare pool uses, implemented by boxes.Store; tests use a fake.
type Store interface {
	CountSpare(ctx context.Context) (reported, booting int, err error)
	InsertSpare(ctx context.Context, b *boxes.Box) error
	SetInstance(ctx context.Context, id, instanceID, instanceType, az, privateIP, lifecycle, imageID string) error
	Transition(ctx context.Context, id string, ev boxes.Event, reason string) (*boxes.Box, error)
	ListByStatus(ctx context.Context, statuses ...string) ([]*boxes.Box, error)
}

// Launcher starts and stops machines; the hosted version's EC2 launcher implements it (same Launch as
// boxes.BoxLauncher).
type Launcher interface {
	Launch(ctx context.Context, boxID string, size boxes.Size) (boxes.Launched, error)
	Terminate(ctx context.Context, instanceID string) error
}

type Manager struct {
	store    Store
	launcher Launcher
	signer   *boxes.Signer
	domain   string
	want     int
	imageID  string // current AMI; empty means the launch template decides and nothing is compared
	interval time.Duration
	now      func() time.Time
}

func New(store Store, launcher Launcher, signer *boxes.Signer, domain string, want int, imageID string) *Manager {
	return &Manager{store: store, launcher: launcher, signer: signer, domain: domain, want: want, imageID: imageID, interval: Interval, now: time.Now}
}

// Plan returns how many to launch and retire this round: top up to want when short (at most maxLaunchRound per round),
// and when over, retire only the checked-in surplus.
func Plan(reported, booting, want int) (launch, retire int) {
	have := reported + booting
	switch {
	case have < want:
		launch = min(want-have, maxLaunchRound)
	case have > want:
		retire = min(have-want, reported)
	}
	return launch, retire
}

func (m *Manager) Run(ctx context.Context) {
	if err := m.Once(ctx); err != nil {
		log.Printf("[pool] %v", err)
	}
	t := time.NewTicker(m.interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if err := m.Once(ctx); err != nil {
				log.Printf("[pool] %v", err)
			}
		}
	}
}

func (m *Manager) Once(ctx context.Context) error {
	if err := m.retireOutdated(ctx); err != nil {
		return err
	}
	reported, booting, err := m.store.CountSpare(ctx)
	if err != nil {
		return fmt.Errorf("count spare: %w", err)
	}
	launch, retire := Plan(reported, booting, m.want)
	for range launch {
		if err := m.launchOne(ctx); err != nil {
			log.Printf("[pool] launch spare: %v", err)
			break
		}
	}
	if retire > 0 {
		if err := m.retire(ctx, retire); err != nil {
			return err
		}
	}
	return nil
}

// launchOne writes the row before launching the machine: the table is the source of truth, and a machine launched
// without a row would be reaped as an orphan. The scene URL key is generated here and kept on claim.
func (m *Manager) launchOne(ctx context.Context) error {
	id, key := boxes.NewBoxID(), boxes.NewSceneKey()
	b := &boxes.Box{ID: id, Status: boxes.StatusSpare, Lifecycle: boxes.LifecycleSpot, SceneKey: key, SceneHost: boxes.SceneHost(id, key, m.domain), BoxToken: m.signer.BootToken(id)}
	if err := m.store.InsertSpare(ctx, b); err != nil {
		return fmt.Errorf("insert spare %s: %w", id, err)
	}
	launched, err := m.launcher.Launch(ctx, id, boxes.SizeOne)
	if err != nil {
		if _, terr := m.store.Transition(ctx, id, boxes.EvTerminated, "launch failed: "+err.Error()); terr != nil {
			log.Printf("[pool] mark %s terminated: %v", id, terr)
		}
		return fmt.Errorf("launch %s: %w", id, err)
	}
	if err := m.store.SetInstance(ctx, id, launched.InstanceID, launched.InstanceType, launched.AvailabilityZone, launched.PrivateIP, launched.Lifecycle, launched.ImageID); err != nil {
		return fmt.Errorf("record instance for %s: %w", id, err)
	}
	log.Printf("[pool] spare %s launched instance=%s type=%s lifecycle=%s", id, launched.InstanceID, launched.InstanceType, launched.Lifecycle)
	return nil
}

// ec2Spares returns the EC2 spares. microVM warm boxes are also spare but are managed by WarmPool: their instance_id
// is the box id, which TerminateInstances would reject, and their image isn't an AMI.
func (m *Manager) ec2Spares(ctx context.Context) ([]*boxes.Box, error) {
	spares, err := m.store.ListByStatus(ctx, boxes.StatusSpare)
	if err != nil {
		return nil, fmt.Errorf("list spare: %w", err)
	}
	out := spares[:0]
	for _, b := range spares {
		if b.PlacementKind == "" || b.PlacementKind == boxes.PlacementEC2 {
			out = append(out, b)
		}
	}
	return out, nil
}

// retireOutdated retires spares launched from another AMI (booting ones too); those without an instance id yet wait
// for the next round. The same round then tops up by count.
func (m *Manager) retireOutdated(ctx context.Context) error {
	if m.imageID == "" {
		return nil
	}
	spares, err := m.ec2Spares(ctx)
	if err != nil {
		return err
	}
	for _, b := range spares {
		if b.InstanceID == "" || b.ImageID == m.imageID {
			continue
		}
		if _, err := m.store.Transition(ctx, b.ID, boxes.EvTerminated, "pool image changed"); err != nil {
			log.Printf("[pool] retire outdated %s: %v", b.ID, err)
			continue
		}
		if err := m.launcher.Terminate(ctx, b.InstanceID); err != nil {
			log.Printf("[pool] terminate %s (%s): %v", b.ID, b.InstanceID, err)
		}
		log.Printf("[pool] spare %s retired (image %q, now %s)", b.ID, b.ImageID, m.imageID)
	}
	return nil
}

// retire retires the oldest n checked-in spares.
func (m *Manager) retire(ctx context.Context, n int) error {
	spares, err := m.ec2Spares(ctx)
	if err != nil {
		return err
	}
	retired := 0
	for _, b := range spares {
		if retired >= n {
			break
		}
		if !b.Reported() {
			continue
		}
		if _, err := m.store.Transition(ctx, b.ID, boxes.EvTerminated, "pool over capacity"); err != nil {
			log.Printf("[pool] retire %s: %v", b.ID, err)
			continue
		}
		if err := m.launcher.Terminate(ctx, b.InstanceID); err != nil {
			log.Printf("[pool] terminate %s (%s): %v", b.ID, b.InstanceID, err)
		}
		retired++
		log.Printf("[pool] spare %s retired (over capacity)", b.ID)
	}
	return nil
}

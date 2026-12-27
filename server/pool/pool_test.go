package pool

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/parallel-preview/parallelpreview/server/boxes"
)

type fakeStore struct {
	boxes map[string]*boxes.Box
	order []string
}

func newFakeStore() *fakeStore { return &fakeStore{boxes: map[string]*boxes.Box{}} }

func (s *fakeStore) CountSpare(_ context.Context) (int, int, error) {
	reported, booting := 0, 0
	for _, b := range s.boxes {
		if b.Status != boxes.StatusSpare {
			continue
		}
		if b.Reported() {
			reported++
		} else {
			booting++
		}
	}
	return reported, booting, nil
}

func (s *fakeStore) InsertSpare(_ context.Context, b *boxes.Box) error {
	cp := *b
	cp.CreatedAt = time.Now().Add(time.Duration(len(s.order)) * time.Second)
	s.boxes[b.ID] = &cp
	s.order = append(s.order, b.ID)
	return nil
}

func (s *fakeStore) SetInstance(_ context.Context, id, instanceID, instanceType, az, privateIP, lifecycle, imageID string) error {
	b := s.boxes[id]
	b.InstanceID, b.InstanceType, b.AvailabilityZone, b.PrivateIP, b.Lifecycle, b.ImageID = instanceID, instanceType, az, privateIP, lifecycle, imageID
	return nil
}

func (s *fakeStore) Transition(_ context.Context, id string, ev boxes.Event, reason string) (*boxes.Box, error) {
	b := s.boxes[id]
	next, err := boxes.Next(b.Status, ev)
	if err != nil {
		return b, err
	}
	b.Status, b.StatusReason = next, reason
	return b, nil
}

func (s *fakeStore) ListByStatus(_ context.Context, statuses ...string) ([]*boxes.Box, error) {
	var out []*boxes.Box
	for _, id := range s.order {
		b := s.boxes[id]
		for _, st := range statuses {
			if b.Status == st {
				out = append(out, b)
			}
		}
	}
	return out, nil
}

type fakeLauncher struct {
	launched   []string
	terminated []string
	failAfter  int
	n          int
	image      string
}

func (l *fakeLauncher) Launch(_ context.Context, boxID string, size boxes.Size) (boxes.Launched, error) {
	if size != 1 {
		return boxes.Launched{}, errors.New("spares are launched with one slot only")
	}
	l.n++
	if l.failAfter > 0 && l.n > l.failAfter {
		return boxes.Launched{}, errors.New("InsufficientInstanceCapacity")
	}
	l.launched = append(l.launched, boxID)
	return boxes.Launched{InstanceID: "i-" + boxID, InstanceType: "r8id.large", AvailabilityZone: "ap-northeast-1a", PrivateIP: "10.0.0.1", Lifecycle: boxes.LifecycleSpot, ImageID: l.image}, nil
}

func (l *fakeLauncher) Terminate(_ context.Context, instanceID string) error {
	l.terminated = append(l.terminated, instanceID)
	return nil
}

func testManager(store Store, launcher Launcher, want int) *Manager {
	signer, _ := boxes.NewSigner("unit-test-secret-at-least-16-chars")
	return New(store, launcher, signer, "box.example.com", want, "")
}

func TestPlan(t *testing.T) {
	cases := []struct {
		reported, booting, want, launch, retire int
	}{
		{0, 0, 2, 2, 0}, {1, 1, 2, 0, 0}, {0, 2, 2, 0, 0}, {2, 0, 2, 0, 0}, {3, 0, 2, 0, 1}, {1, 2, 2, 0, 1}, {0, 3, 2, 0, 0},
		{0, 0, 10, 5, 0}, {0, 0, 0, 0, 0}, {4, 0, 0, 0, 4},
	}
	for _, c := range cases {
		launch, retire := Plan(c.reported, c.booting, c.want)
		if launch != c.launch || retire != c.retire {
			t.Errorf("Plan(%d,%d,%d) = launch %d retire %d, want %d %d", c.reported, c.booting, c.want, launch, retire, c.launch, c.retire)
		}
	}
}

func TestOnceFillsPool(t *testing.T) {
	store := newFakeStore()
	launcher := &fakeLauncher{}
	m := testManager(store, launcher, 2)
	if err := m.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(launcher.launched) != 2 || len(store.boxes) != 2 {
		t.Fatalf("launched %d rows %d", len(launcher.launched), len(store.boxes))
	}
	keys := map[string]bool{}
	for id, b := range store.boxes {
		if b.Status != boxes.StatusSpare || b.InstanceID != "i-"+id || b.BoxToken != m.signer.BootToken(id) {
			t.Fatalf("spare row wrong: %+v", b)
		}
		// A spare's row has its scene URL key from the start; the host is <id>-<key>.box.<domain>
		if len(b.SceneKey) != 10 || b.SceneHost != id+"-"+b.SceneKey+".box.example.com" || keys[b.SceneKey] {
			t.Fatalf("spare scene key/host wrong: key=%q host=%q", b.SceneKey, b.SceneHost)
		}
		keys[b.SceneKey] = true
	}
	if err := m.Once(context.Background()); err != nil || len(launcher.launched) != 2 {
		t.Fatalf("booting spares count toward the pool: %d %v", len(launcher.launched), err)
	}
}

func TestOnceMarksFailedLaunchTerminated(t *testing.T) {
	store := newFakeStore()
	launcher := &fakeLauncher{failAfter: 1}
	m := testManager(store, launcher, 3)
	_ = m.Once(context.Background())
	live, failed := 0, 0
	for _, b := range store.boxes {
		switch b.Status {
		case boxes.StatusSpare:
			live++
		case boxes.StatusTerminated:
			failed++
		}
	}
	if live != 1 || failed != 1 {
		t.Fatalf("live %d failed %d", live, failed)
	}
}

func TestOnceRetiresExcessReportedSpares(t *testing.T) {
	store := newFakeStore()
	launcher := &fakeLauncher{}
	m := testManager(store, launcher, 4)
	_ = m.Once(context.Background())
	now := time.Now()
	for _, id := range store.order {
		b := store.boxes[id]
		b.LastUsedAt = &now
	}
	m.want = 2
	if err := m.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(launcher.terminated) != 2 || launcher.terminated[0] != "i-"+store.order[0] || launcher.terminated[1] != "i-"+store.order[1] {
		t.Fatalf("oldest reported spares must be retired first: %v", launcher.terminated)
	}
	reported, booting, _ := store.CountSpare(context.Background())
	if reported != 2 || booting != 0 {
		t.Fatalf("after retire: reported %d booting %d", reported, booting)
	}
}

// After an AMI change, spares from the old AMI (checked in or booting) are retired and replaced in the same round;
// ones without a machine yet are left alone.
func TestOnceReplacesSparesFromAnotherImage(t *testing.T) {
	store := newFakeStore()
	launcher := &fakeLauncher{image: "ami-old"}
	signer, _ := boxes.NewSigner("unit-test-secret-at-least-16-chars")
	old := New(store, launcher, signer, "box.example.com", 2, "ami-old")
	if err := old.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	store.boxes[store.order[0]].LastUsedAt = &now
	pending := &boxes.Box{ID: "pendingbox01", Status: boxes.StatusSpare}
	_ = store.InsertSpare(context.Background(), pending)

	launcher.image = "ami-new"
	m := New(store, launcher, signer, "box.example.com", 2, "ami-new")
	if err := m.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(launcher.terminated) != 2 {
		t.Fatalf("both old-image spares must be retired: %v", launcher.terminated)
	}
	live := map[string]string{}
	for _, b := range store.boxes {
		if b.Status == boxes.StatusSpare {
			live[b.ID] = b.ImageID
		}
	}
	if _, ok := live["pendingbox01"]; !ok {
		t.Fatal("a spare without an instance yet is left for the next round")
	}
	newOnes := 0
	for id, img := range live {
		if id != "pendingbox01" && img == "ami-new" {
			newOnes++
		}
	}
	if newOnes != 1 {
		t.Fatalf("the pool refills with the new image in the same round (pending one counts as booting): %v", live)
	}
}

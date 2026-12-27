package boxes

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"
)

// capacity_waits_test.go — how the host pool and waking behave with one row per box that found no room
// (capacity_waits), so that many boxes waking at once on a small pool get hosts promptly:
//   - The host pool launches enough hosts at once for the waiting slots; a host counts as able to take a box if it
//     is new or reported room after the box found none — one that existed before the box started waiting and hasn't
//     reported room since doesn't count.
//   - Scale-in removes hosts on an old host AMI first; users' boxes go to hosts on the current host AMI first.
//   - A box a person opened in the App that found no room is woken by the control plane itself once a host has room.

func TestPlacementPrefersTheCurrentHostAMI(t *testing.T) {
	hosts := []*Host{{HostID: "h1-old", AMIID: ""}, {HostID: "h2-cur", AMIID: "ami-cur"}, {HostID: "h3-old", AMIID: "ami-old"}, {HostID: "h4-cur", AMIID: "ami-cur"}}
	ids := func(hs []*Host) []string {
		var out []string
		for _, h := range hs {
			out = append(out, h.HostID)
		}
		return out
	}
	placed := slices.Clone(hosts)
	currentHostsFirst(CurrentHost("ami-cur", nil), placed, func(h *Host) *Host { return h })
	if got := ids(placed); !slices.Equal(got, []string{"h2-cur", "h4-cur", "h1-old", "h3-old"}) {
		t.Fatalf("place on hosts from the current AMI first, in the given order: %v", got)
	}
}

// A person opens a frozen box in the App while both hosts are full (503); after they leave the App and stop calling
// /wake, the control plane wakes it itself once a host frees up. Boxes frozen after the person left, or opened long
// ago, aren't woken.
func TestPersonWaiterWakesTheBoxOnceThereIsRoomAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	f := setupParkHosts(t, h, "h1", "h2")
	tenant, _ := seedTenant(t, h.pool, "tenant-person-waits", PlanPro, 3501)
	b, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.svc.Freeze(ctx, b); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.hosts["h1"].full, f.hosts["h2"].full = true, true
	f.mu.Unlock()

	frozen, _ := h.store.Get(ctx, b.ID)
	if err := h.store.SeePerson(ctx, b.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.WakeForPerson(ctx, frozen, false); err == nil || !strings.Contains(err.Error(), "no host has room") {
		t.Fatalf("both hosts full: %v", err)
	}
	if waits, _ := h.store.RecentWaits(ctx, DemandWindow); len(waits) != 1 || waits[0].Key != b.ID {
		t.Fatalf("the box waits for room: %+v", waits)
	}
	w := NewPersonWaker(h.svc)
	settle := func() {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for {
			w.mu.Lock()
			n := len(w.waking)
			w.mu.Unlock()
			if n == 0 {
				return
			}
			if time.Now().After(deadline) {
				t.Fatal("the waiter is still waking boxes")
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	w.Once(ctx)
	settle()
	if st, _ := h.boxState(b.ID); st != StatusFrozen {
		t.Fatalf("still no room: %s", st)
	}

	f.mu.Lock()
	f.hosts["h2"].full = false
	f.mu.Unlock()
	f.heartbeat(t, "h2", 0, 0, nil)
	w.Once(ctx)
	settle()
	if st, _ := h.boxState(b.ID); st != StatusReady {
		t.Fatalf("the waiter should wake the box on h2: %s", st)
	}
	if woke, _ := h.store.Get(ctx, b.ID); !strings.HasPrefix(woke.PlacementRef, "h2/") {
		t.Fatalf("woke on %s", woke.PlacementRef)
	}
	if waits, _ := h.store.RecentWaits(ctx, DemandWindow); len(waits) != 0 {
		t.Fatalf("a woken box no longer waits: %+v", waits)
	}

	// The person last opened it before it froze (they left, then it froze): not woken
	other, err := h.svc.Start(ctx, tenant, StartRequest{Name: "left alone"})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.store.SeePerson(ctx, other.ID); err != nil {
		t.Fatal(err)
	}
	h.sql(`UPDATE boxes SET person_seen_at = now() - interval '5 minutes' WHERE id = $1`, other.ID)
	if err := h.svc.Freeze(ctx, other); err != nil {
		t.Fatal(err)
	}
	if err := h.store.RecordWait(ctx, other.ID, 1); err != nil {
		t.Fatal(err)
	}
	if ids, err := h.store.PersonWaits(ctx, personWaitFor, DemandWindow, personWaitBatch); err != nil || slices.Contains(ids, other.ID) {
		t.Fatalf("frozen after the person left: %v %v", ids, err)
	}
	// Opened after it froze, but longer than personWaitFor ago: not woken either
	h.sql(`UPDATE boxes SET frozen_at = now() - interval '2 hours', person_seen_at = now() - interval '1 hour' WHERE id = $1`, other.ID)
	if ids, _ := h.store.PersonWaits(ctx, personWaitFor, DemandWindow, personWaitBatch); slices.Contains(ids, other.ID) {
		t.Fatalf("the person stopped waiting long ago: %v", ids)
	}
	h.sql(`UPDATE boxes SET person_seen_at = now() WHERE id = $1`, other.ID)
	if ids, _ := h.store.PersonWaits(ctx, personWaitFor, DemandWindow, personWaitBatch); !slices.Contains(ids, other.ID) {
		t.Fatalf("opened after it froze and waiting: %v", ids)
	}
}

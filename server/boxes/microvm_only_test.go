package boxes

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// waiting returns the boxes still waiting that need nothing extra from a host: size → count.
func (h *harness) waiting() map[Size]int {
	h.t.Helper()
	rows, err := h.pool.Query(`SELECT size FROM capacity_waits WHERE features = '{}'`)
	if err != nil {
		h.t.Fatal(err)
	}
	defer rows.Close()
	out := map[Size]int{}
	for rows.Next() {
		var size Size
		if err := rows.Scan(&size); err != nil {
			h.t.Fatal(err)
		}
		out[size]++
	}
	return out
}

func wantNoCapacity(t *testing.T, what string, err error) {
	t.Helper()
	var ue *UserError
	if !errors.As(err, &ue) || ue.Status != 503 || !strings.Contains(ue.Msg, "no box capacity right now") || !strings.Contains(ue.Msg, "sandbox_start again in about 5 minutes") {
		t.Fatalf("%s: want the 503 no-capacity error, got %v", what, err)
	}
	var we *StartWaitError
	if !errors.As(err, &we) || we.Kind != WaitCapacity {
		t.Fatalf("%s: no capacity must be a waitable StartWaitError: %v", what, err)
	}
}

// microVM only (BOX_EC2_FALLBACK=false, prod): never claim an EC2 spare and never cold start EC2. When nothing fits, return 503 and record the waiting box (retries of the same request
// are the same box); once started it no longer counts as waiting; when a host has room, start on microVM as usual.
func TestMicroVMOnlyNeverPlacesOnEC2AgainstPostgres(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, _ := seedTenant(t, h.pool, "tenant-microvm-only", PlanPro, 2130)
	spare := h.spare()
	h.svc.microVMOnly = true

	// No microVM host: 503, one size-1 box recorded as waiting; the spare stays and EC2 is never launched
	_, err := h.svc.Start(ctx, tenant, StartRequest{})
	wantNoCapacity(t, "no host", err)
	if d := h.waiting(); len(d) != 1 || d[1] != 1 {
		t.Fatalf("waiting after the first miss: %v", d)
	}
	if st, _ := h.boxState(spare.ID); st != StatusSpare || len(h.ec2.runs) != 0 {
		t.Fatalf("no EC2 at all: spare %s, launches %d", st, len(h.ec2.runs))
	}

	// A host has room: start on microVM, the spare is still untouched; the box from before no longer counts as waiting
	fh := useMicroVM(t, h)
	b, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil || b.PlacementKind != PlacementMicroVM {
		t.Fatalf("with room on a host: %v %+v", err, b)
	}
	if st, _ := h.boxState(spare.ID); st != StatusSpare {
		t.Fatalf("spare must stay unclaimed: %s", st)
	}
	if d := h.waiting(); len(d) != 0 {
		t.Fatalf("a started box is no longer waiting: %v", d)
	}

	// The table still shows slots but hostd says full (ErrNoCapacity): still 503, no EC2; a burst of retries is the same box, another request is another box
	fh.full = true
	for range 4 {
		_, err = h.svc.Start(ctx, tenant, StartRequest{Size: 2})
		wantNoCapacity(t, "host full", err)
	}
	if d := h.waiting(); len(d) != 1 || d[2] != 1 {
		t.Fatalf("waiting after four misses of the same size-2 request: %v", d)
	}
	_, err = h.svc.Start(ctx, tenant, StartRequest{Size: 2, Name: "another box"})
	wantNoCapacity(t, "host full", err)
	if d := h.waiting(); len(d) != 1 || d[2] != 2 {
		t.Fatalf("another request is another waiting box: %v", d)
	}
	if len(h.ec2.runs) != 0 {
		t.Fatalf("the EC2 launcher must never be called: %d launches", len(h.ec2.runs))
	}
	if n, _ := h.store.CountActiveByTenant(ctx, tenant.TenantID); n != 1 {
		t.Fatalf("failed starts must not leave active boxes: %d", n)
	}
	if got, err := h.store.RecentWaits(ctx, DemandWindow); err != nil || len(got) != 2 || got[0].Size != 2 || got[1].Size != 2 {
		t.Fatalf("recent waits: %v %v", got, err)
	}
}

// EC2 fallback allowed (default, DEV): when microVM has no room, cold start EC2 and record no demand.
func TestEC2FallbackUnchangedAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, _ := seedTenant(t, h.pool, "tenant-ec2-fallback", PlanPro, 2131)
	fh := useMicroVM(t, h)
	fh.full = true
	h.ec2.hardFail = errors.New("ec2 is down in this test")
	_, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err == nil || !strings.Contains(err.Error(), "could not start a machine") || len(h.ec2.runs) == 0 {
		t.Fatalf("microVM full with fallback on must cold start EC2: %v (launches %d)", err, len(h.ec2.runs))
	}
	if d := h.waiting(); len(d) != 0 {
		t.Fatalf("nothing waits while EC2 can take the box: %v", d)
	}
	if p := h.svc.IdlePolicy(); !p.Dedicated {
		t.Fatalf("with fallback on, the EC2 rules are described: %+v", p)
	}
	h.svc.microVMOnly = true
	if p := h.svc.IdlePolicy(); p.Dedicated {
		t.Fatalf("microVM only: no EC2 rules: %+v", p)
	}
}

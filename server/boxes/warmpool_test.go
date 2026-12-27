package boxes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"
)

// warmpool_test.go — warm pool: config, eviction choice, filling to target and claiming, user boxes and restores evicting warm
// boxes, the target following peaks up and down, reclaiming warm boxes on image change and on draining hosts, claim failures,
// the warm list in heartbeat replies, and the host pool counting warm boxes as space with two-phase draining.
// Database tests need a real Postgres (skipped without TEST_POSTGRES_URI).

func TestParseWarmConfig(t *testing.T) {
	cfg, err := ParseWarmConfig(" 0.5:3:12, 1:1:3,2:0:1 ")
	if err != nil {
		t.Fatal(err)
	}
	want := WarmConfig{SizeHalf: {Min: 3, Max: 12}, SizeOne: {Min: 1, Max: 3}, 2 * SizeOne: {Min: 0, Max: 1}}
	if !reflect.DeepEqual(cfg, want) {
		t.Fatalf("parsed %v, want %v", cfg, want)
	}
	if got := cfg.sizes(); !reflect.DeepEqual(got, []Size{SizeHalf, SizeOne, 2 * SizeOne}) {
		t.Fatalf("sizes smallest first: %v", got)
	}
	if !cfg.Has(SizeHalf) || !cfg.Has(2*SizeOne) || cfg.Has(4*SizeOne) {
		t.Fatalf("Has: %v", cfg)
	}
	if empty, err := ParseWarmConfig(""); err != nil || len(empty) != 0 || empty.Has(SizeOne) {
		t.Fatalf("empty config warms nothing: %v %v", empty, err)
	}
	for _, bad := range []string{"0.3:1:2", "8:0:1", "16:0:1", "x:1:2", "1:2", "1:3:2", "1:-1:2", "1:a:2"} {
		if _, err := ParseWarmConfig(bad); err == nil {
			t.Fatalf("%q should be rejected", bad)
		}
	}
}

// Eviction: none if free slots suffice; one that fits exactly if any; otherwise smallest first until enough; none if even all are not enough.
func TestPickEvictions(t *testing.T) {
	w := func(id string, size Size) WarmBox { return WarmBox{ID: id, Size: size} }
	for _, tc := range []struct {
		name       string
		free, size Size
		warm       []WarmBox
		want       []string
	}{
		{"room already", 1, 1, []WarmBox{w("a", SizeHalf)}, nil},
		{"one that fits", 0, 1, []WarmBox{w("a", SizeHalf), w("b", 1), w("c", 2)}, []string{"b"}},
		{"half is enough", SizeHalf, 1, []WarmBox{w("a", SizeHalf), w("b", 1)}, []string{"a"}},
		{"several small ones", 0, 1, []WarmBox{w("a", SizeHalf), w("b", SizeHalf), w("c", SizeHalf)}, []string{"a", "b"}},
		{"not enough", 0, 2, []WarmBox{w("a", SizeHalf), w("b", 1)}, nil},
	} {
		var got []string
		for _, e := range pickEvictions(tc.free, tc.size, tc.warm) {
			got = append(got, e.ID)
		}
		if !reflect.DeepEqual(got, tc.want) {
			t.Fatalf("%s: evict %v, want %v", tc.name, got, tc.want)
		}
	}
}

// fillWarm runs the warm pool until exactly want are in stock (at most warmPerTick per round).
func fillWarm(t *testing.T, h *harness, wp *WarmPool, want int) []WarmBox {
	t.Helper()
	ctx := context.Background()
	var warm []WarmBox
	for range 5 {
		if err := wp.Once(ctx); err != nil {
			t.Fatal(err)
		}
		var err error
		if warm, err = h.store.ListWarm(ctx); err != nil {
			t.Fatal(err)
		}
		if len(warm) == want {
			return warm
		}
	}
	t.Fatalf("the warm pool should hold %d boxes: %+v", want, warm)
	return nil
}

// The pool fills to its minimum; opening a box claims a warm one (hostd starts no new VM; tenant config is sent on claim); after opens the target rises (peak + 1).
func TestWarmBoxIsClaimedOnStart(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	f := setupParkHosts(t, h, "h1")
	h.svc.warm = WarmConfig{SizeOne: {Min: 1, Max: 3}}
	plan := &WarmPlan{}
	wp := NewWarmPool(h.svc, h.svc.warm, plan)
	if _, ready := plan.Need(); ready {
		t.Fatal("the host pool must wait for the first warm target")
	}
	warm := fillWarm(t, h, wp, 1)
	if w := warm[0]; !w.Ready || w.HostID != "h1" || w.ImageID != "img1" || w.Size != SizeOne {
		t.Fatalf("one ready warm box on h1: %+v", w)
	}
	if need, ready := plan.Need(); !ready || need != 1 {
		t.Fatalf("warm target: %s %v", need, ready)
	}

	tenant, _ := seedTenant(t, h.pool, "tenant-warm1", PlanPro, 3201)
	b, err := h.svc.Start(ctx, tenant, StartRequest{Goal: "claim a warm box"})
	if err != nil {
		t.Fatal(err)
	}
	if b.ID != warm[0].ID || b.Status != StatusReady || b.StartedFrom != StartedFromSpare || b.TenantID != tenant.TenantID || !strings.HasPrefix(b.PlacementRef, "h1/") {
		t.Fatalf("start should claim the warm box: %+v", b)
	}
	if n := f.called("h1 POST /v1/boxes"); n != 1 {
		t.Fatalf("claiming a warm box must not provision another VM: %d", n)
	}
	h.boxd.mu.Lock()
	claim := h.boxd.claim
	h.boxd.mu.Unlock()
	if claim == nil || claim.BoxID != b.ID || claim.BoxToken != b.BoxToken {
		t.Fatalf("the tenant's settings go into the warm box on claim: %+v", claim)
	}
	// 1 opened in this 30 s → target 2, two new ones filled
	for _, w := range fillWarm(t, h, wp, 2) {
		if w.ID == b.ID {
			t.Fatal("a claimed box is no longer warm")
		}
	}
	if need, _ := plan.Need(); need != 2 {
		t.Fatalf("the target follows the claims: %s", need)
	}
}

// User boxes: warm boxes are untouched when free slots suffice; when warm boxes hold every slot the box still fits: control
// first reclaims the evicted warm boxes in the database (smaller, older first) and hostd tears them down in the same open request.
func TestUserBoxEvictsWarmBoxes(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	f := setupParkHosts(t, h, "h1")
	warm := fillWarm(t, h, NewWarmPool(h.svc, WarmConfig{SizeOne: {Min: 5, Max: 5}}, &WarmPlan{}), 5)
	tenant, _ := seedTenant(t, h.pool, "tenant-warm2", PlanMax, 3202)

	first, err := h.svc.Start(ctx, tenant, StartRequest{Size: 2 * SizeOne})
	if err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	_, evicted := f.evicts[first.ID]
	f.mu.Unlock()
	if evicted || !strings.HasPrefix(first.PlacementRef, "h1/") {
		t.Fatalf("there was room, no warm box should give way: %v %s", evicted, first.PlacementRef)
	}

	// 7 slots: 5 warm boxes + the user's 2 slots, 0 free
	vms := []HostVMReport{{VMID: first.ID, State: "running"}}
	for _, w := range warm {
		vms = append(vms, HostVMReport{VMID: w.ID, State: "running"})
	}
	f.heartbeatSlots(t, "h1", 7, 7, 0, vms)
	f.mu.Lock()
	f.hosts["h1"].fullUnlessEvict = true
	f.mu.Unlock()
	if !h.svc.microvm.HasCapacity(ctx, 2*SizeOne) {
		t.Fatal("warm boxes give way, so the host still has room")
	}
	second, err := h.svc.Start(ctx, tenant, StartRequest{Size: 2 * SizeOne})
	if err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	got := f.evicts[second.ID]
	f.mu.Unlock()
	if want := []string{warm[0].ID, warm[1].ID}; !reflect.DeepEqual(got, want) || !strings.HasPrefix(second.PlacementRef, "h1/") {
		t.Fatalf("two warm boxes make room: evict %v, want %v; placed %s", got, want, second.PlacementRef)
	}
	for _, id := range got {
		b, _ := h.store.Get(ctx, id)
		if b.Status != StatusTerminated || b.StatusReason != "made room for box "+second.ID {
			t.Fatalf("evicted warm box %s: %s %q", id, b.Status, b.StatusReason)
		}
	}
	if left, _ := h.store.ListWarm(ctx); len(left) != 3 {
		t.Fatalf("three warm boxes stay: %d", len(left))
	}
}

// A parked box restoring while warm boxes hold its host's slots: evict one warm box and restore in place rather than moving hosts (export and import take over ten seconds).
func TestThawEvictsWarmBoxesOnItsHost(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	f := setupParkHosts(t, h, "h1")
	warm := fillWarm(t, h, NewWarmPool(h.svc, WarmConfig{SizeOne: {Min: 2, Max: 2}}, &WarmPlan{}), 2)
	tenant, _ := seedTenant(t, h.pool, "tenant-warm3", PlanPro, 3203)
	b, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.svc.Freeze(ctx, b); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.hosts["h1"].fullUnlessEvict = true
	f.mu.Unlock()
	frozen, _ := h.store.Get(ctx, b.ID)
	if err := h.svc.Wake(ctx, frozen); err != nil {
		t.Fatal(err)
	}
	woke, _ := h.store.Get(ctx, b.ID)
	f.mu.Lock()
	got := f.evicts[b.ID]
	f.mu.Unlock()
	if woke.Status != StatusReady || !strings.HasPrefix(woke.PlacementRef, "h1/") || !reflect.DeepEqual(got, []string{warm[0].ID}) {
		t.Fatalf("thaw in place after one warm box gives way: %s %s evict %v", woke.Status, woke.PlacementRef, got)
	}
	if w, _ := h.store.Get(ctx, warm[0].ID); w.Status != StatusTerminated {
		t.Fatalf("the evicted warm box is retired: %s", w.Status)
	}
	if f.called("h1 POST /v1/boxes/"+b.ID+"/export") != 0 {
		t.Fatal("thawing in place needs no export")
	}
}

// Warm boxes alone are fewer than the box's slots and only enough together with the host's free slots: evict per the heartbeat's
// free slots and restore in place. The host pool counts free + warm as room and adds no host, so without evicting here the box
// could never wake (e.g. a 4-slot box with 2 free and 2.5 warm slots on its host kept getting 503).
func TestThawCountsFreeSlotsWhenWarmBoxesAloneAreTooFew(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	f := setupParkHosts(t, h, "h1")
	warm := fillWarm(t, h, NewWarmPool(h.svc, WarmConfig{SizeOne: {Min: 3, Max: 3}}, &WarmPlan{}), 3)
	tenant, _ := seedTenant(t, h.pool, "tenant-warm3b", PlanPro, 3213)
	b, err := h.svc.Start(ctx, tenant, StartRequest{Size: 4 * SizeOne})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.svc.Freeze(ctx, b); err != nil {
		t.Fatal(err)
	}
	// 7 slots: three 1-slot warm boxes, someone else's 2-slot box running, the 4-slot box parked → 2 free, 2 more warm boxes must go for it to fit
	vms := []HostVMReport{{VMID: b.ID, State: "frozen", Parked: true}}
	for _, w := range warm {
		vms = append(vms, HostVMReport{VMID: w.ID, State: "running"})
	}
	f.heartbeatSlots(t, "h1", 7, 5, 4, vms)
	f.mu.Lock()
	f.hosts["h1"].thawNeedsEvict = 2
	f.mu.Unlock()
	if !h.svc.microvm.HasCapacity(ctx, 4*SizeOne) {
		t.Fatal("free slots plus warm boxes make room for 4, so the host pool will not launch another host")
	}
	frozen, _ := h.store.Get(ctx, b.ID)
	if err := h.svc.Wake(ctx, frozen); err != nil {
		t.Fatalf("the box must thaw in place: %v", err)
	}
	woke, _ := h.store.Get(ctx, b.ID)
	f.mu.Lock()
	got := f.evicts[b.ID]
	f.mu.Unlock()
	if woke.Status != StatusReady || !strings.HasPrefix(woke.PlacementRef, "h1/") || !reflect.DeepEqual(got, []string{warm[0].ID, warm[1].ID}) {
		t.Fatalf("thaw in place after two warm boxes give way: %s %s evict %v", woke.Status, woke.PlacementRef, got)
	}
	if left, _ := h.store.ListWarm(ctx); len(left) != 1 || left[0].ID != warm[2].ID {
		t.Fatalf("one warm box stays: %+v", left)
	}
	if f.called("h1 POST /v1/boxes/"+b.ID+"/export") != 0 {
		t.Fatal("thawing in place needs no export")
	}
}

// A draining host takes nothing new: an exported frozen box restores by importing from S3 onto another host, and the parked copy on the old host is dropped.
func TestRetiringHostThawsExportedBoxElsewhere(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	f := setupParkHosts(t, h, "h1", "h2")
	tenant, _ := seedTenant(t, h.pool, "tenant-warm4", PlanPro, 3204)
	b, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.svc.Freeze(ctx, b); err != nil {
		t.Fatal(err)
	}
	from, other := "h1", "h2"
	if strings.HasPrefix(b.PlacementRef, "h2/") {
		from, other = "h2", "h1"
	}
	f.heartbeat(t, from, 0, 1, []HostVMReport{{VMID: b.ID, State: "frozen", Parked: true}})
	ex := NewFrozenExporter(h.svc, 30*time.Minute)
	ex.Once(ctx)
	ex.Once(ctx)
	if cur, _ := h.store.Get(ctx, b.ID); cur.ParkedURI == "" {
		t.Fatal("the box should be exported first")
	}
	if err := h.store.SetHostRetiring(ctx, from, time.Now()); err != nil {
		t.Fatal(err)
	}
	frozen, _ := h.store.Get(ctx, b.ID)
	if err := h.svc.Wake(ctx, frozen); err != nil {
		t.Fatal(err)
	}
	moved, _ := h.store.Get(ctx, b.ID)
	if moved.Status != StatusReady || !strings.HasPrefix(moved.PlacementRef, other+"/") {
		t.Fatalf("restored on the other host: %s %s", moved.Status, moved.PlacementRef)
	}
	if f.called(from+" POST /v1/boxes/"+b.ID+"/thaw") != 0 || f.called(from+" DELETE /v1/boxes/"+b.ID) != 1 {
		t.Fatalf("nothing goes back onto the retiring host and its parked copy is dropped: %v", f.calls)
	}
}

// The target follows the opening peak (max per 30 s bucket + 1, clamped to the bounds): up means fill immediately; down means
// minus 1 every 5 minutes, reclaiming one surplus per round. Warm boxes on an old image or a draining host are reclaimed;
// draining hosts are not filled, and rows that fail to fill are not kept.
func TestWarmPoolTargets(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	f := setupParkHosts(t, h, "h1")
	plan := &WarmPlan{}
	wp := NewWarmPool(h.svc, WarmConfig{SizeOne: {Min: 1, Max: 6}}, plan)
	now := time.Now()
	wp.now = func() time.Time { return now }
	round := func(wantWarm int, wantNeed Size) []WarmBox {
		t.Helper()
		if _, err := h.pool.Exec(`UPDATE hosts SET last_heartbeat_at = $1`, now); err != nil {
			t.Fatal(err)
		}
		if err := wp.Once(ctx); err != nil {
			t.Fatal(err)
		}
		warm, err := h.store.ListWarm(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if need, _ := plan.Need(); len(warm) != wantWarm || need != wantNeed {
			t.Fatalf("want %d warm boxes for a %s-slot target, got %d for %s", wantWarm, wantNeed, len(warm), need)
		}
		return warm
	}
	round(1, 1)

	// 3 opened in the same 30 s → target 4, filled right away
	tenant, _ := seedTenant(t, h.pool, "tenant-warm5", PlanPro, 3205)
	bucket := time.Unix(time.Now().Unix()/30*30, 0).Add(time.Second)
	for i := range 3 {
		id := fmt.Sprintf("peakbox%05d", i)
		if _, err := h.pool.Exec(`INSERT INTO boxes (id, tenant_id, status, started_from, lifecycle, placement_kind, placement_ref, instance_id, scene_host, box_token, claimed_at, ready_at, terminated_at, created_at)
			VALUES ($1, $2, 'terminated', 'snapshot', 'spot', 'microvm', 'h9/1', $1, $1 || '.box.test', 'tok-' || $1, $3, $3, $3, $3)`, id, tenant.TenantID, bucket); err != nil {
			t.Fatal(err)
		}
	}
	round(4, 4)

	// Peak over: the target drops by 1 only every 5 minutes, reclaiming one surplus per round
	if _, err := h.pool.Exec(`UPDATE boxes SET claimed_at = claimed_at - interval '2 hours' WHERE id LIKE 'peakbox%'`); err != nil {
		t.Fatal(err)
	}
	before := round(4, 4)
	now = now.Add(warmStepDown)
	round(3, 3)
	retired := 0
	for _, w := range before {
		b, _ := h.store.Get(ctx, w.ID)
		if b.Status == StatusTerminated {
			retired++
			if b.StatusReason != "more warm boxes than the target" || f.called("h1 DELETE /v1/boxes/"+w.ID) != 1 {
				t.Fatalf("the extra warm box is retired on its host: %q", b.StatusReason)
			}
		}
	}
	if retired != 1 {
		t.Fatalf("one extra warm box per round: %d", retired)
	}
	round(3, 3)

	// Image change: old ones reclaimed, refilled to target with the new image
	old := round(3, 3)
	h.svc.microvm.imageID = "img2"
	for _, w := range round(3, 3) {
		if w.ImageID != "img2" {
			t.Fatalf("refilled with the new image: %+v", w)
		}
	}
	if b, _ := h.store.Get(ctx, old[0].ID); b.Status != StatusTerminated || b.StatusReason != "warm pool image changed" {
		t.Fatalf("warm boxes of the old image are retired: %s %q", b.Status, b.StatusReason)
	}

	// Host draining: its warm boxes are reclaimed, nothing is filled there, and failed rows are deleted
	if err := h.store.SetHostRetiring(ctx, "h1", now); err != nil {
		t.Fatal(err)
	}
	round(0, 3)
	var spare int
	if err := h.pool.QueryRow(`SELECT count(*) FROM boxes WHERE status = 'spare'`).Scan(&spare); err != nil || spare != 0 {
		t.Fatalf("no half-made warm rows stay behind: %d %v", spare, err)
	}
}

// A claimed warm box fails its /health probe: reclaim it and try the next, opening a new one if none are left; boxd rejects the config (4xx): reclaim that warm box and return 400.
func TestStartWarmFailures(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	f := setupParkHosts(t, h, "h1")
	h.svc.warm = WarmConfig{SizeOne: {Min: 1, Max: 1}}
	wp := NewWarmPool(h.svc, h.svc.warm, &WarmPlan{})
	warm := fillWarm(t, h, wp, 1)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	dead := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	if _, err := h.pool.Exec(`UPDATE boxes SET boxd_port = $2 WHERE id = $1`, warm[0].ID, dead); err != nil {
		t.Fatal(err)
	}
	tenant, _ := seedTenant(t, h.pool, "tenant-warm6", PlanPro, 3206)
	b, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if b.ID == warm[0].ID || b.Status != StatusReady || f.called("h1 POST /v1/boxes") != 2 {
		t.Fatalf("falls back to a new box: %+v (provisions %d)", b, f.called("h1 POST /v1/boxes"))
	}
	if gone, _ := h.store.Get(ctx, warm[0].ID); gone.Status != StatusTerminated || !strings.Contains(gone.StatusReason, "/health") {
		t.Fatalf("the dead warm box is retired: %s %q", gone.Status, gone.StatusReason)
	}

	warm = fillWarm(t, h, wp, 1)
	h.boxd.mu.Lock()
	h.boxd.rejectAll = true
	h.boxd.mu.Unlock()
	_, err = h.svc.Start(ctx, tenant, StartRequest{})
	var ue *UserError
	if !errors.As(err, &ue) || ue.Status != 400 {
		t.Fatalf("a rejected configuration is the caller's error: %v", err)
	}
	if rejected, _ := h.store.Get(ctx, warm[0].ID); rejected.Status != StatusTerminated || !strings.HasPrefix(rejected.StatusReason, "claim rejected") {
		t.Fatalf("a warm box boxd already touched is not handed out again: %s %q", rejected.Status, rejected.StatusReason)
	}
}

// The heartbeat reply lists this host's warm boxes (hostd handles them last during spot rescue); when the host drains its warm boxes are reclaimed at once and show up in unknown.
func TestHeartbeatReportsWarmBoxes(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	f := setupParkHosts(t, h, "h1")
	warm := fillWarm(t, h, NewWarmPool(h.svc, WarmConfig{SizeOne: {Min: 2, Max: 2}}, &WarmPlan{}), 2)
	ids := []string{warm[0].ID, warm[1].ID}
	sort.Strings(ids)
	vms := []HostVMReport{{VMID: ids[0], State: "running"}, {VMID: ids[1], State: "running"}}
	type reply struct {
		Unknown []string `json:"unknown"`
		Spare   []string `json:"spare"`
	}
	var r reply
	if err := json.Unmarshal([]byte(f.heartbeat(t, "h1", 2, 0, vms)), &r); err != nil {
		t.Fatal(err)
	}
	sort.Strings(r.Spare)
	if !reflect.DeepEqual(r.Spare, ids) || len(r.Unknown) != 0 {
		t.Fatalf("the reply lists the warm boxes: %+v", r)
	}

	body := HostReportBody{HostID: "h1", InstanceID: "i-h1", InstanceType: "r8id.4xlarge", AZ: "ap-northeast-1a", IP: "127.0.0.1",
		Features: []string{HostFeatureParkFrozen, HostFeatureExportFrozen}, VMs: vms, Draining: true}
	body.Slots.Total, body.Slots.Used, body.Slots.Free = 5, 2, 3
	body.Images = append(body.Images, HostImageReport{ImageID: "img1", GoldenReady: true, Sizes: []Size{1, 2, 4}})
	raw, _ := json.Marshal(body)
	code, out := h.call(h.internal, "POST", "/v1/internal/hosts/h1/heartbeat", h.signer.HostToken("h1"), raw, nil)
	if code != 200 {
		t.Fatalf("draining heartbeat: %d %s", code, out)
	}
	r = reply{}
	if err := json.Unmarshal([]byte(out), &r); err != nil {
		t.Fatal(err)
	}
	sort.Strings(r.Unknown)
	if !reflect.DeepEqual(r.Unknown, ids) || len(r.Spare) != 0 {
		t.Fatalf("a draining host drops its warm boxes: %+v", r)
	}
	for _, id := range ids {
		if b, _ := h.store.Get(ctx, id); b.Status != StatusTerminated || b.StatusReason != "its host is draining" {
			t.Fatalf("warm box %s on a draining host: %s %q", id, b.Status, b.StatusReason)
		}
	}
}

// MICROVM_WARM set empty: the pool keeps running, reclaims leftover warm boxes, target 0.
func TestWarmPoolWithoutConfigRetiresLeftovers(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	f := setupParkHosts(t, h, "h1")
	warm := fillWarm(t, h, NewWarmPool(h.svc, WarmConfig{SizeOne: {Min: 2, Max: 2}}, &WarmPlan{}), 2)
	cfg, err := ParseWarmConfig("")
	if err != nil {
		t.Fatal(err)
	}
	plan := &WarmPlan{}
	if err := NewWarmPool(h.svc, cfg, plan).Once(ctx); err != nil {
		t.Fatal(err)
	}
	if left, _ := h.store.ListWarm(ctx); len(left) != 0 {
		t.Fatalf("leftover warm boxes are retired: %+v", left)
	}
	if need, ready := plan.Need(); !ready || need != 0 {
		t.Fatalf("nothing to keep warm: %s %v", need, ready)
	}
	for _, w := range warm {
		if b, _ := h.store.Get(ctx, w.ID); b.Status != StatusTerminated || b.StatusReason != "size no longer kept warm" || f.called("h1 DELETE /v1/boxes/"+w.ID) != 1 {
			t.Fatalf("warm box %s: %s %q", w.ID, b.Status, b.StatusReason)
		}
	}
}

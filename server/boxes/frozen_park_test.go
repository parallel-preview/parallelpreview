package boxes

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/parallel-preview/parallelpreview/server/placement"
)

// frozen_park_test.go — frozen boxes do not hold a slot (hostd's parkFrozen/exportFrozen): when a thaw lands in a different slot the endpoint follows it;
// if the original host has no free slot the box is exported to S3 and thawed on another host; an exported frozen box is not interrupted when its host is gone; the host pool can reclaim hosts holding only exported frozen boxes.
// Needs real Postgres (skipped without TEST_POSTGRES_URI).

// parkHost is the state of one host that supports parkFrozen/exportFrozen.
type parkHost struct {
	full     bool // no free slot: starts and thaws both answer 409 no_capacity
	dead     bool // machine gone: connections drop immediately
	running  map[string]int
	parked   map[string]bool
	exported map[string]string
	nextSlot int
	exports  map[string]int

	// fullUnlessEvict: every slot is taken by warm boxes: starts and thaws without evict answer 409 no_capacity; with evict those boxes are torn down first, then placed
	fullUnlessEvict bool
	// thawNeedsEvict: not enough free slots to thaw; this many more warm boxes must be torn down to fit (a thaw carrying fewer evicts answers 409 no_capacity)
	thawNeedsEvict int
	// fail500: starts and S3 imports on this host answer HTTP 500 with this text (e.g. disk full, no space left on device); thawing a box parked on this host is unaffected
	fail500 string
	// draining: this host is draining: the heartbeat reports draining, and thaws of parked boxes and S3 imports both answer 409 no_capacity (as the real hostd does); running boxes keep running
	draining bool
	// colds: how many cold snapshots were taken (box id → count): the first answers 202, the second answers 200 when done (same as export)
	colds map[string]int
	// thaw500: thaws on this host (of boxes parked here, or S3 imports with source) answer HTTP 500 with this text
	// (e.g. vmctl thaw timing out waiting for the Firecracker API socket); the parked copy stays untouched, and export, cold snapshot and start work as usual
	thaw500 string
	// vmDead: this box still holds its slot but its Firecracker died (killed by the kernel); diskOnly: parked with only its data disk left (the real hostd's parkDead):
	// thaw and export both answer 500, a cold snapshot works
	vmDead, diskOnly map[string]bool
	// stuck: this box's Firecracker hangs and cannot save its memory: a freeze ends it and keeps only the data disk
	stuck map[string]bool
	// freeze500: freezes on this host answer HTTP 500 with this text and the box stays where it is
	freeze500 string
	// cold500: cold snapshots on this host answer HTTP 500 with this text; what is parked stays
	cold500 string
}

// parkHostd is one server playing several hosts (told apart by hostd token). Export answers 202 the first time and 200 when done the second time; a thaw with source imports from the shared s3.
type parkHostd struct {
	mu    sync.Mutex
	h     *harness
	hosts map[string]*parkHost
	s3    map[string]string // uri → box
	calls []string
	// evicts records the evict list sent with starts and thaws (box id → warm boxes to tear down first)
	evicts map[string][]string
	// onThaw is called after a successful thaw, before the response (tests a caller disconnecting mid-thaw)
	onThaw func()
	// onFreeze is called after the freeze finishes, before the response (tests the person stopping the box disconnecting mid-freeze)
	onFreeze func()
	// features are extra capabilities reported in the heartbeat (host id → e.g. egressProxy); egress is the gateway proxy URL set by PUT /v1/boxes/{id}/egress (host id/box id → proxyUrl),
	// egressAddr is the gateway's in-VPC address sent with the same call
	features   map[string][]string
	egress     map[string]string
	egressAddr map[string]string
	// egressNotOnHost: PUT and DELETE egress on these hosts answer 500 (the real hostd failed to change its nft rules)
	egressNotOnHost map[string]bool
	// egressHeld are boxes whose outbound connections hostd holds (host id/box id): an export records only dedicated, without credentials (s3Dedicated),
	// and a box restored from an export is held until control PUTs or DELETEs its egress
	egressHeld  map[string]bool
	s3Dedicated map[string]bool
	// instanceTypes is the instance type reported in the heartbeat (host id → e.g. r8id.2xlarge); r8id.4xlarge if unset
	instanceTypes map[string]string
	// exportFormats records the format sent with each box's last export request (empty string if none)
	exportFormats map[string]string
	// lazyThaw: these hosts answer lazy: true on S3-import thaws (the data disk is read on demand)
	lazyThaw map[string]bool
	// diskFree is the free disk bytes reported in the heartbeat (host id → bytes); hosts without it send no disk in the heartbeat (like an older hostd that does not report it)
	diskFree map[string]int64
}

// killVM: id's VM died on hostID while still holding its slot. parkDead: hostd kept its data disk and released the slot. loseVM: it is gone from the host altogether.
func (f *parkHostd) killVM(hostID, id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.hosts[hostID].vmDead[id] = true
}

func (f *parkHostd) parkDead(hostID, id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	st := f.hosts[hostID]
	delete(st.running, id)
	delete(st.vmDead, id)
	st.parked[id], st.diskOnly[id] = true, true
}

func (f *parkHostd) loseVM(hostID, id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	st := f.hosts[hostID]
	delete(st.running, id)
	delete(st.parked, id)
	delete(st.exported, id)
	delete(st.vmDead, id)
	delete(st.diskOnly, id)
}

func newParkHostd(h *harness, hostIDs ...string) *parkHostd {
	f := &parkHostd{h: h, hosts: map[string]*parkHost{}, s3: map[string]string{}, evicts: map[string][]string{}, features: map[string][]string{}, egress: map[string]string{}, egressAddr: map[string]string{}, egressHeld: map[string]bool{}, s3Dedicated: map[string]bool{}, instanceTypes: map[string]string{},
		diskFree: map[string]int64{}}
	for _, id := range hostIDs {
		f.hosts[id] = &parkHost{running: map[string]int{}, parked: map[string]bool{}, exported: map[string]string{}, exports: map[string]int{}, colds: map[string]int{}, vmDead: map[string]bool{}, diskOnly: map[string]bool{}, stuck: map[string]bool{}}
	}
	return f
}

func (f *parkHostd) called(s string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if c == s {
			n++
		}
	}
	return n
}

func (f *parkHostd) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		var hostID string
		var st *parkHost
		for id, s := range f.hosts {
			if r.Header.Get("Authorization") == "Bearer "+f.h.signer.HostToken(id) {
				hostID, st = id, s
			}
		}
		if st == nil {
			f.mu.Unlock()
			http.Error(w, `{"error":"unauthorized"}`, 401)
			return
		}
		if st.dead {
			f.mu.Unlock()
			if hj, ok := w.(http.Hijacker); ok {
				if c, _, err := hj.Hijack(); err == nil {
					_ = c.Close()
				}
			}
			return
		}
		f.calls = append(f.calls, hostID+" "+r.Method+" "+r.URL.Path)
		f.mu.Unlock()
		parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/v1/boxes"), "/")
		id, op := "", ""
		if len(parts) > 1 {
			id = parts[1]
		}
		if len(parts) > 2 {
			op = parts[2]
		}
		reply := func(code int, v any) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(code)
			_ = json.NewEncoder(w).Encode(v)
		}
		endpoint := func(slot int) map[string]any {
			return map[string]any{"ok": true, "slot": slot, "vmId": id, "state": "ready",
				"endpoint": map[string]any{"ip": "127.0.0.1", "boxdPort": f.h.port, "scenePort": f.h.port}}
		}
		switch {
		case op == "egress" && r.Method == "PUT":
			var body struct {
				Mode      string `json:"mode"`
				ProxyURL  string `json:"proxyUrl"`
				ProxyAddr string `json:"proxyAddr"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body.Mode != "dedicated" || !strings.HasPrefix(body.ProxyURL, "https://") {
				reply(400, map[string]string{"error": "proxyUrl must be https://<account>:<credential>@<gateway>[:port]"})
				return
			}
			f.mu.Lock()
			_, running := st.running[id]
			notOnHost := f.egressNotOnHost[hostID]
			if running && !notOnHost {
				f.egress[hostID+"/"+id] = body.ProxyURL
				f.egressAddr[hostID+"/"+id] = body.ProxyAddr
				delete(f.egressHeld, hostID+"/"+id)
			}
			f.mu.Unlock()
			if notOnHost {
				reply(500, map[string]string{"error": "egress-src.sh dedicated: simulated failure"})
				return
			}
			if !running {
				reply(409, map[string]string{"error": "box_parked"})
				return
			}
			reply(200, map[string]any{"ok": true, "vmId": id, "mode": "dedicated"})
		case op == "egress" && r.Method == "DELETE":
			f.mu.Lock()
			notOnHost := f.egressNotOnHost[hostID]
			if !notOnHost {
				delete(f.egress, hostID+"/"+id)
				delete(f.egressHeld, hostID+"/"+id)
			}
			f.mu.Unlock()
			if notOnHost {
				reply(500, map[string]string{"error": "egress-src.sh clear: simulated failure"})
				return
			}
			reply(200, map[string]any{"ok": true})
		case r.Method == "POST" && op == "coldsnap":
			// Cold snapshot: only hosts that support it (features has coldSnapshot) have this route; for a box parked on this host, or with source (an export on S3)
			var body struct{ Dest, Source string }
			_ = json.NewDecoder(r.Body).Decode(&body)
			f.mu.Lock()
			defer f.mu.Unlock()
			if !slices.Contains(f.features[hostID], HostFeatureColdSnapshot) {
				reply(404, map[string]string{"error": "not found"})
				return
			}
			if st.cold500 != "" {
				reply(500, map[string]string{"error": st.cold500})
				return
			}
			if !st.parked[id] && (body.Source == "" || f.s3[body.Source] != id) {
				if _, ok := st.running[id]; ok {
					reply(409, map[string]string{"error": "not_parked"})
					return
				}
				reply(404, map[string]string{"error": "box_not_found"})
				return
			}
			if !strings.HasPrefix(body.Dest, "s3://parallelsandbox-artifacts-dev/cold/"+id+"/") {
				reply(400, map[string]string{"error": "bad dest " + body.Dest})
				return
			}
			st.colds[id]++
			if st.colds[id] == 1 {
				reply(202, map[string]any{"vmId": id, "state": "snapping"})
				return
			}
			f.s3[body.Dest] = "cold:" + id
			reply(200, map[string]any{"vmId": id, "state": "done", "uri": body.Dest,
				"meta": map[string]any{"storedBytes": 1 << 30, "diskBytes": 40 << 30, "dataBytes": 3 << 30}})
		case r.Method == "POST" && r.URL.Path == "/v1/boxes":
			var body struct {
				BoxID, ImageID string
				Evict          []string
				Cold           string
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			f.mu.Lock()
			if body.Cold != "" && (f.s3[body.Cold] != "cold:"+body.BoxID || !slices.Contains(f.features[hostID], HostFeatureColdSnapshot)) {
				f.mu.Unlock()
				reply(500, map[string]string{"error": "coldboot failed: no cold snapshot at " + body.Cold})
				return
			}
			f.evict(st, body.BoxID, body.Evict)
			if st.full || (st.fullUnlessEvict && len(body.Evict) == 0) {
				f.mu.Unlock()
				reply(409, map[string]string{"error": "no_capacity"})
				return
			}
			if st.fail500 != "" {
				f.mu.Unlock()
				reply(500, map[string]string{"error": st.fail500})
				return
			}
			slot := st.nextSlot
			st.nextSlot++
			st.running[body.BoxID] = slot
			f.mu.Unlock()
			f.h.boxd.mu.Lock()
			f.h.boxd.boxID = body.BoxID
			f.h.boxd.state = "spare"
			f.h.boxd.claim = nil
			f.h.boxd.mu.Unlock()
			rep, _ := json.Marshal(Report{Identity: Identity{InstanceID: body.BoxID, PrivateIP: "172.16.0.2", AZ: "ap-northeast-1a", InstanceType: "microvm/r8id.4xlarge"}, BoxdVersion: "test", APIPort: 9095, ScenePort: 80})
			if code, out := f.h.call(f.h.internal, "POST", "/v1/internal/boxes/"+body.BoxID+"/report", f.h.signer.BootToken(body.BoxID), rep, nil); code != 200 {
				f.h.t.Errorf("boxd report: %d %s", code, out)
			}
			id = body.BoxID
			reply(200, endpoint(slot))
		case r.Method == "POST" && op == "freeze":
			var body struct{ DiskOnly bool }
			_ = json.NewDecoder(r.Body).Decode(&body)
			f.mu.Lock()
			if _, running := st.running[id]; !running && !st.parked[id] {
				f.mu.Unlock()
				reply(404, map[string]string{"error": "box_not_found"})
				return
			}
			if st.freeze500 != "" {
				defer f.mu.Unlock()
				reply(500, map[string]string{"error": "freeze_failed", "detail": st.freeze500})
				return
			}
			delete(st.running, id)
			st.parked[id] = true
			// An older hostd does not know the parameter and saves the memory too
			st.diskOnly[id] = st.stuck[id] || st.diskOnly[id] || (body.DiskOnly && slices.Contains(f.features[hostID], HostFeatureParkDead))
			// Freezing again makes a new parked copy that is not exported yet (the real hostd writes exported empty on freeze)
			delete(st.exported, id)
			delete(st.exports, id)
			hook := f.onFreeze
			f.mu.Unlock()
			if hook != nil {
				hook()
			}
			reply(200, map[string]any{"ok": true, "parked": true, "state": "frozen"})
		case r.Method == "POST" && op == "thaw":
			var body struct {
				Source, UserData string
				Size             int
				Evict            []string
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			f.mu.Lock()
			defer f.mu.Unlock()
			f.evict(st, id, body.Evict)
			if slot, ok := st.running[id]; ok {
				// Already running in this slot (the real hostd answers already, not lazy)
				ep := endpoint(slot)
				ep["already"] = true
				reply(200, ep)
				return
			}
			if !st.parked[id] && body.Source == "" {
				reply(404, map[string]string{"error": "box_not_found"})
				return
			}
			if st.draining || st.full || (st.fullUnlessEvict && len(body.Evict) == 0) || len(body.Evict) < st.thawNeedsEvict {
				reply(409, map[string]string{"error": "no_capacity"})
				return
			}
			if st.diskOnly[id] {
				reply(500, map[string]string{"error": "disk_only: its VM is gone, only its disk is left"})
				return
			}
			if st.thaw500 != "" {
				reply(500, map[string]string{"error": "thaw_failed", "detail": st.thaw500})
				return
			}
			if !st.parked[id] && st.fail500 != "" {
				reply(500, map[string]string{"error": "import_failed", "detail": st.fail500})
				return
			}
			if !st.parked[id] && (f.s3[body.Source] != id || body.UserData == "" || body.Size < 1) {
				reply(500, map[string]string{"error": "import failed"})
				return
			}
			imported := !st.parked[id]
			if imported {
				delete(f.egress, hostID+"/"+id)
				f.egressHeld[hostID+"/"+id] = f.s3Dedicated[body.Source]
			}
			delete(st.parked, id)
			slot := st.nextSlot
			st.nextSlot++
			st.running[id] = slot
			if f.onThaw != nil {
				f.onThaw()
			}
			ep := endpoint(slot)
			if imported && f.lazyThaw[hostID] {
				ep["lazy"] = true
			}
			reply(200, ep)
		case r.Method == "POST" && op == "export":
			f.mu.Lock()
			defer f.mu.Unlock()
			if !st.parked[id] {
				if _, ok := st.running[id]; ok {
					reply(409, map[string]string{"error": "not_parked"})
					return
				}
				reply(404, map[string]string{"error": "box_not_found"})
				return
			}
			if st.diskOnly[id] {
				reply(500, map[string]string{"error": "disk_only: its VM is gone, only its disk is left"})
				return
			}
			if uri := st.exported[id]; uri != "" {
				reply(200, map[string]any{"vmId": id, "state": "exported", "uri": uri})
				return
			}
			if f.exportFormats == nil {
				f.exportFormats = map[string]string{}
			}
			f.exportFormats[id] = r.URL.Query().Get("format")
			st.exports[id]++
			if st.exports[id] == 1 {
				reply(202, map[string]any{"vmId": id, "state": "exporting"})
				return
			}
			uri := "s3://parallelsandbox-artifacts-dev/frozen/" + id + "/20261002T100000Z/"
			st.exported[id] = uri
			f.s3[uri] = id
			f.s3Dedicated[uri] = f.egress[hostID+"/"+id] != ""
			reply(200, map[string]any{"vmId": id, "state": "exported", "uri": uri})
		case r.Method == "DELETE":
			f.mu.Lock()
			delete(st.running, id)
			delete(st.parked, id)
			delete(st.vmDead, id)
			delete(st.diskOnly, id)
			f.mu.Unlock()
			reply(200, map[string]any{"ok": true})
		case r.Method == "GET":
			f.mu.Lock()
			defer f.mu.Unlock()
			if slot, ok := st.running[id]; ok {
				reply(200, map[string]any{"slot": slot, "vmId": id, "state": "running", "firecrackerAlive": !st.vmDead[id]})
				return
			}
			if st.parked[id] {
				reply(200, map[string]any{"slot": -1, "vmId": id, "state": "frozen", "parked": true})
				return
			}
			reply(404, map[string]string{"error": "box_not_found"})
		default:
			reply(404, map[string]string{"error": "not found"})
		}
	})
}

// evict tears down the warm boxes that must make room first, like the real hostd (the caller holds f.mu), and records which ones were sent this time.
func (f *parkHostd) evict(st *parkHost, boxID string, ids []string) {
	if len(ids) == 0 {
		return
	}
	f.evicts[boxID] = ids
	for _, id := range ids {
		delete(st.running, id)
	}
}

// setupParkHosts starts a fake hostd and registers the hosts (supporting parkFrozen/exportFrozen, same instance type), returning the fake hostd.
func setupParkHosts(t *testing.T, h *harness, hostIDs ...string) *parkHostd {
	t.Helper()
	ctx := context.Background()
	f := newParkHostd(h, hostIDs...)
	srv := httptest.NewServer(f.handler())
	t.Cleanup(srv.Close)
	u, _ := url.Parse(srv.URL)
	port, _ := strconv.Atoi(u.Port())
	h.svc.microvm = NewMicroVM(h.store, placement.NewHostdClient(), h.signer, "img1", port, "https://api.example.com")
	for _, id := range hostIDs {
		if err := h.store.InsertHost(ctx, id); err != nil {
			t.Fatal(err)
		}
		f.heartbeat(t, id, 0, 0, nil)
	}
	oldPoll, oldWait := exportPollEvery, thawWaitEvery
	exportPollEvery, thawWaitEvery = 10*time.Millisecond, 10*time.Millisecond
	t.Cleanup(func() { exportPollEvery, thawWaitEvery = oldPoll, oldWait })
	return f
}

// heartbeat sends one host heartbeat: used slots running, parked slots parked; vms are the VMs to include.
func (f *parkHostd) heartbeat(t *testing.T, hostID string, used, parked int, vms []HostVMReport) string {
	t.Helper()
	return f.heartbeatSlots(t, hostID, 5, Size(used), Size(parked), vms)
}

// heartbeatSlots is heartbeat with the host's total slot count given explicitly.
func (f *parkHostd) heartbeatSlots(t *testing.T, hostID string, total, used, parked Size, vms []HostVMReport) string {
	t.Helper()
	f.mu.Lock()
	features := append([]string{HostFeatureParkFrozen, HostFeatureExportFrozen}, f.features[hostID]...)
	instanceType := f.instanceTypes[hostID]
	free, reportsDisk := f.diskFree[hostID]
	f.mu.Unlock()
	if instanceType == "" {
		instanceType = "r8id.4xlarge"
	}
	f.mu.Lock()
	draining := f.hosts[hostID].draining
	f.mu.Unlock()
	rep := HostReportBody{HostID: hostID, InstanceID: "i-" + hostID, InstanceType: instanceType, AZ: "ap-northeast-1a", IP: "127.0.0.1",
		Features: features, VMs: vms, Draining: draining}
	rep.Slots.Total, rep.Slots.Used, rep.Slots.Parked, rep.Slots.Free = total, used, parked, total-used
	rep.Images = append(rep.Images, HostImageReport{ImageID: "img1", GoldenReady: true, Sizes: []Size{1, 2, 4}})
	if reportsDisk {
		total := int64(442 << 30)
		rep.Disk = &struct {
			FreeBytes  *int64 `json:"freeBytes"`
			TotalBytes *int64 `json:"totalBytes"`
		}{FreeBytes: &free, TotalBytes: &total}
	}
	raw, _ := json.Marshal(rep)
	code, body := f.h.call(f.h.internal, "POST", "/v1/internal/hosts/"+hostID+"/heartbeat", f.h.signer.HostToken(hostID), raw, nil)
	if code != 200 {
		t.Fatalf("heartbeat %s: %d %s", hostID, code, body)
	}
	return body
}

// A frozen box gives up its slot: on thaw hostd places it in another slot, control updates the endpoint from the returned slot and port, and later operations go to the new place.
func TestFrozenBoxThawsIntoANewSlot(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	f := setupParkHosts(t, h, "h1")
	tenant, _ := seedTenant(t, h.pool, "tenant-park1", PlanPro, 3101)
	b, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if b.PlacementRef != "h1/0" {
		t.Fatalf("placement: %s", b.PlacementRef)
	}
	if err := h.svc.Freeze(ctx, b); err != nil {
		t.Fatal(err)
	}
	// The freed slot 0 went to another box
	other, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil || other.PlacementRef != "h1/1" {
		t.Fatalf("second box: %+v %v", other, err)
	}
	frozen, _ := h.store.Get(ctx, b.ID)
	if err := h.svc.Wake(ctx, frozen); err != nil {
		t.Fatalf("wake frozen box: %v", err)
	}
	thawed, _ := h.store.Get(ctx, b.ID)
	if thawed.Status != StatusReady || thawed.PlacementRef != "h1/2" || thawed.BoxdPort != h.port || thawed.ParkedURI != "" {
		t.Fatalf("after thaw: status=%s ref=%s port=%d parked=%q", thawed.Status, thawed.PlacementRef, thawed.BoxdPort, thawed.ParkedURI)
	}
	if f.called("h1 POST /v1/boxes/"+b.ID+"/export") != 0 {
		t.Fatal("a thaw on its own host must not export")
	}
}

// The original host has no free slot: export to S3, import and thaw on another host of the same instance type, and drop the original host's copy; two requests hitting this frozen box at once move it only once.
func TestFrozenBoxMovesWhenItsHostIsFull(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	f := setupParkHosts(t, h, "h1", "h2")
	tenant, _ := seedTenant(t, h.pool, "tenant-park2", PlanPro, 3102)
	b, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(b.PlacementRef, "h1/") {
		t.Fatalf("first box should go to the first host: %s", b.PlacementRef)
	}
	if err := h.svc.Freeze(ctx, b); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.hosts["h1"].full = true
	f.mu.Unlock()
	frozen, _ := h.store.Get(ctx, b.ID)
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			cp := *frozen
			errs[i] = h.svc.Wake(ctx, &cp)
		}()
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("exec %d: %v", i, err)
		}
	}
	moved, _ := h.store.Get(ctx, b.ID)
	if moved.Status != StatusReady || !strings.HasPrefix(moved.PlacementRef, "h2/") || moved.ParkedURI != "" {
		t.Fatalf("after move: status=%s ref=%s parked=%q", moved.Status, moved.PlacementRef, moved.ParkedURI)
	}
	if n := f.called("h2 POST /v1/boxes/" + b.ID + "/thaw"); n != 1 {
		t.Fatalf("the box must be moved exactly once, h2 thaw calls: %d (%v)", n, f.calls)
	}
	if f.called("h1 DELETE /v1/boxes/"+b.ID) != 1 {
		t.Fatalf("the parked copy on h1 must be dropped: %v", f.calls)
	}
	f.mu.Lock()
	_, onH2 := f.hosts["h2"].running[b.ID]
	f.mu.Unlock()
	if !onH2 {
		t.Fatal("box should run on h2")
	}
	var claim *time.Time
	if err := h.pool.QueryRow(`SELECT thaw_claimed_until FROM boxes WHERE id = $1`, b.ID).Scan(&claim); err != nil || claim != nil {
		t.Fatalf("thaw claim must be released: %v %v", claim, err)
	}

	// Neither host has a free slot: answer 503 and record the demand; the box stays frozen
	if err := h.svc.Freeze(ctx, moved); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.hosts["h2"].full = true
	f.mu.Unlock()
	again, _ := h.store.Get(ctx, b.ID)
	if err := h.svc.Wake(ctx, again); err == nil || !strings.Contains(err.Error(), "no host has room") {
		t.Fatalf("expected a capacity error: %v", err)
	}
	if waits, _ := h.store.RecentWaits(ctx, DemandWindow); len(waits) != 1 || waits[0].Key != b.ID {
		t.Fatalf("a thaw that found no room must ask the host pool for a host: %+v", waits)
	}
	still, _ := h.store.Get(ctx, b.ID)
	if still.Status != StatusFrozen || still.ParkedURI == "" {
		t.Fatalf("box must stay frozen and keep its export: %s %q", still.Status, still.ParkedURI)
	}
}

// Smaller hosts (r8id.4xlarge → r8id.2xlarge): a box frozen on a 4xlarge must be able to thaw on a 2xlarge of the same family (same CPU),
// while hosts of another family (m8i) are not tried. Matching only the exact instance type would leave these boxes unwakeable once the old hosts are reclaimed.
func TestFrozenBoxThawsOnASmallerHostOfTheSameFamily(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	f := setupParkHosts(t, h, "h1", "h2", "h3")
	tenant, _ := seedTenant(t, h.pool, "tenant-park-family", PlanPro, 3109)
	f.mu.Lock()
	f.hosts["h2"].full, f.hosts["h3"].full = true, true
	f.mu.Unlock()
	b, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil || !strings.HasPrefix(b.PlacementRef, "h1/") {
		t.Fatalf("box should start on h1: %+v %v", b, err)
	}
	if err := h.svc.Freeze(ctx, b); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.hosts["h1"].full = true
	f.hosts["h2"].full, f.hosts["h3"].full = false, false
	f.instanceTypes["h2"], f.instanceTypes["h3"] = "m8i.2xlarge", "r8id.2xlarge"
	f.mu.Unlock()
	f.heartbeat(t, "h2", 0, 0, nil)
	f.heartbeat(t, "h3", 0, 0, nil)

	frozen, _ := h.store.Get(ctx, b.ID)
	if frozen.InstanceType != "microvm/r8id.4xlarge" {
		t.Fatalf("box instance type: %q", frozen.InstanceType)
	}
	if err := h.svc.Wake(ctx, frozen); err != nil {
		t.Fatalf("wake on a smaller host of the same family: %v", err)
	}
	moved, _ := h.store.Get(ctx, b.ID)
	if moved.Status != StatusReady || !strings.HasPrefix(moved.PlacementRef, "h3/") || moved.ParkedURI != "" {
		t.Fatalf("after move: status=%s ref=%s parked=%q", moved.Status, moved.PlacementRef, moved.ParkedURI)
	}
	if n := f.called("h2 POST /v1/boxes/" + b.ID + "/thaw"); n != 0 {
		t.Fatalf("a host of another family must not be tried: %v", f.calls)
	}
}

// Background export: when a host has no running boxes, its parked frozen boxes are sent to S3; an exported frozen box is not interrupted when its host is gone, and the next thaw uses another host;
// the host pool can reclaim a host holding only exported frozen boxes.
func TestExportedFrozenBoxSurvivesItsHost(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	f := setupParkHosts(t, h, "h1", "h2")
	tenant, _ := seedTenant(t, h.pool, "tenant-park3", PlanPro, 3103)
	b, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.svc.Freeze(ctx, b); err != nil {
		t.Fatal(err)
	}
	// h2 has one running box (started while h1 had no free slot)
	f.mu.Lock()
	f.hosts["h1"].full = true
	f.mu.Unlock()
	runner, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil || !strings.HasPrefix(runner.PlacementRef, "h2/") {
		t.Fatalf("runner: %+v %v", runner, err)
	}
	f.heartbeat(t, "h1", 0, 1, []HostVMReport{{VMID: b.ID, State: "frozen", Parked: true}})
	f.heartbeat(t, "h2", 1, 0, []HostVMReport{{VMID: runner.ID, State: "running"}})

	pinned, err := h.store.PinnedOnHost(ctx, "h1")
	if err != nil || pinned != 1 {
		t.Fatalf("an unexported frozen box pins its host: %d %v", pinned, err)
	}
	// Frozen under 30 minutes, but h1 has no running boxes: export (the running one on h2 is left alone)
	ex := NewFrozenExporter(h.svc, 30*time.Minute)
	ex.Once(ctx)
	if cur, _ := h.store.Get(ctx, b.ID); cur.ParkedURI != "" {
		t.Fatal("the first round only starts the export")
	}
	ex.Once(ctx)
	cur, _ := h.store.Get(ctx, b.ID)
	if cur.ParkedURI != "s3://parallelsandbox-artifacts-dev/frozen/"+b.ID+"/20261002T100000Z/" {
		t.Fatalf("parked uri after export: %q", cur.ParkedURI)
	}
	if pinned, _ := h.store.PinnedOnHost(ctx, "h1"); pinned != 0 {
		t.Fatalf("an exported frozen box must not pin its host: %d", pinned)
	}
	if f.called("h2 POST /v1/boxes/"+runner.ID+"/export") != 0 {
		t.Fatal("running boxes are never exported")
	}

	// The host pool (hosted edition) reclaims h1, which holds only exported frozen boxes: mark it reclaiming, shut it down, mark it gone (how the host pool decides is tested in the hosted edition)
	if err := h.store.SetHostRetiring(ctx, "h1", time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := h.store.SetHostState(ctx, "h1", HostGone); err != nil {
		t.Fatal(err)
	}
	h1, _ := h.store.GetHost(ctx, "h1")
	if h1.State != HostGone {
		t.Fatalf("h1 state: %s", h1.State)
	}
	f.mu.Lock()
	f.hosts["h1"].dead = true
	f.mu.Unlock()
	if _, err := h.pool.Exec(`UPDATE hosts SET last_heartbeat_at = now() WHERE host_id = 'h2'`); err != nil {
		t.Fatal(err)
	}

	// Thaw: the original host was reclaimed, so import from S3 into h2
	frozen, _ := h.store.Get(ctx, b.ID)
	if frozen.Status != StatusFrozen {
		t.Fatalf("box must stay frozen when its host retires: %s", frozen.Status)
	}
	if err := h.svc.Wake(ctx, frozen); err != nil {
		t.Fatal(err)
	}
	moved, _ := h.store.Get(ctx, b.ID)
	if moved.Status != StatusReady || !strings.HasPrefix(moved.PlacementRef, "h2/") {
		t.Fatalf("after thaw from S3: %s %s", moved.Status, moved.PlacementRef)
	}
}

// A host whose heartbeat stopped and whose hostd cannot be reached (the machine is really gone): its running boxes are interrupted and exported frozen boxes are kept; frozen boxes never exported are interrupted too.
func TestSilentHostKeepsExportedFrozenBoxes(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	f := setupParkHosts(t, h, "h1", "h2")
	tenant, _ := seedTenant(t, h.pool, "tenant-park4", PlanPro, 3104)
	var ids []string
	for i := 0; i < 3; i++ {
		b, err := h.svc.Start(ctx, tenant, StartRequest{})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, b.ID)
	}
	for _, id := range ids[:2] {
		b, _ := h.store.Get(ctx, id)
		if err := h.svc.Freeze(ctx, b); err != nil {
			t.Fatal(err)
		}
	}
	// The first was exported (the heartbeat carries the export location), the second was not, the third is running
	uri := "s3://parallelsandbox-artifacts-dev/frozen/" + ids[0] + "/20261002T100000Z/"
	f.heartbeat(t, "h1", 1, 2, []HostVMReport{{VMID: ids[0], State: "frozen", Parked: true, Exported: uri}, {VMID: ids[1], State: "frozen", Parked: true}, {VMID: ids[2], State: "running"}})
	if b, _ := h.store.Get(ctx, ids[0]); b.ParkedURI != uri {
		t.Fatalf("heartbeat must record the export: %q", b.ParkedURI)
	}
	f.mu.Lock()
	f.hosts["h1"].dead = true
	f.mu.Unlock()
	h.boxd.mu.Lock()
	h.boxd.down = true
	h.boxd.mu.Unlock()
	if _, err := h.pool.Exec(`UPDATE hosts SET last_heartbeat_at = now() - interval '10 minutes' WHERE host_id = 'h1'`); err != nil {
		t.Fatal(err)
	}
	NewReaper(h.svc).checkHosts(ctx)
	want := []string{StatusFrozen, StatusInterrupted, StatusInterrupted}
	for i, id := range ids {
		if b, _ := h.store.Get(ctx, id); b.Status != want[i] {
			t.Fatalf("box %d on the dead host: %s, want %s", i, b.Status, want[i])
		}
	}
}

// The caller disconnects mid-thaw (the edge only waits 10 seconds to wake, an agent's tool call times out): the box is already running on the host,
// so the status must still be written as ready and the endpoint still updated, not left frozen until the next wake fixes it.
func TestThawFinishesWhenTheCallerGivesUp(t *testing.T) {
	h := newHarness(t)
	f := setupParkHosts(t, h, "h1")
	tenant, _ := seedTenant(t, h.pool, "tenant-park5", PlanPro, 3105)
	ctx := context.Background()
	b, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.svc.Freeze(ctx, b); err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.Start(ctx, tenant, StartRequest{}); err != nil { // the freed slot went to someone else, so the thaw changes slot
		t.Fatal(err)
	}
	frozen, _ := h.store.Get(ctx, b.ID)
	cctx, cancel := context.WithCancel(ctx)
	f.mu.Lock()
	f.onThaw = cancel
	f.mu.Unlock()
	_ = h.svc.Wake(cctx, frozen) // the caller is already gone; any return value is fine
	got, _ := h.store.Get(ctx, b.ID)
	if got.Status != StatusReady || got.PlacementRef != "h1/2" {
		t.Fatalf("a thaw that finished on the host must be recorded even if the caller left: status=%s ref=%s", got.Status, got.PlacementRef)
	}
	var claim *time.Time
	if err := h.pool.QueryRow(`SELECT thaw_claimed_until FROM boxes WHERE id = $1`, b.ID).Scan(&claim); err != nil || claim != nil {
		t.Fatalf("thaw claim must be released: %v %v", claim, err)
	}
}

package boxes

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/parallel-preview/parallelpreview/server/placement"
)

func TestSizeBasics(t *testing.T) {
	for _, s := range []Size{SizeHalf, 1, 2, 4} {
		if !ValidSize(s) || !s.Valid() {
			t.Fatalf("%v must be a valid size", s)
		}
	}
	// Hosts are r8id.2xlarge (7 slots), so an 8-slot box does not fit; the largest is 4 slots.
	for _, s := range []Size{0, 0.3, 3, 8, 16} {
		if ValidSize(s) {
			t.Fatalf("%v must not be a valid size", s)
		}
	}
	if SizeHalf.VCPUs() != 1 || SizeHalf.MemoryGB() != 2 || Size(4).VCPUs() != 8 || Size(4).MemoryGB() != 32 || Size(0).VCPUs() != 2 {
		t.Fatal("vCPU and memory: half a slot is 1 vCPU and 2 GiB, others scale with slots")
	}
	raw, _ := json.Marshal(map[string]Size{"a": SizeHalf, "b": 3.5})
	if string(raw) != `{"a":0.5,"b":3.5}` {
		t.Fatalf("JSON: %s", raw)
	}
	var s Size
	for _, c := range []struct {
		in   any
		want Size
	}{{[]byte("0.5"), SizeHalf}, {[]byte("14"), 14}, {int64(2), 2}, {float64(1.5), 1.5}, {nil, 0}} {
		if err := s.Scan(c.in); err != nil || s != c.want {
			t.Fatalf("Scan(%v) = %v %v, want %v", c.in, s, err, c.want)
		}
	}
	if sizesText() != "0.5, 1, 2, 4" {
		t.Fatalf("the error message must list 0.5 to 4: %s", sizesText())
	}
}

// halfHostd is a fake hostd that reports goldens ready only for 0.5 and 1 slots, and records the size of every box start it receives.
type halfHostd struct {
	fakeHostd
	sizeMu sync.Mutex
	sizes  []float64
}

func (f *halfHostd) handler() http.Handler {
	inner := f.fakeHostd.handler()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" && r.URL.Path == "/v1/boxes" {
			var body struct {
				Size float64 `json:"size"`
			}
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &body)
			f.sizeMu.Lock()
			f.sizes = append(f.sizes, body.Size)
			f.sizeMu.Unlock()
			r.Body = io.NopCloser(bytes.NewReader(raw))
		}
		inner.ServeHTTP(w, r)
	})
}

// Half-slot boxes: send size 0.5 to hostd; report 1 vCPU and 2 GiB;
// placed only on hosts that report a 0.5 golden ready; when none fits, record a 0.5 demand.
func TestHalfSizeBoxes(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	fh := &halfHostd{fakeHostd: fakeHostd{h: h}}
	hostd := httptest.NewServer(fh.handler())
	t.Cleanup(hostd.Close)
	u, _ := url.Parse(hostd.URL)
	hostdPort, _ := strconv.Atoi(u.Port())
	h.svc.microvm = NewMicroVM(h.store, placement.NewHostdClient(), h.signer, "img1", hostdPort, "https://api.example.com")
	h.svc.launcher = nil
	if err := h.store.InsertHost(ctx, "h1"); err != nil {
		t.Fatal(err)
	}
	report := func(sizes []Size, used Size) {
		t.Helper()
		rep := HostReportBody{HostID: "h1", InstanceID: "i-host", InstanceType: "r8id.4xlarge", AZ: "ap-northeast-1a", IP: "127.0.0.1"}
		rep.Slots.Total, rep.Slots.Used, rep.Slots.Free = 14, used, 14-used
		rep.Images = append(rep.Images, HostImageReport{ImageID: "img1", GoldenReady: true, Sizes: sizes})
		raw, _ := json.Marshal(rep)
		if code, body := h.call(h.internal, "POST", "/v1/internal/hosts/h1/report", h.signer.HostToken("h1"), raw, nil); code != 200 {
			t.Fatalf("host report: %d %s", code, body)
		}
	}

	// Old hostd without a 0.5 golden: half slots do not fit, return 503 and record the demand
	report([]Size{1, 2}, 0)
	if h.svc.microvm.HasCapacity(ctx, SizeHalf) {
		t.Fatal("a host without a 0.5 golden must not take half slots")
	}
	tenant, _ := seedTenant(t, h.pool, "tenant-half", PlanFree, 2201)
	// Hosts are r8id.2xlarge (7 slots), the largest is 4: 8 slots returns 400 directly, listing the choices clearly, with no demand recorded
	var ue *UserError
	if _, err := h.svc.Start(ctx, tenant, StartRequest{Size: 8}); !errors.As(err, &ue) || ue.Status != 400 ||
		!strings.Contains(ue.Msg, "size must be one of 0.5, 1, 2, 4; 4 is the largest") {
		t.Fatalf("8 slots must return 400 listing 0.5 to 4: %v", err)
	}
	if _, err := h.svc.Start(ctx, tenant, StartRequest{Size: SizeHalf}); err == nil || !strings.Contains(err.Error(), "no box capacity right now") {
		t.Fatalf("no host for half a slot must return a capacity error: %v", err)
	}
	waits, _ := h.store.RecentWaits(ctx, DemandWindow)
	if len(waits) != 1 || waits[0].Size != SizeHalf || len(waits[0].Features) != 0 {
		t.Fatalf("one 0.5 wait must be recorded: %v", waits)
	}

	// The host reports 3.5 slots used (half slots make .5 possible) and a 0.5 golden ready
	report([]Size{0.5, 1, 2}, 3.5)
	hosts, err := h.store.ListHosts(ctx)
	if err != nil || len(hosts) != 1 || hosts[0].SlotsUsed != 3.5 || hosts[0].FreeSlots() != 10.5 {
		t.Fatalf("host slots must store .5: %+v %v", hosts, err)
	}
	if !h.svc.microvm.HasCapacity(ctx, SizeHalf) {
		t.Fatal("a host with a 0.5 golden must fit half a slot")
	}

	b, err := h.svc.Start(ctx, tenant, StartRequest{Size: SizeHalf, Name: "雲端瀏覽器"})
	if err != nil || b.Size != SizeHalf || b.PlacementKind != PlacementMicroVM {
		t.Fatalf("a half-slot box must start: %+v %v", b, err)
	}
	fh.sizeMu.Lock()
	got := append([]float64(nil), fh.sizes...)
	fh.sizeMu.Unlock()
	if len(got) == 0 || got[len(got)-1] != 0.5 {
		t.Fatalf("hostd must receive size 0.5: %v", got)
	}
	reread, _ := h.store.Get(ctx, b.ID)
	if reread.Size != SizeHalf {
		t.Fatalf("the database must store 0.5: %v", reread.Size)
	}
	view := h.svc.Status(ctx, reread)
	if view.Size != SizeHalf || view.VCPUs != 1 || view.MemoryGB != 2 {
		t.Fatalf("reports 1 vCPU and 2 GiB: %+v", view)
	}

	// The database rejects sizes that are not a multiple of half a slot
	if _, err := h.pool.ExecContext(ctx, `UPDATE boxes SET size = 0.3 WHERE id = $1`, b.ID); err == nil {
		t.Fatal("boxes.size must reject 0.3")
	}
}

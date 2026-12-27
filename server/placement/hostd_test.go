package placement

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func fakeHostd(t *testing.T) (*httptest.Server, *[]string) {
	t.Helper()
	var calls []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" {
			w.WriteHeader(401)
			return
		}
		calls = append(calls, r.Method+" "+r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == "POST" && r.URL.Path == "/v1/boxes":
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			switch body["boxId"] {
			case "full":
				w.WriteHeader(409)
				_, _ = w.Write([]byte(`{"error":"no_capacity"}`))
			case "nogolden":
				w.WriteHeader(503)
				_, _ = w.Write([]byte(`{"error":"golden_not_ready"}`))
			default:
				_, _ = w.Write([]byte(`{"slot":3,"vmId":"` + body["boxId"] + `","imageId":"` + body["imageId"] + `","endpoint":{"ip":"10.0.0.9","boxdPort":30003,"scenePort":31003},"state":"ready","timings":{"readyMs":1400}}`))
			}
		case r.Method == "GET" && r.URL.Path == "/v1/boxes/missing":
			w.WriteHeader(404)
			_, _ = w.Write([]byte(`{"error":"box_not_found"}`))
		case r.Method == "GET":
			_, _ = w.Write([]byte(`{"slot":3,"vmId":"b1","state":"frozen","firecrackerAlive":false,"endpoint":{"ip":"10.0.0.9","boxdPort":30003,"scenePort":31003}}`))
		case r.Method == "DELETE" && r.URL.Path == "/v1/boxes/gone":
			w.WriteHeader(404)
			_, _ = w.Write([]byte(`{"error":"box_not_found"}`))
		default:
			_, _ = w.Write([]byte(`{"ok":true}`))
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &calls
}

func TestHostdClient(t *testing.T) {
	srv, calls := fakeHostd(t)
	c := NewHostdClient()
	host := Target{HostID: "h1", BaseURL: srv.URL, Token: "tok"}
	ctx := context.Background()
	p, err := c.Provision(ctx, host, "b1", "img1", 1, []byte(`{"boxId":"b1"}`), nil)
	if err != nil || p.Slot != 3 || p.Endpoint.BoxdPort != 30003 || p.Endpoint.IP != "10.0.0.9" {
		t.Fatalf("provision: %+v %v", p, err)
	}
	if _, err := c.Provision(ctx, host, "full", "img1", 1, []byte(`{}`), nil); !errors.Is(err, ErrNoCapacity) {
		t.Fatalf("no capacity: %v", err)
	}
	if _, err := c.Provision(ctx, host, "nogolden", "img1", 1, []byte(`{}`), nil); !errors.Is(err, ErrGoldenNotReady) {
		t.Fatalf("golden: %v", err)
	}
	st, err := c.Get(ctx, host, "b1")
	if err != nil || st.State != "frozen" {
		t.Fatalf("get: %+v %v", st, err)
	}
	if _, err := c.Get(ctx, host, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing: %v", err)
	}
	if err := c.Terminate(ctx, host, "gone"); err != nil {
		t.Fatalf("terminate of a gone box must be fine: %v", err)
	}
	if err := c.Freeze(ctx, host, "b1", false); err != nil {
		t.Fatal(err)
	}
	if p, err := c.Thaw(ctx, host, "b1", nil, nil); err != nil || p.Endpoint.IP != "" {
		t.Fatalf("thaw on an old hostd (no endpoint in the reply): %+v %v", p, err)
	}
	if err := c.Interrupt(ctx, host, "b1", time.Date(2026, 9, 16, 10, 0, 0, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}
	if err := c.Terminate(ctx, host, "b1"); err != nil {
		t.Fatal(err)
	}
	want := []string{"POST /v1/boxes", "POST /v1/boxes", "POST /v1/boxes", "GET /v1/boxes/b1", "GET /v1/boxes/missing", "DELETE /v1/boxes/gone",
		"POST /v1/boxes/b1/freeze", "POST /v1/boxes/b1/thaw", "POST /v1/boxes/b1/interrupt", "DELETE /v1/boxes/b1"}
	if len(*calls) != len(want) {
		t.Fatalf("calls: %v", *calls)
	}
	for i := range want {
		if (*calls)[i] != want[i] {
			t.Fatalf("call %d: %s want %s", i, (*calls)[i], want[i])
		}
	}
	if _, err := c.Provision(ctx, Target{BaseURL: srv.URL, Token: "bad"}, "b2", "img1", 1, []byte(`{}`), nil); err == nil {
		t.Fatal("bad token must fail")
	}
}

// hostd where frozen boxes don't hold a slot: restore returns the new slot's endpoint; restore on another host sends
// source/userData/size; export is 202 while in progress and 200 when done; an instance-type mismatch is
// 409 incompatible and a running box is 409 not_parked.
func TestHostdClientThawAndExport(t *testing.T) {
	var got map[string]any
	exports := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/boxes/b1/thaw":
			got = nil
			_ = json.NewDecoder(r.Body).Decode(&got)
			_, _ = w.Write([]byte(`{"ok":true,"slot":5,"vmId":"b1","state":"ready","endpoint":{"ip":"10.0.0.7","boxdPort":30005,"scenePort":31005}}`))
		case "/v1/boxes/other/thaw":
			w.WriteHeader(409)
			_, _ = w.Write([]byte(`{"error":"incompatible","detail":"incompatible: snapshot was saved on r8id.4xlarge"}`))
		case "/v1/boxes/b1/export":
			exports++
			if exports == 1 {
				w.WriteHeader(202)
				_, _ = w.Write([]byte(`{"vmId":"b1","state":"exporting","lastError":""}`))
				return
			}
			_, _ = w.Write([]byte(`{"vmId":"b1","state":"exported","uri":"s3://parallelsandbox-artifacts-dev/frozen/b1/20261002T100000Z/"}`))
		case "/v1/boxes/failing/export":
			w.WriteHeader(202)
			_, _ = w.Write([]byte(`{"vmId":"failing","state":"exporting","lastError":"aws: AccessDenied"}`))
		case "/v1/boxes/running/export":
			w.WriteHeader(409)
			_, _ = w.Write([]byte(`{"error":"not_parked","state":"running"}`))
		}
	}))
	t.Cleanup(srv.Close)
	c := NewHostdClient()
	host := Target{HostID: "h1", BaseURL: srv.URL, Token: "tok"}
	ctx := context.Background()
	p, err := c.Thaw(ctx, host, "b1", nil, nil)
	if err != nil || p.Slot != 5 || p.Endpoint.BoxdPort != 30005 || got != nil {
		t.Fatalf("thaw: %+v %v body=%v", p, err, got)
	}
	src := &ThawSource{URI: "s3://parallelsandbox-artifacts-dev/frozen/b1/20261002T100000Z/", UserData: []byte(`{"boxId":"b1"}`), Size: 2}
	if _, err := c.Thaw(ctx, host, "b1", src, nil); err != nil {
		t.Fatal(err)
	}
	if got["source"] != src.URI || got["size"] != float64(2) || got["userData"] != "eyJib3hJZCI6ImIxIn0=" {
		t.Fatalf("thaw with source body: %v", got)
	}
	if _, err := c.Thaw(ctx, host, "other", src, nil); !errors.Is(err, ErrIncompatible) {
		t.Fatalf("incompatible: %v", err)
	}
	if uri, done, err := c.Export(ctx, host, "b1", 1); err != nil || done || uri != "" {
		t.Fatalf("export in progress: %q %v %v", uri, done, err)
	}
	if uri, done, err := c.Export(ctx, host, "b1", 1); err != nil || !done || uri != src.URI {
		t.Fatalf("export done: %q %v %v", uri, done, err)
	}
	if _, done, err := c.Export(ctx, host, "failing", 1); err == nil || done {
		t.Fatalf("a failed export must surface its error: %v %v", done, err)
	}
	if _, _, err := c.Export(ctx, host, "running", 1); !errors.Is(err, ErrNotParked) {
		t.Fatalf("not parked: %v", err)
	}
}

// Package placement is control's second placement implementation: a box occupies a slot on a microVM host, and
// actions go through that host's hostd API. The EC2 implementation is in the hosted version (boxes.BoxLauncher).
package placement

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

var (
	ErrNoCapacity     = errors.New("hostd: no free slot")
	ErrGoldenNotReady = errors.New("hostd: golden snapshot not ready")
	ErrNotFound       = errors.New("hostd: box not found")
	// ErrIncompatible: the frozen snapshot was saved on another instance type or Firecracker version, so this host
	// can't restore it; try another host.
	ErrIncompatible = errors.New("hostd: frozen box was saved on an incompatible host")
	// ErrNotParked: the box to export is not parked (it was restored and is running, or still holds its slot).
	ErrNotParked = errors.New("hostd: box is not parked")
)

// HostdError is a non-2xx reply from hostd; callers decide by Status and Code (the body's error field).
type HostdError struct {
	Status int
	Code   string
	Body   string
}

func (e *HostdError) Error() string { return fmt.Sprintf("hostd: HTTP %d %s", e.Status, e.Body) }

type Endpoint struct {
	IP        string `json:"ip"`
	BoxdPort  int    `json:"boxdPort"`
	ScenePort int    `json:"scenePort"`
}

type Provisioned struct {
	Slot     int             `json:"slot"`
	VMID     string          `json:"vmId"`
	ImageID  string          `json:"imageId"`
	Endpoint Endpoint        `json:"endpoint"`
	State    string          `json:"state"`
	Timings  json.RawMessage `json:"timings,omitempty"`
	// Lazy: on restore from an S3 import the data disk is read on demand (hostd lazyDisk); the box is already
	// running but the S3 export is still being read, so it must not be deleted.
	Lazy bool `json:"lazy,omitempty"`
	// Already: the box was already running in that slot (the previous restore failed only after the guest came up).
	// hostd doesn't report lazy in this case, so the data disk may still be reading from the S3 export on demand.
	Already bool `json:"already,omitempty"`
}

type BoxStatus struct {
	Slot             int      `json:"slot"`
	VMID             string   `json:"vmId"`
	State            string   `json:"state"`
	FirecrackerAlive bool     `json:"firecrackerAlive"`
	Endpoint         Endpoint `json:"endpoint"`
}

// HostdClient calls a host's hostd.
type HostdClient struct {
	http *http.Client
	// slow is for requests that can take minutes (import from S3, then restore); the caller's context sets the limit.
	slow *http.Client
}

func NewHostdClient() *HostdClient {
	return &HostdClient{http: &http.Client{Timeout: 4 * time.Minute}, slow: &http.Client{Timeout: 45 * time.Minute}}
}

func (c *HostdClient) do(ctx context.Context, host Target, method, path string, body any, out any) error {
	_, err := c.doStatus(ctx, c.http, host, method, path, body, out)
	return err
}

func (c *HostdClient) doStatus(ctx context.Context, client *http.Client, host Target, method, path string, body any, out any) (int, error) {
	var rd io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return 0, err
		}
		rd = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, host.BaseURL+path, rd)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+host.Token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode >= 300 {
		var e struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(raw, &e)
		switch {
		case resp.StatusCode == http.StatusConflict && e.Error == "no_capacity":
			return resp.StatusCode, ErrNoCapacity
		case resp.StatusCode == http.StatusConflict && e.Error == "incompatible":
			return resp.StatusCode, fmt.Errorf("%w: %s", ErrIncompatible, strings.TrimSpace(string(raw)))
		case resp.StatusCode == http.StatusConflict && e.Error == "not_parked":
			return resp.StatusCode, ErrNotParked
		case resp.StatusCode == http.StatusServiceUnavailable && e.Error == "golden_not_ready":
			return resp.StatusCode, ErrGoldenNotReady
		case resp.StatusCode == http.StatusNotFound:
			return resp.StatusCode, ErrNotFound
		}
		return resp.StatusCode, &HostdError{Status: resp.StatusCode, Code: e.Error, Body: strings.TrimSpace(string(raw))}
	}
	if out != nil && len(raw) > 0 {
		return resp.StatusCode, json.Unmarshal(raw, out)
	}
	return resp.StatusCode, nil
}

// Target is a host's hostd address and token (the plaintext token lives only in control's memory, from SSM or from
// host creation).
type Target struct {
	HostID  string
	BaseURL string // http://<host private IP>:9700
	Token   string
}

// size is the slot count (0.5, 1, 2…), sent as a JSON number. Older hostd only accepts integers, so half slots go
// only to hosts that report a ready 0.5 golden snapshot.
// evict lists warm boxes that must make room first (control has already removed them in the database): hostd tears
// them down and picks a slot under the same lock, so nobody else can take the freed slots.
// Older hostd ignores evict and returns no_capacity as before; those warm boxes are reaped as unknown VMs on its next
// heartbeat.
func (c *HostdClient) Provision(ctx context.Context, host Target, boxID, imageID string, size float64, userData []byte, evict []string) (Provisioned, error) {
	var out Provisioned
	if size <= 0 {
		size = 1
	}
	body := map[string]any{
		"boxId": boxID, "imageId": imageID, "size": size, "userData": base64.StdEncoding.EncodeToString(userData),
	}
	if len(evict) > 0 {
		body["evict"] = evict
	}
	err := c.do(ctx, host, http.MethodPost, "/v1/boxes", body, &out)
	return out, err
}

func (c *HostdClient) Get(ctx context.Context, host Target, boxID string) (BoxStatus, error) {
	var out BoxStatus
	err := c.do(ctx, host, http.MethodGet, "/v1/boxes/"+boxID, nil, &out)
	return out, err
}

func (c *HostdClient) Terminate(ctx context.Context, host Target, boxID string) error {
	err := c.do(ctx, host, http.MethodDelete, "/v1/boxes/"+boxID, nil, nil)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	return err
}

// Freeze parks a running box. diskOnly keeps just its data disk (hostd syncs, ends the VM and saves no memory): the box can only be
// booted again from a cold snapshot of that disk. Older hostd ignores the parameter and saves the memory as well.
func (c *HostdClient) Freeze(ctx context.Context, host Target, boxID string, diskOnly bool) error {
	var body any
	if diskOnly {
		body = map[string]bool{"diskOnly": true}
	}
	return c.do(ctx, host, http.MethodPost, "/v1/boxes/"+boxID+"/freeze", body, nil)
}

// ThawSource is a restore on another host: the S3 prefix of the box's export, the box's user-data (bootToken is
// computed by control and not stored in S3), and the slot count.
type ThawSource struct {
	URI      string
	UserData []byte
	Size     float64 // slot count (0.5, 1, 2…)
}

// Thaw restores a frozen box and returns its current slot and endpoint. A parked box goes into any free slot (ports
// may change); when src is not nil this host imports from S3 first.
// Older hostd restores in place and returns no endpoint: an empty Endpoint.IP means the endpoint is unchanged.
// evict is as in Provision: warm boxes that make room before the restore.
func (c *HostdClient) Thaw(ctx context.Context, host Target, boxID string, src *ThawSource, evict []string) (Provisioned, error) {
	var out Provisioned
	var body map[string]any
	client := c.http
	if src != nil {
		size := src.Size
		if size <= 0 {
			size = 1
		}
		body = map[string]any{"source": src.URI, "userData": base64.StdEncoding.EncodeToString(src.UserData), "size": size}
		client = c.slow
	}
	if len(evict) > 0 {
		if body == nil {
			body = map[string]any{}
		}
		body["evict"] = evict
	}
	var payload any
	if body != nil {
		payload = body
	}
	_, err := c.doStatus(ctx, client, host, http.MethodPost, "/v1/boxes/"+boxID+"/thaw", payload, &out)
	return out, err
}

// Export asks hostd to export a parked box to S3 (in the background): when finished it returns the uri and
// done=true; while running it returns done=false, so call again later.
// format 2 asks hostd for the chunked second format (fetched over several connections on import); older hostd
// ignores the parameter and writes the first format.
func (c *HostdClient) Export(ctx context.Context, host Target, boxID string, format int) (uri string, done bool, err error) {
	var out struct {
		State     string `json:"state"`
		URI       string `json:"uri"`
		LastError string `json:"lastError"`
	}
	path := "/v1/boxes/" + boxID + "/export"
	if format == 2 {
		path += "?format=2"
	}
	status, err := c.doStatus(ctx, c.http, host, http.MethodPost, path, nil, &out)
	if err != nil {
		return "", false, err
	}
	if status == http.StatusOK && out.URI != "" {
		return out.URI, true, nil
	}
	if out.LastError != "" {
		return "", false, fmt.Errorf("hostd: previous export failed, retrying: %s", out.LastError)
	}
	return "", false, nil
}

// ColdSnapResult is a finished cold snapshot: its prefix and the numbers hostd wrote to meta.json (StoredBytes is
// the compressed size in S3, which billing uses).
type ColdSnapResult struct {
	URI         string
	StoredBytes int64
	DiskBytes   int64
	DataBytes   int64
	Meta        json.RawMessage
}

// ColdSnap asks hostd to take a cold snapshot of the box into dest (in the background): when finished it returns the
// result and done=true; while running it returns done=false, so call again later.
// source is the box's frozen export in S3, passed when the box isn't on this host (the original host was removed
// after export) so hostd takes the data disk from the export; pass "" when the box is on this host.
// Older hostd lacks this route and returns ErrNotFound (callers check the host's coldSnapshot feature first).
func (c *HostdClient) ColdSnap(ctx context.Context, host Target, boxID, dest, source string) (ColdSnapResult, bool, error) {
	var out struct {
		State     string          `json:"state"`
		URI       string          `json:"uri"`
		Meta      json.RawMessage `json:"meta"`
		LastError string          `json:"lastError"`
	}
	body := map[string]string{"dest": dest}
	if source != "" {
		body["source"] = source
	}
	status, err := c.doStatus(ctx, c.http, host, http.MethodPost, "/v1/boxes/"+boxID+"/coldsnap", body, &out)
	if err != nil {
		return ColdSnapResult{}, false, err
	}
	if status == http.StatusOK && out.URI != "" {
		var m struct {
			StoredBytes int64 `json:"storedBytes"`
			DiskBytes   int64 `json:"diskBytes"`
			DataBytes   int64 `json:"dataBytes"`
		}
		_ = json.Unmarshal(out.Meta, &m)
		return ColdSnapResult{URI: out.URI, StoredBytes: m.StoredBytes, DiskBytes: m.DiskBytes, DataBytes: m.DataBytes, Meta: out.Meta}, true, nil
	}
	if out.LastError != "" {
		return ColdSnapResult{}, false, fmt.Errorf("hostd: previous cold snapshot failed, retrying: %s", out.LastError)
	}
	return ColdSnapResult{}, false, nil
}

// ProvisionCold cold-boots the same box from a cold snapshot (provision with cold). It doesn't use the golden
// snapshot; a host without the image pulls it first, and download, restore and boot take tens of seconds to minutes,
// so it uses the slow client and the caller's context sets the limit. Returns as Provision does (ErrNoCapacity when
// no slot is free).
func (c *HostdClient) ProvisionCold(ctx context.Context, host Target, boxID, imageID string, size float64, userData []byte, cold string, evict []string) (Provisioned, error) {
	var out Provisioned
	if size <= 0 {
		size = 1
	}
	body := map[string]any{
		"boxId": boxID, "imageId": imageID, "size": size, "userData": base64.StdEncoding.EncodeToString(userData), "cold": cold,
	}
	if len(evict) > 0 {
		body["evict"] = evict
	}
	_, err := c.doStatus(ctx, c.slow, host, http.MethodPost, "/v1/boxes", body, &out)
	return out, err
}

func (c *HostdClient) Interrupt(ctx context.Context, host Target, boxID string, deadline time.Time) error {
	return c.do(ctx, host, http.MethodPost, "/v1/boxes/"+boxID+"/interrupt", map[string]string{"deadline": deadline.UTC().Format(time.RFC3339)}, nil)
}

func (c *HostdClient) Pull(ctx context.Context, host Target, imageID string) error {
	return c.do(ctx, host, http.MethodPost, "/v1/images/"+imageID+"/pull", nil, nil)
}

// SetEgress asks hostd to route this box's outbound TCP through the egress gateway from now on (proxyURL carries the
// account id and egress credential; proxyAddr is the gateway's address inside the VPC) and block outbound UDP. A
// parked box returns 409 (box_parked); the caller calls again after restore.
func (c *HostdClient) SetEgress(ctx context.Context, host Target, boxID, proxyURL, proxyAddr string) error {
	return c.do(ctx, host, http.MethodPut, "/v1/boxes/"+boxID+"/egress", map[string]string{"mode": "dedicated", "proxyUrl": proxyURL, "proxyAddr": proxyAddr}, nil)
}

// ClearEgress asks hostd to put this box back on the shared egress (removing its dedicated egress setting).
func (c *HostdClient) ClearEgress(ctx context.Context, host Target, boxID string) error {
	return c.do(ctx, host, http.MethodDelete, "/v1/boxes/"+boxID+"/egress", nil, nil)
}

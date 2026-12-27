package box

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/parallel-preview/parallelpreview/box/controlhttp"
)

// ControlClient is the box's side of the link back to control: boot report and heartbeat. It authenticates with the bootToken from user-data.
type ControlClient struct {
	base      string
	boxID     string
	bootToken string
	http      *controlhttp.Client
}

func NewControlClient(controlURL, boxID, bootToken string) *ControlClient {
	return &ControlClient{base: controlURL, boxID: boxID, bootToken: bootToken, http: controlhttp.New(15 * time.Second)}
}

type ReportBody struct {
	Identity
	BoxdVersion string    `json:"boxdVersion"`
	BootedAt    time.Time `json:"bootedAt"`
	APIPort     int       `json:"apiPort"`
	ScenePort   int       `json:"scenePort"`
	// Features lists what this boxd build can do (Features in box.go); older builds omit it and control treats that as none.
	Features []string `json:"features"`
}

func (c *ControlClient) Report(ctx context.Context, body ReportBody) error {
	return c.post(ctx, "/v1/internal/boxes/"+c.boxID+"/report", body)
}

func (c *ControlClient) Heartbeat(ctx context.Context, h Health) error {
	return c.post(ctx, "/v1/internal/boxes/"+c.boxID+"/heartbeat", h)
}

// WakeDevice tells control the box needs this parked phone (psbx-ios is waiting) and returns its current state (device_park.go).
func (c *ControlClient) WakeDevice(ctx context.Context, deviceID string) (DeviceWake, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+"/v1/internal/boxes/"+c.boxID+"/devices/"+deviceID+"/wake", nil)
	if err != nil {
		return DeviceWake{}, err
	}
	req.Header.Set("Authorization", "Bearer "+c.bootToken)
	code, body, err := c.http.Do(req, 1<<16)
	if err != nil {
		return DeviceWake{}, err
	}
	if code < 200 || code >= 300 {
		return DeviceWake{}, fmt.Errorf("control device wake: HTTP %d: %s", code, bytes.TrimSpace(body[:min(len(body), 512)]))
	}
	var w DeviceWake
	if err := json.Unmarshal(body, &w); err != nil {
		return DeviceWake{}, fmt.Errorf("control device wake: %w", err)
	}
	return w, nil
}

func (c *ControlClient) post(ctx context.Context, path string, body any) error {
	buf, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+path, bytes.NewReader(buf))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.bootToken)
	code, msg, err := c.http.Do(req, 512)
	if err != nil {
		return err
	}
	if code < 200 || code >= 300 {
		return fmt.Errorf("control %s: HTTP %d: %s", path, code, bytes.TrimSpace(msg))
	}
	return nil
}

// AWSIdentity asks control for a short-lived identity credential (only available when the environment has an AWS role enabled).
func (c *ControlClient) AWSIdentity(ctx context.Context) (*AWSIdentity, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+"/v1/internal/boxes/"+c.boxID+"/aws-identity", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.bootToken)
	code, body, err := c.http.Do(req, 1<<20)
	if err != nil {
		return nil, err
	}
	if code < 200 || code >= 300 {
		return nil, fmt.Errorf("control aws-identity: HTTP %d: %s", code, bytes.TrimSpace(body[:min(len(body), 512)]))
	}
	var id AWSIdentity
	if err := json.Unmarshal(body, &id); err != nil {
		return nil, err
	}
	return &id, nil
}

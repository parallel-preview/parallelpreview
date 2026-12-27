package box

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// IMDS is EC2 instance metadata (IMDSv2). Boxes have no IAM role; this only reads identity, user-data and spot interruption notices.
type IMDS interface {
	Get(ctx context.Context, path string) (body string, status int, err error)
}

type ec2IMDS struct {
	base string
	http *http.Client
}

func NewIMDS(base string) IMDS {
	return &ec2IMDS{base: strings.TrimRight(base, "/"), http: &http.Client{Timeout: 3 * time.Second}}
}

func (m *ec2IMDS) Get(ctx context.Context, path string) (string, int, error) {
	req, _ := http.NewRequestWithContext(ctx, http.MethodPut, m.base+"/latest/api/token", nil)
	req.Header.Set("X-aws-ec2-metadata-token-ttl-seconds", "60")
	resp, err := m.http.Do(req)
	if err != nil {
		return "", 0, fmt.Errorf("imds token: %w", err)
	}
	tok, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", resp.StatusCode, fmt.Errorf("imds token: HTTP %d", resp.StatusCode)
	}
	req, _ = http.NewRequestWithContext(ctx, http.MethodGet, m.base+"/latest/"+strings.TrimLeft(path, "/"), nil)
	req.Header.Set("X-aws-ec2-metadata-token", string(tok))
	resp, err = m.http.Do(req)
	if err != nil {
		return "", 0, fmt.Errorf("imds %s: %w", path, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return strings.TrimSpace(string(body)), resp.StatusCode, nil
}

type Identity struct {
	InstanceID   string `json:"instanceId"`
	PrivateIP    string `json:"privateIp"`
	PublicIP     string `json:"publicIp"`
	AZ           string `json:"az"`
	InstanceType string `json:"instanceType"`
}

func imdsRequired(ctx context.Context, m IMDS, path string) (string, error) {
	body, status, err := m.Get(ctx, path)
	if err != nil {
		return "", err
	}
	if status != http.StatusOK {
		return "", fmt.Errorf("imds %s: HTTP %d", path, status)
	}
	return body, nil
}

func LoadIdentity(ctx context.Context, m IMDS) (Identity, error) {
	var id Identity
	var err error
	if id.InstanceID, err = imdsRequired(ctx, m, "meta-data/instance-id"); err != nil {
		return id, err
	}
	if id.PrivateIP, err = imdsRequired(ctx, m, "meta-data/local-ipv4"); err != nil {
		return id, err
	}
	if id.AZ, err = imdsRequired(ctx, m, "meta-data/placement/availability-zone"); err != nil {
		return id, err
	}
	if id.InstanceType, err = imdsRequired(ctx, m, "meta-data/instance-type"); err != nil {
		return id, err
	}
	body, status, err := m.Get(ctx, "meta-data/public-ipv4")
	if err != nil {
		return id, err
	}
	if status == http.StatusOK {
		id.PublicIP = body
	}
	return id, nil
}

// BootConfig is the JSON control puts in user-data when it launches the machine: which box this is, where to check in, and the token to check in with.
type BootConfig struct {
	ControlURL string `json:"controlUrl"`
	BoxID      string `json:"boxId"`
	BootToken  string `json:"bootToken"`
}

func ParseBootConfig(raw string) (BootConfig, error) {
	var c BootConfig
	if err := json.Unmarshal([]byte(raw), &c); err != nil {
		return c, fmt.Errorf("user-data is not JSON: %w", err)
	}
	if c.ControlURL == "" || c.BoxID == "" || c.BootToken == "" {
		return c, fmt.Errorf("user-data is missing controlUrl, boxId or bootToken")
	}
	if !strings.HasPrefix(c.ControlURL, "http://") && !strings.HasPrefix(c.ControlURL, "https://") {
		return c, fmt.Errorf("controlUrl must be http(s)://")
	}
	c.ControlURL = strings.TrimRight(c.ControlURL, "/")
	return c, nil
}

func LoadBootConfig(ctx context.Context, m IMDS) (BootConfig, error) {
	raw, err := imdsRequired(ctx, m, "user-data")
	if err != nil {
		return BootConfig{}, err
	}
	return ParseBootConfig(raw)
}

// SpotAction is a spot interruption notice: IMDS meta-data/spot/instance-action returns 404 normally and {action, time} two minutes before the instance is reclaimed.
type SpotAction struct {
	Action string `json:"action"`
	Time   string `json:"time"`
}

func SpotInstanceAction(ctx context.Context, m IMDS) (*SpotAction, error) {
	body, status, err := m.Get(ctx, "meta-data/spot/instance-action")
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, nil
	}
	var a SpotAction
	if err := json.Unmarshal([]byte(body), &a); err != nil {
		return nil, fmt.Errorf("spot instance-action is not JSON: %w", err)
	}
	return &a, nil
}

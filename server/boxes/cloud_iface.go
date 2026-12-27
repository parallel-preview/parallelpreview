package boxes

import (
	"context"
	"errors"
	"strings"
	"time"
)

// cloud_iface.go — interfaces and shared types the Service uses for cloud machines (EC2 boxes, per-tenant ECR, egress
// gateway pools, device host power). The implementations live in the hosted version (the EC2/ECR layer isn't in
// this repo); self-hosted setups leave them nil in Deps: no EC2 cold launch, no tenant registry.

const (
	TagBox   = "psbx:box"
	TagStage = "psbx:stage"
	TagHost  = "psbx:host"
)

// HostBootDeadline: a host launched by the host pool that hasn't reported in this long after boot is terminated and
// replaced; within this time a booting host counts as room for waiting boxes.
const HostBootDeadline = 20 * time.Minute

// BoxLauncher launches and terminates whole machines for boxes (EC2 cold launch, reaping orphaned machines); nil
// means no EC2 cold launch.
type BoxLauncher interface {
	// ImageID is the AMI boxes currently launch from (BOX_AMI_ID); empty if unset.
	ImageID() string
	// Launch starts a machine of size units for boxID.
	Launch(ctx context.Context, boxID string, size Size) (Launched, error)
	// Terminate terminates a machine; one that no longer exists counts as success.
	Terminate(ctx context.Context, instanceID string) error
	// ListTagged lists this stage's machines tagged psbx:box that aren't terminated, for reaping orphans.
	ListTagged(ctx context.Context) ([]InstanceInfo, error)
	// Describe returns the state of the given machines; ones that don't exist are omitted.
	Describe(ctx context.Context, instanceIDs []string) (map[string]InstanceInfo, error)
}

type Launched struct {
	InstanceID       string
	InstanceType     string
	AvailabilityZone string
	PrivateIP        string
	Lifecycle        string
	ImageID          string
}

type InstanceInfo struct {
	InstanceID  string
	BoxID       string
	State       string
	StateReason string
	LaunchTime  time.Time
	PrivateIP   string
	PublicIP    string
}

// SpotInterrupted reports whether the machine was terminated by a spot reclaim.
func (i InstanceInfo) SpotInterrupted() bool {
	return strings.Contains(i.StateReason, "Spot")
}

// BootConfig is the boot user-data (JSON) the box uses to report in to control.
type BootConfig struct {
	ControlURL string `json:"controlUrl"`
	BoxID      string `json:"boxId"`
	BootToken  string `json:"bootToken"`
}

// ImageRegistry is a per-tenant image registry (ECR in the hosted version); nil means boxes don't log in to a tenant registry.
type ImageRegistry interface {
	Server() string
	// ImagePrefix is the image prefix the tenant may register (<server>/<repository>:).
	ImagePrefix(tenantID string) string
	// DeleteImage deletes a tag from the tenant's repository and reports whether it existed.
	DeleteImage(ctx context.Context, tenantID, tag string) (bool, error)
	// ClaimLogin is the Login used when claiming a box: a token with at least minValid left may be reused.
	ClaimLogin(ctx context.Context, tenantID string, minValid time.Duration) (RegistryLogin, error)
	// Login returns docker login credentials for the tenant, with a fresh token every time.
	Login(ctx context.Context, tenantID string) (RegistryLogin, error)
}

// TenantRepository is the tenant's repository name in the registry.
func TenantRepository(tenantID string) string {
	return "parallelsandbox/tenant-" + tenantID
}

// GatewayChecker is a region's egress gateway pool: when assigning an IP finds too few free slots, it is asked to
// check right away (without waiting for the next round).
type GatewayChecker interface {
	Check(ctx context.Context)
}

// RegisterGatewayPool connects the region's egress gateway pool (the hosted version's pool registers itself on creation).
func (s *Service) RegisterGatewayPool(region string, p GatewayChecker) {
	if s.gatewayPools == nil {
		s.gatewayPools = map[string]GatewayChecker{}
	}
	s.gatewayPools[region] = p
}

// DeviceHostPower starts and stops pooled device hosts (EC2 StartInstances/StopInstances); implemented by the hosted
// version's device host launcher, faked in tests.
type DeviceHostPower interface {
	// StartHost starts the machine tagged psbx:device-host=hostID; does nothing if it is already running (or booting).
	// While it is still stopping it returns ErrDeviceHostStopping and the caller retries in a few seconds; if EC2
	// refuses to start it (no capacity and the like) it returns ErrDeviceHostCannotStart.
	StartHost(ctx context.Context, hostID string) error
	StopHost(ctx context.Context, instanceID string) error
}

// ErrDeviceHostStopping: the machine is still stopping and can't start until it has stopped.
var ErrDeviceHostStopping = errors.New("the device host instance is still stopping")

// ErrDeviceHostCannotStart: EC2 refused to start the machine (no capacity and the like). The caller records it on the
// host and the host pool launches a replacement. Throttling, EC2 internal errors and connection failures don't count:
// those just retry next time.
var ErrDeviceHostCannotStart = errors.New("EC2 refused to start the device host")

package envs

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/lib/pq"

	"github.com/parallel-preview/parallelpreview/server/boxes"
	"github.com/parallel-preview/parallelpreview/server/brand"
	"github.com/parallel-preview/parallelpreview/server/tunnel"
)

var (
	envNameRe     = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)
	serviceNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$`)
	hostRe        = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)*$`)
	roleARNRe     = regexp.MustCompile(`^arn:aws[a-z-]*:iam::\d{12}:role/[\w+=,.@/-]{1,512}$`)
	regionRe      = regexp.MustCompile(`^[a-z]{2}(-gov)?-[a-z]+-\d$`)
)

const maxEndpoints = 100

type Service struct {
	store  *Store
	cipher *boxes.Cipher
	relay  *Relay
	aws    AWSConnector
	cfg    Config
}

type Config struct {
	// APIURL is the ParallelPreview API the connector connects to (PSBX_URL in the docker run shown on screen).
	APIURL string
	// ConnectorImage is the connector image the customer runs.
	ConnectorImage string
	// AWSPrincipal is our role ARN that goes in the customer role's trust policy.
	AWSPrincipal string
	// AWSTemplateURL is the CloudFormation template (public URL) for the read-only role, used by the one-click create button.
	AWSTemplateURL string
	// OIDCIssuer issues box identity tokens (the URL the customer enters when creating the OIDC provider in AWS).
	OIDCIssuer string
	// AWSBoxRoleTemplateURL is the CloudFormation template (public URL) for the role boxes use.
	AWSBoxRoleTemplateURL string
}

func NewService(store *Store, cipher *boxes.Cipher, relay *Relay, aws AWSConnector, cfg Config) *Service {
	return &Service{store: store, cipher: cipher, relay: relay, aws: aws, cfg: cfg}
}

func userErr(status int, format string, a ...any) error {
	return &boxes.UserError{Status: status, Msg: fmt.Sprintf(format, a...)}
}

func notFound(what string, err error) error {
	if errors.Is(err, ErrNotFound) {
		return userErr(http.StatusNotFound, "%s not found", what)
	}
	return err
}

func isUnique(err error) bool {
	var pe *pq.Error
	return errors.As(err, &pe) && pe.Code == "23505"
}

// ---- Environments ----

func (s *Service) CreateEnvironment(ctx context.Context, tenantID, name, externalBaseURL string) (*Environment, error) {
	name = strings.TrimSpace(name)
	if !envNameRe.MatchString(name) {
		return nil, userErr(http.StatusBadRequest, "environment name must be lowercase letters, digits and dashes (1-32), for example dev or staging")
	}
	base, err := boxes.ValidateExternalBaseURL(externalBaseURL)
	if err != nil {
		return nil, userErr(http.StatusBadRequest, "%v", err)
	}
	e := &Environment{ID: boxes.NewID(), TenantID: tenantID, Name: name, ExternalBaseURL: base}
	if err := s.store.CreateEnvironment(ctx, e); err != nil {
		if isUnique(err) {
			return nil, userErr(http.StatusConflict, "environment %q already exists", name)
		}
		return nil, err
	}
	return s.store.GetEnvironment(ctx, tenantID, e.ID)
}

func (s *Service) Environment(ctx context.Context, tenantID, name string) (*Environment, error) {
	e, err := s.store.GetEnvironmentByName(ctx, tenantID, name)
	return e, notFound(fmt.Sprintf("environment %q", name), err)
}

// EnvironmentPatch changes only the fields given; omitted fields stay as they are.
type EnvironmentPatch struct {
	ExternalBaseURL *string
	AWSRoleARN      *string
	AWSRegion       *string
}

func (s *Service) UpdateEnvironment(ctx context.Context, tenantID, name string, patch EnvironmentPatch) (*Environment, error) {
	e, err := s.Environment(ctx, tenantID, name)
	if err != nil {
		return nil, err
	}
	if patch.ExternalBaseURL != nil {
		base, err := boxes.ValidateExternalBaseURL(*patch.ExternalBaseURL)
		if err != nil {
			return nil, userErr(http.StatusBadRequest, "%v", err)
		}
		e.ExternalBaseURL = base
	}
	if patch.AWSRoleARN != nil {
		arn := strings.TrimSpace(*patch.AWSRoleARN)
		if arn != "" && !roleARNRe.MatchString(arn) {
			return nil, userErr(http.StatusBadRequest, "awsRoleArn %q is not an IAM role ARN (arn:aws:iam::<account>:role/<name>)", arn)
		}
		e.AWSRoleARN = arn
	}
	if patch.AWSRegion != nil {
		region := strings.TrimSpace(*patch.AWSRegion)
		if region != "" && !regionRe.MatchString(region) {
			return nil, userErr(http.StatusBadRequest, "awsRegion %q is not an AWS region", region)
		}
		e.AWSRegion = region
	}
	if e.AWSRoleARN != "" && e.AWSRegion == "" {
		return nil, userErr(http.StatusBadRequest, "awsRegion is required together with awsRoleArn")
	}
	if err := s.store.UpdateEnvironment(ctx, e); err != nil {
		return nil, err
	}
	return s.store.GetEnvironment(ctx, tenantID, e.ID)
}

func (s *Service) DeleteEnvironment(ctx context.Context, tenantID, name string) error {
	e, err := s.Environment(ctx, tenantID, name)
	if err != nil {
		return err
	}
	return s.store.DeleteEnvironment(ctx, tenantID, e.ID)
}

// DeleteAllForTenant deletes all of a tenant's environments (for account deletion): it kicks the connectors on every connection, deletes the
// environments (connections, private addresses and service settings go with them),
// and finally clears the AWS role. Local connectors drop at once; those on other control tasks drop at their next heartbeat when the session rows are gone.
// A failure on one environment doesn't stop the rest; all errors are returned. Deleted ones leave the list, so a rerun only does what remains.
func (s *Service) DeleteAllForTenant(ctx context.Context, tenantID string) error {
	list, err := s.store.ListEnvironments(ctx, tenantID)
	if err != nil {
		return fmt.Errorf("list environments: %w", err)
	}
	var errs []error
	for _, e := range list {
		conns, err := s.store.ListConnections(ctx, e.ID)
		if err != nil {
			errs = append(errs, fmt.Errorf("list connections of %s: %w", e.Name, err))
			continue
		}
		for _, c := range conns {
			if s.relay != nil {
				s.relay.Disconnect(ctx, c.ID)
			}
		}
		if err := s.store.DeleteEnvironment(ctx, tenantID, e.ID); err != nil && !errors.Is(err, ErrNotFound) {
			errs = append(errs, fmt.Errorf("delete environment %s: %w", e.Name, err))
		}
	}
	if err := s.ClearAWS(ctx, tenantID); err != nil {
		errs = append(errs, fmt.Errorf("clear AWS role: %w", err))
	}
	return errors.Join(errs...)
}

// ---- boxes.EnvironmentSource ----

func (s *Service) Resolve(ctx context.Context, tenantID, name string) (string, string, error) {
	e, err := s.store.GetEnvironmentByName(ctx, tenantID, strings.TrimSpace(name))
	if errors.Is(err, ErrNotFound) {
		list, lerr := s.store.ListEnvironments(ctx, tenantID)
		if lerr != nil {
			return "", "", lerr
		}
		if len(list) == 0 {
			return "", "", userErr(http.StatusBadRequest, "environment %q not found: this account has no environments yet; the person creates one in the %s app (Environments)", name, brand.Name)
		}
		names := make([]string, 0, len(list))
		for _, x := range list {
			names = append(names, x.Name)
		}
		return "", "", userErr(http.StatusBadRequest, "environment %q not found; this account has: %s", name, strings.Join(names, ", "))
	}
	if err != nil {
		return "", "", err
	}
	return e.ID, e.ExternalBaseURL, nil
}

// AWSRole returns the AWS role and region the environment grants to boxes (boxes.EnvironmentSource).
func (s *Service) AWSRole(ctx context.Context, tenantID, environmentID string) (string, string, error) {
	e, err := s.store.GetEnvironment(ctx, tenantID, environmentID)
	if errors.Is(err, ErrNotFound) {
		return "", "", nil
	}
	if err != nil {
		return "", "", err
	}
	return e.AWSRoleARN, e.AWSRegion, nil
}

func (s *Service) ForClaim(ctx context.Context, tenantID, environmentID string) (map[string]map[string]string, []boxes.PrivateEndpoint, error) {
	e, err := s.store.GetEnvironment(ctx, tenantID, environmentID)
	if errors.Is(err, ErrNotFound) {
		return nil, nil, userErr(http.StatusConflict, "the environment this box was started with no longer exists")
	}
	if err != nil {
		return nil, nil, err
	}
	env, err := s.decryptAll(ctx, e.ID)
	if err != nil {
		return nil, nil, err
	}
	conns, err := s.store.ListConnections(ctx, e.ID)
	if err != nil {
		return nil, nil, err
	}
	seen := map[string]bool{}
	var eps []boxes.PrivateEndpoint
	for _, c := range conns {
		for _, ep := range c.Endpoints {
			k := tunnel.Target(ep.Host, ep.Port)
			if !seen[k] {
				seen[k] = true
				eps = append(eps, boxes.PrivateEndpoint{Host: ep.Host, Port: ep.Port})
			}
		}
	}
	return env, eps, nil
}

// Names returns all of a tenant's environment names (sorted); on error it returns none, since callers only use it for hints.
func (s *Service) Names(ctx context.Context, tenantID string) []string {
	list, err := s.store.ListEnvironments(ctx, tenantID)
	if err != nil {
		return nil
	}
	names := make([]string, 0, len(list))
	for _, e := range list {
		names = append(names, e.Name)
	}
	return names
}

func (s *Service) Name(ctx context.Context, tenantID, environmentID string) string {
	e, err := s.store.GetEnvironment(ctx, tenantID, environmentID)
	if err != nil {
		return ""
	}
	return e.Name
}

// ---- Connections ----

func newConnectorToken() string {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return connTokenPref + hex.EncodeToString(b)
}

// CreateConnection returns the connection and its token; the token appears only here, once.
func (s *Service) CreateConnection(ctx context.Context, tenantID, envName, name string) (*Connection, string, error) {
	e, err := s.Environment(ctx, tenantID, envName)
	if err != nil {
		return nil, "", err
	}
	name = strings.TrimSpace(name)
	if name == "" {
		name = "connector"
	}
	if len([]rune(name)) > 60 {
		return nil, "", userErr(http.StatusBadRequest, "connection name is longer than 60 characters")
	}
	token := newConnectorToken()
	c := &Connection{ID: boxes.NewID(), EnvironmentID: e.ID, TenantID: tenantID, Name: name, TokenPrefix: token[:len(connTokenPref)+6]}
	if err := s.store.CreateConnection(ctx, c, hashToken(token)); err != nil {
		if isUnique(err) {
			return nil, "", userErr(http.StatusConflict, "connection %q already exists in %s", name, envName)
		}
		return nil, "", err
	}
	c, err = s.store.GetConnection(ctx, tenantID, c.ID)
	return c, token, err
}

// connectionIn returns this connection in the environment; one outside the environment (or tenant) is treated as not found.
func (s *Service) connectionIn(ctx context.Context, tenantID, envName, id string) (*Connection, error) {
	e, err := s.Environment(ctx, tenantID, envName)
	if err != nil {
		return nil, err
	}
	c, err := s.store.GetConnection(ctx, tenantID, id)
	if err == nil && c.EnvironmentID != e.ID {
		err = ErrNotFound
	}
	return c, notFound("connection", err)
}

// RotateConnectionToken issues a new token; the old one stops working at once, and attached connectors need the new one to reconnect.
func (s *Service) RotateConnectionToken(ctx context.Context, tenantID, envName, id string) (string, error) {
	c, err := s.connectionIn(ctx, tenantID, envName, id)
	if err != nil {
		return "", err
	}
	token := newConnectorToken()
	if err := s.store.RotateConnectionToken(ctx, tenantID, c.ID, hashToken(token), token[:len(connTokenPref)+6]); err != nil {
		return "", notFound("connection", err)
	}
	if s.relay != nil {
		s.relay.Disconnect(ctx, c.ID)
	}
	return token, nil
}

func (s *Service) DeleteConnection(ctx context.Context, tenantID, envName, id string) error {
	c, err := s.connectionIn(ctx, tenantID, envName, id)
	if err != nil {
		return err
	}
	return notFound("connection", s.store.DeleteConnection(ctx, tenantID, c.ID))
}

// SetEndpoints replaces a connection's private address list. host is a hostname or IP; wildcards and URLs are rejected.
func (s *Service) SetEndpoints(ctx context.Context, tenantID, envName, id string, eps []Endpoint) (*Connection, error) {
	c, err := s.connectionIn(ctx, tenantID, envName, id)
	if err != nil {
		return nil, err
	}
	if len(eps) > maxEndpoints {
		return nil, userErr(http.StatusBadRequest, "at most %d endpoints per connection", maxEndpoints)
	}
	clean := make([]Endpoint, 0, len(eps))
	for _, ep := range eps {
		h := tunnel.NormalizeHost(ep.Host)
		if net.ParseIP(h) == nil && (!hostRe.MatchString(h) || len(h) > 253) {
			return nil, userErr(http.StatusBadRequest, "%q is not a host name or IP address", ep.Host)
		}
		if ep.Port < 1 || ep.Port > 65535 {
			return nil, userErr(http.StatusBadRequest, "port of %s must be 1-65535", ep.Host)
		}
		clean = append(clean, Endpoint{Host: h, Port: ep.Port})
	}
	if err := s.store.ReplaceEndpoints(ctx, c.ID, clean); err != nil {
		return nil, err
	}
	return s.store.GetConnection(ctx, tenantID, c.ID)
}

// ---- Service settings ----

func (s *Service) encrypt(vars map[string]string) ([]byte, []string, error) {
	raw, err := json.Marshal(vars)
	if err != nil {
		return nil, nil, err
	}
	ct, err := s.cipher.Encrypt(string(raw))
	return ct, sortedKeys(vars), err
}

func (s *Service) decrypt(x *ServiceSetting) (map[string]string, error) {
	plain, err := s.cipher.Decrypt(x.Ciphertext)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	return out, json.Unmarshal([]byte(plain), &out)
}

func (s *Service) decryptAll(ctx context.Context, environmentID string) (map[string]map[string]string, error) {
	list, err := s.store.ListServices(ctx, environmentID)
	if err != nil {
		return nil, err
	}
	out := make(map[string]map[string]string, len(list))
	for _, x := range list {
		vars, err := s.decrypt(x)
		if err != nil {
			return nil, fmt.Errorf("decrypt settings of %s: %w", x.Name, err)
		}
		out[x.Name] = vars
	}
	return out, nil
}

func validServiceName(name string) error {
	if !serviceNameRe.MatchString(name) {
		return userErr(http.StatusBadRequest, "service name %q: use letters, digits, dot, dash or underscore (1-64)", name)
	}
	return nil
}

// PutDotenv sets (or overwrites) a service's settings in this environment from an uploaded .env.
func (s *Service) PutDotenv(ctx context.Context, tenantID, envName, name, dotenv string) (*ServiceSetting, error) {
	if err := validServiceName(name); err != nil {
		return nil, err
	}
	e, err := s.Environment(ctx, tenantID, envName)
	if err != nil {
		return nil, err
	}
	vars, err := ParseDotenv(dotenv)
	if err != nil {
		return nil, userErr(http.StatusBadRequest, ".env: %v", err)
	}
	ct, keys, err := s.encrypt(vars)
	if err != nil {
		return nil, err
	}
	x := &ServiceSetting{EnvironmentID: e.ID, Name: name, Source: "dotenv", Keys: keys, Ciphertext: ct}
	if err := s.store.PutService(ctx, x); err != nil {
		return nil, err
	}
	return s.store.GetService(ctx, e.ID, name)
}

func (s *Service) ListServices(ctx context.Context, tenantID, envName string) ([]*ServiceSetting, error) {
	e, err := s.Environment(ctx, tenantID, envName)
	if err != nil {
		return nil, err
	}
	return s.store.ListServices(ctx, e.ID)
}

func (s *Service) DeleteService(ctx context.Context, tenantID, envName, name string) error {
	e, err := s.Environment(ctx, tenantID, envName)
	if err != nil {
		return err
	}
	return notFound("service "+name, s.store.DeleteService(ctx, e.ID, name))
}

// SuggestEndpoints finds private addresses in all of the environment's service settings, minus those already listed on connections.
func (s *Service) SuggestEndpoints(ctx context.Context, tenantID, envName string) ([]Endpoint, error) {
	e, err := s.Environment(ctx, tenantID, envName)
	if err != nil {
		return nil, err
	}
	all, err := s.decryptAll(ctx, e.ID)
	if err != nil {
		return nil, err
	}
	conns, err := s.store.ListConnections(ctx, e.ID)
	if err != nil {
		return nil, err
	}
	listed := map[string]bool{}
	for _, c := range conns {
		for _, ep := range c.Endpoints {
			listed[tunnel.Target(ep.Host, ep.Port)] = true
		}
	}
	out := []Endpoint{}
	for _, ep := range SuggestEndpoints(all) {
		if !listed[tunnel.Target(ep.Host, ep.Port)] {
			out = append(out, ep)
		}
	}
	return out, nil
}

// ---- AWS ----

func (s *Service) awsSetup(ctx context.Context, tenantID string) (*TenantAWS, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return nil, err
	}
	return s.store.EnsureTenantAWS(ctx, tenantID, "psbx-"+hex.EncodeToString(b))
}

// SetAWSRole records the customer's read-only role after one test sign-in; it isn't saved if that fails.
func (s *Service) SetAWSRole(ctx context.Context, tenantID, roleARN, region string) (*TenantAWS, error) {
	roleARN = strings.TrimSpace(roleARN)
	if !roleARNRe.MatchString(roleARN) {
		return nil, userErr(http.StatusBadRequest, "not an IAM role ARN: %q", roleARN)
	}
	t, err := s.awsSetup(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	if s.aws == nil {
		return nil, userErr(http.StatusServiceUnavailable, "AWS import is not available on this control plane")
	}
	acct, err := s.aws.Account(ctx, roleARN, t.ExternalID, regionOr(region))
	if err == nil {
		err = acct.Verify(ctx)
	}
	if err != nil {
		return nil, userErr(http.StatusBadRequest, "could not assume %s with external ID %s: %v", roleARN, t.ExternalID, err)
	}
	if err := s.store.SetTenantAWSRole(ctx, tenantID, roleARN, true); err != nil {
		return nil, err
	}
	return s.store.GetTenantAWS(ctx, tenantID)
}

func (s *Service) ClearAWS(ctx context.Context, tenantID string) error {
	err := s.store.SetTenantAWSRole(ctx, tenantID, "", false)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	return err
}

func regionOr(r string) string {
	if strings.TrimSpace(r) == "" {
		return "us-east-1"
	}
	return strings.TrimSpace(r)
}

func (s *Service) awsAccount(ctx context.Context, tenantID, region string) (AWSAccount, error) {
	t, err := s.store.GetTenantAWS(ctx, tenantID)
	if errors.Is(err, ErrNotFound) || (err == nil && t.RoleARN == "") {
		return nil, userErr(http.StatusBadRequest, "connect your AWS account first (Environments → AWS account)")
	}
	if err != nil {
		return nil, err
	}
	if s.aws == nil {
		return nil, userErr(http.StatusServiceUnavailable, "AWS import is not available on this control plane")
	}
	return s.aws.Account(ctx, t.RoleARN, t.ExternalID, regionOr(region))
}

func (s *Service) ListECSServices(ctx context.Context, tenantID, region string) ([]ECSService, error) {
	acct, err := s.awsAccount(ctx, tenantID, region)
	if err != nil {
		return nil, err
	}
	list, err := acct.ListECSServices(ctx)
	if err != nil {
		return nil, userErr(http.StatusBadGateway, "list ECS services in %s: %v", regionOr(region), err)
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].Cluster != list[j].Cluster {
			return list[i].Cluster < list[j].Cluster
		}
		return list[i].Service < list[j].Service
	})
	return list, nil
}

type ImportRequest struct {
	Region    string `json:"region"`
	Cluster   string `json:"cluster"`
	Service   string `json:"service"`
	Container string `json:"container"`
	Name      string `json:"name"`
}

// ImportECS reads the current task definition of the customer's ECS service and stores that container's settings as this environment's service settings.
func (s *Service) ImportECS(ctx context.Context, tenantID, envName string, req ImportRequest) (*ServiceSetting, error) {
	e, err := s.Environment(ctx, tenantID, envName)
	if err != nil {
		return nil, err
	}
	if req.Cluster == "" || req.Service == "" {
		return nil, userErr(http.StatusBadRequest, "cluster and service are required")
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		name = req.Service
	}
	if err := validServiceName(name); err != nil {
		return nil, err
	}
	acct, err := s.awsAccount(ctx, tenantID, req.Region)
	if err != nil {
		return nil, err
	}
	td, err := acct.TaskDefinition(ctx, req.Cluster, req.Service)
	if err != nil {
		return nil, userErr(http.StatusBadGateway, "read ECS service %s/%s: %v", req.Cluster, req.Service, err)
	}
	c, err := pickContainer(td, req.Container)
	if err != nil {
		return nil, err
	}
	vars, skipped, err := ResolveContainer(ctx, acct, c)
	if err != nil {
		return nil, userErr(http.StatusBadGateway, "%v", err)
	}
	ct, keys, err := s.encrypt(vars)
	if err != nil {
		return nil, err
	}
	x := &ServiceSetting{EnvironmentID: e.ID, Name: name, Source: "aws-ecs", Keys: keys, Ciphertext: ct,
		SourceRef: SourceRef{Region: regionOr(req.Region), Cluster: req.Cluster, Service: req.Service, Container: c.Name, TaskDefinition: td.ARN, Image: c.Image, Skipped: skipped}}
	if err := s.store.PutService(ctx, x); err != nil {
		return nil, err
	}
	return s.store.GetService(ctx, e.ID, name)
}

// Resync rereads the source of the last import (used after a new task definition revision).
func (s *Service) Resync(ctx context.Context, tenantID, envName, name string) (*ServiceSetting, error) {
	e, err := s.Environment(ctx, tenantID, envName)
	if err != nil {
		return nil, err
	}
	x, err := s.store.GetService(ctx, e.ID, name)
	if err != nil {
		return nil, notFound("service "+name, err)
	}
	if x.Source != "aws-ecs" {
		return nil, userErr(http.StatusBadRequest, "%s came from an uploaded .env; upload it again to change it", name)
	}
	return s.ImportECS(ctx, tenantID, envName, ImportRequest{Region: x.SourceRef.Region, Cluster: x.SourceRef.Cluster, Service: x.SourceRef.Service, Container: x.SourceRef.Container, Name: name})
}

func pickContainer(td *TaskDefinition, want string) (ContainerDef, error) {
	if want != "" {
		for _, c := range td.Containers {
			if c.Name == want {
				return c, nil
			}
		}
		return ContainerDef{}, userErr(http.StatusBadRequest, "container %q is not in %s", want, td.ARN)
	}
	var essential []ContainerDef
	for _, c := range td.Containers {
		if c.Essential {
			essential = append(essential, c)
		}
	}
	switch {
	case len(td.Containers) == 1:
		return td.Containers[0], nil
	case len(essential) == 1:
		return essential[0], nil
	}
	var names []string
	for _, c := range td.Containers {
		names = append(names, c.Name)
	}
	return ContainerDef{}, userErr(http.StatusBadRequest, "%s has several containers (%s); pick one", td.ARN, strings.Join(names, ", "))
}

// ---- Overall view for the UI and agents ----

type ConnectionView struct {
	ID               string     `json:"id"`
	Name             string     `json:"name"`
	TokenPrefix      string     `json:"tokenPrefix"`
	Online           bool       `json:"online"`
	Sessions         int        `json:"sessions"`
	LastSeenAt       *time.Time `json:"lastSeenAt,omitempty"`
	ConnectorVersion string     `json:"connectorVersion,omitempty"`
	// RTTMs is the round trip in ms from ParallelPreview to this connector (measured at heartbeats, smallest across attached sessions); absent when
	// disconnected or not yet measured.
	RTTMs     *int       `json:"rttMs,omitempty"`
	Endpoints []Endpoint `json:"endpoints"`
}

type ServiceView struct {
	Name      string    `json:"name"`
	Source    string    `json:"source"`
	SourceRef SourceRef `json:"sourceRef"`
	Keys      []string  `json:"keys"`
	SyncedAt  time.Time `json:"syncedAt"`
	// Notable is the settings worth reading first: connections, modes, permissions (notable.go); NotableMore counts those past the cap.
	Notable     []NotableSetting `json:"notable,omitempty"`
	NotableMore int              `json:"notableMore,omitempty"`
}

type EnvironmentView struct {
	ID              string `json:"id"`
	Name            string `json:"name"`
	ExternalBaseURL string `json:"externalBaseUrl"`
	AWSRoleARN      string `json:"awsRoleArn"`
	AWSRegion       string `json:"awsRegion"`
	AWSSubject      string `json:"awsSubject"`
	OIDCIssuer      string `json:"oidcIssuer"`
	// AWSBoxRoleTemplateURL is the CloudFormation template for the role boxes use; QuickCreate is the one-click create link with parameters filled in.
	AWSBoxRoleTemplateURL    string           `json:"awsBoxRoleTemplateUrl,omitempty"`
	AWSBoxRoleQuickCreateURL string           `json:"awsBoxRoleQuickCreateUrl,omitempty"`
	Connections              []ConnectionView `json:"connections"`
	Services                 []ServiceView    `json:"services"`
	CreatedAt                time.Time        `json:"createdAt"`
}

func (s *Service) View(ctx context.Context, e *Environment) (*EnvironmentView, error) {
	subject := "tenant:" + e.TenantID + ":env:" + e.Name
	v := &EnvironmentView{ID: e.ID, Name: e.Name, ExternalBaseURL: e.ExternalBaseURL, AWSRoleARN: e.AWSRoleARN, AWSRegion: e.AWSRegion,
		AWSSubject: subject, OIDCIssuer: s.cfg.OIDCIssuer, AWSBoxRoleTemplateURL: s.cfg.AWSBoxRoleTemplateURL,
		AWSBoxRoleQuickCreateURL: boxRoleQuickCreateURL(s.cfg.AWSBoxRoleTemplateURL, subject, e.Name), CreatedAt: e.CreatedAt,
		Connections: []ConnectionView{}, Services: []ServiceView{}}
	conns, err := s.store.ListConnections(ctx, e.ID)
	if err != nil {
		return nil, err
	}
	for _, c := range conns {
		online, n := false, 0
		var rtt *int
		if s.relay != nil {
			online, n, rtt = s.relay.Status(ctx, c.ID)
		}
		v.Connections = append(v.Connections, ConnectionView{ID: c.ID, Name: c.Name, TokenPrefix: c.TokenPrefix, Online: online, Sessions: n,
			LastSeenAt: c.LastSeenAt, ConnectorVersion: c.ConnectorVersion, RTTMs: rtt, Endpoints: c.Endpoints})
	}
	svcs, err := s.store.ListServices(ctx, e.ID)
	if err != nil {
		return nil, err
	}
	hosts := environmentHosts(conns, e.ExternalBaseURL)
	for _, x := range svcs {
		sv := ServiceView{Name: x.Name, Source: x.Source, SourceRef: x.SourceRef, Keys: x.Keys, SyncedAt: x.SyncedAt, Notable: []NotableSetting{}}
		// If decryption fails, only notable is missing; the environment is still shown.
		if s.cipher == nil {
			// No key (tests and tools that only check connection status): skip
		} else if vars, err := s.decrypt(x); err != nil {
			log.Printf("[envs] decrypt settings of %s/%s for notable: %v", e.Name, x.Name, err)
		} else {
			sv.Notable, sv.NotableMore = NotableSettings(vars, hosts)
		}
		v.Services = append(v.Services, sv)
	}
	return v, nil
}

func (s *Service) Views(ctx context.Context, tenantID string) ([]*EnvironmentView, error) {
	list, err := s.store.ListEnvironments(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	out := make([]*EnvironmentView, 0, len(list))
	for _, e := range list {
		v, err := s.View(ctx, e)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, nil
}

// RunCommand is the docker run the customer pastes from the screen (the token is present only on create or rotate). The API the connector
// connects to (PSBX_URL) is always written out
// rather than relying on the image default: the image ships separately, and its default may not match this control's URL.
func (s *Service) RunCommand(token string) string {
	cmd := "docker run -d --name parallelsandbox-connector --restart=always -e PSBX_CONNECTOR_TOKEN=" + token
	if s.cfg.APIURL != "" {
		cmd += " -e PSBX_URL=" + s.cfg.APIURL
	}
	return cmd + " " + s.cfg.ConnectorImage
}

// boxRoleQuickCreateURL is the link behind the app's "Create with CloudFormation" button: parameters are prefilled, the customer only picks permissions.
func boxRoleQuickCreateURL(templateURL, subject, envName string) string {
	if templateURL == "" {
		return ""
	}
	q := url.Values{}
	q.Set("templateURL", templateURL)
	q.Set("stackName", "ParallelSandboxBox-"+envName)
	q.Set("param_Subject", subject)
	q.Set("param_RoleName", "ParallelSandboxBox-"+envName)
	return "https://console.aws.amazon.com/cloudformation/home#/stacks/quickcreate?" + q.Encode()
}

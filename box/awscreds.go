package box

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// awscreds.go — the AWS credentials endpoint inside a box. When the environment has a role, boxd listens
// on 169.254.170.2:51679 (the ECS address, which every AWS SDK recognizes); programs and containers in the
// box point AWS_CONTAINER_CREDENTIALS_FULL_URI at it, and the SDK fetches credentials and refreshes them
// itself when they expire.
//
// Where the credentials come from: boxd asks control for a short-lived identity token (OIDC), then calls
// STS AssumeRoleWithWebIdentity itself to exchange it for temporary credentials of the customer's role.
// The credentials never pass through control, and the box holds no long-term keys.

const (
	awsCredsIP   = "169.254.170.2"
	awsCredsPort = 51679
	// Renew early: the AWS SDK also renews early; 5 minutes leaves room for retries.
	awsCredsRenewBefore = 5 * time.Minute
)

// AWSRole is the role the environment grants to the box.
type AWSRole struct {
	RoleARN string `json:"roleArn"`
	Region  string `json:"region"`
}

// AWSIdentity is the identity token signed by control.
type AWSIdentity struct {
	RoleARN   string    `json:"roleArn"`
	Region    string    `json:"region"`
	Subject   string    `json:"subject"`
	Token     string    `json:"token"`
	ExpiresAt time.Time `json:"expiresAt"`
}

// IdentitySource asks control for an identity token; box.go wires it to ControlClient.AWSIdentity.
type IdentitySource func(ctx context.Context) (*AWSIdentity, error)

type awsCredentials struct {
	AccessKeyID     string    `json:"AccessKeyId"`
	SecretAccessKey string    `json:"SecretAccessKey"`
	Token           string    `json:"Token"`
	Expiration      time.Time `json:"Expiration"`
}

type AWSCreds struct {
	ops      NetOps
	identity IdentitySource
	boxID    string
	http     *http.Client
	now      func() time.Time
	// ip, port and stsEndpoint are replaced only by tests (tests can't bind 169.254.170.2 or call the real STS).
	ip          string
	port        int
	stsEndpoint func(region string) string

	mu      sync.Mutex
	addr    string
	path    string
	ln      net.Listener
	srv     *http.Server
	served  chan struct{}
	bound   bool
	role    AWSRole
	current *awsCredentials
}

func NewAWSCreds(ops NetOps, identity IdentitySource, boxID string) *AWSCreds {
	return &AWSCreds{
		ops: ops, identity: identity, boxID: boxID,
		http: &http.Client{Timeout: 20 * time.Second},
		now:  time.Now,
		ip:   awsCredsIP, port: awsCredsPort,
		stsEndpoint: func(region string) string {
			if region == "" {
				return "https://sts.amazonaws.com/"
			}
			return "https://sts." + region + ".amazonaws.com/"
		},
	}
}

// Start binds the address and opens the endpoint. It returns the URL for AWS_CONTAINER_CREDENTIALS_FULL_URI.
func (a *AWSCreds) Start(role AWSRole) (string, error) {
	if a == nil || role.RoleARN == "" {
		return "", nil
	}
	secret := make([]byte, 16)
	if _, err := rand.Read(secret); err != nil {
		return "", err
	}
	if err := a.ops.AddAddr(a.ip); err != nil {
		return "", fmt.Errorf("bind %s: %w", a.ip, err)
	}
	ln, err := net.Listen("tcp", net.JoinHostPort(a.ip, strconv.Itoa(a.port)))
	if err != nil {
		_ = a.ops.DelAddr(a.ip)
		return "", fmt.Errorf("listen on %s:%d: %w", a.ip, a.port, err)
	}
	addr := ln.Addr().String()
	path := "/" + hex.EncodeToString(secret)
	mux := http.NewServeMux()
	mux.HandleFunc(path, a.serve)
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	served := make(chan struct{})
	a.mu.Lock()
	a.addr, a.path, a.ln, a.srv, a.served, a.bound, a.role, a.current = addr, path, ln, srv, served, true, role, nil
	a.mu.Unlock()
	go func() {
		_ = srv.Serve(ln)
		close(served)
	}()
	log.Printf("[boxd] AWS credentials endpoint: %s (role %s, region %s)", uriOf(addr, path), role.RoleARN, role.Region)
	return uriOf(addr, path), nil
}

func uriOf(addr, path string) string { return "http://" + addr + path }

// URI is the current credentials URL, or "" when the endpoint is not open.
func (a *AWSCreds) URI() string {
	if a == nil {
		return ""
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.path == "" {
		return ""
	}
	return uriOf(a.addr, a.path)
}

// Region is the environment's region (written into env vars for programs that don't set one).
func (a *AWSCreds) Region() string {
	if a == nil {
		return ""
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.role.Region
}

func (a *AWSCreds) Stop() {
	if a == nil {
		return
	}
	a.mu.Lock()
	srv, ln, served, bound, ip := a.srv, a.ln, a.served, a.bound, a.ip
	a.srv, a.ln, a.served, a.path, a.addr, a.current, a.bound = nil, nil, nil, "", "", nil, false
	a.mu.Unlock()
	if srv != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
		_ = ln.Close()
		select {
		case <-served:
		case <-time.After(2 * time.Second):
		}
	}
	if bound {
		if err := a.ops.DelAddr(ip); err != nil {
			log.Printf("[boxd] remove %s: %v", ip, err)
		}
	}
}

func (a *AWSCreds) serve(w http.ResponseWriter, r *http.Request) {
	creds, err := a.credentials(r.Context())
	if err != nil {
		log.Printf("[boxd] get AWS credentials: %v", err)
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(creds)
}

// credentials returns unexpired credentials, fetching new ones when they are about to expire or missing.
func (a *AWSCreds) credentials(ctx context.Context) (*awsCredentials, error) {
	a.mu.Lock()
	cur, role := a.current, a.role
	a.mu.Unlock()
	if cur != nil && cur.Expiration.Sub(a.now()) > awsCredsRenewBefore {
		return cur, nil
	}
	if role.RoleARN == "" {
		return nil, errors.New("this box has no AWS role")
	}
	id, err := a.identity(ctx)
	if err != nil {
		return nil, fmt.Errorf("get an identity token from control: %w", err)
	}
	creds, err := a.assumeRole(ctx, id)
	if err != nil {
		return nil, err
	}
	a.mu.Lock()
	a.current = creds
	a.mu.Unlock()
	return creds, nil
}

type assumeRoleResponse struct {
	XMLName xml.Name `xml:"AssumeRoleWithWebIdentityResponse"`
	Result  struct {
		Credentials struct {
			AccessKeyID     string    `xml:"AccessKeyId"`
			SecretAccessKey string    `xml:"SecretAccessKey"`
			SessionToken    string    `xml:"SessionToken"`
			Expiration      time.Time `xml:"Expiration"`
		} `xml:"Credentials"`
	} `xml:"AssumeRoleWithWebIdentityResult"`
}

// assumeRole calls STS. AssumeRoleWithWebIdentity needs no request signing, so no AWS SDK is needed.
func (a *AWSCreds) assumeRole(ctx context.Context, id *AWSIdentity) (*awsCredentials, error) {
	region := id.Region
	if region == "" {
		region = a.Region()
	}
	form := url.Values{
		"Action":           {"AssumeRoleWithWebIdentity"},
		"Version":          {"2011-06-15"},
		"RoleArn":          {id.RoleARN},
		"RoleSessionName":  {"psbx-" + a.boxID},
		"WebIdentityToken": {id.Token},
		"DurationSeconds":  {"3600"},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.stsEndpoint(region), strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/xml")
	resp, err := a.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("call STS: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("STS answered HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var parsed assumeRoleResponse
	if err := xml.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("read the STS response: %w", err)
	}
	c := parsed.Result.Credentials
	if c.AccessKeyID == "" || c.SecretAccessKey == "" {
		return nil, errors.New("the STS response has no credentials")
	}
	return &awsCredentials{AccessKeyID: c.AccessKeyID, SecretAccessKey: c.SecretAccessKey, Token: c.SessionToken, Expiration: c.Expiration}, nil
}

// withAWSCredsEnv adds the credentials endpoint to every service's settings; variables a service already sets are left alone (it runs as configured on dev).
func withAWSCredsEnv(env map[string]map[string]string, uri, region string) map[string]map[string]string {
	if uri == "" {
		return env
	}
	out := make(map[string]map[string]string, len(env))
	for name, vars := range env {
		merged := make(map[string]string, len(vars)+3)
		for k, v := range vars {
			merged[k] = v
		}
		merged["AWS_CONTAINER_CREDENTIALS_FULL_URI"] = uri
		if region != "" {
			if _, ok := merged["AWS_REGION"]; !ok {
				merged["AWS_REGION"] = region
			}
			if _, ok := merged["AWS_DEFAULT_REGION"]; !ok {
				merged["AWS_DEFAULT_REGION"] = region
			}
		}
		out[name] = merged
	}
	return out
}

package box

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

// Credentials endpoint: exchanges control's identity token at STS for temporary credentials, renews only near
// expiry, and serves the ECS format the SDK reads.
func TestAWSCredsServesAndCaches(t *testing.T) {
	var minted, assumed int
	sts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Error(err)
		}
		if got := r.Form.Get("Action"); got != "AssumeRoleWithWebIdentity" {
			t.Errorf("Action=%q", got)
		}
		if got := r.Form.Get("RoleArn"); got != "arn:aws:iam::123456789012:role/psbx-box" {
			t.Errorf("RoleArn=%q", got)
		}
		if got := r.Form.Get("WebIdentityToken"); got != "token-1" {
			t.Errorf("WebIdentityToken=%q", got)
		}
		if got := r.Form.Get("RoleSessionName"); got != "psbx-b1" {
			t.Errorf("RoleSessionName=%q", got)
		}
		assumed++
		w.Header().Set("Content-Type", "text/xml")
		_, _ = w.Write([]byte(`<AssumeRoleWithWebIdentityResponse><AssumeRoleWithWebIdentityResult><Credentials>
			<AccessKeyId>AKIA1</AccessKeyId><SecretAccessKey>secret1</SecretAccessKey>
			<SessionToken>session1</SessionToken><Expiration>2026-09-23T01:00:00Z</Expiration>
		</Credentials></AssumeRoleWithWebIdentityResult></AssumeRoleWithWebIdentityResponse>`))
	}))
	defer sts.Close()

	ops := &fakeNetOps{}
	a := NewAWSCreds(ops, func(ctx context.Context) (*AWSIdentity, error) {
		minted++
		return &AWSIdentity{RoleARN: "arn:aws:iam::123456789012:role/psbx-box", Region: "ap-northeast-1", Token: "token-1"}, nil
	}, "b1")
	a.ip, a.port = "127.0.0.1", 0
	a.stsEndpoint = func(region string) string {
		if region != "ap-northeast-1" {
			t.Errorf("region=%q", region)
		}
		return sts.URL + "/"
	}
	a.now = func() time.Time { return time.Date(2026, 9, 23, 0, 0, 0, 0, time.UTC) }

	uri, err := a.Start(AWSRole{RoleARN: "arn:aws:iam::123456789012:role/psbx-box", Region: "ap-northeast-1"})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Stop()
	if !strings.HasPrefix(uri, "http://127.0.0.1:") || a.URI() != uri {
		t.Fatalf("uri=%q URI()=%q", uri, a.URI())
	}
	if len(ops.added) != 1 || ops.added[0] != "127.0.0.1" {
		t.Fatalf("bound addresses: %v", ops.added)
	}

	var got awsCredentials
	for i := 0; i < 2; i++ {
		resp, err := http.Get(uri)
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != 200 {
			t.Fatalf("HTTP %d", resp.StatusCode)
		}
		if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
	}
	if got.AccessKeyID != "AKIA1" || got.SecretAccessKey != "secret1" || got.Token != "session1" {
		t.Fatalf("credentials: %+v", got)
	}
	if !got.Expiration.Equal(time.Date(2026, 9, 23, 1, 0, 0, 0, time.UTC)) {
		t.Fatalf("expiration: %v", got.Expiration)
	}
	if assumed != 1 || minted != 1 {
		t.Fatalf("unexpired credentials should come from the cache: assumed=%d minted=%d", assumed, minted)
	}

	// Renew when less than 5 minutes remain.
	a.now = func() time.Time { return time.Date(2026, 9, 23, 0, 57, 0, 0, time.UTC) }
	resp, err := http.Get(uri)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if assumed != 2 || minted != 2 {
		t.Fatalf("credentials near expiry should be renewed: assumed=%d minted=%d", assumed, minted)
	}

	// Stopping must clean up fully.
	a.Stop()
	if a.URI() != "" || len(ops.del) != 1 {
		t.Fatalf("after Stop URI=%q del=%v", a.URI(), ops.del)
	}
}

// When control can't provide an identity token, answer 502 and pass the error through as-is.
func TestAWSCredsIdentityError(t *testing.T) {
	ops := &fakeNetOps{}
	a := NewAWSCreds(ops, func(ctx context.Context) (*AWSIdentity, error) {
		return nil, errors.New("control aws-identity: HTTP 404: this box has no AWS role")
	}, "b1")
	a.ip, a.port = "127.0.0.1", 0
	uri, err := a.Start(AWSRole{RoleARN: "arn:aws:iam::123456789012:role/psbx-box", Region: "ap-northeast-1"})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Stop()
	resp, err := http.Get(uri)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("HTTP %d", resp.StatusCode)
	}
}

// A service's own AWS_REGION is not overwritten; the credentials endpoint is always added.
func TestWithAWSCredsEnv(t *testing.T) {
	in := map[string]map[string]string{
		"api":    {"AWS_REGION": "us-east-1", "X": "1"},
		"worker": {},
	}
	out := withAWSCredsEnv(in, "http://169.254.170.2:51679/abc", "ap-northeast-1")
	if out["api"]["AWS_REGION"] != "us-east-1" || out["api"]["X"] != "1" {
		t.Fatalf("api: %+v", out["api"])
	}
	if out["api"]["AWS_CONTAINER_CREDENTIALS_FULL_URI"] != "http://169.254.170.2:51679/abc" {
		t.Fatalf("api: %+v", out["api"])
	}
	if out["worker"]["AWS_REGION"] != "ap-northeast-1" || out["worker"]["AWS_DEFAULT_REGION"] != "ap-northeast-1" {
		t.Fatalf("worker: %+v", out["worker"])
	}
	if in["api"]["AWS_CONTAINER_CREDENTIALS_FULL_URI"] != "" {
		t.Fatal("must not modify the input map")
	}
	if same := withAWSCredsEnv(in, "", ""); len(same) != len(in) {
		t.Fatal("with no role, env should be returned as-is")
	}
	if _, err := url.Parse(out["api"]["AWS_CONTAINER_CREDENTIALS_FULL_URI"]); err != nil {
		t.Fatal(err)
	}
}

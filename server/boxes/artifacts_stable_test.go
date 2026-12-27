package boxes

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

type recordingPresigner struct{ at time.Time }

func (p *recordingPresigner) PresignHTTP(_ context.Context, _ aws.Credentials, _ *http.Request, _, _, _ string, signingTime time.Time, _ ...func(*v4.SignerOptions)) (string, http.Header, error) {
	p.at = signingTime
	return "", nil, nil
}

func TestWindowedPresignerSignsAtWindowStart(t *testing.T) {
	inner := &recordingPresigner{}
	p := windowedPresigner{inner: inner}
	at := time.Date(2026, 9, 23, 0, 17, 42, 0, time.UTC)
	if _, _, err := p.PresignHTTP(context.Background(), aws.Credentials{}, nil, "", "s3", "ap-northeast-1", at); err != nil {
		t.Fatal(err)
	}
	if want := time.Date(2026, 9, 23, 0, 10, 0, 0, time.UTC); !inner.at.Equal(want) {
		t.Fatalf("signed at %v, want %v", inner.at, want)
	}
}

func TestPresignGetStableSameURLWithinWindow(t *testing.T) {
	client := s3.New(s3.Options{
		Region: "ap-northeast-1",
		Credentials: aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
			return aws.Credentials{AccessKeyID: "AKIDEXAMPLE", SecretAccessKey: "secret"}, nil
		}),
	})
	a := NewS3Artifacts(client, "parallelsandbox-artifacts-test")
	key := "tenants/tn_1/boxes/bx_1/messages/20260923T001742-image-1.jpg"
	first, err := a.PresignGetStable(context.Background(), key, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	second, err := a.PresignGetStable(context.Background(), key, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if first != second {
		t.Fatalf("urls differ:\n%s\n%s", first, second)
	}
	u, err := url.Parse(first)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	if got := q.Get("X-Amz-Expires"); got != "4200" {
		t.Fatalf("X-Amz-Expires = %s, want 4200 (ttl + window)", got)
	}
	signed, err := time.Parse("20060102T150405Z", q.Get("X-Amz-Date"))
	if err != nil {
		t.Fatal(err)
	}
	if !signed.Equal(signed.Truncate(stableSignWindow)) || time.Since(signed) >= stableSignWindow {
		t.Fatalf("X-Amz-Date %s is not the start of the current window", q.Get("X-Amz-Date"))
	}
}

// When the temporary signing credentials won't outlast the URL: fetch new ones before signing; if those fall short
// too, the returned expiry is when the credentials expire, and new credentials aren't requested on every signature
// within a minute.
func TestPresignGetUntilFollowsCredentialExpiry(t *testing.T) {
	ctx := context.Background()
	calls := 0
	lifetimes := []time.Duration{10 * time.Minute, 6 * time.Hour}
	provider := aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
		life := lifetimes[min(calls, len(lifetimes)-1)]
		calls++
		return aws.Credentials{AccessKeyID: fmt.Sprintf("ASIATEST%d", calls), SecretAccessKey: "secret", SessionToken: "token",
			CanExpire: true, Expires: time.Now().Add(life)}, nil
	})
	a := NewS3Artifacts(s3.New(s3.Options{Region: "ap-northeast-1", Credentials: aws.NewCredentialsCache(provider)}), "bucket")
	got, until, err := a.PresignGetUntil(ctx, "transfer/tn/bx/x.png", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if calls != 2 || !strings.Contains(got, "ASIATEST2") {
		t.Fatalf("credentials expiring in 10 minutes must be replaced before signing an hour-long URL: calls=%d url=%s", calls, got)
	}
	if d := time.Until(until); d < 59*time.Minute || d > time.Hour {
		t.Fatalf("fresh credentials last 6h, so the URL lasts the full hour: %v", d)
	}

	calls = 0
	lifetimes = []time.Duration{10 * time.Minute}
	a = NewS3Artifacts(s3.New(s3.Options{Region: "ap-northeast-1", Credentials: aws.NewCredentialsCache(provider)}), "bucket")
	if _, until, err = a.PresignGetUntil(ctx, "transfer/tn/bx/x.png", time.Hour); err != nil {
		t.Fatal(err)
	}
	if d := time.Until(until); d > 10*time.Minute || d < 9*time.Minute {
		t.Fatalf("expiresAt must be when the signing credentials expire: %v", d)
	}
	before := calls
	if _, _, err = a.PresignGetUntil(ctx, "transfer/tn/bx/y.png", time.Hour); err != nil {
		t.Fatal(err)
	}
	if calls != before {
		t.Fatalf("no new credentials within a minute of the last refresh: %d calls, was %d", calls, before)
	}
}

// Issuing an upload URL under tenants/<account>/ notes that the account's storage may change until the URL expires
// (usage remeasures by it); other prefixes don't count as storage and aren't reported.
func TestPresignPutReportsTenantStorageChange(t *testing.T) {
	client := s3.New(s3.Options{
		Region: "ap-northeast-1",
		Credentials: aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
			return aws.Credentials{AccessKeyID: "AKIDEXAMPLE", SecretAccessKey: "secret"}, nil
		}),
	})
	a := NewS3Artifacts(client, "parallelsandbox-artifacts-dev")
	var got []string
	a.OnTenantChange(func(_ context.Context, tenantID string, within time.Duration) {
		got = append(got, fmt.Sprintf("%s %s", tenantID, within))
	})
	for _, key := range []string{"tenants/t1/boxes/b1/shot/20261214T000000-a.png", "transfer/t1/b1/x", "frozen/b1/20261214T000000Z/data.ext4"} {
		if _, err := a.PresignPut(context.Background(), key, time.Hour); err != nil {
			t.Fatal(err)
		}
	}
	if len(got) != 1 || got[0] != "t1 1h0m0s" {
		t.Fatalf("only the tenants/ upload is reported, with its URL lifetime: %v", got)
	}
}

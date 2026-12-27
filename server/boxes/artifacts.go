package boxes

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
)

// artifacts.go — artifacts (screenshots, recordings) live in the S3 bucket parallelsandbox-artifacts-<stage>,
// always keyed tenants/<tenant>/boxes/<box>/<kind>/<time>-<name>; stored bytes are metered by summing the
// tenants/<tenant>/ prefix. Files sandbox_get hands from a box to the AI aren't artifacts but temporary:
// they go under transfer/<tenant>/… (TransferKey), don't count as storage, and the bucket deletes them after a day.
// Boxes upload only through presigned PUT URLs; Content-Type isn't signed, the box sends its own.

type Artifacts interface {
	PresignPut(ctx context.Context, key string, ttl time.Duration) (string, error)
	PresignGet(ctx context.Context, key string, ttl time.Duration) (string, error)
	// PresignGetStable returns the same URL for the same key within one time window, valid for at least ttl,
	// so the browser can reuse images it already downloaded when the app refetches the list every few seconds.
	PresignGetStable(ctx context.Context, key string, ttl time.Duration) (string, error)
	Put(ctx context.Context, key, contentType string, body []byte) error
	Get(ctx context.Context, key string) ([]byte, error)
	Delete(ctx context.Context, key string) error
	SizeUnder(ctx context.Context, prefix string) (int64, error)
	// DeleteUnder deletes every object under prefix and returns how many and how many bytes (the storage deletion
	// API reports these to the person).
	DeleteUnder(ctx context.Context, prefix string) (int, int64, error)
}

func ArtifactKey(tenantID, boxID, kind, name string) string {
	name = strings.NewReplacer("/", "_", "\\", "_", " ", "_").Replace(name)
	return fmt.Sprintf("tenants/%s/boxes/%s/%s/%s-%s", tenantID, boxID, kind, time.Now().UTC().Format("20060102T150405"), name)
}

func TenantPrefix(tenantID string) string {
	return "tenants/" + tenantID + "/"
}

// TransferKey is the key of one file sandbox_get hands from a box to the AI: once the AI downloads it through the
// one-hour URL it is useless, so it isn't kept long or counted as storage. It lives outside tenants/ (usage sums
// storage under tenants/<t>/), and the bucket lifecycle rule expire-transfer-1d deletes it after a day. Every call
// gets a unique key: two same-named files in the same second (a/index.html and b/index.html in paths, or the same
// file fetched twice) would otherwise overwrite each other and the first URL would download the second file.
func TransferKey(tenantID, boxID, name string) string {
	name = strings.NewReplacer("/", "_", "\\", "_", " ", "_").Replace(name)
	return fmt.Sprintf("%s%s/%s-%s-%s", TransferPrefix(tenantID), boxID, time.Now().UTC().Format("20060102T150405"), NewID(), name)
}

// TransferPrefix is the tenant's prefix for temporary transfer files (deleted with the account).
func TransferPrefix(tenantID string) string {
	return "transfer/" + tenantID + "/"
}

// MessagePrefix is the tenant's prefix for message image attachments (messageImageKey in messages.go).
func MessagePrefix(tenantID string) string {
	return "messages/" + tenantID + "/"
}

type S3Artifacts struct {
	bucket  string
	client  *s3.Client
	presign *s3.PresignClient
	stable  *s3.PresignClient

	refreshMu   sync.Mutex
	refreshedAt time.Time

	// tenantChanged is called when something under tenants/<account>/ is written, deleted (within 0) or an upload URL
	// is issued (within is the URL's lifetime); usage uses it to remeasure only accounts that changed
	tenantChanged func(ctx context.Context, tenantID string, within time.Duration)
}

// OnTenantChange sets the function called when something under tenants/<account>/ changes (write, delete, upload
// URL issued): usage.Meter.StorageChanged.
func (a *S3Artifacts) OnTenantChange(f func(ctx context.Context, tenantID string, within time.Duration)) {
	a.tenantChanged = f
}

// touch notes that the storage of the account owning key may change from now until within; keys outside
// tenants/<account>/ don't count as storage.
func (a *S3Artifacts) touch(ctx context.Context, key string, within time.Duration) {
	if a.tenantChanged == nil {
		return
	}
	rest, ok := strings.CutPrefix(key, "tenants/")
	if !ok {
		return
	}
	if tenant, _, ok := strings.Cut(rest, "/"); ok && tenant != "" {
		a.tenantChanged(ctx, tenant, within)
	}
}

// stableSignWindow — PresignGetStable truncates the signing time to the start of this window, so URLs signed within
// one window are identical.
const stableSignWindow = 10 * time.Minute

func NewS3Artifacts(client *s3.Client, bucket string) *S3Artifacts {
	stable := s3.NewPresignClient(client, func(o *s3.PresignOptions) {
		o.Presigner = windowedPresigner{inner: v4.NewSigner(func(so *v4.SignerOptions) { so.DisableURIPathEscaping = true })}
	})
	return &S3Artifacts{bucket: bucket, client: client, presign: s3.NewPresignClient(client), stable: stable}
}

type windowedPresigner struct {
	inner s3.HTTPPresignerV4
}

func (p windowedPresigner) PresignHTTP(ctx context.Context, credentials aws.Credentials, r *http.Request, payloadHash, service, region string, signingTime time.Time, optFns ...func(*v4.SignerOptions)) (string, http.Header, error) {
	return p.inner.PresignHTTP(ctx, credentials, r, payloadHash, service, region, signingTime.UTC().Truncate(stableSignWindow), optFns...)
}

func (a *S3Artifacts) PresignPut(ctx context.Context, key string, ttl time.Duration) (string, error) {
	req, err := a.presign.PresignPutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(a.bucket), Key: aws.String(key)}, s3.WithPresignExpires(ttl))
	if err != nil {
		return "", err
	}
	a.touch(ctx, key, ttl)
	return req.URL, nil
}

func (a *S3Artifacts) PresignGet(ctx context.Context, key string, ttl time.Duration) (string, error) {
	url, _, err := a.PresignGetUntil(ctx, key, ttl)
	return url, err
}

// PresignGetUntil is PresignGet that also returns when the URL actually stops working: it is signed with the control
// task role's temporary credentials, and if they expire before ttl the URL dies with them (S3 returns 403), so the
// earlier of the two is returned.
func (a *S3Artifacts) PresignGetUntil(ctx context.Context, key string, ttl time.Duration) (string, time.Time, error) {
	until := time.Now().Add(ttl)
	if exp, ok := a.credentialsUntil(ctx, ttl); ok && exp.Before(until) {
		until = exp
	}
	req, err := a.presign.PresignGetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(a.bucket), Key: aws.String(key)}, s3.WithPresignExpires(ttl))
	if err != nil {
		return "", time.Time{}, err
	}
	return req.URL, until, nil
}

// credentialsMinRefresh: when credentials won't last ttl, refresh at most this often, so fresh credentials that
// still fall short don't trigger a refresh on every signature.
const credentialsMinRefresh = time.Minute

// credentialsUntil returns when the signing credentials expire (false if they don't). If they won't last ttl it
// first has the SDK fetch new ones: by default the SDK uses temporary credentials until the moment they expire, so a
// one-hour URL signed near expiry would 403 early (sporadic 403 / STS InvalidAccessKeyId on sandbox_get URLs).
func (a *S3Artifacts) credentialsUntil(ctx context.Context, ttl time.Duration) (time.Time, bool) {
	provider := a.client.Options().Credentials
	if provider == nil {
		return time.Time{}, false
	}
	creds, err := provider.Retrieve(ctx)
	if err != nil || !creds.CanExpire {
		return time.Time{}, false
	}
	if time.Until(creds.Expires) >= ttl {
		return creds.Expires, true
	}
	cache, ok := provider.(*aws.CredentialsCache)
	if !ok {
		return creds.Expires, true
	}
	a.refreshMu.Lock()
	defer a.refreshMu.Unlock()
	if time.Since(a.refreshedAt) < credentialsMinRefresh {
		if fresh, err := cache.Retrieve(ctx); err == nil {
			return fresh.Expires, fresh.CanExpire
		}
		return creds.Expires, true
	}
	a.refreshedAt = time.Now()
	cache.Invalidate()
	fresh, err := cache.Retrieve(ctx)
	if err != nil {
		return creds.Expires, true
	}
	return fresh.Expires, fresh.CanExpire
}

func (a *S3Artifacts) PresignGetStable(ctx context.Context, key string, ttl time.Duration) (string, error) {
	req, err := a.stable.PresignGetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(a.bucket), Key: aws.String(key)}, s3.WithPresignExpires(ttl+stableSignWindow))
	if err != nil {
		return "", err
	}
	return req.URL, nil
}

func (a *S3Artifacts) Put(ctx context.Context, key, contentType string, body []byte) error {
	_, err := a.client.PutObject(ctx, &s3.PutObjectInput{
		Bucket:        aws.String(a.bucket),
		Key:           aws.String(key),
		Body:          bytes.NewReader(body),
		ContentType:   aws.String(contentType),
		ContentLength: aws.Int64(int64(len(body))),
	})
	a.touch(ctx, key, 0)
	return err
}

// PutStream is Put with the content streamed from body (persistent folder contents can reach several GB, too much
// to hold in memory); size is the total bytes. A single PUT is at most 5 GB; the persistent folder limit is smaller.
func (a *S3Artifacts) PutStream(ctx context.Context, key, contentType string, body io.ReadSeeker, size int64) error {
	_, err := a.client.PutObject(ctx, &s3.PutObjectInput{
		Bucket:        aws.String(a.bucket),
		Key:           aws.String(key),
		Body:          body,
		ContentType:   aws.String(contentType),
		ContentLength: aws.Int64(size),
	})
	a.touch(ctx, key, 0)
	return err
}

func (a *S3Artifacts) Get(ctx context.Context, key string) ([]byte, error) {
	out, err := a.client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(a.bucket), Key: aws.String(key)})
	if err != nil {
		return nil, err
	}
	defer out.Body.Close()
	return io.ReadAll(out.Body)
}

func (a *S3Artifacts) Delete(ctx context.Context, key string) error {
	_, err := a.client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(a.bucket), Key: aws.String(key)})
	a.touch(ctx, key, 0)
	return err
}

// Bucket is the S3 bucket name (exported frozen boxes at s3://<bucket>/frozen/… are matched against it).
func (a *S3Artifacts) Bucket() string { return a.bucket }

// DeletePrefix deletes every object under prefix (used for account deletion); rules as in DeleteUnder.
func (a *S3Artifacts) DeletePrefix(ctx context.Context, prefix string) error {
	_, _, err := a.DeleteUnder(ctx, prefix)
	return err
}

// DeleteUnder deletes every object under prefix and returns how many and how many bytes: ListObjectsV2 returns at
// most 1000 per page, and each page is removed with one DeleteObjects (also capped at 1000). DeleteObjects succeeds
// even when individual objects fail; failures are in the response's Errors and must be checked, and they aren't
// counted. prefix must be at least two levels like <kind>/<id>/ and end in /: tenants/abc would also delete
// tenants/abcd/, and tenants/ would delete every tenant.
func (a *S3Artifacts) DeleteUnder(ctx context.Context, prefix string) (int, int64, error) {
	if !strings.HasSuffix(prefix, "/") || strings.Contains(prefix, "//") || strings.Count(prefix, "/") < 2 || strings.HasPrefix(prefix, "/") {
		return 0, 0, fmt.Errorf("refusing to delete s3 prefix %q", prefix)
	}
	// Record only after deleting: an S3 listing that overlaps the deletion doesn't count; the next round remeasures
	defer a.touch(ctx, prefix, 0)
	var n int
	var total int64
	var token *string
	for {
		page, err := a.client.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String(a.bucket), Prefix: aws.String(prefix), ContinuationToken: token})
		if err != nil {
			return n, total, fmt.Errorf("list s3://%s/%s: %w", a.bucket, prefix, err)
		}
		if len(page.Contents) > 0 {
			ids := make([]s3types.ObjectIdentifier, 0, len(page.Contents))
			for _, obj := range page.Contents {
				ids = append(ids, s3types.ObjectIdentifier{Key: obj.Key})
			}
			out, err := a.client.DeleteObjects(ctx, &s3.DeleteObjectsInput{Bucket: aws.String(a.bucket), Delete: &s3types.Delete{Objects: ids, Quiet: aws.Bool(true)}})
			if err != nil {
				return n, total, fmt.Errorf("delete s3://%s/%s: %w", a.bucket, prefix, err)
			}
			failed := make(map[string]bool, len(out.Errors))
			for _, e := range out.Errors {
				failed[aws.ToString(e.Key)] = true
			}
			for _, obj := range page.Contents {
				if !failed[aws.ToString(obj.Key)] {
					n++
					total += aws.ToInt64(obj.Size)
				}
			}
			if len(out.Errors) > 0 {
				first := out.Errors[0]
				return n, total, fmt.Errorf("delete s3://%s/%s: %d objects failed, first %s: %s %s", a.bucket, prefix, len(out.Errors),
					aws.ToString(first.Key), aws.ToString(first.Code), aws.ToString(first.Message))
			}
		}
		if !aws.ToBool(page.IsTruncated) || page.NextContinuationToken == nil {
			return n, total, nil
		}
		token = page.NextContinuationToken
	}
}

// ListFolders returns the folders one level under prefix (common prefixes ending in /), e.g. one per freeze under
// frozen/<box>/.
func (a *S3Artifacts) ListFolders(ctx context.Context, prefix string) ([]string, error) {
	var folders []string
	paginator := s3.NewListObjectsV2Paginator(a.client, &s3.ListObjectsV2Input{Bucket: aws.String(a.bucket), Prefix: aws.String(prefix), Delimiter: aws.String("/")})
	for paginator.HasMorePages() {
		page, err := paginator.NextPage(ctx)
		if err != nil {
			return nil, fmt.Errorf("list s3://%s/%s: %w", a.bucket, prefix, err)
		}
		for _, p := range page.CommonPrefixes {
			folders = append(folders, aws.ToString(p.Prefix))
		}
	}
	return folders, nil
}

func (a *S3Artifacts) SizeUnder(ctx context.Context, prefix string) (int64, error) {
	var total int64
	paginator := s3.NewListObjectsV2Paginator(a.client, &s3.ListObjectsV2Input{Bucket: aws.String(a.bucket), Prefix: aws.String(prefix)})
	for paginator.HasMorePages() {
		page, err := paginator.NextPage(ctx)
		if err != nil {
			return 0, err
		}
		for _, obj := range page.Contents {
			total += aws.ToInt64(obj.Size)
		}
	}
	return total, nil
}

package boxes

import (
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// fakeS3 is an S3 (path-style) that only does ListObjectsV2 and DeleteObjects, with at most 1000 per page like the real one.
type fakeS3 struct {
	mu      sync.Mutex
	objects map[string]bool
	batches []int
	// keys in denied can't be deleted: DeleteObjects still returns 200 with the failures in the response's Error
	// elements (as the real S3 does).
	denied map[string]bool
}

func (f *fakeS3) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	q := r.URL.Query()
	switch {
	case r.Method == http.MethodGet && q.Get("list-type") == "2":
		var keys []string
		for k := range f.objects {
			if strings.HasPrefix(k, q.Get("prefix")) {
				keys = append(keys, k)
			}
		}
		sort.Strings(keys)
		start := 0
		if tok := q.Get("continuation-token"); tok != "" {
			start = sort.SearchStrings(keys, tok)
			for start < len(keys) && keys[start] <= tok {
				start++
			}
		}
		end := min(start+1000, len(keys))
		page := keys[start:end]
		var b strings.Builder
		fmt.Fprintf(&b, `<?xml version="1.0" encoding="UTF-8"?><ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Name>bucket</Name><Prefix>%s</Prefix><KeyCount>%d</KeyCount><MaxKeys>1000</MaxKeys><IsTruncated>%v</IsTruncated>`,
			q.Get("prefix"), len(page), end < len(keys))
		if end < len(keys) {
			fmt.Fprintf(&b, `<NextContinuationToken>%s</NextContinuationToken>`, page[len(page)-1])
		}
		for _, k := range page {
			fmt.Fprintf(&b, `<Contents><Key>%s</Key><Size>1</Size></Contents>`, k)
		}
		b.WriteString(`</ListBucketResult>`)
		w.Header().Set("Content-Type", "application/xml")
		io.WriteString(w, b.String())
	case r.Method == http.MethodPost && q.Has("delete"):
		var req struct {
			Objects []struct {
				Key string `xml:"Key"`
			} `xml:"Object"`
		}
		if err := xml.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		f.batches = append(f.batches, len(req.Objects))
		var b strings.Builder
		b.WriteString(`<?xml version="1.0" encoding="UTF-8"?><DeleteResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">`)
		for _, o := range req.Objects {
			if f.denied[o.Key] {
				fmt.Fprintf(&b, `<Error><Key>%s</Key><Code>AccessDenied</Code><Message>Access Denied</Message></Error>`, o.Key)
				continue
			}
			delete(f.objects, o.Key)
		}
		b.WriteString(`</DeleteResult>`)
		w.Header().Set("Content-Type", "application/xml")
		io.WriteString(w, b.String())
	default:
		http.Error(w, "fake S3 does not do "+r.Method+" "+r.URL.String(), http.StatusNotImplemented)
	}
}

func (f *fakeS3) left(prefix string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for k := range f.objects {
		if strings.HasPrefix(k, prefix) {
			n++
		}
	}
	return n
}

// Account deletion removes a tenant's S3 prefix: over 1000 objects are paged and deleted in batches; only that
// prefix goes (t1 must not take t10 with it); individual failures return an error; prefixes that are empty or don't
// end in / are refused (so all of tenants/ can't be deleted).
func TestS3DeletePrefix(t *testing.T) {
	f := &fakeS3{objects: map[string]bool{}, denied: map[string]bool{}}
	for i := 0; i < 2500; i++ {
		f.objects[fmt.Sprintf("tenants/t1/boxes/b1/shots/%05d.png", i)] = true
	}
	f.objects["tenants/t10/boxes/b9/shots/keep.png"] = true
	f.objects["messages/t1/b1/img.png"] = true
	srv := httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(srv.Close)
	client := s3.New(s3.Options{
		Region:       "ap-northeast-1",
		BaseEndpoint: aws.String(srv.URL),
		UsePathStyle: true,
		Credentials: aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
			return aws.Credentials{AccessKeyID: "AKIDEXAMPLE", SecretAccessKey: "secret"}, nil
		}),
	})
	a := NewS3Artifacts(client, "bucket")
	ctx := context.Background()

	if err := a.DeletePrefix(ctx, TenantPrefix("t1")); err != nil {
		t.Fatal(err)
	}
	if n := f.left("tenants/t1/"); n != 0 {
		t.Fatalf("%d objects left under tenants/t1/", n)
	}
	if f.left("tenants/t10/") != 1 || f.left("messages/t1/") != 1 {
		t.Fatal("other prefixes must not be touched")
	}
	if len(f.batches) != 3 || f.batches[0] != 1000 || f.batches[1] != 1000 || f.batches[2] != 500 {
		t.Fatalf("one batch per page, at most 1000 per batch: %v", f.batches)
	}
	if err := a.DeletePrefix(ctx, TenantPrefix("t1")); err != nil || len(f.batches) != 3 {
		t.Fatalf("deleting an already empty prefix must succeed without sending deletes: %v %v", err, f.batches)
	}

	f.denied["messages/t1/b1/img.png"] = true
	if err := a.DeletePrefix(ctx, MessagePrefix("t1")); err == nil || !strings.Contains(err.Error(), "AccessDenied") {
		t.Fatalf("an object that can't be deleted must return an error: %v", err)
	}
	for _, bad := range []string{"", "/", "tenants/t1", "tenants", "tenants/", "tenants//", "/tenants/t1/", TenantPrefix("")} {
		if err := a.DeletePrefix(ctx, bad); err == nil {
			t.Fatalf("prefix %q must be refused", bad)
		}
	}
	if f.left("tenants/t10/") != 1 {
		t.Fatal("a refused prefix must delete nothing")
	}
}

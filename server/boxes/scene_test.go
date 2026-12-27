package boxes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"testing"
)

func TestNewSceneKeyFormat(t *testing.T) {
	keyRe := regexp.MustCompile(`^[a-z0-9]{10}$`)
	// The scene label edge accepts (internal/edge's sceneLabelRe, without the -<port> part): hostnames built from newly generated keys must pass
	labelRe := regexp.MustCompile(`^[a-z0-9]{6,32}-[a-z0-9]{8,32}$`)
	seen := map[string]bool{}
	chars := map[rune]int{}
	const n = 3000
	for range n {
		k := NewSceneKey()
		if !keyRe.MatchString(k) {
			t.Fatalf("key format: %q", k)
		}
		if seen[k] {
			t.Fatalf("duplicate key %q", k)
		}
		seen[k] = true
		for _, c := range k {
			chars[c]++
		}
		label := strings.TrimSuffix(SceneHost(NewBoxID(), k, "box.parallelsandbox.com"), ".box.parallelsandbox.com")
		if !labelRe.MatchString(label) || len(label) > 63 {
			t.Fatalf("scene label %q is not one valid DNS label the edge accepts", label)
		}
	}
	// All 36 characters are used, roughly evenly (each expected n*10/36 ≈ 833; the bounds are wide and only catch obvious skew)
	if len(chars) != 36 {
		t.Fatalf("alphabet coverage %d/36: %v", len(chars), chars)
	}
	for c, got := range chars {
		if got < 600 || got > 1100 {
			t.Errorf("char %q appeared %d times, expected about 833", c, got)
		}
	}
}

func TestSceneURLHelper(t *testing.T) {
	const domain = "box.example.com"
	if got := SceneHost("abc123abc123", "k3y9x2m8p1", domain); got != "abc123abc123-k3y9x2m8p1.box.example.com" {
		t.Fatalf("keyed host: %s", got)
	}
	if got := (PageAddress{}).URL(SceneHost("abc123abc123", "k3y9x2m8p1", domain)); got != "https://abc123abc123-k3y9x2m8p1.box.example.com" {
		t.Fatalf("keyed url: %s", got)
	}
	// Boxes opened before migration 048 have no key: unchanged
	if got := SceneHost("abc123abc123", "", domain); got != "abc123abc123.box.example.com" {
		t.Fatalf("legacy host: %s", got)
	}
	if got := (PageAddress{}).URL(SceneHost("abc123abc123", "", domain)); got != "https://abc123abc123.box.example.com" {
		t.Fatalf("legacy url: %s", got)
	}
	if got := (PageAddress{Scheme: "http", Port: "8080"}).URL("b1-k.localhost"); got != "http://b1-k.localhost:8080" {
		t.Fatalf("self-hosted url: %s", got)
	}
	svc := NewService(Deps{Domain: domain, AppURL: "https://app.example.com"})
	keyed := &Box{ID: "abc123abc123", SceneKey: "k3y9x2m8p1", SceneHost: "stale.example.com"}
	if svc.SceneHost(keyed) != "abc123abc123-k3y9x2m8p1."+domain || svc.SceneURL(keyed) != "https://abc123abc123-k3y9x2m8p1."+domain {
		t.Fatalf("service helper must build from id and key, not the stored scene_host: %s %s", svc.SceneHost(keyed), svc.SceneURL(keyed))
	}
	old := &Box{ID: "abc123abc123"}
	if svc.SceneURL(old) != "https://abc123abc123."+domain {
		t.Fatalf("service helper, keyless box: %s", svc.SceneURL(old))
	}
}

// Against real Postgres: keys are written and read back; for boxes before migration 048 (scene_key NULL) edge sees an empty key.
func TestEdgeTargetAndSceneKeysAgainstPostgres(t *testing.T) {
	pool, _ := openTestDB(t)
	store := NewStore(pool)
	ctx := context.Background()

	id, key := NewBoxID(), NewSceneKey()
	if err := store.InsertSpare(ctx, &Box{ID: id, Status: StatusSpare, Lifecycle: LifecycleSpot, PrivateIP: "10.0.0.8", SceneKey: key, SceneHost: SceneHost(id, key, "box.test"), BoxToken: "boot-" + id}); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(`INSERT INTO boxes (id, status, lifecycle, private_ip, scene_host, box_token) VALUES ('oldbox000001', 'spare', 'spot', '10.0.0.9', 'oldbox000001.box.test', 'tok-old')`); err != nil {
		t.Fatal(err)
	}

	got, err := store.EdgeTarget(ctx, id)
	if err != nil || got.BoxID != id || got.SceneKey != key || got.Status != StatusSpare || got.PrivateIP != "10.0.0.8" {
		t.Fatalf("keyed box: %+v %v", got, err)
	}
	old, err := store.EdgeTarget(ctx, "oldbox000001")
	if err != nil || old.BoxID != "oldbox000001" || old.SceneKey != "" || old.PrivateIP != "10.0.0.9" {
		t.Fatalf("keyless box: %+v %v", old, err)
	}
	if _, err := store.EdgeTarget(ctx, "nosuchbox001"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown box: %v", err)
	}

	b, err := store.Get(ctx, id)
	if err != nil || b.SceneKey != key || b.SceneHost != id+"-"+key+".box.test" {
		t.Fatalf("stored keyed box: %+v %v", b, err)
	}
	if ob, err := store.Get(ctx, "oldbox000001"); err != nil || ob.SceneKey != "" || ob.SceneHost != "oldbox000001.box.test" {
		t.Fatalf("stored keyless box: %+v %v", ob, err)
	}

	keys, err := store.SceneKeys(ctx, []string{id, "oldbox000001", "nosuchbox001"})
	if err != nil || len(keys) != 1 || keys[id] != key {
		t.Fatalf("scene keys: %v %v", keys, err)
	}
	if keys, err := store.SceneKeys(ctx, nil); err != nil || len(keys) != 0 {
		t.Fatalf("scene keys of nothing: %v %v", keys, err)
	}

	// No key is written as NULL (a keyless box), not an empty string
	id2 := NewBoxID()
	if err := store.InsertSpare(ctx, &Box{ID: id2, Status: StatusSpare, Lifecycle: LifecycleSpot, SceneHost: SceneHost(id2, "", "box.test"), BoxToken: "boot-" + id2}); err != nil {
		t.Fatal(err)
	}
	var isNull bool
	if err := pool.QueryRow(`SELECT scene_key IS NULL FROM boxes WHERE id = $1`, id2).Scan(&isNull); err != nil || !isNull {
		t.Fatalf("empty key must be stored as NULL: %v %v", isNull, err)
	}

	// Edge deployed before control: before migration 048 runs (no scene_key column) the box is still found, treated as keyless
	if _, err := pool.Exec(`ALTER TABLE boxes DROP COLUMN scene_key`); err != nil {
		t.Fatal(err)
	}
	if pre, err := store.EdgeTarget(ctx, id); err != nil || pre.BoxID != id || pre.SceneKey != "" || pre.PrivateIP != "10.0.0.8" {
		t.Fatalf("before migration 048: %+v %v", pre, err)
	}
	if _, err := store.EdgeTarget(ctx, "nosuchbox001"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("before migration 048, unknown box: %v", err)
	}
}

// Spares opened before migration 048 have no key: one is added on claim, and both the tenant's URL and the hostname boxd receives carry it.
func TestKeylessSpareGetsSceneKeyAtClaim(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, _ := seedTenant(t, h.pool, "tenant-keyless", PlanPro, 7001)
	spare := h.spare()
	if _, err := h.pool.Exec(`UPDATE boxes SET scene_key = NULL, scene_host = id || '.box.example.com' WHERE id = $1`, spare.ID); err != nil {
		t.Fatal(err)
	}
	b, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil || b.ID != spare.ID || b.Status != StatusReady {
		t.Fatalf("claim: %+v %v", b, err)
	}
	host := b.ID + "-" + b.SceneKey + ".box.example.com"
	if len(b.SceneKey) != 10 || b.SceneHost != host || h.boxd.claim.SceneHost != host || h.svc.SceneURL(b) != "https://"+host {
		t.Fatalf("keyless spare must get a key at claim: key=%q host=%q claimed with %q", b.SceneKey, b.SceneHost, h.boxd.claim.SceneHost)
	}
	if got, err := h.store.EdgeTarget(ctx, b.ID); err != nil || got.SceneKey != b.SceneKey {
		t.Fatalf("edge must see the new key: %+v %v", got, err)
	}
}

// URLs of other web services in the box, <id>-<key>-<targetPort>: keyless boxes have none, and port must be 1-65535.
func TestServiceURLHelper(t *testing.T) {
	const domain = "box.example.com"
	if got := (PageAddress{}).URL(ServiceHost("abc123abc123", "k3y9x2m8p1", 5173, domain)); got != "https://abc123abc123-k3y9x2m8p1-5173.box.example.com" {
		t.Fatalf("service url: %s", got)
	}
	for _, c := range []struct {
		key  string
		port int
	}{{"", 5173}, {"k3y9x2m8p1", 0}, {"k3y9x2m8p1", 65536}} {
		if got := (PageAddress{}).URL(ServiceHost("abc123abc123", c.key, c.port, domain)); got != "" {
			t.Fatalf("%+v: want no url, got %q", c, got)
		}
	}
	// A new box yields a single DNS label (the *.box wildcard cert covers one level), within 63 characters even with the longest port
	for range 300 {
		label := strings.TrimSuffix(ServiceHost(NewBoxID(), NewSceneKey(), 65535, domain), "."+domain)
		if strings.Contains(label, ".") || len(label) > 63 {
			t.Fatalf("service label %q is not one DNS label", label)
		}
	}
}

// Services returned to agent and app: only web-flagged ones get a URL, the first is the scene URL, others need boxd to report scene-ports; webUrl is the first web service with a URL.
func TestServiceViewsGiveEachWebServiceItsOwnURL(t *testing.T) {
	s := &Service{domain: "box.test"}
	scene := "https://abc123abc123-k3y9x2m8p1.box.test"
	b := &Box{ID: "abc123abc123", SceneKey: "k3y9x2m8p1", BoxdFeatures: []string{FeatureTargetPort, FeatureScenePorts},
		Services: []ServiceSpec{
			{Name: "api.test.internal", Port: 80, TargetPort: 18080},
			{Name: "web.test.internal", Port: 5173, Web: true},
			{Name: "admin.test.internal", Port: 8081, TargetPort: 18081, Web: true},
			{Name: "db.test.internal", Port: 5432},
		}}
	urls := func(views []ServiceView) []string {
		var out []string
		for _, v := range views {
			out = append(out, v.URL)
		}
		return out
	}

	views, webURL := s.ServiceViews(b)
	want := []string{"", "https://abc123abc123-k3y9x2m8p1-5173.box.test", "https://abc123abc123-k3y9x2m8p1-18081.box.test", ""}
	if got := urls(views); fmt.Sprint(got) != fmt.Sprint(want) || webURL != want[1] {
		t.Fatalf("API first: urls %q webUrl %q, want %q %q", got, webURL, want, want[1])
	}
	// The JSON is the declaration plus a url; the stored declaration must not be modified
	if got, _ := json.Marshal(views[2]); string(got) != `{"name":"admin.test.internal","port":8081,"targetPort":18081,"web":true,"url":"https://abc123abc123-k3y9x2m8p1-18081.box.test"}` {
		t.Fatalf("view json %s", got)
	}
	if got, _ := json.Marshal(b.Services); strings.Contains(string(got), "url") {
		t.Fatalf("stored services changed: %s", got)
	}

	// The first service is flagged web: its URL is the scene URL and also webUrl
	first := *b
	first.Services = []ServiceSpec{{Name: "web", Port: 3000, Web: true}, {Name: "docs", Port: 4000, Web: true}}
	views, webURL = s.ServiceViews(&first)
	if got := urls(views); fmt.Sprint(got) != fmt.Sprint([]string{scene, "https://abc123abc123-k3y9x2m8p1-4000.box.test"}) || webURL != scene {
		t.Fatalf("web first: urls %q webUrl %q", got, webURL)
	}

	// Old boxd (no scene-ports) has a scene entry that ignores Host: only the first service gets a URL, and if it is not web there is no webUrl
	old := *b
	old.BoxdFeatures = []string{FeatureTargetPort}
	views, webURL = s.ServiceViews(&old)
	if got := urls(views); fmt.Sprint(got) != fmt.Sprint([]string{"", "", "", ""}) || webURL != "" {
		t.Fatalf("old boxd, API first: urls %q webUrl %q", got, webURL)
	}
	oldFirst := first
	oldFirst.BoxdFeatures = nil
	views, webURL = s.ServiceViews(&oldFirst)
	if got := urls(views); fmt.Sprint(got) != fmt.Sprint([]string{scene, ""}) || webURL != scene {
		t.Fatalf("old boxd, web first: urls %q webUrl %q", got, webURL)
	}

	// Keyless boxes (opened before migration 048) have no service URLs
	keyless := *b
	keyless.SceneKey = ""
	if _, webURL := s.ServiceViews(&keyless); webURL != "" {
		t.Fatalf("keyless box webUrl %q", webURL)
	}
	if views, webURL := s.ServiceViews(&Box{ID: "abc123abc123"}); views != nil || webURL != "" {
		t.Fatalf("no services: %v %q", views, webURL)
	}
}

// After the box domain changes: a scene hostname recorded at box creation is on the old domain and URLs keep using it (boxd only accepts the suffix from claim time); unrecorded ones use the current suffix.
func TestBoxURLsKeepTheDomainTheBoxWasCreatedWith(t *testing.T) {
	s := &Service{domain: "box.new.test", domainAliases: []string{"box.old.test"}}
	b := &Box{ID: "abc123abc123", SceneKey: "k3y9x2m8p1", SceneHost: "abc123abc123-k3y9x2m8p1.box.old.test", BoxdFeatures: []string{FeatureTargetPort, FeatureScenePorts},
		Services: []ServiceSpec{{Name: "web", Port: 3000, Web: true}, {Name: "admin", Port: 4000, Web: true}}}
	views, webURL := s.ServiceViews(b)
	if webURL != "https://abc123abc123-k3y9x2m8p1.box.old.test" || views[1].URL != "https://abc123abc123-k3y9x2m8p1-4000.box.old.test" ||
		s.SceneHost(b) != b.SceneHost {
		t.Fatalf("box on the old domain: %q %q %q", webURL, views[1].URL, s.SceneHost(b))
	}
	for _, host := range []string{"", "abc123abc123-k3y9x2m8p1.stale.example.com"} {
		other := *b
		other.SceneHost = host
		if got := s.SceneURL(&other); got != "https://abc123abc123-k3y9x2m8p1.box.new.test" {
			t.Fatalf("box with scene host %q: %s", host, got)
		}
	}
}

package boxes

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// orientation_fallback_test.go — when the account defaults to portrait but the image's boxd cannot rotate the screen,
// a start must not fail the claim, burn a host slot, and blame ports 80/9095. Portrait falls back to landscape when it
// can, and the response says so; a missing feature with no fallback (targetport…) is still refused, with advice that
// names what is actually missing.

func TestPortraitFallsBackToLandscapeOnAnOldImage(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, _ := seedTenant(t, h.pool, "tenant-portrait", PlanPro, 7301)
	// The account defaults to portrait and the start carries no orientation.
	if _, err := h.pool.Exec(`UPDATE tenants SET screen_orientation='portrait' WHERE id=$1`, tenant.TenantID); err != nil {
		t.Fatal(err)
	}
	go h.reportColdBox(ctx, newBoxdFeatures) // has targetport etc., but not screen-orientation
	b, err := h.svc.Start(ctx, tenant, StartRequest{})
	if err != nil {
		t.Fatalf("a missing screen-orientation must not fail the start: %v", err)
	}
	if b.Status != StatusReady || b.Orientation != "landscape" || !strings.Contains(b.OrientationNote, "started in landscape") {
		t.Fatalf("the box runs landscape and the response says so: %s %s %q", b.Status, b.Orientation, b.OrientationNote)
	}
	if cur, _ := h.store.Get(ctx, b.ID); cur.Status != StatusReady || cur.Orientation != "landscape" {
		t.Fatalf("the box is kept and recorded as landscape (screenshots use it): %s %s", cur.Status, cur.Orientation)
	}
	h.boxd.mu.Lock()
	claimed := h.boxd.claim
	h.boxd.mu.Unlock()
	if claimed == nil || claimed.Orientation != "" {
		t.Fatalf("an old boxd gets no orientation field: %+v", claimed)
	}

	// Features with no fallback are still refused: the advice talks about targetPort, not screen orientation.
	go h.reportColdBox(ctx, nil)
	web := []ServiceSpec{{Name: "api.test.internal", Port: 80, TargetPort: 18080, Web: true}}
	_, err = h.svc.Start(ctx, tenant, StartRequest{Orientation: "portrait", Services: web})
	var ue *UserError
	if !errors.As(err, &ue) || !strings.Contains(ue.Msg, "does not support targetport yet") || strings.Contains(ue.Msg, "screen-orientation") {
		t.Fatalf("targetport cannot fall back: %v", err)
	}
}

func TestBoxdFeatureErrorAdvisesForWhatIsMissing(t *testing.T) {
	msg := (&BoxdFeatureError{BoxID: "b1", BoxdVersion: "fc4c34b", Missing: []string{FeatureAddrPerName}}).Error()
	if strings.Contains(msg, "9095") || strings.Contains(msg, "port 80") || !strings.Contains(msg, "without links") {
		t.Fatalf("links need their own advice, not the targetPort one: %s", msg)
	}
	msg = (&BoxdFeatureError{BoxID: "b1", Missing: []string{FeatureTargetPort}}).Error()
	if !strings.Contains(msg, "without targetPort and not on port 80 or 9095") || !strings.Contains(msg, "an older version") {
		t.Fatalf("targetport keeps its advice: %s", msg)
	}
	msg = (&BoxdFeatureError{BoxID: "b1", Missing: []string{featureScreenOrientation, "future-thing"}}).Error()
	if !strings.Contains(msg, "orientation landscape") || !strings.Contains(msg, "needs future-thing") || strings.Contains(msg, "9095") {
		t.Fatalf("each missing feature gets its own advice: %s", msg)
	}
	if hard := hardFeatures([]string{featureScreenOrientation, FeatureTargetPort}); len(hard) != 1 || hard[0] != FeatureTargetPort {
		t.Fatalf("only screen-orientation can fall back: %v", hard)
	}
}

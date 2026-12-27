package boxes

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"slices"
	"time"

	"github.com/gin-gonic/gin"
)

func validOrientation(value string) bool { return value == "portrait" || value == "landscape" }

const featureScreenOrientation = "screen-orientation"

// degradableFeatures are features a box can still start without: if boxd lacks one, the box degrades (portrait falls back to
// boxd's default landscape) and the sandbox_start response says so, instead of failing the claim and discarding the box.
// Otherwise, a control that defaults to portrait ahead of an updated image would fail every start and burn a host each time.
// Degrading any other feature (targetport, link, ...) would silently do the wrong thing, so those are still rejected.
var degradableFeatures = []string{featureScreenOrientation}

// landscapeFallbackNote is the orientationNote in the sandbox_start response when the box falls back to landscape.
const landscapeFallbackNote = "Portrait was requested, but this box's image cannot rotate its screen yet, so the box started in landscape (1280x800) instead. " +
	"Pages render in a 1280x800 window; for a phone-sized screen start a new box after the box image is updated."

// hardFeatures returns the entries of missing that cannot be degraded.
func hardFeatures(missing []string) []string {
	var hard []string
	for _, f := range missing {
		if !slices.Contains(degradableFeatures, f) {
			hard = append(hard, f)
		}
	}
	return hard
}

// fallBackToLandscape records a box that asked for portrait but whose boxd cannot rotate as landscape (screenshot size and the
// app's screen both read this column); it does nothing if box_token has changed.
func (s *Service) fallBackToLandscape(ctx context.Context, b *Box) error {
	if _, err := s.store.db.ExecContext(ctx, `UPDATE boxes SET orientation='landscape', updated_at=now() WHERE id=$1 AND box_token=$2`, b.ID, b.BoxToken); err != nil {
		return fmt.Errorf("fall back to landscape: %w", err)
	}
	log.Printf("[boxes] box %s runs boxd %s without %s: portrait falls back to landscape", b.ID, b.BoxdVersion, featureScreenOrientation)
	b.Orientation = "landscape"
	return nil
}

func requiredBoxFeatures(services []ServiceSpec, orientation string) []string {
	features := RequiredFeatures(services)
	if orientation == "portrait" {
		features = append(features, featureScreenOrientation)
	}
	return features
}
func orientationOrLandscape(value string) string {
	if value == "portrait" {
		return value
	}
	return "landscape"
}
func orientationSize(value string) (int, int) {
	if value == "portrait" {
		return 390, 844
	}
	return 1280, 800
}

// The box owns its AI screen preference. Changing an account never resizes an existing box.
func (a *REST) setOrientation(c *gin.Context) {
	b := a.ownedBox(c)
	if b == nil {
		return
	}
	var body struct {
		Orientation string `json:"orientation"`
	}
	if c.ShouldBindJSON(&body) != nil || !validOrientation(body.Orientation) {
		WriteError(c, userErr(400, "orientation must be portrait or landscape"))
		return
	}
	if b.Status != StatusReady {
		WriteError(c, userErr(409, "wake the box and hand control back before changing its screen"))
		return
	}
	if !slices.Contains(b.BoxdFeatures, featureScreenOrientation) {
		WriteError(c, userErr(409, "this box needs a newer image to change its screen orientation"))
		return
	}
	if err := a.svc.boxd.postJSON(c.Request.Context(), b, b.BoxToken, "/screen/orientation", body, nil); err != nil {
		var boxdErr *BoxdError
		if errors.As(err, &boxdErr) && boxdErr.Status == http.StatusConflict {
			WriteError(c, userErr(http.StatusConflict, "this box cannot change its screen; start a new box with the latest image"))
			return
		}
		WriteError(c, err)
		return
	}
	if _, err := a.svc.store.db.ExecContext(c.Request.Context(), `UPDATE boxes SET orientation=$3, updated_at=now() WHERE id=$1 AND tenant_id=$2`, b.ID, b.TenantID, body.Orientation); err != nil {
		rollback, cancel := context.WithTimeout(context.WithoutCancel(c.Request.Context()), 5*time.Second)
		defer cancel()
		if undo := a.svc.boxd.postJSON(rollback, b, b.BoxToken, "/screen/orientation", gin.H{"orientation": orientationOrLandscape(b.Orientation)}, nil); undo != nil {
			log.Printf("[boxes] restore screen orientation for %s after database failure: %v", b.ID, undo)
		}
		WriteError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"orientation": body.Orientation})
}

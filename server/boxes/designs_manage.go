package boxes

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"net/http"

	"github.com/gin-gonic/gin"
)

// designs_manage.go — people organize their own designs in the app:
//   - POST /v1/designs/:id/seen {version}: the account has seen this design up to that version. designs.seen_version only increases and never exceeds the latest version (migration 094);
//     versions above it are unseen (DesignView.unseen), and the app's design list and drafts tab show a red dot. A new version from the AI is unseen again.
//     The app sends the version on screen, not "latest": if the AI draws a new version while the person is looking, that one still gets the red dot.
//   - DELETE /v1/designs/:id: deletes every version of a design. Reports on it (box_messages) cascade, and the bindings back to the original conversation are deleted by
//     the design_versions trigger; images (tenants/<t>/designs/) and report attachments (messages/<t>/designs/<id>/reports/) are deleted after the rows are gone.
//     If the AI later draws the same topic again, it is a new design starting at v1.
//   - POST /v1/designs/:id/final {final, version}: mark or unmark final, so the person can decide with one tap, not only the AI.
//     designs.final_version is the version marked final; the design is final only while it equals the latest version (migration 097), so a new version from the AI reopens it.
//     The app sends the latest version on screen: if the AI draws a new version at the moment of the tap, that one stays open. The AI uses sandbox_design_final; no version means the latest.
//   - On handoff (sandbox_review) the designs of this piece of work become final automatically, without relying on the AI to call the tool: designs of the same conversation (it drew the latest version) or the same box.
//     A new version reopens them. Final only takes a design off "Ready for you"; the box page's drafts cell still shows it, so at handoff this conversation's designs with no box get linked to the handed-over box.
// People coming in with a share link or a receipt token are stopped at requireTenant (these routes aren't among those it lets them through), so only the account itself can do this.

// MarkDesignSeen records that the account has seen this design up to version, returning the version stored (lower than before keeps the old value; above the latest stores the latest).
func (s *Store) MarkDesignSeen(ctx context.Context, tenantID, designID string, version int) (int, error) {
	var seen int
	err := s.db.QueryRowContext(ctx, `UPDATE designs SET seen_version = GREATEST(seen_version, LEAST($3, latest_version))
		WHERE tenant_id = $1 AND id = $2 RETURNING seen_version`, tenantID, designID, version).Scan(&seen)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrNotFound
	}
	return seen, err
}

// SetDesignFinal changes a design's final state and returns whether it is final afterwards. With final true it is final at version (0 or above the latest means the latest);
// with false it goes back to open. Both the person tapping in the app and the AI using sandbox_design_final come here.
func (s *Service) SetDesignFinal(ctx context.Context, tenantID, designID string, final bool, version int) (bool, error) {
	var out bool
	err := s.store.db.QueryRowContext(ctx, `UPDATE designs SET final_version = CASE WHEN NOT $3::boolean THEN 0
			WHEN $4::int > 0 THEN LEAST($4::int, latest_version) ELSE latest_version END
		WHERE tenant_id = $1 AND id = $2 RETURNING final_version >= latest_version`, tenantID, designID, final, version).Scan(&out)
	if errors.Is(err, sql.ErrNoRows) {
		return false, ErrNotFound
	}
	return out, err
}

// finalizeDesignsOfWork marks this piece of work's designs final: those whose latest version this conversation drew, or that are linked to this box.
func (s *Store) finalizeDesignsOfWork(ctx context.Context, tenantID, agentID, boxID string) error {
	if agentID == "" && boxID == "" {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `UPDATE designs d SET final_version = d.latest_version
		WHERE d.tenant_id = $1 AND d.final_version < d.latest_version
		AND (($3::text <> '' AND d.box_id = $3) OR ($2::text <> '' AND EXISTS (
			SELECT 1 FROM design_versions v WHERE v.design_id = d.id AND v.version = d.latest_version AND v.agent_id = $2)))`,
		tenantID, agentID, boxID)
	return err
}

// linkDesignsOfConversation links the designs this conversation drew that have no box yet to this box. Designs already linked to another box are left alone.
func (s *Store) linkDesignsOfConversation(ctx context.Context, tenantID, agentID, boxID string) error {
	if agentID == "" {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `UPDATE designs d SET box_id = $3
		WHERE d.tenant_id = $1 AND d.box_id IS NULL AND EXISTS (
			SELECT 1 FROM design_versions v WHERE v.design_id = d.id AND v.version = d.latest_version AND v.agent_id = $2)`,
		tenantID, agentID, boxID)
	return err
}

// finalizeDesignsOnReview: on handoff this work's designs all become final; first this conversation's designs are linked to this box so the box page shows them.
// Failures are only logged: the handoff has already happened and must not fail because of this.
func (s *Service) finalizeDesignsOnReview(ctx context.Context, b *Box, agentID string) {
	if err := s.store.linkDesignsOfConversation(ctx, b.TenantID, agentID, b.ID); err != nil {
		log.Printf("[designs] link to box %s: %v", b.ID, err)
	}
	if err := s.store.finalizeDesignsOfWork(ctx, b.TenantID, agentID, b.ID); err != nil {
		log.Printf("[designs] finalize on review of box %s: %v", b.ID, err)
	}
}

// deleteDesign deletes a design and every version of it in one transaction, returning the images those versions stored (for file deletion); a design not owned by this account returns ErrNotFound.
// It locks the design first: if the AI is drawing the next version at the same time, its save won't find this design and starts a new one from v1 (insertDesign's errDesignVersionTaken).
func (s *Store) deleteDesign(ctx context.Context, tenantID, designID string) ([]DesignImage, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var id string
	err = tx.QueryRowContext(ctx, `SELECT id FROM designs WHERE tenant_id = $1 AND id = $2 FOR UPDATE`, tenantID, designID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, `DELETE FROM design_versions WHERE tenant_id = $1 AND design_id = $2 RETURNING images`, tenantID, designID)
	if err != nil {
		return nil, err
	}
	var images []DesignImage
	for rows.Next() {
		var raw []byte
		var list []DesignImage
		if err := rows.Scan(&raw); err != nil {
			rows.Close()
			return nil, err
		}
		if err := json.Unmarshal(raw, &list); err != nil {
			rows.Close()
			return nil, err
		}
		images = append(images, list...)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM designs WHERE tenant_id = $1 AND id = $2`, tenantID, designID); err != nil {
		return nil, err
	}
	return images, tx.Commit()
}

// DeleteDesign deletes one of the account's designs (every version, the reports on it) along with its images and report attachments. Files go only after the rows; failures to delete files are only logged:
// no rows point at them anymore, and report attachments also expire with the messages' retention period.
func (s *Service) DeleteDesign(ctx context.Context, tenantID, designID string) error {
	images, err := s.store.deleteDesign(ctx, tenantID, designID)
	if err != nil {
		return err
	}
	if s.artifacts == nil {
		return nil
	}
	_ = s.deleteDesignFiles(context.WithoutCancel(ctx), tenantID, designID, images)
	return nil
}

// deleteDesignFiles deletes a design's files in S3: every version's images and the attachments of reports on it. Failures are logged; returns the first error.
func (s *Service) deleteDesignFiles(ctx context.Context, tenantID, designID string, images []DesignImage) error {
	var first error
	for _, img := range images {
		if err := s.artifacts.Delete(ctx, img.Key); err != nil {
			log.Printf("[designs] delete %s image %s: %v", designID, img.Key, err)
			if first == nil {
				first = err
			}
		}
	}
	prefix := reportTarget{tenantID: tenantID, designID: designID}.filePrefix()
	if _, _, err := s.artifacts.DeleteUnder(ctx, prefix); err != nil {
		log.Printf("[designs] delete %s report files: %v", designID, err)
		if first == nil {
			first = err
		}
	}
	return first
}

// markDesignSeen: POST /v1/designs/:id/seen {"version": n}, sent when the app opens that design with version n on screen.
func (a *REST) markDesignSeen(c *gin.Context) {
	var req struct {
		Version int `json:"version"`
	}
	if err := c.ShouldBindJSON(&req); err != nil || req.Version < 1 {
		WriteError(c, userErr(http.StatusBadRequest, "version is required: the version number shown on screen"))
		return
	}
	seen, err := a.svc.store.MarkDesignSeen(c.Request.Context(), principal(c).TenantID, c.Param("id"), req.Version)
	if err != nil {
		WriteError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"seenVersion": seen})
}

// setDesignFinal: POST /v1/designs/:id/final {"final": true, "version": n}, the final button on the app's design page.
func (a *REST) setDesignFinal(c *gin.Context) {
	var req struct {
		Final   *bool `json:"final"`
		Version int   `json:"version"`
	}
	if err := c.ShouldBindJSON(&req); err != nil || req.Final == nil || req.Version < 0 {
		WriteError(c, userErr(http.StatusBadRequest, "final is required: true to mark the design final, false to undo it"))
		return
	}
	final, err := a.svc.SetDesignFinal(c.Request.Context(), principal(c).TenantID, c.Param("id"), *req.Final, req.Version)
	if err != nil {
		WriteError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"final": final})
}

// deleteDesign: DELETE /v1/designs/:id, "Delete this design" on the app's design page.
func (a *REST) deleteDesign(c *gin.Context) {
	if err := a.svc.DeleteDesign(c.Request.Context(), principal(c).TenantID, c.Param("id")); err != nil {
		WriteError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

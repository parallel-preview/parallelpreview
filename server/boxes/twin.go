package boxes

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/lib/pq"

	"github.com/parallel-preview/parallelpreview/server/lang"
	"github.com/parallel-preview/parallelpreview/twin"
)

// twin.go — the review twin: every time a version is handed over, it uses that version once the way the box's owner
// would, while the owner reviews it too.
//
// Handing over does not wait for it: the twin works on a tester's screen of its own inside the box (aitest.go).
// It knows how the owner reviews (twin_rules, learned in twin_learn.go), what the owner said while this was being
// made (twin_corpus rows of this box or its drafts, each with the AI message it replied to) and what they said about
// earlier versions (box_messages); twin.TwinPrompt puts that together. It goes through the version the way the owner
// does and then says what they would send back; nothing means it passes. What it picks (twin_findings) shows in that
// version's report, where the owner removes what they do not want and sends the rest with their own. What they removed
// is remembered: it is not raised again on this line of work, and the persona learns from it (settleTwinPoints).
// tenants.twin_off turns it off for every box.

// afterReview is the background work after a hand-over: the review twin uses the version, and when the box was sent
// out for testing with "run on every version" on, the AI testers go again.
func (s *Service) afterReview(ctx context.Context, b *Box, r *Review) {
	s.runTwin(ctx, b, r)
	if p, err := s.store.OpenPublish(ctx, b.TenantID, b.ID); err == nil && p.AIs > 0 && p.AIAuto {
		s.runAIRound(ctx, p.TenantID, p.ID)
	}
}

// TwinOff tells whether the account turned its review twin off.
func (s *Store) TwinOff(ctx context.Context, tenantID string) (bool, error) {
	var off bool
	err := s.db.QueryRowContext(ctx, `SELECT twin_off FROM tenants WHERE id=$1`, tenantID).Scan(&off)
	if errors.Is(err, sql.ErrNoRows) {
		return false, ErrNotFound
	}
	return off, err
}

func (s *Store) SetTwinOff(ctx context.Context, tenantID string, off bool) error {
	_, err := s.db.ExecContext(ctx, `UPDATE tenants SET twin_off=$2 WHERE id=$1`, tenantID, off)
	return err
}

// runTwin lets the review twin use this version. It does not run when it is off, when the version is not a web page,
// or when there is no model to call for this account.
func (s *Service) runTwin(ctx context.Context, b *Box, r *Review) {
	if r.URL == "" {
		return
	}
	if off, err := s.store.TwinOff(ctx, b.TenantID); err != nil || off {
		return
	}
	member, err := s.aiMember(ctx, b.TenantID)
	if err != nil {
		return
	}
	if _, err := s.store.db.ExecContext(ctx, `INSERT INTO twin_runs(review_id,tenant_id,box_id,status) VALUES($1,$2,$3,'testing') ON CONFLICT (review_id) DO NOTHING`,
		r.ID, b.TenantID, b.ID); err != nil {
		log.Printf("[twin] box=%s review=%s: %v", b.ID, r.ID, err)
		return
	}
	err = func() error {
		brief, err := s.twinBrief(ctx, b, r)
		if err != nil {
			return err
		}
		who, about := twin.TwinPrompt(brief)
		steps, findings, err := s.runAITest(ctx, b, twin.Test{Member: member, ScreenID: twin.ScreenID("twin", r.ID), URL: r.URL,
			Lang: s.tenantLanguage(ctx, b.TenantID), Model: twin.TwinModel, Action: twin.TwinAction, Who: who, Brief: about, Owner: true,
			Shots: ArtifactKey(b.TenantID, b.ID, "twin", r.ID),
			OnStep: func(steps []twin.Step, _ []twin.Finding) {
				if _, err := s.store.db.ExecContext(ctx, `UPDATE twin_runs SET steps=$2, updated_at=now() WHERE review_id=$1`, r.ID, []byte(twin.StepsJSON(steps))); err != nil {
					log.Printf("[twin] save the steps of %s: %v", r.ID, err)
				}
			}})
		if err != nil {
			return err
		}
		return s.store.finishTwin(ctx, r.ID, steps, findings)
	}()
	if err != nil {
		log.Printf("[twin] box=%s review=%s: %v", b.ID, r.ID, err)
		if _, serr := s.store.db.ExecContext(context.WithoutCancel(ctx), `UPDATE twin_runs SET status='failed', error=$2, updated_at=now() WHERE review_id=$1`, r.ID, err.Error()); serr != nil {
			log.Printf("[twin] save the failure of %s: %v", r.ID, serr)
		}
		return
	}
	log.Printf("[twin] box=%s review=%s done", b.ID, r.ID)
}

func (s *Store) finishTwin(ctx context.Context, reviewID string, steps []twin.Step, findings []twin.Finding) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `DELETE FROM twin_findings WHERE review_id=$1`, reviewID); err != nil {
		return err
	}
	for i, f := range findings {
		if _, err := tx.ExecContext(ctx, `INSERT INTO twin_findings(id,review_id,position,step,text,image_key) VALUES($1,$2,$3,$4,$5,$6)`,
			NewID(), reviewID, i, f.Step, f.Text, f.ImageKey); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE twin_runs SET status='ready', steps=$2, error='', updated_at=now() WHERE review_id=$1`, reviewID, []byte(twin.StepsJSON(steps))); err != nil {
		return err
	}
	return tx.Commit()
}

// twinBrief is everything the twin knows about this version.
func (s *Service) twinBrief(ctx context.Context, b *Box, r *Review) (twin.Brief, error) {
	brief := twin.Brief{Goal: b.Goal, What: r.What}
	var err error
	if brief.Rules, err = s.store.twinRules(ctx, b.TenantID); err != nil {
		return brief, err
	}
	if brief.Usual, brief.Most, err = s.store.twinPointsPerReport(ctx, b.TenantID); err != nil {
		return brief, err
	}
	if brief.Line, err = s.store.twinLine(ctx, b.TenantID, b.ID); err != nil {
		return brief, err
	}
	if brief.Rounds, err = s.store.twinRounds(ctx, b.TenantID, b.ID); err != nil {
		return brief, err
	}
	brief.Removed, err = s.store.twinRemoved(ctx, b.TenantID, b.ID)
	return brief, err
}

// twinLine is what the owner said on this line of work: the corpus of this box or its drafts, oldest first.
func (s *Store) twinLine(ctx context.Context, tenantID, boxID string) ([]twin.LineItem, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT text, replied_to FROM twin_corpus WHERE tenant_id=$1 AND kind='reply'
		AND (box_id=$2 OR design_id IN (SELECT id FROM designs WHERE tenant_id=$1 AND box_id=$2)) ORDER BY said_at DESC LIMIT 400`, tenantID, boxID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var newest []twin.LineItem
	for rows.Next() {
		var it twin.LineItem
		if err := rows.Scan(&it.Text, &it.RepliedTo); err != nil {
			return nil, err
		}
		newest = append(newest, it)
	}
	return twin.TrimLine(newest), rows.Err()
}

// twinRounds are the reports the owner sent on this box's earlier versions and its drafts, oldest first, each with what
// was read from its pictures.
func (s *Store) twinRounds(ctx context.Context, tenantID, boxID string) ([]twin.Round, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT text, ARRAY(SELECT n.saw || ' → ' || n.want FROM twin_corpus c JOIN twin_notes n ON n.corpus_id = c.id
				WHERE c.tenant_id=$1 AND c.kind='report' AND c.report_id <> '' AND c.report_id = m.report_id ORDER BY n.position)
		FROM (SELECT text, report_id, at FROM box_messages WHERE tenant_id=$1 AND sender='human'
			AND (box_id=$2 OR design_id IN (SELECT id FROM designs WHERE tenant_id=$1 AND box_id=$2)) ORDER BY at DESC LIMIT $3) m ORDER BY at`, tenantID, boxID, twin.RoundsMax)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []twin.Round
	for rows.Next() {
		var r twin.Round
		if err := rows.Scan(&r.Text, pq.Array(&r.Meant)); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// twinRemoved are the points the twin picked in this box that the owner threw out, the newest first.
func (s *Store) twinRemoved(ctx context.Context, tenantID, boxID string) ([]string, error) {
	var out []string
	err := s.db.QueryRowContext(ctx, `SELECT ARRAY(SELECT n.saw FROM twin_corpus c JOIN twin_notes n ON n.corpus_id = c.id
		WHERE c.tenant_id=$1 AND c.kind='removed' AND c.box_id=$2 ORDER BY c.said_at DESC, n.position LIMIT $3)`, tenantID, boxID, twin.RemovedMax).Scan(pq.Array(&out))
	return out, err
}

// ResumeTwinRuns marks runs a stopped server left halfway as failed: the owner is already reviewing that version, so
// they do not run again.
func (s *Service) ResumeTwinRuns(ctx context.Context) {
	if _, err := s.store.db.ExecContext(ctx, `UPDATE twin_runs SET status='failed', error='the server restarted while it was testing', updated_at=now()
		WHERE status='testing' AND updated_at < now() - interval '2 minutes'`); err != nil {
		log.Printf("[twin] close unfinished runs: %v", err)
	}
}

// ---- REST ----

type twinFindingView struct {
	ID       string `json:"id"`
	Step     int    `json:"step"`
	Text     string `json:"text"`
	ImageURL string `json:"imageUrl,omitempty"`
}

// getTwin returns how far the twin got on a version and what it picked: the link's own version for someone who came
// by a review link, else the one waiting for review, or ?review=. A tester the box was sent out to does not see it:
// it is made of how the owner thinks.
func (a *REST) getTwin(c *gin.Context) {
	b := a.ownedBox(c)
	if b == nil {
		return
	}
	ctx := c.Request.Context()
	reviewID := c.Query("review")
	if g, guest := reviewGuest(ctx); guest {
		if g.publishID != "" {
			WriteError(c, userErr(http.StatusForbidden, "this is the box owner's review twin"))
			return
		}
		reviewID = g.claims.ReviewID
	} else if reviewID == "" {
		rev, err := a.svc.currentReview(ctx, b.ID)
		if errors.Is(err, ErrNotFound) {
			c.JSON(http.StatusOK, gin.H{"status": "none", "findings": []twinFindingView{}})
			return
		}
		if err != nil {
			WriteError(c, err)
			return
		}
		reviewID = rev.ID
	}
	var status, errText string
	err := a.svc.store.db.QueryRowContext(ctx, `SELECT status, error FROM twin_runs WHERE tenant_id=$1 AND box_id=$2 AND review_id=$3`, b.TenantID, b.ID, reviewID).Scan(&status, &errText)
	c.Header("Cache-Control", "no-store")
	if errors.Is(err, sql.ErrNoRows) {
		c.JSON(http.StatusOK, gin.H{"reviewId": reviewID, "status": "none", "findings": []twinFindingView{}})
		return
	}
	if err != nil {
		WriteError(c, err)
		return
	}
	rows, err := a.svc.store.db.QueryContext(ctx, `SELECT id, step, text, image_key FROM twin_findings WHERE review_id=$1 ORDER BY position`, reviewID)
	if err != nil {
		WriteError(c, err)
		return
	}
	defer rows.Close()
	findings := []twinFindingView{}
	for rows.Next() {
		var f twinFindingView
		var key string
		if err := rows.Scan(&f.ID, &f.Step, &f.Text, &key); err != nil {
			WriteError(c, err)
			return
		}
		if key != "" {
			if u, err := a.svc.artifacts.PresignGetStable(ctx, key, presignGetTTL); err == nil {
				f.ImageURL = u
			}
		}
		findings = append(findings, f)
	}
	if len(findings) > 0 {
		// from here on these points are in the report the owner is writing: the ones not sent were removed (settleTwinPoints)
		if _, err := a.svc.store.db.ExecContext(ctx, `UPDATE twin_findings SET shown_at=now() WHERE review_id=$1 AND shown_at IS NULL`, reviewID); err != nil {
			log.Printf("[twin] save that %s was seen: %v", reviewID, err)
		}
	}
	c.JSON(http.StatusOK, gin.H{"reviewId": reviewID, "status": status, "error": errText, "findings": findings})
}

// getTwinSettings is the review twin's part of the settings: on or off, and the rules it learned, each with the
// owner's words it came from.
func (a *REST) getTwinSettings(c *gin.Context) {
	tenantID := principal(c).TenantID
	ctx := c.Request.Context()
	off, err := a.svc.store.TwinOff(ctx, tenantID)
	if err != nil {
		WriteError(c, err)
		return
	}
	rules, err := a.svc.store.twinRules(ctx, tenantID)
	if err != nil {
		WriteError(c, err)
		return
	}
	removed := twinRemovedLabels[lang.Or(a.svc.tenantLanguage(ctx, tenantID), lang.ZhHant)]
	for _, r := range rules {
		for i := range r.Sources {
			if r.Sources[i].Kind == twin.KindRemoved {
				r.Sources[i].Where = removed
			}
		}
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, gin.H{"on": !off, "rules": rules})
}

// twinRemovedLabels is the line under the words of a rule's source that is a point the owner removed.
var twinRemovedLabels = map[string]string{
	lang.ZhHant: "驗收分身挑的，你刪掉了",
	lang.En:     "Raised by your review twin, deleted by you",
	lang.Ja:     "検収の分身が挙げ、あなたが削除",
	lang.Ko:     "검수 분신이 짚었고, 당신이 삭제함",
	lang.Vi:     "Bản sao kiểm thử nêu ra, bạn đã xóa",
}

func (a *REST) putTwinSettings(c *gin.Context) {
	var in struct {
		On *bool `json:"on"`
	}
	if err := c.ShouldBindJSON(&in); err != nil || in.On == nil {
		WriteError(c, userErr(http.StatusBadRequest, "on is true or false"))
		return
	}
	if err := a.svc.store.SetTwinOff(c.Request.Context(), principal(c).TenantID, !*in.On); err != nil {
		WriteError(c, err)
		return
	}
	a.getTwinSettings(c)
}

func (a *REST) deleteTwinRule(c *gin.Context) {
	res, err := a.svc.store.db.ExecContext(c.Request.Context(), `UPDATE twin_rules SET deleted_at=now() WHERE tenant_id=$1 AND id=$2 AND deleted_at IS NULL`,
		principal(c).TenantID, c.Param("ruleId"))
	if err != nil {
		WriteError(c, err)
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		WriteError(c, ErrNotFound)
		return
	}
	a.getTwinSettings(c)
}

func (a *REST) registerTwin(v1 gin.IRouter) {
	v1.GET("/boxes/:id/twin", a.getTwin)
	v1.GET("/twin", a.getTwinSettings)
	v1.PUT("/twin", a.putTwinSettings)
	v1.DELETE("/twin/rules/:ruleId", a.deleteTwinRule)
	v1.POST("/twin/corpus", a.postTwinCorpus)
}

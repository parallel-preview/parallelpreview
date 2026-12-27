package boxes

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"slices"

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
// does and then says what they would send back; nothing means it passes. What it picks (twin_findings) shows with the AI's
// side of that version, apart from the owner's own report. The owner ticks the points to change and sends those
// (sendTwin): they reach the AI as a report of the twin's own (SenderTwin). What the owner saw and did not send is
// remembered: it is not raised again on this line of work, and the persona learns from it (settleTwinPoints).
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
// was read from its pictures. The twin's own reports are not among them.
func (s *Store) twinRounds(ctx context.Context, tenantID, boxID string) ([]twin.Round, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT text, ARRAY(SELECT n.saw || ' → ' || n.want FROM twin_corpus c JOIN twin_notes n ON n.corpus_id = c.id
				WHERE c.tenant_id=$1 AND c.kind='report' AND c.report_id <> '' AND c.report_id = m.report_id ORDER BY n.position)
		FROM (SELECT text, report_id, at FROM box_messages WHERE tenant_id=$1 AND sender='human' AND COALESCE(report->'from'->>'kind','') <> $4
			AND (box_id=$2 OR design_id IN (SELECT id FROM designs WHERE tenant_id=$1 AND box_id=$2)) ORDER BY at DESC LIMIT $3) m ORDER BY at`, tenantID, boxID, twin.RoundsMax, SenderTwin)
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
// they do not run again. It also takes the twin's points out of the reports they were sent in (twin_apart.go).
func (s *Service) ResumeTwinRuns(ctx context.Context) {
	if _, err := s.store.db.ExecContext(ctx, `UPDATE twin_runs SET status='failed', error='the server restarted while it was testing', updated_at=now()
		WHERE status='testing' AND updated_at < now() - interval '2 minutes'`); err != nil {
		log.Printf("[twin] close unfinished runs: %v", err)
	}
	if err := s.takeSentTwinPointsApart(ctx); err != nil {
		log.Printf("[twin] take the twin's points out of reports: %v", err)
	}
}

// ---- REST ----

type twinFindingView struct {
	ID       string `json:"id"`
	Step     int    `json:"step"`
	Text     string `json:"text"`
	ImageURL string `json:"imageUrl,omitempty"`
	// Outcome is what the owner did with it: sent to the AI, removed (seen and not sent), or empty while undecided.
	Outcome string `json:"outcome,omitempty"`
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
	rows, err := a.svc.store.db.QueryContext(ctx, `SELECT id, step, text, image_key, outcome FROM twin_findings WHERE review_id=$1 ORDER BY position`, reviewID)
	if err != nil {
		WriteError(c, err)
		return
	}
	defer rows.Close()
	findings := []twinFindingView{}
	for rows.Next() {
		var f twinFindingView
		var key string
		if err := rows.Scan(&f.ID, &f.Step, &f.Text, &key, &f.Outcome); err != nil {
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
	c.JSON(http.StatusOK, gin.H{"reviewId": reviewID, "status": status, "error": errText, "findings": findings})
}

// twinPointsIn is the version and the points a request on the twin's points is about. ok is false when it was answered:
// a tester the box was sent out to has no part in the owner's twin, and a handover link covers its own version.
func (a *REST) twinPointsIn(c *gin.Context) (b *Box, reviewID string, points []string, ok bool) {
	if b = a.ownedBox(c); b == nil {
		return nil, "", nil, false
	}
	g, guest := reviewGuest(c.Request.Context())
	if guest && g.publishID != "" {
		WriteError(c, userErr(http.StatusForbidden, "this is the box owner's review twin"))
		return nil, "", nil, false
	}
	var in struct {
		ReviewID string   `json:"reviewId"`
		Points   []string `json:"points"`
	}
	if err := c.ShouldBindJSON(&in); err != nil || in.ReviewID == "" {
		WriteError(c, userErr(http.StatusBadRequest, "reviewId is required"))
		return nil, "", nil, false
	}
	if guest && !g.covers(in.ReviewID) {
		WriteError(c, userErr(http.StatusForbidden, "review access is for another review"))
		return nil, "", nil, false
	}
	return b, in.ReviewID, in.Points, true
}

// seeTwin: the person has the twin's points on a version in front of them. From here on, one they do not send is one
// they do not want (settleTwinPoints).
func (a *REST) seeTwin(c *gin.Context) {
	b, reviewID, _, ok := a.twinPointsIn(c)
	if !ok {
		return
	}
	if _, err := a.svc.store.db.ExecContext(c.Request.Context(), `UPDATE twin_findings f SET shown_at=now() FROM twin_runs r
		WHERE r.review_id = f.review_id AND r.tenant_id=$1 AND r.box_id=$2 AND f.review_id=$3 AND f.shown_at IS NULL`, b.TenantID, b.ID, reviewID); err != nil {
		WriteError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

// sendTwin hands the points the person ticked to the AI, as a report of the twin's own; the ones left unticked are
// thrown out. A version's points are sent once.
func (a *REST) sendTwin(c *gin.Context) {
	b, reviewID, points, ok := a.twinPointsIn(c)
	if !ok {
		return
	}
	ctx := c.Request.Context()
	by := a.svc.store.reportSender(ctx, a.reportAccount(c), nil)
	if err := a.svc.sendTwinPoints(ctx, b, reviewID, points, by); err != nil {
		WriteError(c, err)
		return
	}
	a.reportSent(c, reportTarget{tenantID: b.TenantID, box: b}, twinReportID(reviewID))
}

// twinReportID is the report the twin's points on this version go to the AI in: one per version.
func twinReportID(reviewID string) string { return "twin-" + reviewID }

func (s *Service) sendTwinPoints(ctx context.Context, b *Box, reviewID string, points []string, by *ReportSender) error {
	rows, err := s.store.db.QueryContext(ctx, `SELECT f.id, f.step, f.text, f.image_key FROM twin_findings f JOIN twin_runs r ON r.review_id = f.review_id
		WHERE r.tenant_id=$1 AND r.box_id=$2 AND f.review_id=$3 ORDER BY f.position`, b.TenantID, b.ID, reviewID)
	if err != nil {
		return err
	}
	defer rows.Close()
	report := HumanReport{ID: twinReportID(reviewID), ReviewID: reviewID, From: &ReportSender{Kind: SenderTwin},
		Notes: []json.RawMessage{}, Recordings: []json.RawMessage{}, Files: map[string]ReportFile{}}
	var images []MessageImage
	var sent []string
	for rows.Next() {
		var id, text, key string
		var step int
		if err := rows.Scan(&id, &step, &text, &key); err != nil {
			return err
		}
		if !slices.Contains(points, id) {
			continue
		}
		note := map[string]any{"id": twinNotePrefix + id, "text": text, "source": map[string]any{"kind": "attachment", "label": fmt.Sprintf("Review twin · step %d", step)}}
		if key != "" {
			name := fmt.Sprintf("point_%d", len(sent))
			report.Files[name] = ReportFile{Key: key, ContentType: "image/png"}
			note["image"] = name
			if len(images) < 4 {
				images = append(images, MessageImage{Key: key, ContentType: "image/png"})
			}
		}
		raw, _ := json.Marshal(note)
		report.Notes = append(report.Notes, raw)
		sent = append(sent, id)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(sent) == 0 {
		return userErr(http.StatusBadRequest, "tick at least one of the twin's points on this version")
	}
	_, inserted, summary, err := s.commitReport(ctx, reportTarget{tenantID: b.TenantID, box: b}, &report, images, 0)
	if err != nil || !inserted {
		return err
	}
	s.settleTwinPoints(context.WithoutCancel(ctx), b.TenantID, b.ID, reviewID, sent, ownWords(b.TenantID, by))
	s.recordNow(ctx, b, eventFields{Kind: EventSay, Summary: summary, Actor: ActorHuman})
	s.MarkReviewOpened(ctx, b, reviewID, ReviewOpenedReport)
	log.Printf("[twin] handed %d points to the AI tenant=%s box=%s review=%s", len(sent), b.TenantID, b.ID, reviewID)
	return nil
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

// twinRemovedLabels is the line under the words of a rule's source that is a point the owner did not send.
var twinRemovedLabels = map[string]string{
	lang.ZhHant: "驗收分身挑的，你沒送",
	lang.En:     "Raised by your review twin, not sent by you",
	lang.Ja:     "検収の分身が挙げ、あなたは送らなかった",
	lang.Ko:     "검수 분신이 짚었지만, 당신이 보내지 않음",
	lang.Vi:     "Bản sao kiểm thử nêu ra, bạn không gửi",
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
	v1.POST("/boxes/:id/twin/seen", a.seeTwin)
	v1.POST("/boxes/:id/twin/send", a.sendTwin)
	v1.GET("/twin", a.getTwinSettings)
	v1.PUT("/twin", a.putTwinSettings)
	v1.DELETE("/twin/rules/:ruleId", a.deleteTwinRule)
	v1.POST("/twin/corpus", a.postTwinCorpus)
}

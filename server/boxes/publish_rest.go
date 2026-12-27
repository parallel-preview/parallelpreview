package boxes

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/lib/pq"
	"github.com/parallel-preview/parallelpreview/twin"
)

// REST for published tests (publish.go). The publisher: GET/PUT/DELETE /v1/boxes/:id/publish, accept or decline,
// mark paid, view raw reports. A tester with the link (pb1) submits reports through the existing
// POST /v1/boxes/:id/reports (the publish target in reports.go), gets a claim code afterwards, and uses it to sign in
// to collect credits or leave a cash payout account.

func (a *REST) registerPublish(v1 gin.IRouter) {
	v1.GET("/boxes/:id/publish", a.getPublish)
	v1.PUT("/boxes/:id/publish", a.putPublish)
	v1.DELETE("/boxes/:id/publish", a.closePublish)
	v1.POST("/boxes/:id/publish/testers/:testerId/decision", a.decideTester)
	v1.POST("/boxes/:id/publish/testers/:testerId/paid", a.markTesterPaid)
	v1.GET("/boxes/:id/publish/testers/:testerId/reports", a.testerReports)
	v1.POST("/boxes/:id/publish/testers/:testerId/claim", a.claimTesterPoints)
	v1.POST("/boxes/:id/publish/testers/:testerId/account", a.saveTesterAccount)
}

// publishTesterRoute is what a person who came in through a published test link may use beyond guest access (reviewAccessAllowed): collecting credits and leaving an account after submitting a report.
func publishTesterRoute(method, route string) bool {
	return method == http.MethodPost && (route == "/v1/boxes/:id/publish/testers/:testerId/claim" || route == "/v1/boxes/:id/publish/testers/:testerId/account")
}

// ownerBox is the publisher's own box; a person who came in through the link cannot manage the published test.
func (a *REST) ownerBox(c *gin.Context) *Box {
	if _, guest := reviewGuest(c.Request.Context()); guest {
		WriteError(c, userErr(http.StatusForbidden, "only the box owner manages its tests"))
		return nil
	}
	return a.ownedBox(c)
}

type publishView struct {
	ID           string `json:"id"`
	Humans       int    `json:"humans"`
	RewardKind   string `json:"rewardKind"`
	RewardAmount int    `json:"rewardAmount"`
	AIs          int    `json:"ais"`
	AIAuto       bool   `json:"aiAuto"`
	ReportMode   string `json:"reportMode"`
	Link         string `json:"link,omitempty"`
	CreatedAt    string `json:"createdAt"`
	ClosedAt     string `json:"closedAt,omitempty"`
	HumansDone   int    `json:"humansDone"`
	AIsDone      int    `json:"aisDone"`
	AIsTesting   int    `json:"aisTesting"`
}

type findingView struct {
	ID       string          `json:"id"`
	Text     string          `json:"text"`
	ImageURL string          `json:"imageUrl,omitempty"`
	Source   json.RawMessage `json:"source"`
}

type testerView struct {
	ID        string          `json:"id"`
	Kind      string          `json:"kind"`
	Name      string          `json:"name"`
	Persona   json.RawMessage `json:"persona,omitempty"`
	ReviewID  string          `json:"reviewId"`
	Status    string          `json:"status"`
	Error     string          `json:"error,omitempty"`
	Decision  string          `json:"decision,omitempty"`
	Rewarded  bool            `json:"rewarded,omitempty"`
	Account   *CashAccount    `json:"account,omitempty"`
	HasRaw    bool            `json:"hasRaw"`
	CreatedAt string          `json:"createdAt"`
	Findings  []findingView   `json:"findings"`
	// Steps is how the AI tester tested this round: each step's frame, title and description (human testers have none).
	Steps []stepView `json:"steps,omitempty"`
	// Round is the AI tester's round number (incremented for each version tested when a review runs it automatically); Findings are the latest round's points.
	Round int `json:"round,omitempty"`
}

type stepView struct {
	N        int    `json:"n"`
	Title    string `json:"title"`
	Text     string `json:"text"`
	ImageURL string `json:"imageUrl,omitempty"`
	Width    int    `json:"width,omitempty"`
	Height   int    `json:"height,omitempty"`
}

// getPublish: the box's latest published test (open or closed) and each tester's organized findings; {publish:null} if never published.
func (a *REST) getPublish(c *gin.Context) {
	b := a.ownerBox(c)
	if b == nil {
		return
	}
	a.writePublish(c, b)
}

func (a *REST) writePublish(c *gin.Context, b *Box) {
	ctx := c.Request.Context()
	p, err := a.svc.store.LatestPublish(ctx, b.TenantID, b.ID)
	if errors.Is(err, ErrNotFound) {
		c.JSON(http.StatusOK, gin.H{"publish": nil, "testers": []testerView{}})
		return
	}
	if err != nil {
		WriteError(c, err)
		return
	}
	testers, err := a.svc.store.ListPublishTesters(ctx, p.ID)
	if err != nil {
		WriteError(c, err)
		return
	}
	findings, err := a.svc.store.ListPublishFindings(ctx, p.ID)
	if err != nil {
		WriteError(c, err)
		return
	}
	view := publishView{ID: p.ID, Humans: p.Humans, RewardKind: p.RewardKind, RewardAmount: p.RewardAmount, AIs: p.AIs, AIAuto: p.AIAuto,
		ReportMode: p.ReportMode, CreatedAt: p.CreatedAt.UTC().Format(time.RFC3339)}
	if p.ClosedAt != nil {
		view.ClosedAt = p.ClosedAt.UTC().Format(time.RFC3339)
	} else if view.Link, err = a.svc.PublishShareURL(ctx, b, p); err != nil {
		WriteError(c, err)
		return
	}
	out := make([]testerView, 0, len(testers))
	for _, t := range testers {
		tv := testerView{ID: t.ID, Kind: t.Kind, Name: t.Name, Persona: t.Persona, ReviewID: t.ReviewID, Status: t.Status, Error: t.Error,
			Decision: t.Decision, Rewarded: t.RewardedAt != nil, HasRaw: t.Kind == TesterHuman || len(t.Steps) > 2,
			CreatedAt: t.CreatedAt.UTC().Format(time.RFC3339), Findings: []findingView{}}
		if t.Kind == TesterHuman {
			view.HumansDone++
		} else if t.Status == TesterReady {
			view.AIsDone++
		} else if t.Status == TesterTesting || t.Status == TesterOrganizing {
			view.AIsTesting++
		}
		// Cash: the account is shown to the publisher only once accepted and not yet marked paid.
		if p.RewardKind == RewardCash && t.Decision == DecisionAccepted && t.RewardedAt == nil {
			tv.Account = a.svc.openAccount(t)
		}
		latest := -1 // every report from a human is listed; for an AI tester only the latest round
		if t.Kind == TesterAI {
			// The finished round is organized-1; while testing or after a failure it is the round being tested (or left unfinished).
			latest = max(t.Organized-1, 0)
			if t.Status != TesterReady {
				latest = t.Organized
			}
			tv.Round = latest + 1
			tv.Steps = a.stepViews(ctx, t.Steps)
		}
		for _, f := range findings[t.ID] {
			if latest >= 0 && f.ReportNo != latest {
				continue
			}
			fv := findingView{ID: f.ID, Text: f.Text, Source: f.Source}
			if f.ImageKey != "" {
				if url, err := a.svc.artifacts.PresignGetStable(ctx, f.ImageKey, presignGetTTL); err == nil {
					fv.ImageURL = url
				}
			}
			tv.Findings = append(tv.Findings, fv)
		}
		out = append(out, tv)
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, gin.H{"publish": view, "testers": out})
}

func (a *REST) putPublish(c *gin.Context) {
	b := a.ownerBox(c)
	if b == nil {
		return
	}
	var in PublishSettings
	if err := c.ShouldBindJSON(&in); err != nil {
		WriteError(c, userErr(http.StatusBadRequest, "invalid settings"))
		return
	}
	if _, err := a.svc.PublishBox(c.Request.Context(), b, in); err != nil {
		WriteError(c, err)
		return
	}
	a.writePublish(c, b)
}

func (a *REST) closePublish(c *gin.Context) {
	b := a.ownerBox(c)
	if b == nil {
		return
	}
	if err := a.svc.ClosePublish(c.Request.Context(), b); err != nil {
		WriteError(c, err)
		return
	}
	a.writePublish(c, b)
}

func (a *REST) decideTester(c *gin.Context) {
	b := a.ownerBox(c)
	if b == nil {
		return
	}
	var in struct {
		Accept *bool `json:"accept"`
	}
	if err := c.ShouldBindJSON(&in); err != nil || in.Accept == nil {
		WriteError(c, userErr(http.StatusBadRequest, "accept is true or false"))
		return
	}
	if err := a.svc.DecideTester(c.Request.Context(), b, c.Param("testerId"), *in.Accept); err != nil {
		WriteError(c, err)
		return
	}
	a.writePublish(c, b)
}

func (a *REST) markTesterPaid(c *gin.Context) {
	b := a.ownerBox(c)
	if b == nil {
		return
	}
	if err := a.svc.MarkCashPaid(c.Request.Context(), b, c.Param("testerId")); err != nil {
		WriteError(c, err)
		return
	}
	a.writePublish(c, b)
}

// testerReports: the raw reports one human tester sent, in the order sent (the same format the app uses for a person's own sent reports, with files as presigned URLs).
func (a *REST) testerReports(c *gin.Context) {
	b := a.ownerBox(c)
	if b == nil {
		return
	}
	ctx := c.Request.Context()
	t, _, err := a.svc.ownedTester(ctx, b, c.Param("testerId"))
	if err != nil {
		WriteError(c, err)
		return
	}
	if len(t.ReportIDs) == 0 {
		WriteError(c, ErrNotFound)
		return
	}
	views := make([]*HumanReport, 0, len(t.ReportIDs))
	for _, id := range t.ReportIDs {
		row, err := a.svc.store.reportRow(ctx, b.TenantID, id)
		if err != nil {
			WriteError(c, err)
			return
		}
		view, err := a.svc.HumanReportView(ctx, &row.report)
		if err != nil {
			WriteError(c, err)
			return
		}
		views = append(views, view)
	}
	c.JSON(http.StatusOK, gin.H{"reports": views})
}

// testerSelf is a tester who came in through the link acting on their own entry: it must be a published test link and the claim code must match.
func (a *REST) testerSelf(c *gin.Context) (*Box, string, bool) {
	g, guest := reviewGuest(c.Request.Context())
	if !guest || g.publishID == "" {
		WriteError(c, userErr(http.StatusForbidden, "open the test link to do this"))
		return nil, "", false
	}
	b := a.ownedBox(c)
	if b == nil {
		return nil, "", false
	}
	return b, c.Param("testerId"), true
}

func (a *REST) claimTesterPoints(c *gin.Context) {
	b, testerID, ok := a.testerSelf(c)
	if !ok {
		return
	}
	var in struct {
		Claim   string `json:"claim"`
		Account string `json:"account"`
	}
	if err := c.ShouldBindJSON(&in); err != nil || strings.TrimSpace(in.Account) == "" {
		WriteError(c, userErr(http.StatusBadRequest, "sign in to claim the points"))
		return
	}
	if err := a.svc.ClaimPoints(c.Request.Context(), b, testerID, in.Claim, strings.TrimSpace(in.Account)); err != nil {
		WriteError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

func (a *REST) saveTesterAccount(c *gin.Context) {
	b, testerID, ok := a.testerSelf(c)
	if !ok {
		return
	}
	var in struct {
		Claim string `json:"claim"`
		CashAccount
	}
	if err := c.ShouldBindJSON(&in); err != nil {
		WriteError(c, userErr(http.StatusBadRequest, "name, bank and account number are required"))
		return
	}
	if err := a.svc.SaveCashAccount(c.Request.Context(), b, testerID, in.Claim, in.CashAccount); err != nil {
		WriteError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

// testerReportSent is the reply after a tester submits: the id of their entry, the claim code (sent when signing in to collect credits or leaving an account), and the reward.
func (a *REST) testerReportSent(c *gin.Context, t reportTarget, reportID string) {
	ctx := c.Request.Context()
	var testerID string
	err := a.svc.store.db.QueryRowContext(ctx, `SELECT id FROM publish_testers WHERE publish_id=$1 AND $2 = ANY(report_ids)`, t.publishID, reportID).Scan(&testerID)
	if err != nil {
		WriteError(c, err)
		return
	}
	p, err := a.svc.store.GetPublish(ctx, t.tenantID, t.publishID)
	if err != nil {
		WriteError(c, err)
		return
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, gin.H{"ok": true, "reportId": reportID, "testerId": testerID, "claim": a.svc.testerClaim(testerID),
		"rewardKind": p.RewardKind, "rewardAmount": p.RewardAmount})
}

// ---- Receiving tester reports (called by reports.go's commitReport inside its transaction) ----

// testerKey identifies one tester: the signed-in account, or this device's guest id; with neither, only this report counts.
func testerKey(report *HumanReport) string {
	if from := report.From; from != nil {
		if from.Kind == SenderAccount && from.TenantID != "" {
			return "account:" + from.TenantID
		}
		if from.GuestID != "" {
			return "guest:" + from.GuestID
		}
	}
	return "report:" + report.ID
}

func testerName(report *HumanReport) string {
	if report.From != nil {
		return strings.TrimSpace(report.From.Name)
	}
	return ""
}

// admitTester locks the published test, confirms it is still open, and returns the tester for this report: the same
// person (testerKey) sending again gets their existing entry (locked, existing); a new tester needs a free place.
func (s *Store) admitTester(ctx context.Context, tx *sql.Tx, t reportTarget, report *HumanReport) (tester *PublishTester, existing bool, err error) {
	var humans int
	var closed sql.NullTime
	err = tx.QueryRowContext(ctx, `SELECT humans, closed_at FROM publishes WHERE id=$1 AND tenant_id=$2 FOR UPDATE`, t.publishID, t.tenantID).Scan(&humans, &closed)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && closed.Valid) {
		return nil, false, userErr(http.StatusGone, "this test has closed")
	}
	if err != nil {
		return nil, false, err
	}
	key := testerKey(report)
	tester, err = scanTester(tx.QueryRowContext(ctx, `SELECT `+testerCols+` FROM publish_testers WHERE publish_id=$1 AND kind='human' AND guest_key=$2 FOR UPDATE`, t.publishID, key))
	if err == nil {
		return tester, true, nil
	}
	if !errors.Is(err, ErrNotFound) {
		return nil, false, err
	}
	taken, err := s.publishHumansTaken(ctx, tx, t.publishID)
	if err != nil {
		return nil, false, err
	}
	if taken >= humans {
		return nil, false, userErr(http.StatusConflict, "all tester places are taken")
	}
	return &PublishTester{ID: "tst_" + NewID(), PublishID: t.publishID, TenantID: t.tenantID, Kind: TesterHuman, ReviewID: report.ReviewID,
		GuestKey: key, Name: testerName(report), ReportIDs: []string{report.ID}, Status: TesterOrganizing}, false, nil
}

func (s *Store) insertTester(ctx context.Context, tx *sql.Tx, t *PublishTester) error {
	var persona any
	if len(t.Persona) > 0 {
		persona = []byte(t.Persona)
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO publish_testers(id,publish_id,tenant_id,kind,review_id,guest_key,name,report_ids,persona,status)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`, t.ID, t.PublishID, t.TenantID, t.Kind, t.ReviewID, t.GuestKey, t.Name, pq.Array(t.ReportIDs), persona, t.Status)
	return err
}

// appendTesterReport appends another report from the same person to their entry, waiting to be organized; the name follows the latest submission.
func (s *Store) appendTesterReport(ctx context.Context, tx *sql.Tx, testerID, reportID, name string) error {
	_, err := tx.ExecContext(ctx, `UPDATE publish_testers SET report_ids=array_append(report_ids, $2), name=COALESCE(NULLIF($3, ''), name),
		status='organizing', error='', updated_at=now() WHERE id=$1`, testerID, reportID, name)
	return err
}

// LatestPublish is the box's latest published test (open ones first); ErrNotFound if never published.
func (s *Store) LatestPublish(ctx context.Context, tenantID, boxID string) (*Publish, error) {
	return scanPublish(s.db.QueryRowContext(ctx, `SELECT `+publishCols+` FROM publishes WHERE tenant_id=$1 AND box_id=$2
		ORDER BY closed_at IS NULL DESC, created_at DESC LIMIT 1`, tenantID, boxID))
}

// ResumePublishWork picks up testers left half-organized at startup (the previous control stopped while organizing); AI testers interrupted mid-test retest this version.
func (s *Service) ResumePublishWork(ctx context.Context) {
	s.resumeAITesters(ctx)
	rows, err := s.store.db.QueryContext(ctx, `SELECT tenant_id, id FROM publish_testers WHERE status='organizing' AND kind='human'`)
	if err != nil {
		log.Printf("[publish] resume organizing testers: %v", err)
		return
	}
	defer rows.Close()
	for rows.Next() {
		var tenantID, testerID string
		if rows.Scan(&tenantID, &testerID) == nil {
			s.organizeAsync(tenantID, testerID)
		}
	}
}

// stepViews turns each step an AI tester recorded into its view form (screenshots as URLs).
func (a *REST) stepViews(ctx context.Context, raw json.RawMessage) []stepView {
	var steps []twin.Step
	if json.Unmarshal(raw, &steps) != nil {
		return nil
	}
	out := make([]stepView, 0, len(steps))
	for _, st := range steps {
		v := stepView{N: st.N, Title: st.Title, Text: st.Text, Width: st.Width, Height: st.Height}
		if st.ImageKey != "" {
			if u, err := a.svc.artifacts.PresignGetStable(ctx, st.ImageKey, presignGetTTL); err == nil {
				v.ImageURL = u
			}
		}
		out = append(out, v)
	}
	return out
}

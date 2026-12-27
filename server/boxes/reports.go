package boxes

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"regexp"
	"slices"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/parallel-preview/parallelpreview/server/lang"
)

const reportMaxBytes = 128 << 20

var reportIDPattern = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,80}$`)

type ReportFile struct {
	Key         string `json:"key,omitempty"`
	URL         string `json:"url,omitempty"`
	ContentType string `json:"contentType"`
}
type HumanReport struct {
	ID         string                `json:"id"`
	ReviewID   string                `json:"reviewId,omitempty"`
	Text       string                `json:"text"`
	Notes      []json.RawMessage     `json:"notes"`
	Recordings []json.RawMessage     `json:"recordings"`
	Files      map[string]ReportFile `json:"files"`
	// Device is the device that sent the report (where the reviewer actually looked); later handoffs pick the browser engine from it (reviewer_device.go).
	Device *ReportDevice `json:"device,omitempty"`
	// From is who sent it (report_sender.go): filled in by the backend on receipt; accounts from the verified identity, guests keep only the guest id and name they reported.
	From *ReportSender `json:"from,omitempty"`
	// Passed means the person pressed "Done with this", passing this version (passReport): only the backend records it; submitted reports never count as passed.
	Passed bool `json:"passed,omitempty"`
}

// ReportDevice records only the User-Agent: engine and device name are both derived from it.
type ReportDevice struct {
	UserAgent string `json:"userAgent"`
}

// Report URLs are signed when read, so a delayed AI still gets usable recording links.
func (s *Service) HumanReportView(ctx context.Context, report *HumanReport) (*HumanReport, error) {
	if report == nil || report.ID == "" {
		return nil, nil
	}
	out := *report
	out.Files = make(map[string]ReportFile, len(report.Files))
	for name, file := range report.Files {
		url, err := s.artifacts.PresignGetStable(ctx, file.Key, presignGetTTL)
		if err != nil {
			return nil, err
		}
		out.Files[name] = ReportFile{URL: url, ContentType: file.ContentType}
	}
	return &out, nil
}

func reportContentType(data []byte, hinted string) string {
	// The replay from the product page's review toolbar (rrweb events as JSON, gzipped).
	if len(data) >= 3 && data[0] == 0x1f && data[1] == 0x8b && data[2] == 0x08 {
		return "application/gzip"
	}
	if kind, _, ok := DetectImage(data); ok {
		return kind
	}
	if len(data) >= 12 && string(data[4:8]) == "ftyp" {
		if strings.HasPrefix(hinted, "audio/mp4") {
			return "audio/mp4"
		}
		return "video/mp4"
	}
	if bytes.HasPrefix(data, []byte{0x1a, 0x45, 0xdf, 0xa3}) {
		if strings.HasPrefix(hinted, "audio/webm") {
			return "audio/webm"
		}
		return "video/webm"
	}
	if bytes.HasPrefix(data, []byte("OggS")) {
		return "audio/ogg"
	}
	if len(data) >= 12 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WAVE" {
		return "audio/wav"
	}
	return ""
}

// reportTarget is what a report is about: a box (handoffs, messages to the box) or a design (designID, one version of that design; designs are not tied to a box, so their reports carry no box).
type reportTarget struct {
	tenantID string
	box      *Box
	designID string
	// publishID is set for reports sent through a published test link (box is set too): stored as sender='tester', for the publisher, not sent to the AI (publish.go).
	publishID string
}

// id is this target's value in its box_messages column, and the target id used for receipt tokens and delivery event ids.
func (t reportTarget) id() string {
	if t.box != nil {
		return t.box.ID
	}
	return t.designID
}

// column is the box_messages column that points at this target.
func (t reportTarget) column() string {
	if t.box != nil {
		return "box_id"
	}
	return "design_id"
}

// filePrefix is where report attachments live in artifacts (under messages/<tenant>/: not counted toward storage, expires with the messages).
func (t reportTarget) filePrefix() string {
	if t.box != nil {
		return MessagePrefix(t.tenantID) + t.box.ID + "/reports/"
	}
	return MessagePrefix(t.tenantID) + "designs/" + t.designID + "/reports/"
}

// sendReport: POST /v1/boxes/:id/reports, a report on a box (handoffs, messages to the box), recorded as sent by reportAccount.
func (a *REST) sendReport(c *gin.Context) {
	b := a.ownedBox(c)
	if b == nil {
		return
	}
	t := reportTarget{tenantID: b.TenantID, box: b}
	if g, guest := reviewGuest(c.Request.Context()); guest {
		t.publishID = g.publishID
	}
	a.acceptReport(c, t, a.reportAccount(c))
}

// reportAccount is the signed-in account of whoever reports on a box (sends feedback, presses Done with this): someone who came through a
// handoff link is a guest, recorded as the account this device is signed into (reviewGuestAccount), or nil if none; otherwise it is the box owner.
func (a *REST) reportAccount(c *gin.Context) *Principal {
	if _, guest := reviewGuest(c.Request.Context()); guest {
		return a.reviewGuestAccount(c)
	}
	p := principal(c)
	return &p
}

// sendDesignReport: POST /v1/designs/:id/reports, a report on one version of a design (report.reviewId is that version's dsn_ id).
// Anyone with the link can send feedback without signing in: recorded as the signed-in account if present, otherwise as a guest. The report is
// stored under the account that drew it and goes back to the AI conversation that drew that version.
func (a *REST) sendDesignReport(c *gin.Context) {
	account, ok := a.optionalAccount(c)
	if !ok {
		return
	}
	tenantID, err := a.svc.store.designTenant(c.Request.Context(), c.Param("id"))
	if err != nil {
		WriteError(c, err)
		return
	}
	a.acceptReport(c, reportTarget{tenantID: tenantID, designID: c.Param("id")}, account)
}

func (s *Store) reportExists(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, t reportTarget, reportID string) (bool, error) {
	var exists bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM box_messages WHERE tenant_id=$1 AND `+t.column()+`=$2 AND report_id=$3)`, t.tenantID, t.id(), reportID).Scan(&exists)
	return exists, err
}

// reviewFeedbackText is the line a box report gives the AI: the person replied after using this version, so the next version is the product
// changed as asked, tried, and handed over again with sandbox_review; draw a draft only if the report asks for one.
func reviewFeedbackText(summary string) string {
	return fmt.Sprintf("Review feedback: %s. Read the attached report, including timestamps and files. "+
		"The person tried this version in the box: change the build as asked, try it, then hand the next version over with sandbox_review, "+
		"with no draft (sandbox_draft) or approval question first; draw a draft only when this feedback asks for one.", summary)
}

// twinFeedbackText is the line the review twin's points give the AI; senderNote says whose they are.
func twinFeedbackText(summary string) string {
	return fmt.Sprintf("Review feedback: %s. Read the attached report and its pictures: "+
		"change the build as asked, try it, then hand the next version over with sandbox_review, "+
		"with no draft (sandbox_draft) or approval question first.", summary)
}

// reviewPassedText is the line given to the AI when the person presses "Done with this": this version passes as it is, nothing to change, no next version needed.
const reviewPassedText = "Review passed: the person tried this version and pressed Done with this, passing it as it is with no changes asked. " +
	"It needs no next version."

// reviewPassedLabels is the text of the "Done with this" button (the app's boxesReviewDone), stored as the report's content in the account's language: the app's "human" round shows this line and whether the AI received it.
var reviewPassedLabels = map[string]string{
	lang.ZhHant: "驗完了",
	lang.En:     "Done with this",
	lang.Ja:     "確認しました",
	lang.Ko:     "확인했어요",
	lang.Vi:     "Đã xem xong",
}

// reviewPassedLabel is "Done with this" in this language; unknown languages use English.
func reviewPassedLabel(language string) string {
	return reviewPassedLabels[lang.Or(language, lang.En)]
}

// passReport is the report recorded when the person presses "Done with this"; it takes the same path back to the handoff's conversation as feedback
// (bound local hook, feedback card, fromHuman on the next tool call). The report id derives from the handoff: one per handoff.
func passReport(reviewID, language string, from *ReportSender) HumanReport {
	return HumanReport{ID: "passed-" + reviewID, ReviewID: reviewID, Text: reviewPassedLabel(language), Passed: true,
		Notes: []json.RawMessage{}, Recordings: []json.RawMessage{}, Files: map[string]ReportFile{}, From: from}
}

// All notes, timed transcripts and media enter the human→AI queue in one transaction.
// A stable client report ID makes retrying after a lost response safe.
// account is the sender's signed-in account; nil for a guest (report_sender.go).
func (a *REST) acceptReport(c *gin.Context, t reportTarget, account *Principal) {
	ctx := c.Request.Context()
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, reportMaxBytes)
	if err := c.Request.ParseMultipartForm(4 << 20); err != nil {
		WriteError(c, userErr(400, "invalid report or report exceeds 128 MB"))
		return
	}
	defer c.Request.MultipartForm.RemoveAll()
	raw := c.PostForm("report")
	var report HumanReport
	if len(raw) > 2<<20 || json.Unmarshal([]byte(raw), &report) != nil || !reportIDPattern.MatchString(report.ID) || len(report.Notes) > 40 || len(report.Recordings) > 10 || len([]rune(report.Text)) > 2000 {
		WriteError(c, userErr(400, "invalid report"))
		return
	}
	if strings.TrimSpace(report.Text) == "" && len(report.Notes) == 0 && len(report.Recordings) == 0 {
		WriteError(c, userErr(400, "report is empty"))
		return
	}
	report.From = a.svc.store.reportSender(ctx, account, report.From)
	report.Passed = false
	if report.Device != nil {
		if ua := CleanReviewerUserAgent(report.Device.UserAgent); ua != "" {
			report.Device = &ReportDevice{UserAgent: ua}
		} else {
			report.Device = nil
		}
	}
	isDesign := strings.HasPrefix(report.ReviewID, DesignIDPrefix)
	switch {
	case t.box != nil && isDesign:
		// Designs are not tied to boxes: design reports have a single entry point, and the box page's design tab sends there too
		WriteError(c, userErr(400, "feedback on a design goes to /v1/designs/<designId>/reports"))
		return
	case t.box == nil && !isDesign:
		WriteError(c, userErr(400, "reviewId is required: the id of the design version (dsn_…) this feedback is about"))
		return
	}
	exists, err := a.svc.store.reportExists(ctx, a.svc.store.db, t, report.ID)
	if err != nil {
		WriteError(c, err)
		return
	}
	if exists {
		a.reportAccepted(c, t, report.ID)
		return
	}
	report.Files = map[string]ReportFile{}
	var stored []string
	committed := false
	defer func() {
		if !committed {
			for _, key := range stored {
				_ = a.svc.artifacts.Delete(context.WithoutCancel(ctx), key)
			}
		}
	}()
	if len(c.Request.MultipartForm.File) > 60 {
		WriteError(c, userErr(400, "too many files"))
		return
	}
	for name, files := range c.Request.MultipartForm.File {
		if !reportIDPattern.MatchString(name) || len(files) != 1 {
			WriteError(c, userErr(400, "invalid file name"))
			return
		}
		f, err := files[0].Open()
		if err != nil {
			WriteError(c, err)
			return
		}
		data, err := io.ReadAll(io.LimitReader(f, 112<<20+1))
		f.Close()
		if err != nil || len(data) > 112<<20 {
			WriteError(c, userErr(400, "file exceeds 112 MB"))
			return
		}
		kind := reportContentType(data, files[0].Header.Get("Content-Type"))
		if kind == "" {
			WriteError(c, userErr(400, "unsupported report file"))
			return
		}
		key := t.filePrefix() + NewID() + "-" + name
		if err := a.svc.artifacts.Put(ctx, key, kind, data); err != nil {
			WriteError(c, err)
			return
		}
		stored = append(stored, key)
		report.Files[name] = ReportFile{Key: key, ContentType: kind}
	}
	// Check file references before accepting a report; no silent missing attachments.
	for _, items := range [][]json.RawMessage{report.Notes, report.Recordings} {
		for _, item := range items {
			var refs map[string]json.RawMessage
			if json.Unmarshal(item, &refs) != nil {
				WriteError(c, userErr(400, "invalid report item"))
				return
			}
			for _, field := range []string{"image", "video", "audio", "replay"} {
				if value, ok := refs[field]; ok {
					var name string
					if json.Unmarshal(value, &name) != nil {
						WriteError(c, userErr(400, "invalid file reference"))
						return
					}
					if name != "" {
						file, ok := report.Files[name]
						if !ok {
							WriteError(c, userErr(400, "missing attachment %s", name))
							return
						}
						// A replay is always gzipped JSON; images, video and audio cannot pass gzip off as themselves.
						if (field == "replay") != (file.ContentType == "application/gzip") {
							WriteError(c, userErr(400, "attachment %s is not a valid %s", name, field))
							return
						}
					}
				}
			}
		}
	}
	sender := report.From
	var twinSent []string
	if t.box != nil && t.publishID == "" {
		points, err := a.svc.store.twinPoints(ctx, report.ReviewID)
		if err != nil {
			WriteError(c, err)
			return
		}
		var theirs *HumanReport
		if theirs, twinSent = takeTwinPoints(&report, points); theirs != nil {
			if _, _, _, err := a.svc.commitReport(ctx, t, theirs, noteImages(theirs), 0); err != nil {
				WriteError(c, err)
				return
			}
			stored = withoutFiles(stored, theirs)
		}
	}
	// With a replay and a box that can play it (boxd reports replay-render): record "video being generated" first, and ReplayRenderer fills in video when done. Designs have no box to play in.
	replayPending := 0
	if t.box != nil && slices.Contains(t.box.BoxdFeatures, FeatureReplayRender) {
		for i, item := range report.Recordings {
			var fields map[string]json.RawMessage
			if json.Unmarshal(item, &fields) != nil {
				continue
			}
			var replay, video string
			_ = json.Unmarshal(fields["replay"], &replay)
			_ = json.Unmarshal(fields["video"], &video)
			if replay == "" || video != "" {
				continue
			}
			fields["replayVideo"], _ = json.Marshal("pending")
			if raw, err := json.Marshal(fields); err == nil {
				report.Recordings[i] = raw
				replayPending++
			}
		}
	}
	organize, inserted, summary, err := a.svc.commitReport(ctx, t, &report, noteImages(&report), replayPending)
	if err != nil {
		WriteError(c, err)
		return
	}
	if !inserted {
		a.reportAccepted(c, t, report.ID)
		return
	}
	committed = true
	if t.publishID != "" {
		log.Printf("[publish] tester report tenant=%s box=%s publish=%s report=%s organize=%q", t.tenantID, t.box.ID, t.publishID, report.ID, organize)
		a.svc.KickRecordingViews(t.tenantID, report)
		if organize != "" {
			a.svc.organizeAsync(t.tenantID, organize)
		}
		a.reportAccepted(c, t, report.ID)
		return
	}
	if t.box != nil {
		a.svc.recordNow(ctx, t.box, eventFields{Kind: EventSay, Summary: summary, Actor: ActorHuman})
		if report.ReviewID != "" {
			a.svc.MarkReviewOpened(ctx, t.box, report.ReviewID, ReviewOpenedReport)
		}
		log.Printf("[review] report tenant=%s box=%s review=%s report=%s client=%s", t.tenantID, t.box.ID, report.ReviewID, report.ID, a.svc.reportClient(ctx, t, report.ReviewID))
	} else {
		log.Printf("[design] report tenant=%s design=%s version=%s report=%s client=%s", t.tenantID, t.designID, report.ReviewID, report.ID, a.svc.reportClient(ctx, t, report.ReviewID))
	}
	if len(twinSent) > 0 {
		a.svc.settleTwinPoints(context.WithoutCancel(ctx), t.tenantID, t.box.ID, report.ReviewID, twinSent, ownWords(t.tenantID, sender))
	}
	// The owner's own reports are also material for the review twin to learn the person's style (twin_learn.go)
	a.svc.addTwinReport(context.WithoutCancel(ctx), t, &report)
	// Recording thumbnails, laser-pointer and click-moment frames: ask the recording view service to start capturing now, so they are mostly ready by the time the AI reads the report.
	a.svc.KickRecordingViews(t.tenantID, report)
	a.reportSent(c, t, report.ID)
}

// reportAccepted is the reply after accepting a report: a tester report for the publisher returns the tester's own entry (publish_rest.go); everything else returns the usual receipt.
func (a *REST) reportAccepted(c *gin.Context, t reportTarget, reportID string) {
	if t.publishID != "" {
		a.testerReportSent(c, t, reportID)
		return
	}
	a.reportSent(c, t, reportID)
}

// reportSummary is a report in one line: what the person wrote, else how much is in it.
func reportSummary(report *HumanReport) string {
	if text := strings.TrimSpace(report.Text); text != "" {
		return text
	}
	return fmt.Sprintf("%d annotated notes and %d recordings", len(report.Notes), len(report.Recordings))
}

// commitReport records one report, with files already stored, in a single transaction: closes the handoff's round (or accepts it as a follow-up)
// and writes box_messages. A tester report from a published link is stored as sender='tester', creating that tester or appending to their
// existing entry; organize is the tester to start organizing (empty if already organizing: that pass picks this one up). inserted false means
// the same report was already accepted (a resend). Both reports sent from the app (acceptReport) and organized published-test findings handed
// straight to the AI (sendFindingsToAI) and the points ticked among the review twin's (sendTwinPoints) go through here.
func (s *Service) commitReport(ctx context.Context, t reportTarget, report *HumanReport, images []MessageImage, replayPending int) (organize string, inserted bool, summary string, err error) {
	imageJSON, _ := json.Marshal(images)
	if images == nil {
		imageJSON = []byte("[]")
	}
	tx, err := s.store.db.BeginTx(ctx, nil)
	if err != nil {
		return "", false, "", err
	}
	defer tx.Rollback()
	// Serialize report submissions for this box or design, then recheck idempotency after acquiring the lock.
	lockTable := "boxes"
	if t.box == nil {
		lockTable = "designs"
	}
	var lockedID string
	if err := tx.QueryRowContext(ctx, `SELECT id FROM `+lockTable+` WHERE id=$1 AND tenant_id=$2 FOR UPDATE`, t.id(), t.tenantID).Scan(&lockedID); err != nil {
		return "", false, "", err
	}
	exists, err := s.store.reportExists(ctx, tx, t, report.ID)
	if err != nil {
		return "", false, "", err
	}
	if exists {
		return "", false, "", nil
	}
	// A tester from a published link: their entry is still open and has room (a repeat sender appends to their entry); the report is stored for the publisher and never touches the handoff
	var tester *PublishTester
	var existing bool
	if t.publishID != "" {
		if tester, existing, err = s.store.admitTester(ctx, tx, t, report); err != nil {
			return "", false, "", err
		}
	}

	// A report on one version of a design (draft): reviewId is that version's id, and no handoff is touched (designs need no passing or finalizing).
	var design *designRef
	if t.box == nil {
		if design, err = designForReport(ctx, tx, t.tenantID, t.designID, report.ReviewID); err != nil {
			return "", false, "", err
		}
	}
	// Older Apps could omit the review ID when a saved recording belonged to
	// an earlier round. Resolve the active handoff while holding the box lock,
	// so the durable report still reaches that review's original consumer.
	// With no waiting handoff, the round that already took feedback (and has no newer handoff) takes it as a follow-up.
	if t.box != nil && t.publishID == "" && report.ReviewID == "" {
		err := tx.QueryRowContext(ctx, `SELECT id FROM reviews
			WHERE tenant_id=$1 AND box_id=$2 AND status='waiting'
			ORDER BY created_at DESC LIMIT 1 FOR UPDATE`, t.tenantID, t.box.ID).Scan(&report.ReviewID)
		if errors.Is(err, sql.ErrNoRows) {
			err = tx.QueryRowContext(ctx, `SELECT r.id FROM reviews r
				WHERE r.tenant_id=$1 AND r.box_id=$2 AND `+followUpReviewCond, t.tenantID, t.box.ID).Scan(&report.ReviewID)
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return "", false, "", err
		}
	}
	if t.box != nil && t.publishID == "" && report.ReviewID != "" {
		result, err := tx.ExecContext(ctx, personClosesReviewSQL+` WHERE id=$1 AND box_id=$2 AND tenant_id=$3 AND status='waiting'`, report.ReviewID, t.box.ID, t.tenantID)
		if err != nil {
			return "", false, "", err
		}
		n, _ := result.RowsAffected()
		if n == 0 {
			// The person adds more while the AI is still working on earlier feedback: the round is already closed, so accept it and bind it to the same round, back to the original conversation.
			// Someone with a handoff link: the same link may have gone to several people, so after another one sent feedback or passed it and before the AI hands over the next version, this round still accepts (latestClosedReviewCond).
			cond := followUpReviewCond
			if _, guest := reviewGuest(ctx); guest {
				cond = latestClosedReviewCond
			}
			var followUp bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM reviews r
				WHERE r.tenant_id=$1 AND r.box_id=$2 AND r.id=$3 AND `+cond+`)`, t.tenantID, t.box.ID, report.ReviewID).Scan(&followUp); err != nil {
				return "", false, "", err
			}
			if !followUp {
				return "", false, "", userErr(409, "the review changed; keep your draft and reopen the box")
			}
		}
	}
	summary = reportSummary(report)
	text := reviewFeedbackText(summary)
	switch {
	case design != nil:
		text = design.feedbackText(summary)
	case report.From != nil && report.From.Kind == SenderTwin:
		text = twinFeedbackText(summary)
	}
	text += senderNote(report.From, t.tenantID)
	if replayPending > 0 {
		text += replayPendingNote
	}
	reportJSON, _ := json.Marshal(*report)
	insert := `INSERT INTO box_messages(tenant_id,box_id,sender,text,images,report,report_id) VALUES($1,$2,'human',$3,$4,$5,$6) ON CONFLICT (tenant_id,box_id,report_id) WHERE report_id IS NOT NULL DO NOTHING`
	if t.publishID != "" {
		insert = strings.Replace(insert, `'human'`, `'tester'`, 1)
		text = "Tester report: " + summary + senderNote(report.From, t.tenantID)
	}
	if t.box == nil {
		insert = `INSERT INTO box_messages(tenant_id,design_id,sender,text,images,report,report_id) VALUES($1,$2,'human',$3,$4,$5,$6) ON CONFLICT (tenant_id,design_id,report_id) WHERE design_id IS NOT NULL AND report_id IS NOT NULL DO NOTHING`
	}
	result, err := tx.ExecContext(ctx, insert, t.tenantID, t.id(), text, imageJSON, reportJSON, report.ID)
	if err != nil {
		return "", false, "", err
	}
	n, _ := result.RowsAffected()
	if n == 0 {
		return "", false, "", nil
	}
	if tester != nil {
		if existing {
			err = s.store.appendTesterReport(ctx, tx, tester.ID, report.ID, testerName(report))
		} else {
			err = s.store.insertTester(ctx, tx, tester)
		}
		if err != nil {
			return "", false, "", err
		}
		if !existing || tester.Status != TesterOrganizing {
			organize = tester.ID
		}
	}
	if err := tx.Commit(); err != nil {
		return "", false, "", err
	}
	return organize, true, summary, nil
}

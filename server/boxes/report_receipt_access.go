package boxes

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
)

// A submitted review no longer grants screen or box access. This independent
// capability only reads the receipt of the exact submitted report for seven days.
const reportReceiptTokenVersion = "rr1"
const ReportReceiptTTL = 7 * 24 * time.Hour
const reportReceiptRoute = "/v1/boxes/:id/reports/:reportId/receipt"

// designReportReceiptRoute is the receipt for a report on a design (designs are not tied to a box); the target id in the token is the design's id.
const designReportReceiptRoute = "/v1/designs/:id/reports/:reportId/receipt"

var ErrTokenReport = errors.New("receipt token is for another report")

type ReportReceiptToken struct {
	// BoxID is the report's target: the box id, or for a report on a design, the design's id (dsg_).
	BoxID    string
	ReportID string
	Exp      time.Time
}

func reportReceiptPayload(boxID, reportID string, exp time.Time) string {
	return reportReceiptTokenVersion + "." + boxID + "." + reportID + "." + strconv.FormatInt(exp.Unix(), 10)
}

func (s *Signer) MintReportReceiptToken(boxID, reportID string, exp time.Time) string {
	p := reportReceiptPayload(boxID, reportID, exp)
	return p + "." + signPayload(s.derive("report-receipt", boxID), p)
}

func (s *Signer) VerifyReportReceiptToken(boxID, reportID, token string, now time.Time) (ReportReceiptToken, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 5 || parts[0] != reportReceiptTokenVersion || parts[1] == "" || !reportIDPattern.MatchString(parts[2]) || parts[4] == "" {
		return ReportReceiptToken{}, ErrTokenFormat
	}
	exp, err := strconv.ParseInt(parts[3], 10, 64)
	if err != nil {
		return ReportReceiptToken{}, ErrTokenFormat
	}
	claims := ReportReceiptToken{BoxID: parts[1], ReportID: parts[2], Exp: time.Unix(exp, 0)}
	want := signPayload(s.derive("report-receipt", claims.BoxID), reportReceiptPayload(claims.BoxID, claims.ReportID, claims.Exp))
	if subtle.ConstantTimeCompare([]byte(want), []byte(parts[4])) != 1 {
		return ReportReceiptToken{}, ErrTokenSig
	}
	if claims.BoxID != boxID {
		return ReportReceiptToken{}, ErrTokenBox
	}
	if claims.ReportID != reportID {
		return ReportReceiptToken{}, ErrTokenReport
	}
	if !now.Before(claims.Exp) {
		return ReportReceiptToken{}, ErrTokenExpired
	}
	return claims, nil
}

// DeliveredAt means that the full report reached a host/tool. Only the read
// dispatch state is the original host's read ACK; neither means work is done.
// Host is the AI client label (codex, claude-code, ...) of the registered host that
// leased the report. HostInactive means that host's local relay found the original
// conversation not running while the report waits for it (Claude Desktop stops
// idle sessions); the conversation takes it once the person sends it a message.
// Conversation says this round's AI is a remote client with a feedback card in its conversation
// (feedback_card.go), so the page can send the person back there.
type ReportReceipt struct {
	ReportID      string              `json:"reportId"`
	ReportedAt    time.Time           `json:"reportedAt"`
	DeliveredAt   *time.Time          `json:"deliveredAt"`
	DispatchState string              `json:"dispatchState"`
	Host          string              `json:"host,omitempty"`
	HostInactive  bool                `json:"hostInactive,omitempty"`
	Conversation  *ReportConversation `json:"conversation,omitempty"`
}

// ReportConversation: Client is which AI (chatgpt, claude, codex...); CardOpen means the card in the conversation was open within the last minute; SentAt is when the card pasted the feedback back into the conversation;
// OpenURL is the link that opens the original conversation (ReviewConversation.OpenURL).
type ReportConversation struct {
	Client   string     `json:"client"`
	CardOpen bool       `json:"cardOpen"`
	SentAt   *time.Time `json:"sentAt,omitempty"`
	OpenURL  string     `json:"openUrl,omitempty"`
}

func (s *Store) reportReceipt(ctx context.Context, t reportTarget, reportID string) (*ReportReceipt, string, error) {
	receipt := &ReportReceipt{ReportID: reportID}
	var reviewID string
	var carded bool
	var conversation ReportConversation
	var conversationID string
	err := s.db.QueryRowContext(ctx, `SELECT m.at,m.delivered_at,COALESCE(m.report->>'reviewId',''),
		COALESCE(d.state,CASE WHEN m.delivered_at IS NULL THEN 'queued' ELSE 'tool_delivered' END),
		COALESCE(c.host,''),COALESCE(d.state='leased' AND d.host_inactive_at IS NOT NULL,false),
		fc.review_id IS NOT NULL,COALESCE(fc.client,''),COALESCE(fc.last_seen_at>now()-interval '1 minute',false),fs.sent_at,COALESCE(fc.conversation_id,'')
		FROM box_messages m LEFT JOIN feedback_dispatches d ON d.message_id=m.id
		LEFT JOIN feedback_consumers c ON c.tenant_id=d.tenant_id AND c.consumer_id=d.consumer_id
		LEFT JOIN feedback_cards fc ON fc.tenant_id=m.tenant_id AND fc.review_id=m.report->>'reviewId'
		LEFT JOIN feedback_card_sends fs ON fs.message_id=m.id
		WHERE m.tenant_id=$1 AND m.`+t.column()+`=$2 AND m.report_id=$3 AND m.sender='human'`, t.tenantID, t.id(), reportID).
		Scan(&receipt.ReportedAt, &receipt.DeliveredAt, &reviewID, &receipt.DispatchState, &receipt.Host, &receipt.HostInactive,
			&carded, &conversation.Client, &conversation.CardOpen, &conversation.SentAt, &conversationID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, "", ErrNotFound
	}
	if err != nil {
		return nil, "", err
	}
	if carded {
		conversation.OpenURL = conversationOpenURL(conversation.Client, conversationID)
		receipt.Conversation = &conversation
	}
	return receipt, reviewID, nil
}

type reportReceiptAccessKey struct{}

func (a *REST) authenticateReportReceipt(c *gin.Context, token string) bool {
	if c.Request.Method != http.MethodGet || (c.FullPath() != reportReceiptRoute && c.FullPath() != designReportReceiptRoute) {
		c.JSON(http.StatusForbidden, gin.H{"error": "report receipt access does not permit this action"})
		return false
	}
	claims, err := a.svc.signer.VerifyReportReceiptToken(c.Param("id"), c.Param("reportId"), token, a.svc.now())
	if err != nil {
		WriteError(c, userErr(http.StatusUnauthorized, "report receipt expired or unavailable"))
		return false
	}
	var t reportTarget
	if c.FullPath() == designReportReceiptRoute {
		t.designID = claims.BoxID
		t.tenantID, err = a.svc.store.designTenant(c.Request.Context(), claims.BoxID)
	} else if t.box, err = a.svc.store.Get(c.Request.Context(), claims.BoxID); err == nil {
		t.tenantID = t.box.TenantID
	}
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			err = userErr(http.StatusUnauthorized, "report receipt expired or unavailable")
		}
		WriteError(c, err)
		return false
	}
	receipt, _, err := a.svc.store.reportReceipt(c.Request.Context(), t, claims.ReportID)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			err = userErr(http.StatusUnauthorized, "report receipt expired or unavailable")
		}
		WriteError(c, err)
		return false
	}
	if claims.Exp.After(receipt.ReportedAt.Add(ReportReceiptTTL)) {
		WriteError(c, userErr(http.StatusUnauthorized, "report receipt expired or unavailable"))
		return false
	}
	// No tenant identity is granted to a receipt holder, even inside this route.
	c.Request = c.Request.WithContext(context.WithValue(c.Request.Context(), reportReceiptAccessKey{}, receipt))
	return true
}

func (a *REST) getReportReceipt(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	if receipt, ok := c.Request.Context().Value(reportReceiptAccessKey{}).(*ReportReceipt); ok {
		c.JSON(http.StatusOK, receipt)
		return
	}
	b := a.ownedBox(c)
	if b == nil {
		return
	}
	receipt, _, err := a.svc.store.reportReceipt(c.Request.Context(), reportTarget{tenantID: b.TenantID, box: b}, c.Param("reportId"))
	if err != nil {
		WriteError(c, err)
		return
	}
	c.JSON(http.StatusOK, receipt)
}

// getDesignReportReceipt: GET /v1/designs/:id/reports/:reportId/receipt, with that report's receipt token or a signed-in account:
// the account that drew the design sees every report; other accounts see only the ones they sent (reports are filed under the drawing account).
func (a *REST) getDesignReportReceipt(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	if receipt, ok := c.Request.Context().Value(reportReceiptAccessKey{}).(*ReportReceipt); ok {
		c.JSON(http.StatusOK, receipt)
		return
	}
	ctx := c.Request.Context()
	tenantID, err := a.svc.store.designTenant(ctx, c.Param("id"))
	if err != nil {
		WriteError(c, err)
		return
	}
	t := reportTarget{tenantID: tenantID, designID: c.Param("id")}
	if viewer := principal(c).TenantID; viewer != tenantID {
		var sender string
		err := a.svc.store.db.QueryRowContext(ctx, `SELECT COALESCE(report->'from'->>'tenantId','') FROM box_messages
			WHERE tenant_id=$1 AND design_id=$2 AND report_id=$3 AND sender='human' AND report->'from'->>'kind'=$4`, tenantID, t.designID, c.Param("reportId"), SenderAccount).Scan(&sender)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && sender != viewer) {
			err = ErrNotFound
		}
		if err != nil {
			WriteError(c, err)
			return
		}
	}
	receipt, _, err := a.svc.store.reportReceipt(ctx, t, c.Param("reportId"))
	if err != nil {
		WriteError(c, err)
		return
	}
	c.JSON(http.StatusOK, receipt)
}

func (a *REST) reportSent(c *gin.Context, t reportTarget, reportID string) {
	receipt, reviewID, err := a.svc.store.reportReceipt(c.Request.Context(), t, reportID)
	if err != nil {
		WriteError(c, err)
		return
	}
	if guest, ok := reviewGuest(c.Request.Context()); ok && !guest.covers(reviewID) {
		WriteError(c, userErr(http.StatusForbidden, "report belongs to another review"))
		return
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, gin.H{"ok": true, "reportId": reportID, "reviewId": reviewID,
		"receiptToken": a.svc.signer.MintReportReceiptToken(t.id(), reportID, receipt.ReportedAt.Add(ReportReceiptTTL))})
}

package boxes

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"regexp"
	"strings"
	"unicode"

	"github.com/gin-gonic/gin"

	"github.com/parallel-preview/parallelpreview/server/brand"
)

// Who sent a report: anyone with the link can give feedback (handover link, design page); signing in only adds a name. Each report records it in report.from.
// account is a signed-in account: the backend verified it, and tenantId and the account's display name are recorded.
// guest is someone without sign-in using the link: this device's fixed guest id and an optional self-entered name, both self-reported and used only to tell people apart.
// twin is the box owner's review twin: the points it picked on a version that the person ticked (twin.go). Only the backend records it.
// Reports are always filed under the link's account (the one that opened the box or drew the design) and return to the original AI conversation; the app labels each report with a name, and so does the line for the AI.
const (
	SenderAccount = "account"
	SenderGuest   = "guest"
	SenderTwin    = "twin"
)

type ReportSender struct {
	Kind     string `json:"kind"`
	TenantID string `json:"tenantId,omitempty"`
	Name     string `json:"name,omitempty"`
	GuestID  string `json:"guestId,omitempty"`
}

var guestIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{8,64}$`)

const senderNameMax = 40

// cleanSenderName removes control characters, collapses runs of whitespace, and keeps at most 40 characters.
func cleanSenderName(name string) string {
	name = strings.Join(strings.FieldsFunc(name, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }), " ")
	if runes := []rune(name); len(runes) > senderNameMax {
		name = strings.TrimSpace(string(runes[:senderNameMax]))
	}
	return name
}

func cleanGuestID(id string) string {
	if guestIDPattern.MatchString(id) {
		return id
	}
	return ""
}

// guestSender is someone not signed in: only their self-reported guest id and name are kept; other fields are ignored.
func guestSender(claimed *ReportSender) *ReportSender {
	from := &ReportSender{Kind: SenderGuest}
	if claimed != nil {
		from.GuestID = cleanGuestID(claimed.GuestID)
		from.Name = cleanSenderName(claimed.Name)
	}
	return from
}

// accountSender is a signed-in account: the name is the account's display name; if unreadable, only tenantId is recorded.
func (s *Store) accountSender(ctx context.Context, tenantID string) *ReportSender {
	from := &ReportSender{Kind: SenderAccount, TenantID: tenantID}
	var name string
	if err := s.db.QueryRowContext(ctx, `SELECT display_name FROM tenants WHERE id = $1`, tenantID).Scan(&name); err != nil && !errors.Is(err, sql.ErrNoRows) {
		log.Printf("[report] read display name of reporting account tenant=%s: %v", tenantID, err)
	}
	from.Name = cleanSenderName(name)
	return from
}

// reportSender is who this report records as sender: signed-in accounts by verified identity (accountSender), guests (account nil) only by self-reported guest id and name (guestSender).
func (s *Store) reportSender(ctx context.Context, account *Principal, claimed *ReportSender) *ReportSender {
	if account != nil {
		return s.accountSender(ctx, account.TenantID)
	}
	return guestSender(claimed)
}

// otherSender is the person someone else's report came from; nil when the link's own account sent it, or nobody was recorded.
func otherSender(from *ReportSender, ownerTenantID string) *ReportSender {
	if from == nil || from.Kind == SenderAccount && from.TenantID == ownerTenantID {
		return nil
	}
	return from
}

// senderNote is the "who said it" appended to the line for the AI: nothing when the link's own account sent it;
// otherwise who it was, since several people may send through one link and the AI must tell which points came from the same person.
func senderNote(from *ReportSender, ownerTenantID string) string {
	from = otherSender(from, ownerTenantID)
	switch {
	case from == nil:
		return ""
	case from.Kind == SenderTwin:
		return " These points were picked by the person's review twin, an AI that uses each version the way they do, and the person ticked them to be changed. " +
			"What the person says themselves comes in a report of its own."
	case from.Kind == SenderAccount && from.Name != "":
		return fmt.Sprintf(" Sent by %q, a different %s account that opened the link.", from.Name, brand.Name)
	case from.Kind == SenderAccount:
		return " Sent by a different " + brand.Name + " account that opened the link."
	case from.Name != "":
		return fmt.Sprintf(" Sent by a guest named %q who opened the link without signing in.", from.Name)
	case from.GuestID != "":
		return fmt.Sprintf(" Sent by a guest who opened the link without signing in (guest %s).", shortGuestID(from.GuestID))
	default:
		return " Sent by a guest who opened the link without signing in."
	}
}

func shortGuestID(id string) string {
	if len(id) > 6 {
		return id[:6]
	}
	return id
}

// optionalAccount is the identity on routes usable with just a link (design page): no token means guest (nil); a token is verified like a normal sign-in,
// and failure returns 401/503 (the app renews its token and resends) rather than silently recording a guest. Handover and receipt capability tokens are not accounts and also count as guest.
func (a *REST) optionalAccount(c *gin.Context) (*Principal, bool) {
	token := BearerToken(c.Request)
	if token == "" || guestLinkToken(token) || strings.HasPrefix(token, reportReceiptTokenVersion+".") {
		return nil, true
	}
	p, ok := a.authenticate(c)
	if !ok {
		return nil, false
	}
	return &p, true
}

// reviewGuestAccount: someone who came in by handover link while signed in on this device sends that account's token with the report (multipart field account);
// if it verifies, the report is recorded as that account; missing or failing, it is a guest. The token only identifies the person and grants nothing beyond the link.
func (a *REST) reviewGuestAccount(c *gin.Context) *Principal {
	token := strings.TrimSpace(c.Request.PostFormValue("account"))
	if token == "" || guestLinkToken(token) || strings.HasPrefix(token, reportReceiptTokenVersion+".") {
		return nil
	}
	req := c.Request.Clone(c.Request.Context())
	req.Header.Set("Authorization", "Bearer "+token)
	p, err := a.auth.Authenticate(req)
	if err != nil {
		return nil
	}
	return &p
}

// messageViewer is who is reading messages: the link's own account sees everything; other accounts see only reports they sent, guests only those sent from this device (?guest=<guest id>),
// so people's reports stay private from others (recordings contain voice and screen). Messages from the AI side are always shown.
type messageViewer struct {
	owner    bool
	tenantID string
	guestID  string
}

func (v messageViewer) sees(m BoxMessage) bool {
	if v.owner || m.Sender != SenderHuman {
		return true
	}
	if m.Report == nil || m.Report.From == nil {
		return false
	}
	from := m.Report.From
	if v.tenantID != "" {
		return from.Kind == SenderAccount && from.TenantID == v.tenantID
	}
	return v.guestID != "" && from.Kind == SenderGuest && from.GuestID == v.guestID
}

func filterMessages(msgs []BoxMessage, viewer messageViewer) []BoxMessage {
	if viewer.owner {
		return msgs
	}
	out := make([]BoxMessage, 0, len(msgs))
	for _, m := range msgs {
		if viewer.sees(m) {
			out = append(out, m)
		}
	}
	return out
}

func viewerGuestID(c *gin.Context) string {
	return cleanGuestID(c.Query("guest"))
}

package boxes

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/lib/pq"
)

// Publish for testing (migration 140): the version a box handed over is sent to a group of real people and a group of AI testers.
// People test through a link (publish_access.go) and send reports; each report is first organized by AI into "captured screen + one
// line of what to change" (publish_organize.go),
// and the publisher picks which to add to their own report and sends it with the usual "Ask AI to fix", or sets them to go to the AI
// directly (sendFindingsToAI).
// Points rewards are held in escrow by the deployment's billing backend (jobs/escrow): publishing holds "testers × per tester"; accepting
// a tester transfers their share, and rejected, unused or closed shares are refunded.
// Cash rewards only record the account the tester leaves (encrypted); the publisher sees it only after accepting, pays it themselves,
// and the account is deleted once marked paid.

const (
	RewardNone   = "none"
	RewardPoints = "points"
	RewardCash   = "cash"

	ReportPick   = "pick"
	ReportDirect = "direct"

	TesterHuman = "human"
	TesterAI    = "ai"

	TesterTesting    = "testing"
	TesterOrganizing = "organizing"
	TesterReady      = "ready"
	TesterFailed     = "failed"

	DecisionAccepted = "accepted"
	DecisionRejected = "rejected"

	SenderTester = "tester"

	publishMaxHumans = 100
	publishMaxAIs    = 10
	publishMaxReward = 100000
)

type Publish struct {
	ID           string
	TenantID     string
	BoxID        string
	Humans       int
	RewardKind   string
	RewardAmount int
	AIs          int
	AIAuto       bool
	ReportMode   string
	Held         int
	// ShortURL is the short link the publisher shares (pointing to the long URL with pb1): created the first time it is needed
	// (PublishShareURL); empty until then.
	ShortURL  string
	CreatedAt time.Time
	ClosedAt  *time.Time
}

type PublishTester struct {
	ID         string
	PublishID  string
	TenantID   string
	Kind       string
	ReviewID   string
	GuestKey   string
	Name       string
	ReportIDs  []string
	Organized  int
	Persona    json.RawMessage
	Steps      json.RawMessage
	Status     string
	Error      string
	Decision   string
	MemberID   string
	Account    []byte
	RewardedAt *time.Time
	CreatedAt  time.Time
}

type PublishFinding struct {
	ID        string          `json:"id"`
	TesterID  string          `json:"-"`
	ReportNo  int             `json:"-"`
	Position  int             `json:"-"`
	Text      string          `json:"text"`
	ImageKey  string          `json:"-"`
	ImageType string          `json:"-"`
	Source    json.RawMessage `json:"source"`
}

// PublishSettings is the content of the "Publish for testing" settings card.
type PublishSettings struct {
	Humans       int    `json:"humans"`
	RewardKind   string `json:"rewardKind"`
	RewardAmount int    `json:"rewardAmount"`
	AIs          int    `json:"ais"`
	AIAuto       bool   `json:"aiAuto"`
	ReportMode   string `json:"reportMode"`
}

func (p PublishSettings) validate() error {
	switch {
	case p.Humans < 0 || p.Humans > publishMaxHumans:
		return userErr(http.StatusBadRequest, "humans must be 0..%d", publishMaxHumans)
	case p.AIs < 0 || p.AIs > publishMaxAIs:
		return userErr(http.StatusBadRequest, "ais must be 0..%d", publishMaxAIs)
	case p.Humans+p.AIs == 0:
		return userErr(http.StatusBadRequest, "send the test to at least one person or AI")
	case p.RewardKind != RewardNone && p.RewardKind != RewardPoints && p.RewardKind != RewardCash:
		return userErr(http.StatusBadRequest, "rewardKind is none, points or cash")
	case p.RewardKind == RewardNone && p.RewardAmount != 0:
		return userErr(http.StatusBadRequest, "no reward has no amount")
	case p.RewardKind != RewardNone && (p.RewardAmount <= 0 || p.RewardAmount > publishMaxReward):
		return userErr(http.StatusBadRequest, "rewardAmount must be 1..%d", publishMaxReward)
	case p.ReportMode != ReportPick && p.ReportMode != ReportDirect:
		return userErr(http.StatusBadRequest, "reportMode is pick or direct")
	}
	return nil
}

// PublishBackend moves the points a test gives its testers: held from the owner when the test is sent out, released
// to a tester whose report the owner accepts, refunded when nobody uses them. ResolveMember tells whose account the
// tester who claims points signed in with. A server without one gives no points.
type PublishBackend interface {
	EscrowHold(ctx context.Context, poster, requestID, holdID string, amount int) error
	EscrowRelease(ctx context.Context, poster, taker, requestID, applicationID string, amount int) error
	EscrowRefund(ctx context.Context, poster, requestID, refundID string, amount int) error
	ResolveMember(ctx context.Context, token string) (string, error)
}

// ---- Tables ----

const publishCols = `id, tenant_id, box_id, humans, reward_kind, reward_amount, ais, ai_auto, report_mode, held, short_url, created_at, closed_at`

func scanPublish(row interface{ Scan(...any) error }) (*Publish, error) {
	var p Publish
	var closed sql.NullTime
	err := row.Scan(&p.ID, &p.TenantID, &p.BoxID, &p.Humans, &p.RewardKind, &p.RewardAmount, &p.AIs, &p.AIAuto, &p.ReportMode, &p.Held, &p.ShortURL, &p.CreatedAt, &closed)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	p.ClosedAt = nullTime(closed)
	return &p, nil
}

func (s *Store) GetPublish(ctx context.Context, tenantID, id string) (*Publish, error) {
	return scanPublish(s.db.QueryRowContext(ctx, `SELECT `+publishCols+` FROM publishes WHERE tenant_id=$1 AND id=$2`, tenantID, id))
}

// OpenPublish returns the box's open publish; ErrNotFound if none.
func (s *Store) OpenPublish(ctx context.Context, tenantID, boxID string) (*Publish, error) {
	return scanPublish(s.db.QueryRowContext(ctx, `SELECT `+publishCols+` FROM publishes WHERE tenant_id=$1 AND box_id=$2 AND closed_at IS NULL`, tenantID, boxID))
}

// publishHumansTaken is the number of human slots used: distinct testers who have sent a report (one person sending several counts once).
func (s *Store) publishHumansTaken(ctx context.Context, q queryer, publishID string) (int, error) {
	var n int
	err := q.QueryRowContext(ctx, `SELECT count(*) FROM publish_testers WHERE publish_id=$1 AND kind='human'`, publishID).Scan(&n)
	return n, err
}

type queryer interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

const testerCols = `id, publish_id, tenant_id, kind, review_id, guest_key, name, report_ids, organized, persona, steps, status, error,
	COALESCE(decision,''), member_id, account, rewarded_at, created_at`

func scanTester(row interface{ Scan(...any) error }) (*PublishTester, error) {
	var t PublishTester
	var persona []byte
	var rewarded sql.NullTime
	err := row.Scan(&t.ID, &t.PublishID, &t.TenantID, &t.Kind, &t.ReviewID, &t.GuestKey, &t.Name, pq.Array(&t.ReportIDs), &t.Organized, &persona, &t.Steps, &t.Status, &t.Error,
		&t.Decision, &t.MemberID, &t.Account, &rewarded, &t.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if len(persona) > 0 {
		t.Persona = persona
	}
	t.RewardedAt = nullTime(rewarded)
	return &t, nil
}

func (s *Store) GetPublishTester(ctx context.Context, tenantID, id string) (*PublishTester, error) {
	return scanTester(s.db.QueryRowContext(ctx, `SELECT `+testerCols+` FROM publish_testers WHERE tenant_id=$1 AND id=$2`, tenantID, id))
}

func (s *Store) ListPublishTesters(ctx context.Context, publishID string) ([]*PublishTester, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+testerCols+` FROM publish_testers WHERE publish_id=$1 ORDER BY created_at DESC, id`, publishID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*PublishTester{}
	for rows.Next() {
		t, err := scanTester(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func (s *Store) ListPublishFindings(ctx context.Context, publishID string) (map[string][]PublishFinding, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT f.id, f.tester_id, f.report_no, f.position, f.text, f.image_key, f.image_type, f.source
		FROM publish_findings f JOIN publish_testers t ON t.id=f.tester_id WHERE t.publish_id=$1 ORDER BY f.tester_id, f.report_no, f.position`, publishID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string][]PublishFinding{}
	for rows.Next() {
		var f PublishFinding
		if err := rows.Scan(&f.ID, &f.TesterID, &f.ReportNo, &f.Position, &f.Text, &f.ImageKey, &f.ImageType, &f.Source); err != nil {
			return nil, err
		}
		out[f.TesterID] = append(out[f.TesterID], f)
	}
	return out, rows.Err()
}

func (s *Store) setTesterStatus(ctx context.Context, testerID, status, errText string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE publish_testers SET status=$2, error=$3, updated_at=now() WHERE id=$1`, testerID, status, errText)
	return err
}

// saveFindings records the points organized from a tester's reportNo-th report (re-organizing the same report replaces them).
func (s *Store) saveFindings(ctx context.Context, testerID string, reportNo int, findings []PublishFinding) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `DELETE FROM publish_findings WHERE tester_id=$1 AND report_no=$2`, testerID, reportNo); err != nil {
		return err
	}
	for i, f := range findings {
		source := f.Source
		if len(source) == 0 {
			source = json.RawMessage(`{}`)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO publish_findings(id,tester_id,report_no,position,text,image_key,image_type,source) VALUES($1,$2,$3,$4,$5,$6,$7,$8)`,
			NewID(), testerID, reportNo, i, f.Text, f.ImageKey, f.ImageType, []byte(source)); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// advanceOrganized advances the organized count past reportNo; no-op if someone already advanced it.
func (s *Store) advanceOrganized(ctx context.Context, testerID string, reportNo int) error {
	_, err := s.db.ExecContext(ctx, `UPDATE publish_testers SET organized=$2+1, updated_at=now() WHERE id=$1 AND organized=$2`, testerID, reportNo)
	return err
}

// finishOrganizing marks the tester organized once every report is organized; if another report arrived meanwhile (report_ids grew),
// it does not mark and returns false so organizing continues.
func (s *Store) finishOrganizing(ctx context.Context, testerID string) (bool, error) {
	result, err := s.db.ExecContext(ctx, `UPDATE publish_testers SET status='ready', error='', updated_at=now()
		WHERE id=$1 AND status='organizing' AND organized=cardinality(report_ids)`, testerID)
	if err != nil {
		return false, err
	}
	n, _ := result.RowsAffected()
	return n > 0, nil
}

// ---- Publisher: publish, change settings, close ----

// testerClaim is the claim code the tester holds: given when they send a report, and carried later when signing in to claim points
// or leaving a cash account (not stored; recomputed from testerID).
func (s *Service) testerClaim(testerID string) string {
	return signPayload(s.signer.derive("publish-claim", testerID), testerID)
}

func (s *Service) checkTesterClaim(testerID, claim string) bool {
	return claim != "" && subtle.ConstantTimeCompare([]byte(s.testerClaim(testerID)), []byte(claim)) == 1
}

// PublishBox publishes, or changes the settings of the open publish. Points rewards are held here; if they cannot be held (not
// enough points) nothing is published.
// Once someone has sent a report, the reward kind and per-tester amount cannot change (terms promised to testers), and the tester
// count can only grow, never below the slots already used.
func (s *Service) PublishBox(ctx context.Context, b *Box, in PublishSettings) (*Publish, error) {
	if err := in.validate(); err != nil {
		return nil, err
	}
	if !reviewLinkOpen(b) {
		return nil, userErr(http.StatusConflict, "this box is stopped")
	}
	if _, err := s.currentReview(ctx, b.ID); errors.Is(err, ErrNotFound) {
		return nil, userErr(http.StatusConflict, "nothing was handed over in this box yet")
	} else if err != nil {
		return nil, err
	}
	if in.RewardKind == RewardPoints && s.publish == nil {
		return nil, userErr(http.StatusServiceUnavailable, "points rewards are not available on this server")
	}
	p, err := s.store.OpenPublish(ctx, b.TenantID, b.ID)
	if errors.Is(err, ErrNotFound) {
		return s.createPublish(ctx, b, in)
	}
	if err != nil {
		return nil, err
	}
	return s.updatePublish(ctx, b, p, in)
}

func (s *Service) createPublish(ctx context.Context, b *Box, in PublishSettings) (*Publish, error) {
	p := &Publish{ID: "pub_" + NewID(), TenantID: b.TenantID, BoxID: b.ID, Humans: in.Humans, RewardKind: in.RewardKind, RewardAmount: in.RewardAmount,
		AIs: in.AIs, AIAuto: in.AIAuto, ReportMode: in.ReportMode}
	if _, err := s.store.db.ExecContext(ctx, `INSERT INTO publishes(id,tenant_id,box_id,humans,reward_kind,reward_amount,ais,ai_auto,report_mode)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9)`, p.ID, p.TenantID, p.BoxID, p.Humans, p.RewardKind, p.RewardAmount, p.AIs, p.AIAuto, p.ReportMode); err != nil {
		if strings.Contains(err.Error(), "publishes_open_box") {
			return nil, userErr(http.StatusConflict, "this box was just sent out; reopen it")
		}
		return nil, err
	}
	if p.RewardKind == RewardPoints {
		if err := s.adjustHeld(ctx, p, p.Humans*p.RewardAmount); err != nil {
			// Could not hold: publish nothing; delete the row just created, the link was never given out
			if _, derr := s.store.db.ExecContext(context.WithoutCancel(ctx), `DELETE FROM publishes WHERE id=$1 AND held=0`, p.ID); derr != nil {
				log.Printf("[publish] delete %s after the hold failed: %v", p.ID, derr)
			}
			return nil, err
		}
	}
	s.startAITesters(ctx, p, b)
	return s.store.GetPublish(ctx, p.TenantID, p.ID)
}

func (s *Service) updatePublish(ctx context.Context, b *Box, p *Publish, in PublishSettings) (*Publish, error) {
	taken, err := s.store.publishHumansTaken(ctx, s.store.db, p.ID)
	if err != nil {
		return nil, err
	}
	if taken > 0 && (in.RewardKind != p.RewardKind || in.RewardAmount != p.RewardAmount) {
		return nil, userErr(http.StatusConflict, "testers already sent reports under this reward; keep the reward")
	}
	if in.Humans < taken {
		return nil, userErr(http.StatusConflict, "%d testers already sent reports", taken)
	}
	want := 0
	if in.RewardKind == RewardPoints {
		if want, err = s.rewardNeed(ctx, p.ID, in.Humans-taken, in.RewardAmount); err != nil {
			return nil, err
		}
	}
	// Hold first, then change: if the points cannot be held, the settings stay as they were
	if want > p.Held {
		if err := s.adjustHeld(ctx, p, want); err != nil {
			return nil, err
		}
	}
	if _, err := s.store.db.ExecContext(ctx, `UPDATE publishes SET humans=$2, reward_kind=$3, reward_amount=$4, ais=$5, ai_auto=$6, report_mode=$7, updated_at=now()
		WHERE id=$1 AND closed_at IS NULL`, p.ID, in.Humans, in.RewardKind, in.RewardAmount, in.AIs, in.AIAuto, in.ReportMode); err != nil {
		return nil, err
	}
	if want < p.Held {
		if err := s.adjustHeld(ctx, p, want); err != nil {
			return nil, err
		}
	}
	updated, err := s.store.GetPublish(ctx, p.TenantID, p.ID)
	if err != nil {
		return nil, err
	}
	// AI testers were added: the newly scheduled ones test (those who already tested this version do not test again)
	s.startAITesters(ctx, updated, b)
	return updated, nil
}

// rewardNeed is the points this publish must hold now: unused slots, plus shares of testers who sent reports and are undecided, or
// accepted but not yet claimed.
func (s *Service) rewardNeed(ctx context.Context, publishID string, openSlots, amount int) (int, error) {
	var waiting int
	err := s.store.db.QueryRowContext(ctx, `SELECT count(*) FROM publish_testers WHERE publish_id=$1 AND kind='human'
		AND (decision IS NULL OR (decision='accepted' AND rewarded_at IS NULL))`, publishID).Scan(&waiting)
	return (max(0, openSlots) + waiting) * amount, err
}

// adjustHeld adjusts the points held in escrow to want: holds more (hold) or refunds the excess (refund). publishes.held is the amount
// currently held, neither released nor refunded.
func (s *Service) adjustHeld(ctx context.Context, p *Publish, want int) error {
	if want == p.Held {
		return nil
	}
	poster, err := s.member(ctx, p.TenantID)
	if err != nil {
		return err
	}
	if want > p.Held {
		amount := want - p.Held
		if err := s.publish.EscrowHold(ctx, poster, p.ID, "hold-"+NewID(), amount); err != nil {
			return escrowErr(err)
		}
		_, err = s.store.db.ExecContext(ctx, `UPDATE publishes SET held=held+$2, updated_at=now() WHERE id=$1`, p.ID, amount)
		p.Held += amount
		return err
	}
	amount := p.Held - want
	if err := s.publish.EscrowRefund(ctx, poster, p.ID, "refund-"+NewID(), amount); err != nil {
		return escrowErr(err)
	}
	_, err = s.store.db.ExecContext(ctx, `UPDATE publishes SET held=held-$2, updated_at=now() WHERE id=$1`, p.ID, amount)
	p.Held -= amount
	return err
}

// ClosePublish closes the box's open publish: the link stops working and unused points are refunded (shares accepted but not yet
// claimed stay reserved for their testers).
func (s *Service) ClosePublish(ctx context.Context, b *Box) error {
	p, err := s.store.OpenPublish(ctx, b.TenantID, b.ID)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if _, err := s.store.db.ExecContext(ctx, `UPDATE publishes SET closed_at=now(), updated_at=now() WHERE id=$1 AND closed_at IS NULL`, p.ID); err != nil {
		return err
	}
	if p.RewardKind != RewardPoints {
		return nil
	}
	want, err := s.rewardNeed(ctx, p.ID, 0, p.RewardAmount)
	if err != nil {
		return err
	}
	return s.adjustHeld(ctx, p, want)
}

func escrowErr(err error) error {
	var status interface{ HTTPStatus() int }
	if errors.As(err, &status) && status.HTTPStatus() == http.StatusConflict {
		return userErr(http.StatusPaymentRequired, "not enough points to hold the rewards")
	}
	return err
}

// ---- Accept, reject, pay rewards ----

// DecideTester accepts or rejects one human tester (only needed when there is a reward). Accept: points are released if the tester
// has claimed them, cash shows the publisher the account;
// reject: that share of points is refunded. A decision cannot be changed (points have already moved).
func (s *Service) DecideTester(ctx context.Context, b *Box, testerID string, accept bool) error {
	t, p, err := s.ownedTester(ctx, b, testerID)
	if err != nil {
		return err
	}
	if t.Kind != TesterHuman || p.RewardKind == RewardNone {
		return userErr(http.StatusBadRequest, "only rewarded human testers are accepted or rejected")
	}
	decision := DecisionRejected
	if accept {
		decision = DecisionAccepted
	}
	res, err := s.store.db.ExecContext(ctx, `UPDATE publish_testers SET decision=$2, decided_at=now(), updated_at=now() WHERE id=$1 AND decision IS NULL`, t.ID, decision)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		if t.Decision == decision {
			return nil
		}
		return userErr(http.StatusConflict, "already decided")
	}
	t.Decision = decision
	if p.RewardKind != RewardPoints {
		return nil
	}
	if !accept {
		poster, err := s.member(ctx, p.TenantID)
		if err != nil {
			return err
		}
		if err := s.publish.EscrowRefund(ctx, poster, p.ID, "reject-"+t.ID, p.RewardAmount); err != nil {
			return escrowErr(err)
		}
		_, err = s.store.db.ExecContext(ctx, `UPDATE publishes SET held=held-$2, updated_at=now() WHERE id=$1`, p.ID, p.RewardAmount)
		return err
	}
	return s.releaseReward(ctx, p, t)
}

// releaseReward: the tester was accepted and has signed in to claim, so transfer that share of points to them. Whichever of the two
// happens last calls it.
func (s *Service) releaseReward(ctx context.Context, p *Publish, t *PublishTester) error {
	if p.RewardKind != RewardPoints || t.Decision != DecisionAccepted || t.MemberID == "" || t.RewardedAt != nil {
		return nil
	}
	poster, err := s.member(ctx, p.TenantID)
	if err != nil {
		return err
	}
	if err := s.publish.EscrowRelease(ctx, poster, t.MemberID, p.ID, t.ID, p.RewardAmount); err != nil {
		return escrowErr(err)
	}
	res, err := s.store.db.ExecContext(ctx, `UPDATE publish_testers SET rewarded_at=now(), updated_at=now() WHERE id=$1 AND rewarded_at IS NULL`, t.ID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 1 {
		_, err = s.store.db.ExecContext(ctx, `UPDATE publishes SET held=held-$2, updated_at=now() WHERE id=$1`, p.ID, p.RewardAmount)
	}
	return err
}

// MarkCashPaid: the publisher has paid; records it as paid and deletes the tester's account details.
func (s *Service) MarkCashPaid(ctx context.Context, b *Box, testerID string) error {
	t, p, err := s.ownedTester(ctx, b, testerID)
	if err != nil {
		return err
	}
	if p.RewardKind != RewardCash || t.Decision != DecisionAccepted {
		return userErr(http.StatusConflict, "accept this tester's report first")
	}
	_, err = s.store.db.ExecContext(ctx, `UPDATE publish_testers SET rewarded_at=COALESCE(rewarded_at, now()), account=NULL, updated_at=now() WHERE id=$1`, t.ID)
	return err
}

func (s *Service) ownedTester(ctx context.Context, b *Box, testerID string) (*PublishTester, *Publish, error) {
	t, err := s.store.GetPublishTester(ctx, b.TenantID, testerID)
	if err != nil {
		return nil, nil, err
	}
	p, err := s.store.GetPublish(ctx, b.TenantID, t.PublishID)
	if err != nil {
		return nil, nil, err
	}
	if p.BoxID != b.ID {
		return nil, nil, ErrNotFound
	}
	return t, p, nil
}

// ---- Testers: sign in to claim points, leave a cash account ----

// CashAccount is the payment account a tester leaves.
type CashAccount struct {
	Name   string `json:"name"`
	Bank   string `json:"bank"`
	Number string `json:"number"`
}

func (a CashAccount) clean() (CashAccount, error) {
	a.Name, a.Bank, a.Number = strings.TrimSpace(a.Name), strings.TrimSpace(a.Bank), strings.TrimSpace(a.Number)
	if a.Name == "" || a.Bank == "" || a.Number == "" || len([]rune(a.Name)) > 60 || len([]rune(a.Bank)) > 60 || len(a.Number) > 40 {
		return a, userErr(http.StatusBadRequest, "name, bank and account number are required")
	}
	return a, nil
}

func (s *Service) claimedTester(ctx context.Context, b *Box, testerID, claim string) (*PublishTester, *Publish, error) {
	if !s.checkTesterClaim(testerID, claim) {
		return nil, nil, userErr(http.StatusForbidden, "this claim is not yours")
	}
	return s.ownedTester(ctx, b, testerID)
}

// ClaimPoints: the tester signs in with a member account to claim; records their member id, and transfers right away if the publisher
// has already accepted.
func (s *Service) ClaimPoints(ctx context.Context, b *Box, testerID, claim, memberToken string) error {
	t, p, err := s.claimedTester(ctx, b, testerID, claim)
	if err != nil {
		return err
	}
	if p.RewardKind != RewardPoints {
		return userErr(http.StatusConflict, "this test gives no points")
	}
	if s.publish == nil {
		return userErr(http.StatusServiceUnavailable, "points rewards are not available on this server")
	}
	member, err := s.publish.ResolveMember(ctx, memberToken)
	if err != nil {
		return userErr(http.StatusUnauthorized, "sign in to claim the points")
	}
	if t.MemberID != "" && t.MemberID != member {
		return userErr(http.StatusConflict, "these points were claimed by another account")
	}
	if _, err := s.store.db.ExecContext(ctx, `UPDATE publish_testers SET member_id=$2, updated_at=now() WHERE id=$1 AND member_id=''`, t.ID, member); err != nil {
		return err
	}
	t.MemberID = member
	return s.releaseReward(ctx, p, t)
}

// SaveCashAccount: the tester leaves a payment account, stored encrypted; the publisher sees it only after accepting, and it is deleted
// once paid.
func (s *Service) SaveCashAccount(ctx context.Context, b *Box, testerID, claim string, account CashAccount) error {
	t, p, err := s.claimedTester(ctx, b, testerID, claim)
	if err != nil {
		return err
	}
	if p.RewardKind != RewardCash {
		return userErr(http.StatusConflict, "this test gives no cash")
	}
	if t.RewardedAt != nil {
		return userErr(http.StatusConflict, "already paid")
	}
	account, err = account.clean()
	if err != nil {
		return err
	}
	raw, _ := json.Marshal(account)
	sealed, err := s.cipher.Encrypt(string(raw))
	if err != nil {
		return err
	}
	_, err = s.store.db.ExecContext(ctx, `UPDATE publish_testers SET account=$2, updated_at=now() WHERE id=$1`, t.ID, sealed)
	return err
}

func (s *Service) openAccount(t *PublishTester) *CashAccount {
	if len(t.Account) == 0 || s.cipher == nil {
		return nil
	}
	raw, err := s.cipher.Decrypt(t.Account)
	if err != nil {
		log.Printf("[publish] decrypt cash account tester=%s: %v", t.ID, err)
		return nil
	}
	var a CashAccount
	if json.Unmarshal([]byte(raw), &a) != nil {
		return nil
	}
	return &a
}

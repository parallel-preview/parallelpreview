package boxes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"sync"

	"github.com/parallel-preview/parallelpreview/twin"
)

// publish_ai.go — the AI testers of a box sent out for testing: different people made up from what the box is for, each
// with a model of its own, each using the version handed over (aitest.go).
//
// One tester is one publish_testers row (kind=ai); its persona says who it is, what it wants to get done and which
// model sees for it. Testing one version is a round: publish_findings.report_no is the round, organized is how many
// rounds are done, and the app shows the latest. With "run on every version" on, every tester goes again at each
// hand-over (afterReview calls runAIRound). When reports go straight to the AI, a finished round sends only findings
// that were not sent before; one the AI said it fixed but is still there stays for the owner to pick. A round with
// nothing new sends nothing, so the box's AI has nothing to change and hands over nothing more: the back and forth
// ends there by itself.

// runningAITesters are the testers testing now: one tester never runs two rounds at once.
var runningAITesters sync.Map

func (s *Service) startAITesters(ctx context.Context, p *Publish, b *Box) {
	if p.AIs == 0 {
		return
	}
	go s.runAIRound(context.WithoutCancel(ctx), p.TenantID, p.ID)
}

// runAIRound sends every AI tester that has not tested the box's current version yet, making up new people first when
// there are too few.
func (s *Service) runAIRound(ctx context.Context, tenantID, publishID string) {
	p, err := s.store.GetPublish(ctx, tenantID, publishID)
	if err != nil || p.ClosedAt != nil || p.AIs == 0 {
		return
	}
	b, err := s.store.Get(ctx, p.BoxID)
	if err != nil {
		log.Printf("[publish] AI testers of %s: %v", p.ID, err)
		return
	}
	review, err := s.currentReview(ctx, b.ID)
	if err != nil {
		log.Printf("[publish] AI testers of %s: no version: %v", p.ID, err)
		return
	}
	testers, err := s.aiTesters(ctx, p)
	if err != nil {
		log.Printf("[publish] AI testers of %s: %v", p.ID, err)
		return
	}
	if missing := p.AIs - len(testers); missing > 0 {
		added, err := s.addAITesters(ctx, p, b, review, len(testers), missing)
		if err != nil {
			log.Printf("[publish] make up AI testers for %s: %v", p.ID, err)
		}
		testers = append(testers, added...)
	}
	for i, t := range testers {
		if i >= p.AIs {
			break
		}
		if t.ReviewID == review.ID && t.Status == TesterReady {
			continue // tested this version already
		}
		go s.runAITester(ctx, p, b, review, t)
	}
}

// aiTesters are the AI testers of p, the first made up first.
func (s *Service) aiTesters(ctx context.Context, p *Publish) ([]*PublishTester, error) {
	all, err := s.store.ListPublishTesters(ctx, p.ID)
	if err != nil {
		return nil, err
	}
	var out []*PublishTester
	for i := len(all) - 1; i >= 0; i-- { // ListPublishTesters gives the newest first
		if all[i].Kind == TesterAI {
			out = append(out, all[i])
		}
	}
	return out, nil
}

// addAITesters makes up n new testers from what the box is for and stores them as testing (they go right after).
func (s *Service) addAITesters(ctx context.Context, p *Publish, b *Box, review *Review, have, n int) ([]*PublishTester, error) {
	member, err := s.aiMember(ctx, p.TenantID)
	if err != nil {
		return nil, err
	}
	people, err := twin.People(ctx, s.ai, member, s.tenantLanguage(ctx, p.TenantID), b.Goal, review.What, have, n)
	if err != nil {
		return nil, err
	}
	var added []*PublishTester
	tx, err := s.store.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	for _, person := range people {
		raw, _ := json.Marshal(person)
		t := &PublishTester{ID: "tst_" + NewID(), PublishID: p.ID, TenantID: p.TenantID, Kind: TesterAI, ReviewID: review.ID,
			Name: person.Title, ReportIDs: []string{}, Persona: raw, Status: TesterTesting}
		if err := s.store.insertTester(ctx, tx, t); err != nil {
			return nil, err
		}
		added = append(added, t)
	}
	return added, tx.Commit()
}

// runAITester runs one tester's round on this version: every step is saved as it happens, the findings when it is
// done, and the new ones go to the AI when reports go straight there.
func (s *Service) runAITester(ctx context.Context, p *Publish, b *Box, review *Review, t *PublishTester) {
	if _, busy := runningAITesters.LoadOrStore(t.ID, true); busy {
		return
	}
	defer runningAITesters.Delete(t.ID)
	round := t.Organized
	err := func() error {
		var person twin.Persona
		if err := json.Unmarshal(t.Persona, &person); err != nil {
			return fmt.Errorf("persona: %w", err)
		}
		if review.URL == "" {
			return errors.New("this version is an app on the box's screen; AI testers use versions handed over as a web page")
		}
		if _, err := s.store.db.ExecContext(ctx, `UPDATE publish_testers SET review_id=$2, steps='[]', status='testing', error='', updated_at=now() WHERE id=$1`, t.ID, review.ID); err != nil {
			return err
		}
		member, err := s.aiMember(ctx, p.TenantID)
		if err != nil {
			return err
		}
		who, brief := twin.TesterPrompt(person)
		steps, findings, err := s.runAITest(ctx, b, twin.Test{Member: member, ScreenID: twin.ScreenID("ai", t.ID), URL: review.URL,
			Lang: s.tenantLanguage(ctx, p.TenantID), Model: person.Model, Action: twin.TesterAction, Who: who, Brief: brief,
			Shots: ArtifactKey(p.TenantID, b.ID, "aitest", fmt.Sprintf("%s-r%d", t.ID, round+1)),
			OnStep: func(steps []twin.Step, _ []twin.Finding) {
				if _, err := s.store.db.ExecContext(ctx, `UPDATE publish_testers SET steps=$2, updated_at=now() WHERE id=$1`, t.ID, []byte(twin.StepsJSON(steps))); err != nil {
					log.Printf("[publish] save the steps of AI tester %s: %v", t.ID, err)
				}
			}})
		if err != nil {
			return err
		}
		if _, err := s.store.db.ExecContext(ctx, `UPDATE publish_testers SET steps=$2, updated_at=now() WHERE id=$1`, t.ID, []byte(twin.StepsJSON(steps))); err != nil {
			return err
		}
		out := make([]PublishFinding, 0, len(findings))
		for _, f := range findings {
			src, _ := json.Marshal(map[string]any{"kind": "step", "step": f.Step, "round": round + 1})
			out = append(out, PublishFinding{Text: f.Text, ImageKey: f.ImageKey, ImageType: "image/png", Source: src})
		}
		if err := s.store.saveFindings(ctx, t.ID, round, out); err != nil {
			return err
		}
		fresh, err := s.store.GetPublish(ctx, p.TenantID, p.ID)
		if err != nil {
			return err
		}
		if fresh.ReportMode == ReportDirect && fresh.ClosedAt == nil {
			if err := s.sendNewAIFindings(ctx, fresh, t, round, member); err != nil {
				return err
			}
		}
		_, err = s.store.db.ExecContext(ctx, `UPDATE publish_testers SET organized=$2, status='ready', error='', updated_at=now() WHERE id=$1`, t.ID, round+1)
		return err
	}()
	if err != nil {
		log.Printf("[publish] AI tester %s: %v", t.ID, err)
		if serr := s.store.setTesterStatus(context.WithoutCancel(ctx), t.ID, TesterFailed, err.Error()); serr != nil {
			log.Printf("[publish] save the failure of AI tester %s: %v", t.ID, serr)
		}
	}
}

// sendNewAIFindings sends the round's findings that were not sent before into the box; the ones that say the same as
// an earlier one stay for the owner to pick.
func (s *Service) sendNewAIFindings(ctx context.Context, p *Publish, t *PublishTester, round int, member string) error {
	all, err := s.store.ListPublishFindings(ctx, p.ID)
	if err != nil {
		return err
	}
	var earlier, texts []string
	var now, send []PublishFinding
	for _, f := range all[t.ID] {
		switch {
		case f.ReportNo < round:
			earlier = append(earlier, f.Text)
		case f.ReportNo == round:
			now, texts = append(now, f), append(texts, f.Text)
		}
	}
	fresh, err := twin.Fresh(ctx, s.ai, member, earlier, texts)
	if err != nil {
		return err
	}
	for _, i := range fresh {
		send = append(send, now[i])
	}
	if len(send) == 0 {
		log.Printf("[publish] AI tester %s round %d: nothing new to send", t.ID, round+1)
		return nil
	}
	return s.sendFindingsToAI(ctx, p, t, round, nil, send)
}

// resumeAITesters sends the testers a stopped server left halfway to test the box's current version again.
func (s *Service) resumeAITesters(ctx context.Context) {
	rows, err := s.store.db.QueryContext(ctx, `SELECT DISTINCT tenant_id, publish_id FROM publish_testers WHERE kind='ai' AND status='testing'`)
	if err != nil {
		log.Printf("[publish] resume AI testers: %v", err)
		return
	}
	defer rows.Close()
	for rows.Next() {
		var tenantID, publishID string
		if rows.Scan(&tenantID, &publishID) == nil {
			go s.runAIRound(context.WithoutCancel(ctx), tenantID, publishID)
		}
	}
}

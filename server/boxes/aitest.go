package boxes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lib/pq"

	"github.com/parallel-preview/parallelpreview/server/ai"
	"github.com/parallel-preview/parallelpreview/twin"
	"github.com/parallel-preview/parallelpreview/twin/screen"
)

// aitest.go — an AI uses a version: the review twin and the AI testers both run through twin.Engine. This file gives
// the engine its two hands: the tester's screen (a headless browser of its own inside the box, boxd's /screens) and a
// place for the pictures (artifacts). Model calls are made for the account that owns the box.

// aiTestPerBox is how many testers use one box at once: each is a Chromium of its own, and a box of size 1 holds
// this many.
const aiTestPerBox = 3

// boxTesterSlots bounds the tester screens open in one box: box id → chan struct{}.
var boxTesterSlots sync.Map

func testerSlot(boxID string) chan struct{} {
	ch, _ := boxTesterSlots.LoadOrStore(boxID, make(chan struct{}, aiTestPerBox))
	return ch.(chan struct{})
}

var errNoTesterScreens = errors.New("this box runs an older box image without tester screens; AI testers run once the box is on the current image")

// runAITest lets one AI use the version on b and returns every step and the problems it saw.
func (s *Service) runAITest(ctx context.Context, b *Box, t twin.Test) ([]twin.Step, []twin.Finding, error) {
	if !slices.Contains(b.BoxdFeatures, FeatureTesterScreens) {
		return nil, nil, errNoTesterScreens
	}
	if slices.Contains(b.BoxdFeatures, FeatureTesterMic) {
		t.Brief += "\n\n" + twin.MicNote
	}
	ctx, cancel := context.WithTimeout(ctx, twin.Timeout)
	defer cancel()
	slot := testerSlot(b.ID)
	select {
	case slot <- struct{}{}:
	case <-ctx.Done():
		return nil, nil, ctx.Err()
	}
	defer func() { <-slot }()
	t.Desktop = b.Orientation == "landscape"
	engine := twin.Engine{AI: s.ai, Screen: boxScreen{boxd: s.boxd, box: b}, Shots: artifactShots{s.artifacts}}
	return engine.Run(ctx, t)
}

// boxScreen is a tester's screen inside a box.
type boxScreen struct {
	boxd *BoxdClient
	box  *Box
}

func (s boxScreen) Open(ctx context.Context, req screen.OpenRequest) (*screen.Shot, error) {
	return s.boxd.OpenTesterScreen(ctx, s.box, s.box.BoxToken, req)
}

func (s boxScreen) Act(ctx context.Context, id string, step screen.Step) (*screen.Shot, error) {
	shot, err := s.boxd.TesterAct(ctx, s.box, s.box.BoxToken, id, step)
	var be *BoxdError
	if errors.As(err, &be) {
		for status, kind := range map[int]error{400: screen.ErrBadStep, 502: screen.ErrBrowser} {
			if be.Status == status {
				return nil, fmt.Errorf("%w: %s", kind, strings.TrimPrefix(be.Message, kind.Error()+": "))
			}
		}
	}
	return shot, err
}

func (s boxScreen) Close(ctx context.Context, id string) error {
	return s.boxd.CloseTesterScreen(ctx, s.box, s.box.BoxToken, id)
}

// artifactShots keeps a test's pictures in the artifact store. The numbered picture is only for the model's one look
// at it and is deleted after that; the clean one stays until SweepAITestShots.
type artifactShots struct{ store Artifacts }

func (a artifactShots) Keep(ctx context.Context, name string, png []byte) (string, error) {
	return name, a.store.Put(ctx, name, "image/png", png)
}

func (a artifactShots) ForModel(ctx context.Context, name string, png []byte) (string, func(), error) {
	if err := a.store.Put(ctx, name, "image/png", png); err != nil {
		return "", nil, err
	}
	url, err := a.store.PresignGet(ctx, name, time.Hour)
	if err != nil {
		return "", nil, err
	}
	return url, func() {
		if err := a.store.Delete(context.WithoutCancel(ctx), name); err != nil {
			log.Printf("[aitest] delete %s: %v", name, err)
		}
	}, nil
}

func (a artifactShots) Kept(ctx context.Context, key string) (string, error) {
	return a.store.PresignGet(ctx, key, time.Hour)
}

// SweepAITestShots deletes the pictures of review twins and AI testers older than mediaRetention: the files, the
// recorded steps and each finding's picture (its words stay). A human tester's findings use the pictures of their
// report and expire with it (DeleteOldBoxMessages).
func (s *Service) SweepAITestShots(ctx context.Context, now time.Time) {
	cutoff := now.Add(-mediaRetention)
	sweep := func(what, selectSQL, clearSQL string) {
		rows, err := s.store.db.QueryContext(ctx, selectSQL, cutoff)
		if err != nil {
			log.Printf("[aitest] find expired %s pictures: %v", what, err)
			return
		}
		type expired struct {
			id    string
			steps []byte
			keys  []string
		}
		var list []expired
		for rows.Next() {
			var e expired
			if err := rows.Scan(&e.id, &e.steps, pq.Array(&e.keys)); err == nil {
				list = append(list, e)
			}
		}
		rows.Close()
		for _, e := range list {
			var steps []twin.Step
			_ = json.Unmarshal(e.steps, &steps)
			keys := map[string]bool{}
			for _, st := range steps {
				keys[st.ImageKey] = true
			}
			for _, k := range e.keys {
				keys[k] = true
			}
			delete(keys, "")
			for k := range keys {
				if err := s.artifacts.Delete(ctx, k); err != nil {
					log.Printf("[aitest] delete expired picture %s: %v", k, err)
				}
			}
			if _, err := s.store.db.ExecContext(ctx, clearSQL, e.id); err != nil {
				log.Printf("[aitest] clear expired %s %s: %v", what, e.id, err)
			}
		}
		if len(list) > 0 {
			log.Printf("[aitest] cleared the pictures of %d %s runs older than %s", len(list), what, mediaRetention)
		}
	}
	sweep("review twin", `SELECT r.review_id, r.steps, COALESCE(array_agg(f.image_key) FILTER (WHERE f.image_key <> ''), '{}')
		FROM twin_runs r LEFT JOIN twin_findings f ON f.review_id = r.review_id
		WHERE r.updated_at < $1 AND r.status <> 'testing' AND (r.steps <> '[]' OR f.image_key <> '') GROUP BY r.review_id, r.steps`,
		`WITH s AS (UPDATE twin_runs SET steps='[]' WHERE review_id=$1) UPDATE twin_findings SET image_key='' WHERE review_id=$1`)
	sweep("AI tester", `SELECT t.id, t.steps, COALESCE(array_agg(f.image_key) FILTER (WHERE f.image_key <> ''), '{}')
		FROM publish_testers t LEFT JOIN publish_findings f ON f.tester_id = t.id
		WHERE t.kind = 'ai' AND t.updated_at < $1 AND t.status <> 'testing' AND (t.steps <> '[]' OR f.image_key <> '') GROUP BY t.id, t.steps`,
		`WITH s AS (UPDATE publish_testers SET steps='[]' WHERE id=$1) UPDATE publish_findings SET image_key='', image_type='' WHERE tester_id=$1`)
}

// aiMember is the account model calls for a tenant are made for; ai.ErrNotConfigured when this server has no model.
func (s *Service) aiMember(ctx context.Context, tenantID string) (string, error) {
	if s.ai == nil {
		return "", ai.ErrNotConfigured
	}
	return s.member(ctx, tenantID)
}

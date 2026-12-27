package boxes

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/lib/pq"

	"github.com/parallel-preview/parallelpreview/twin"
)

// twin_learn.go — where the review twin's persona comes from (twin_corpus → twin_notes → twin_rules). What counts as
// material, how it is read and how the profile changes is in twin/learn.go; this file stores it.
//
// Three kinds of material: the reports the owner sends here (addTwinReport), read with their pictures while the report
// is kept (box_messages); what the local adapter brings: what they typed to their AI, with the AI message it replied to
// (at a hand-over or a draft, for the box or design it belongs to), and once from the computer's history, the reports
// sent before with what was typed; and the points the twin picked that the owner did not send (settleTwinPoints). The
// same report is kept once whichever way it comes. New material is read as it arrives and placed in the profile at once.
// A remark stands behind one line (twin_notes.rule_id; NULL while no line covers it, '' once its line no longer holds):
// how many a line has and the newest words behind it are counted from there. A line the owner deleted is not written again.

const (
	// twinCorpusItemsMax and twinCorpusTextMax bound one upload from the adapter.
	twinCorpusItemsMax = 500
	twinCorpusTextMax  = 20000
)

// twinRules is the profile: the parts in order, "try" as the owner does things, in the others the lines with the most
// remarks first, each with the newest words behind it.
func (s *Store) twinRules(ctx context.Context, tenantID string) ([]twin.Rule, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT r.id, r.part, r.text, count(n.id) FROM twin_rules r LEFT JOIN twin_notes n ON n.rule_id = r.id
		WHERE r.tenant_id=$1 AND r.deleted_at IS NULL GROUP BY r.id
		ORDER BY array_position($2, r.part), CASE WHEN r.part=$3 THEN r.position END, count(n.id) DESC, r.position, r.id`, tenantID, pq.Array(twin.Parts), twin.PartTry)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []twin.Rule{}
	at := map[string]int{}
	for rows.Next() {
		r := twin.Rule{Sources: []twin.Source{}}
		if err := rows.Scan(&r.ID, &r.Part, &r.Text, &r.Remarks); err != nil {
			return nil, err
		}
		at[r.ID] = len(out)
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	said, err := s.db.QueryContext(ctx, `SELECT rule_id, kind, place, quote, said_at FROM (
			SELECT n.rule_id, c.kind, COALESCE(NULLIF(c.source,''), NULLIF(c.conversation,''), c.kind) AS place, n.quote, c.said_at,
				row_number() OVER (PARTITION BY n.rule_id ORDER BY c.said_at DESC, c.id, n.position) AS nth
			FROM twin_notes n JOIN twin_corpus c ON c.id = n.corpus_id WHERE n.tenant_id=$1 AND n.rule_id <> '') s
		WHERE nth <= $2 ORDER BY rule_id, nth`, tenantID, twin.SourcesMax)
	if err != nil {
		return nil, err
	}
	defer said.Close()
	for said.Next() {
		var rule string
		var src twin.Source
		var when time.Time
		if err := said.Scan(&rule, &src.Kind, &src.Where, &src.Quote, &when); err != nil {
			return nil, err
		}
		if i, ok := at[rule]; ok {
			src.At = when.UTC().Format(time.RFC3339)
			out[i].Sources = append(out[i].Sources, src)
		}
	}
	return out, said.Err()
}

// TwinCorpusItem is one piece of material as the adapter sends it.
type TwinCorpusItem struct {
	Kind         string `json:"kind"`
	Text         string `json:"text"`
	RepliedTo    string `json:"repliedTo,omitempty"`
	BoxID        string `json:"boxId,omitempty"`
	DesignID     string `json:"designId,omitempty"`
	Conversation string `json:"conversation,omitempty"`
	Client       string `json:"client,omitempty"`
	Source       string `json:"source,omitempty"`
	At           string `json:"at,omitempty"`
	// ReportID and From are the report's id and who sent it, for kind report.
	ReportID string        `json:"reportId,omitempty"`
	From     *ReportSender `json:"from,omitempty"`
}

// ownWords tells whether a report is the owner's own words: sent by their account, or by a guest who gave no name (the
// owner opening the link without signing in). A report without a sender was sent by the owner in the app.
func ownWords(tenantID string, from *ReportSender) bool {
	return from == nil || from.TenantID == tenantID || (from.Kind == "guest" && from.Name == "")
}

// addTwinCorpus stores material (the same piece once; a report by its id) and returns how much was new. It goes under
// a box or design only when that is the account's own.
func (s *Service) addTwinCorpus(ctx context.Context, tenantID string, items []TwinCorpusItem) (int, error) {
	added := 0
	for _, it := range items {
		text := strings.TrimSpace(it.Text)
		if text == "" || !slices.Contains(twin.Kinds, it.Kind) || !ownWords(tenantID, it.From) {
			continue
		}
		text = twin.Clip(text, twinCorpusTextMax)
		replied := twin.Clip(strings.TrimSpace(it.RepliedTo), twinCorpusTextMax)
		if it.BoxID != "" && !s.store.ownsRow(ctx, "boxes", tenantID, it.BoxID) {
			it.BoxID = ""
		}
		if it.DesignID != "" && !s.store.ownsRow(ctx, "designs", tenantID, it.DesignID) {
			it.DesignID = ""
		}
		at, err := time.Parse(time.RFC3339, it.At)
		if err != nil {
			at = time.Now()
		}
		same := it.Kind + "\x00" + text + "\x00" + replied + "\x00" + it.BoxID + "\x00" + it.DesignID
		if it.Kind == twin.KindReport && it.ReportID != "" {
			same = "report:" + it.ReportID
		}
		sum := sha256.Sum256([]byte(same))
		reportID := ""
		if it.Kind == twin.KindReport {
			reportID = twin.Clip(it.ReportID, 80)
		}
		res, err := s.store.db.ExecContext(ctx, `INSERT INTO twin_corpus(id,tenant_id,kind,text,replied_to,box_id,design_id,conversation,client,source,said_at,hash,report_id)
			VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13) ON CONFLICT (tenant_id, hash) DO NOTHING`,
			NewID(), tenantID, it.Kind, text, replied, it.BoxID, it.DesignID, twin.Clip(it.Conversation, 200), twin.Clip(it.Client, 40), twin.Clip(it.Source, 300), at.UTC(), hex.EncodeToString(sum[:]), reportID)
		if err != nil {
			return added, err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			added++
		}
	}
	if added > 0 {
		s.learnTwinAsync(tenantID)
	}
	return added, nil
}

func (s *Store) ownsRow(ctx context.Context, table, tenantID, id string) bool {
	var ok bool
	_ = s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM `+pq.QuoteIdentifier(table)+` WHERE tenant_id=$1 AND id=$2)`, tenantID, id).Scan(&ok)
	return ok
}

// addTwinReport stores a report the box's owner sent as material, with what the AI said when it handed that version
// over, and settles which points the review twin picked on that version the owner kept and which they threw out.
// Reports from testers and from guests who gave a name are not the owner's words.
func (s *Service) addTwinReport(ctx context.Context, t reportTarget, report *HumanReport) {
	if t.publishID != "" || !ownWords(t.tenantID, report.From) {
		return
	}
	points, err := s.store.twinPoints(ctx, report.ReviewID)
	if err != nil {
		log.Printf("[twin] the twin's points on the version of report %s: %v", report.ID, err)
	}
	words, _ := reportScript(report, points, false)
	it := TwinCorpusItem{Kind: twin.KindReport, ReportID: report.ID, From: report.From, Text: words, DesignID: t.designID, Source: "ParallelPreview report"}
	handed := `SELECT d.topic || E'\n' || v.note FROM design_versions v JOIN designs d ON d.id = v.design_id WHERE d.tenant_id=$1 AND v.id=$2`
	if t.box != nil {
		it.BoxID = t.box.ID
		handed = `SELECT what FROM reviews WHERE tenant_id=$1 AND id=$2`
		var sent []string
		for _, raw := range report.Notes {
			var note struct {
				ID string `json:"id"`
			}
			_ = json.Unmarshal(raw, &note)
			if id, ok := strings.CutPrefix(note.ID, twinNotePrefix); ok {
				sent = append(sent, id)
			}
		}
		s.settleTwinPoints(ctx, t.tenantID, t.box.ID, report.ReviewID, sent)
	}
	if err := s.store.db.QueryRowContext(ctx, handed, t.tenantID, report.ReviewID).Scan(&it.RepliedTo); err != nil && !errors.Is(err, sql.ErrNoRows) {
		log.Printf("[twin] which version report %s is on: %v", report.ID, err)
	}
	if _, err := s.addTwinCorpus(ctx, t.tenantID, []TwinCorpusItem{it}); err != nil {
		log.Printf("[twin] store report %s: %v", report.ID, err)
	}
}

const (
	// twinNotePrefix starts the id of a point the review twin picked, in the owner's report (web: reviewTwin.ts); the
	// rest is twin_findings.id.
	twinNotePrefix = "twin-"
	// twinSeenAfter is how long after a point was given out it counts as seen. One given out just before the owner
	// pressed send may not have been drawn in their report yet.
	twinSeenAfter = 30 * time.Second
)

// twinPoints are the points the review twin picked on this version, as it wrote them (id → text).
func (s *Store) twinPoints(ctx context.Context, reviewID string) (map[string]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, text FROM twin_findings WHERE review_id=$1`, reviewID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var id, text string
		if err := rows.Scan(&id, &text); err != nil {
			return nil, err
		}
		out[id] = strings.TrimSpace(text)
	}
	return out, rows.Err()
}

// settleTwinPoints runs when the owner sends their report on a version or passes it: of the points the review twin
// picked that they saw, the ones sent along are kept, the others were thrown out. Those become one piece of material, a
// remark each. A point is settled once.
func (s *Service) settleTwinPoints(ctx context.Context, tenantID, boxID, reviewID string, sent []string) {
	removed, err := s.store.settleTwinPoints(ctx, tenantID, boxID, reviewID, sent)
	if err != nil {
		log.Printf("[twin] review=%s the points thrown out: %v", reviewID, err)
		return
	}
	if removed > 0 {
		s.learnTwinAsync(tenantID)
	}
}

func (s *Store) settleTwinPoints(ctx context.Context, tenantID, boxID, reviewID string, sent []string) (int, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, `WITH settled AS (
			UPDATE twin_findings f SET outcome = CASE WHEN f.id = ANY($3) THEN 'sent' ELSE 'removed' END
			FROM twin_runs r WHERE r.review_id = f.review_id AND r.tenant_id=$1 AND f.review_id=$2 AND f.outcome = ''
				AND (f.id = ANY($3) OR f.shown_at < now() - $4 * interval '1 second')
			RETURNING f.position, f.text, f.outcome)
		SELECT text FROM settled WHERE outcome='removed' ORDER BY position`, tenantID, reviewID, pq.Array(sent), twinSeenAfter.Seconds())
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	var removed []string
	for rows.Next() {
		var text string
		if err := rows.Scan(&text); err != nil {
			return 0, err
		}
		removed = append(removed, text)
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	if len(removed) > 0 {
		id := NewID()
		if _, err := tx.ExecContext(ctx, `INSERT INTO twin_corpus(id,tenant_id,kind,text,replied_to,box_id,source,hash,read_at)
			VALUES($1,$2,'removed',$3,COALESCE((SELECT what FROM reviews WHERE tenant_id=$2 AND id=$4),''),$5,'ParallelPreview report',$6,now())`,
			id, tenantID, strings.Join(removed, "\n"), reviewID, boxID, "removed:"+id); err != nil {
			return 0, err
		}
		for i, text := range removed {
			if _, err := tx.ExecContext(ctx, `INSERT INTO twin_notes(id,tenant_id,corpus_id,position,part,saw,quote) VALUES($1,$2,$3,$4,$5,$6,$6)`,
				NewID(), tenantID, id, i, twin.PartRemoved, twin.Clip(text, 300)); err != nil {
				return 0, err
			}
		}
	}
	return len(removed), tx.Commit()
}

// reportPicture is one picture in a report: the one a point was drawn on, or a moment of a recording where the person
// pointed with the laser pointer or clicked.
type reportPicture struct{ label, key string }

// reportScript is what the person said themselves in a report: what they wrote, their circled points and the words on
// the pictures, and what they said in recordings. points are what the review twin picked on this version as it wrote
// them: one whose text the person left alone is not their words. withPictures gives the pictures too: a point says which
// one it is drawn on, and what they said in a recording carries the time, to match the pictures of that moment.
func reportScript(report *HumanReport, points map[string]string, withPictures bool) (string, []reportPicture) {
	var b strings.Builder
	var pics, laser, tap []reportPicture
	if text := strings.TrimSpace(report.Text); text != "" {
		b.WriteString(text + "\n")
	}
	for _, raw := range report.Notes {
		var note struct {
			ID     string `json:"id"`
			Text   string `json:"text"`
			Image  string `json:"image"`
			Labels []struct {
				Text string `json:"text"`
			} `json:"labels"`
		}
		if json.Unmarshal(raw, &note) != nil {
			continue
		}
		text := strings.TrimSpace(note.Text)
		if id, ok := strings.CutPrefix(note.ID, twinNotePrefix); ok && (points[id] == "" || points[id] == text) {
			continue
		}
		if text == "" && len(note.Labels) == 0 {
			continue
		}
		if file, ok := report.Files[note.Image]; withPictures && ok && len(pics) < twin.PicturesMax {
			pics = append(pics, reportPicture{label: "the picture that point was drawn on", key: file.Key})
			text = strings.TrimSpace(text + fmt.Sprintf(" (drawn on IMG %d)", len(pics)))
		}
		if text != "" {
			b.WriteString("- " + text + "\n")
		}
		for _, l := range note.Labels {
			b.WriteString("  (written on the picture) " + l.Text + "\n")
		}
	}
	for i, raw := range report.Recordings {
		fields, _ := recordingFields(raw)
		var transcript []TranscriptSegment
		_ = json.Unmarshal(fields["transcript"], &transcript)
		if withPictures {
			fmt.Fprintf(&b, "Recording %d, what they said:\n", i+1)
		}
		for _, seg := range transcript {
			// What they said to the product is not what they think of it
			if seg.To == "product" {
				continue
			}
			if withPictures {
				fmt.Fprintf(&b, "%s %s\n", clockTime(int64(seg.StartMs)), seg.Text)
			} else {
				b.WriteString(seg.Text + " ")
			}
		}
		b.WriteString("\n")
		view := recordingView(fields)
		if !withPictures || view == nil {
			continue
		}
		for _, image := range view.Images {
			file, ok := report.Files[image.File]
			if !ok {
				continue
			}
			pic := reportPicture{label: fmt.Sprintf("Recording %d: %s", i+1, image.Label), key: file.Key}
			switch image.Kind {
			case "laser":
				laser = append(laser, pic)
			case "tap":
				tap = append(tap, pic)
			}
		}
	}
	// every picture they drew on, then the laser pointer, then clicks in the places left; what does not fit is thinned out evenly
	pics = append(pics, spread(laser, twin.PicturesMax-len(pics))...)
	pics = append(pics, spread(tap, twin.PicturesMax-len(pics))...)
	return b.String(), pics
}

// spread picks at most n of list, evenly and in order.
func spread[T any](list []T, n int) []T {
	if len(list) <= n {
		return list
	}
	out := make([]T, 0, max(n, 0))
	for i := range max(n, 0) {
		out = append(out, list[i*len(list)/n])
	}
	return out
}

// postTwinCorpus takes the material the local adapter sends.
func (a *REST) postTwinCorpus(c *gin.Context) {
	if _, guest := reviewGuest(c.Request.Context()); guest {
		WriteError(c, userErr(http.StatusForbidden, "sign in to add to your review twin"))
		return
	}
	var in struct {
		Items []TwinCorpusItem `json:"items"`
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 16<<20)
	if err := c.ShouldBindJSON(&in); err != nil || len(in.Items) > twinCorpusItemsMax {
		WriteError(c, userErr(http.StatusBadRequest, "items: at most %d", twinCorpusItemsMax))
		return
	}
	tenantID := principal(c).TenantID
	if off, err := a.svc.store.TwinOff(c.Request.Context(), tenantID); err == nil && off {
		c.JSON(http.StatusOK, gin.H{"added": 0, "off": true})
		return
	}
	n, err := a.svc.addTwinCorpus(c.Request.Context(), tenantID, in.Items)
	if err != nil {
		WriteError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"added": n})
}

// ---- learning ----

// learning holds the accounts being learned from now, one pass at a time each: material that arrives meanwhile is
// taken by the next pass. tenant id → *learnState.
var learning sync.Map

type learnState struct {
	mu    sync.Mutex
	dirty bool
}

func (s *Service) learnTwinAsync(tenantID string) {
	if s.ai == nil {
		return
	}
	v, loaded := learning.LoadOrStore(tenantID, &learnState{})
	st := v.(*learnState)
	st.mu.Lock()
	st.dirty = true
	st.mu.Unlock()
	if loaded {
		return // the pass running now sees dirty when it ends
	}
	go func() {
		defer learning.Delete(tenantID)
		for {
			st.mu.Lock()
			again := st.dirty
			st.dirty = false
			st.mu.Unlock()
			if !again {
				return
			}
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
			if err := s.learnTwin(ctx, tenantID); err != nil {
				log.Printf("[twin] learn %s: %v", tenantID, err)
			}
			cancel()
		}
	}()
}

// learnTwin reads the material not read yet, then places the new remarks in the profile.
func (s *Service) learnTwin(ctx context.Context, tenantID string) error {
	member, err := s.aiMember(ctx, tenantID)
	if err != nil {
		return err
	}
	// what could be read counts even when some of it could not
	return errors.Join(s.readTwinCorpus(ctx, tenantID, member), s.updateTwinProfile(ctx, tenantID, member))
}

func (s *Service) readTwinCorpus(ctx context.Context, tenantID, member string) error {
	language := s.tenantLanguage(ctx, tenantID)
	for _, kind := range twin.Kinds {
		for {
			if kind == twin.KindReply {
				var notes int
				if err := s.store.db.QueryRowContext(ctx, `SELECT count(*) FROM twin_notes WHERE tenant_id=$1`, tenantID).Scan(&notes); err != nil {
					return err
				}
				if notes >= twin.NotesMax {
					break
				}
			}
			items, err := s.unreadCorpus(ctx, tenantID, kind)
			if err != nil {
				return err
			}
			if len(items) == 0 {
				break
			}
			if err := twin.Read(ctx, s.ai, member, language, items, func(read []twin.Material, notes map[string][]twin.Note) error {
				return s.store.saveTwinNotes(ctx, tenantID, read, notes)
			}); err != nil {
				return err
			}
		}
	}
	return nil
}

// openTwinReport gives a report still kept here with its pictures. It waits for recordings still being rendered; without
// pictures (not rendered, or gone) only the words are read.
func (s *Service) openTwinReport(ctx context.Context, tenantID, reportID string) (string, []twin.Picture, error) {
	s.EnsureRecordingViews(ctx, tenantID, reportID, recordingViewKickWait)
	row, err := s.store.reportRow(ctx, tenantID, reportID)
	if errors.Is(err, ErrNotFound) {
		return "", nil, nil
	}
	if err != nil {
		return "", nil, err
	}
	points, err := s.store.twinPoints(ctx, row.report.ReviewID)
	if err != nil {
		return "", nil, err
	}
	script, found := reportScript(&row.report, points, true)
	pictures := make([]twin.Picture, 0, len(found))
	for _, p := range found {
		u, err := s.artifacts.PresignGet(ctx, p.key, time.Hour)
		if err != nil {
			return "", nil, err
		}
		pictures = append(pictures, twin.Picture{Label: p.label, Image: u})
	}
	return script, pictures, nil
}

// unreadCorpus is the next material of one kind not read yet, the newest first. A report still kept here is opened with
// its pictures when it is read.
func (s *Service) unreadCorpus(ctx context.Context, tenantID, kind string) ([]twin.Material, error) {
	rows, err := s.store.db.QueryContext(ctx, `SELECT id, kind, text, replied_to, conversation, source, said_at,
			CASE WHEN report_id <> '' AND EXISTS(SELECT 1 FROM box_messages m WHERE m.tenant_id=c.tenant_id AND m.report_id=c.report_id) THEN report_id ELSE '' END
		FROM twin_corpus c WHERE tenant_id=$1 AND kind=$2 AND read_at IS NULL ORDER BY said_at DESC LIMIT 400`, tenantID, kind)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []twin.Material
	for rows.Next() {
		var it twin.Material
		var reportID string
		if err := rows.Scan(&it.ID, &it.Kind, &it.Text, &it.RepliedTo, &it.Conversation, &it.Source, &it.SaidAt, &reportID); err != nil {
			return nil, err
		}
		if reportID != "" {
			it.Open = func(ctx context.Context) (string, []twin.Picture, error) {
				return s.openTwinReport(ctx, tenantID, reportID)
			}
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

// saveTwinNotes stores the remarks of this material and marks it read. A piece another server already read is not
// stored again.
func (s *Store) saveTwinNotes(ctx context.Context, tenantID string, items []twin.Material, notes map[string][]twin.Note) error {
	ids := make([]string, 0, len(items))
	for _, it := range items {
		ids = append(ids, it.ID)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var read []string
	if err := tx.QueryRowContext(ctx, `WITH r AS (UPDATE twin_corpus SET read_at=now() WHERE tenant_id=$1 AND id = ANY($2) AND read_at IS NULL RETURNING id)
		SELECT COALESCE(array_agg(id), '{}') FROM r`, tenantID, pq.Array(ids)).Scan(pq.Array(&read)); err != nil {
		return err
	}
	for _, id := range read {
		for i, n := range notes[id] {
			if _, err := tx.ExecContext(ctx, `INSERT INTO twin_notes(id,tenant_id,corpus_id,position,part,did,saw,want,quote) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9)`,
				NewID(), tenantID, id, i, n.Part, n.Did, n.Saw, n.Want, n.Quote); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

// updateTwinProfile places the new remarks in the profile, with the older ones no line covers yet (twin.Place).
func (s *Service) updateTwinProfile(ctx context.Context, tenantID, member string) error {
	var fresh int
	var asOf sql.NullTime
	if err := s.store.db.QueryRowContext(ctx, `SELECT count(*), max(created_at) FROM twin_notes WHERE tenant_id=$1 AND profiled_at IS NULL`, tenantID).Scan(&fresh, &asOf); err != nil {
		return err
	}
	if fresh == 0 {
		return nil
	}
	notes, err := s.store.looseTwinNotes(ctx, tenantID)
	if err != nil {
		return err
	}
	rules, err := s.store.twinRules(ctx, tenantID)
	if err != nil {
		return err
	}
	deleted, err := s.store.deletedTwinRules(ctx, tenantID)
	if err != nil {
		return err
	}
	change, err := twin.Place(ctx, s.ai, member, s.tenantLanguage(ctx, tenantID), rules, deleted, notes)
	if err != nil {
		return err
	}
	err = s.store.changeTwinRules(ctx, tenantID, change, fresh, asOf.Time)
	if errors.Is(err, errTwinProfileMoved) {
		return s.updateTwinProfile(ctx, tenantID, member)
	}
	if err != nil {
		return err
	}
	log.Printf("[twin] learn %s: %d remarks (%d new) changed %d lines and dropped %d", tenantID, len(notes), fresh, len(change.Lines), len(change.Drop))
	return nil
}

// looseTwinNotes are the remarks to place (twin.Loose), oldest first.
func (s *Store) looseTwinNotes(ctx context.Context, tenantID string) ([]twin.Note, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT n.id, n.part, n.did, n.saw, n.want, n.quote, n.profiled_at IS NOT NULL, c.kind, c.said_at
		FROM twin_notes n JOIN twin_corpus c ON c.id = n.corpus_id WHERE n.tenant_id=$1 AND n.rule_id IS NULL ORDER BY c.said_at, c.id, n.position`, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []twin.Note
	for rows.Next() {
		var n twin.Note
		if err := rows.Scan(&n.ID, &n.Part, &n.Did, &n.Saw, &n.Want, &n.Quote, &n.Placed, &n.Kind, &n.SaidAt); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return twin.Loose(out), rows.Err()
}

// errTwinProfileMoved: another server placed some of these remarks meanwhile; start over from the profile as it is now.
var errTwinProfileMoved = errors.New("the profile changed meanwhile")

// changeTwinRules writes one change to the profile and counts the fresh remarks up to asOf as placed. A line the owner
// deleted meanwhile is not written back. Above twin.RulesMax the lines with the fewest remarks go; theirs wait for the
// same thing to come up again.
func (s *Store) changeTwinRules(ctx context.Context, tenantID string, change *twin.Change, fresh int, asOf time.Time) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `UPDATE twin_notes SET profiled_at=now() WHERE tenant_id=$1 AND profiled_at IS NULL AND created_at <= $2`, tenantID, asOf)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); int(n) != fresh {
		return errTwinProfileMoved
	}
	exec := func(query string, args ...any) {
		if err == nil {
			_, err = tx.ExecContext(ctx, query, args...)
		}
	}
	for id, into := range change.Drop {
		exec(`UPDATE twin_notes SET rule_id=$3 WHERE tenant_id=$1 AND rule_id=$2`, tenantID, id, into)
		exec(`DELETE FROM twin_rules WHERE tenant_id=$1 AND id=$2 AND deleted_at IS NULL`, tenantID, id)
	}
	for _, l := range change.Lines {
		id := l.Rule
		if id == "" {
			id = twin.NewRuleID()
			exec(`INSERT INTO twin_rules(id,tenant_id,part,text,position) SELECT $1,$2,$3,$4,COALESCE(max(position),0)+1 FROM twin_rules WHERE tenant_id=$2`, id, tenantID, l.Part, l.Text)
		} else {
			exec(`UPDATE twin_rules SET part=COALESCE(NULLIF($3,''),part), text=COALESCE(NULLIF($4,''),text), updated_at=now() WHERE tenant_id=$1 AND id=$2 AND deleted_at IS NULL`,
				tenantID, id, l.Part, l.Text)
		}
		exec(`UPDATE twin_notes SET rule_id=$3 WHERE tenant_id=$1 AND id = ANY($2)`, tenantID, pq.Array(l.Notes), id)
	}
	exec(`WITH extra AS (SELECT r.id FROM twin_rules r LEFT JOIN twin_notes n ON n.rule_id = r.id WHERE r.tenant_id=$1 AND r.deleted_at IS NULL
				GROUP BY r.id ORDER BY count(n.id) DESC, r.created_at, r.id OFFSET $2),
			gone AS (DELETE FROM twin_rules WHERE id IN (SELECT id FROM extra))
		UPDATE twin_notes SET rule_id=NULL WHERE tenant_id=$1 AND rule_id IN (SELECT id FROM extra)`, tenantID, twin.RulesMax)
	if err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) deletedTwinRules(ctx context.Context, tenantID string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT text FROM twin_rules WHERE tenant_id=$1 AND deleted_at IS NOT NULL ORDER BY deleted_at DESC LIMIT 100`, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var t string
		if err := rows.Scan(&t); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// twinPointsPerReport is how many things this person points at in one report (twin.PointsPerReport).
func (s *Store) twinPointsPerReport(ctx context.Context, tenantID string) (usual, most int, err error) {
	var counts pq.Int64Array
	if err := s.db.QueryRowContext(ctx, `SELECT COALESCE(array_agg(n), '{}') FROM (SELECT count(*) AS n FROM twin_notes n JOIN twin_corpus c ON c.id = n.corpus_id
		WHERE n.tenant_id=$1 AND c.kind='report' GROUP BY n.corpus_id) t`, tenantID).Scan(&counts); err != nil {
		return 0, 0, err
	}
	list := make([]int, len(counts))
	for i, n := range counts {
		list[i] = int(n)
	}
	usual, most = twin.PointsPerReport(list)
	return usual, most, nil
}

// ResumeTwinLearning goes on with material a stopped server left unread and remarks it left unplaced.
func (s *Service) ResumeTwinLearning(ctx context.Context) {
	rows, err := s.store.db.QueryContext(ctx, `SELECT id FROM tenants WHERE NOT twin_off AND id IN (
		SELECT tenant_id FROM twin_corpus WHERE read_at IS NULL UNION SELECT tenant_id FROM twin_notes WHERE profiled_at IS NULL)`)
	if err != nil {
		log.Printf("[twin] find unread material: %v", err)
		return
	}
	defer rows.Close()
	for rows.Next() {
		var tenantID string
		if rows.Scan(&tenantID) == nil {
			s.learnTwinAsync(tenantID)
		}
	}
}

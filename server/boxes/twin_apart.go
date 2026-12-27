package boxes

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"slices"
	"strings"
)

// The review twin's points and the person's own words are two reports. A page loaded before that was so sends them in
// one, and reports sent from such pages are stored that way: here they are taken apart.

// twinNotePrefix starts the id of a point the review twin picked, in the twin's report; the rest is twin_findings.id.
const twinNotePrefix = "twin-"

// takeTwinPoints takes the points the review twin picked out of a report and returns them as a report of the twin's own
// (nil when there are none), with the ids of the points sent. points are the twin's points on that version as it wrote
// them (id → text): one the person reworded holds their words and stays in their report. A report left with nothing
// of the person's becomes the twin's as a whole and keeps its id; theirs is then nil.
func takeTwinPoints(report *HumanReport, points map[string]string) (theirs *HumanReport, sent []string) {
	own, picked := []json.RawMessage{}, []json.RawMessage{}
	for _, raw := range report.Notes {
		var note map[string]json.RawMessage
		var id, text string
		_ = json.Unmarshal(raw, &note)
		_ = json.Unmarshal(note["id"], &id)
		_ = json.Unmarshal(note["text"], &text)
		id, twins := strings.CutPrefix(id, twinNotePrefix)
		if !twins {
			own = append(own, raw)
			continue
		}
		sent = append(sent, id)
		if points[id] == "" || points[id] == strings.TrimSpace(text) {
			picked = append(picked, raw)
			continue
		}
		note["id"], _ = json.Marshal(id)
		raw, _ = json.Marshal(note)
		own = append(own, raw)
	}
	if len(sent) == 0 {
		return nil, nil
	}
	from := &ReportSender{Kind: SenderTwin}
	if len(own) == 0 && len(report.Recordings) == 0 && strings.TrimSpace(report.Text) == "" {
		report.From = from
		return nil, sent
	}
	report.Notes = own
	if len(picked) == 0 {
		return nil, sent
	}
	theirs = &HumanReport{ID: twinNotePrefix + report.ID, ReviewID: report.ReviewID, From: from, Notes: picked, Recordings: []json.RawMessage{}, Files: map[string]ReportFile{}}
	for _, raw := range picked {
		var note struct {
			Image string `json:"image"`
		}
		_ = json.Unmarshal(raw, &note)
		if file, ok := report.Files[note.Image]; ok {
			theirs.Files[note.Image] = file
			delete(report.Files, note.Image)
		}
	}
	return theirs, sent
}

// takeSentTwinPointsApart does the same to the reports stored with both in them. The AI has what it was given: the
// twin's part counts as delivered when the report was.
func (s *Service) takeSentTwinPointsApart(ctx context.Context) error {
	rows, err := s.store.db.QueryContext(ctx, `SELECT DISTINCT m.id FROM twin_runs r
		JOIN box_messages m ON m.tenant_id = r.tenant_id AND m.box_id = r.box_id AND m.report->>'reviewId' = r.review_id
		WHERE m.sender='human' AND m.report->'from'->>'kind' IS DISTINCT FROM $1 AND m.report->>'notes' LIKE '%"id": "`+twinNotePrefix+`%'`, SenderTwin)
	if err != nil {
		return err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, id := range ids {
		if err := s.takeMessageApart(ctx, id); err != nil {
			return fmt.Errorf("message %d: %w", id, err)
		}
	}
	if len(ids) > 0 {
		log.Printf("[twin] took the twin's points out of %d reports", len(ids))
	}
	return nil
}

func (s *Service) takeMessageApart(ctx context.Context, id int64) error {
	tx, err := s.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var tenantID string
	var raw []byte
	if err := tx.QueryRowContext(ctx, `SELECT tenant_id, report FROM box_messages WHERE id=$1 FOR UPDATE`, id).Scan(&tenantID, &raw); err != nil {
		return err
	}
	var report HumanReport
	if err := json.Unmarshal(raw, &report); err != nil {
		return err
	}
	points, err := s.store.twinPoints(ctx, report.ReviewID)
	if err != nil {
		return err
	}
	theirs, _ := takeTwinPoints(&report, points)
	ownJSON, _ := json.Marshal(report)
	ownImages, _ := json.Marshal(noteImages(&report))
	if _, err := tx.ExecContext(ctx, `UPDATE box_messages SET report=$2, images=$3 WHERE id=$1`, id, ownJSON, ownImages); err != nil {
		return err
	}
	if theirs != nil {
		theirJSON, _ := json.Marshal(theirs)
		theirImages, _ := json.Marshal(noteImages(theirs))
		if _, err := tx.ExecContext(ctx, `INSERT INTO box_messages(tenant_id,box_id,at,sender,text,delivered_at,nudged_at,images,report,report_id)
			SELECT tenant_id,box_id,at,sender,$2,delivered_at,nudged_at,$3,$4,$5 FROM box_messages WHERE id=$1
			ON CONFLICT (tenant_id,box_id,report_id) WHERE report_id IS NOT NULL DO NOTHING`,
			id, twinFeedbackText(reportSummary(theirs))+senderNote(theirs.From, tenantID), theirImages, theirJSON, theirs.ID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// noteImages are the first annotated pictures of a report, in the order the notes were made.
func noteImages(report *HumanReport) []MessageImage {
	images := []MessageImage{}
	for _, raw := range report.Notes {
		var note struct {
			Image string `json:"image"`
		}
		_ = json.Unmarshal(raw, &note)
		if file, ok := report.Files[note.Image]; ok && strings.HasPrefix(file.ContentType, "image/") && len(images) < 4 {
			images = append(images, MessageImage{Key: file.Key, ContentType: file.ContentType})
		}
	}
	return images
}

// withoutFiles are the stored files that are not this report's.
func withoutFiles(stored []string, report *HumanReport) []string {
	return slices.DeleteFunc(stored, func(key string) bool {
		for _, file := range report.Files {
			if file.Key == key {
				return true
			}
		}
		return false
	})
}

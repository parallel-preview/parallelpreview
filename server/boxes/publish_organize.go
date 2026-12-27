package boxes

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/parallel-preview/parallelpreview/server/ai"
	"github.com/parallel-preview/parallelpreview/server/lang"
)

// A real tester's report is long (recordings, transcripts, full screenshots) and the publisher will not read each one: on arrival it goes to a model that turns it into
// "a captured screen + one sentence of what to change" (publish_findings); the raw report stays one click away. The screens are images already in the report:
// the annotated screenshot, or the large frames the recording service captures at laser-pointer and click moments (aiView in recording_view.go).
// The model call goes through the deployment's vision model (ai.Client); its cost is charged to the publisher.

const (
	organizeMaxImages = 20
	// organizeViewWait is how long organizing waits at most for the recording frames to be captured (a recording takes about a minute or two).
	organizeViewWait = 4 * time.Minute
	// organizeTimeout is the most one report takes, waiting for frames included; each report has its own, so a long wait on one does not fail the next.
	organizeTimeout = 10 * time.Minute
	organizeAction  = "parallelpreview_tester_report"
)

const organizeSystem = `You help the team that built a product read one usability test report from a real person who tried the product.
The report is raw: an overall comment, annotated screenshots (notes) and screen recordings with timed transcripts and the moments the person pointed at or clicked.
Pull out every distinct thing the person found wrong, confusing or missing, as the changes the team should consider. Leave out praise, small talk and anything the person did not mean as a problem.
For each finding write one plain sentence in %s saying what is wrong from the person's point of view (what they tried, what happened), concrete enough to act on, without proposing a solution.
Pick for each finding the single image that best shows it, by its label (IMG 1, IMG 2, ...), or none when no image shows it. Do not use the same image for two findings unless it really shows both.
Answer with JSON only: {"findings":[{"text":"...","image":"IMG 3"}]}. An empty list is fine when the report names no problem.`

const organizeSchema = `{"type":"object","properties":{"findings":{"type":"array","items":{"type":"object","properties":{"text":{"type":"string"},"image":{"type":"string"}},"required":["text","image"],"additionalProperties":false}}},"required":["findings"],"additionalProperties":false}`

// organizeImage is one image shown to the model and where it came from in the report.
type organizeImage struct {
	label  string
	url    string
	file   string
	source map[string]any
}

func (s *Service) organizeAsync(tenantID, testerID string) {
	go func() {
		if err := s.organizeTester(context.Background(), tenantID, testerID); err != nil {
			log.Printf("[publish] organize tester %s: %v", testerID, err)
			if serr := s.store.setTesterStatus(context.Background(), testerID, TesterFailed, err.Error()); serr != nil {
				log.Printf("[publish] record organize failure %s: %v", testerID, serr)
			}
		}
	}()
}

// organizeTester organizes each not-yet-organized report of one real tester in the order they arrived; a report sent during organizing is picked up in the same run, and the tester is marked organized only when all are done.
func (s *Service) organizeTester(ctx context.Context, tenantID, testerID string) error {
	for {
		t, err := s.store.GetPublishTester(ctx, tenantID, testerID)
		if err != nil {
			return err
		}
		if t.Kind != TesterHuman || t.Status != TesterOrganizing {
			return nil
		}
		if t.Organized >= len(t.ReportIDs) {
			done, err := s.store.finishOrganizing(ctx, t.ID)
			if err != nil || done {
				return err
			}
			continue
		}
		if err := s.organizeReport(ctx, t, t.Organized); err != nil {
			return err
		}
	}
}

// organizeReport has the model turn tester report n into points to change; when the report mode hands reports straight to the AI, the organized points are then sent into the box.
func (s *Service) organizeReport(ctx context.Context, t *PublishTester, n int) error {
	member, err := s.aiMember(ctx, t.TenantID)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, organizeTimeout)
	defer cancel()
	reportID := t.ReportIDs[n]
	s.EnsureRecordingViews(ctx, t.TenantID, reportID, organizeViewWait)
	row, err := s.store.reportRow(ctx, t.TenantID, reportID)
	if err != nil {
		return err
	}
	view, err := s.HumanReportView(ctx, &row.report)
	if err != nil {
		return err
	}
	prompt, images := organizeMaterial(view)
	req := ai.Request{
		SystemPrompt: fmt.Sprintf(organizeSystem, lang.Name(s.tenantLanguage(ctx, t.TenantID))),
		Prompt:       prompt, Action: organizeAction, Model: "vision", Temperature: 0.2, MaxTokens: 3000, Schema: json.RawMessage(organizeSchema),
	}
	for _, img := range images {
		req.Images = append(req.Images, img.url)
	}
	res, err := s.ai.Prompt(ctx, member, req)
	if err != nil {
		return err
	}
	findings, err := parseFindings(res.Content, images, row.report.Files)
	if err != nil {
		return err
	}
	if err := s.store.saveFindings(ctx, t.ID, n, findings); err != nil {
		return err
	}
	log.Printf("[publish] organized tester %s report %d: %d points (%s)", t.ID, n+1, len(findings), res.Model)
	p, err := s.store.GetPublish(ctx, t.TenantID, t.PublishID)
	if err != nil {
		return err
	}
	// A report counts as organized only once it is sent into the box: if sending fails it is resent on the next run (same id, never sent twice)
	if p.ReportMode == ReportDirect {
		saved, err := s.store.ListPublishFindings(ctx, p.ID)
		if err != nil {
			return err
		}
		var mine []PublishFinding
		for _, f := range saved[t.ID] {
			if f.ReportNo == n {
				mine = append(mine, f)
			}
		}
		if err := s.sendFindingsToAI(ctx, p, t, n, row.report.From, mine); err != nil {
			return err
		}
	}
	return s.store.advanceOrganized(ctx, t.ID, n)
}

// organizeMaterial writes one report as text for the model and lists its images (full annotated screenshots and the recording frames meant for AI, at most organizeMaxImages).
func organizeMaterial(report *HumanReport) (string, []organizeImage) {
	var b strings.Builder
	var images []organizeImage
	addImage := func(file string, source map[string]any, desc string) string {
		f, ok := report.Files[file]
		if file == "" || !ok || !strings.HasPrefix(f.ContentType, "image/") || len(images) >= organizeMaxImages {
			return ""
		}
		label := fmt.Sprintf("IMG %d", len(images)+1)
		images = append(images, organizeImage{label: label, url: f.URL, file: file, source: source})
		return fmt.Sprintf(" [%s: %s]", label, desc)
	}
	if text := strings.TrimSpace(report.Text); text != "" {
		fmt.Fprintf(&b, "Overall comment: %s\n\n", text)
	}
	for i, raw := range report.Notes {
		var note struct {
			ID     string `json:"id"`
			Text   string `json:"text"`
			Image  string `json:"image"`
			Source struct {
				Label   string   `json:"label"`
				Seconds *float64 `json:"seconds"`
			} `json:"source"`
			Labels []struct {
				Text string `json:"text"`
			} `json:"labels"`
		}
		if json.Unmarshal(raw, &note) != nil {
			continue
		}
		fmt.Fprintf(&b, "Note %d: %s", i+1, strings.TrimSpace(note.Text))
		for _, l := range note.Labels {
			fmt.Fprintf(&b, " (written on the image: %s)", l.Text)
		}
		b.WriteString(addImage(note.Image, map[string]any{"kind": "note", "noteId": note.ID}, "the screenshot of this note, with what the person circled"))
		b.WriteString("\n")
	}
	for i, raw := range report.Recordings {
		fields, id := recordingFields(raw)
		if fields == nil {
			continue
		}
		fmt.Fprintf(&b, "\nRecording %d:\n", i+1)
		v := recordingView(fields)
		if v == nil || v.Status != "ready" {
			// The recording frames were not captured: transcript only
			var transcript []TranscriptSegment
			_ = json.Unmarshal(fields["transcript"], &transcript)
			for _, seg := range transcript {
				fmt.Fprintf(&b, "%s %s%s\n", clockTime(int64(seg.StartMs)), seg.toldTo(), seg.Text)
			}
			continue
		}
		b.WriteString(v.Text)
		b.WriteString("\n")
		for _, img := range v.Images {
			if img.Kind == "sheet" {
				continue
			}
			b.WriteString(addImage(img.File, map[string]any{"kind": "recording", "recordingId": id, "atMs": img.AtMs},
				fmt.Sprintf("recording %d at %s, %s", i+1, clockTime(img.AtMs), img.Label)))
			b.WriteString("\n")
		}
	}
	return b.String(), images
}

// TranscriptSegment is one segment of a recording transcript (milliseconds). When To is "product", the person said it
// to the product while using it (the product was listening too): it is not something to change.
// Times follow the microphone's samples, so after the recording was split mid-way (a screenshot, another speaker) they carry fractions.
type TranscriptSegment struct {
	StartMs float64 `json:"startMs"`
	EndMs   float64 `json:"endMs"`
	Text    string  `json:"text"`
	To      string  `json:"to,omitempty"`
}

// toldTo is the note put before the line for the model; lines said to the AI have none.
func (seg TranscriptSegment) toldTo() string {
	if seg.To == "product" {
		return "(said to the product while using it, not feedback) "
	}
	return ""
}

func clockTime(ms int64) string {
	sec := ms / 1000
	return fmt.Sprintf("%d:%02d", sec/60, sec%60)
}

// parseFindings reads the model's JSON and maps each image it picked back to that file in the report (an artifacts key).
func parseFindings(content string, images []organizeImage, files map[string]ReportFile) ([]PublishFinding, error) {
	start, end := strings.Index(content, "{"), strings.LastIndex(content, "}")
	if start < 0 || end <= start {
		return nil, fmt.Errorf("organizer answered without JSON: %.200s", content)
	}
	var out struct {
		Findings []struct {
			Text  string `json:"text"`
			Image string `json:"image"`
		} `json:"findings"`
	}
	if err := json.Unmarshal([]byte(content[start:end+1]), &out); err != nil {
		return nil, fmt.Errorf("organizer JSON: %w", err)
	}
	byLabel := map[string]organizeImage{}
	for _, img := range images {
		byLabel[img.label] = img
	}
	findings := []PublishFinding{}
	for _, f := range out.Findings {
		text := strings.TrimSpace(f.Text)
		if text == "" {
			continue
		}
		finding := PublishFinding{Text: text, Source: json.RawMessage(`{}`)}
		if img, ok := byLabel[strings.TrimSpace(f.Image)]; ok {
			if file, ok := files[img.file]; ok {
				finding.ImageKey, finding.ImageType = file.Key, file.ContentType
			}
			finding.Source, _ = json.Marshal(img.source)
		}
		findings = append(findings, finding)
	}
	return findings, nil
}

// sendFindingsToAI: when the report mode is "hand straight to the AI", the organized points of tester report n (round n for an AI tester) become one report sent into the box as a message to the AI
// (the same path as a person pressing "hand to AI"). One message per point: that screen and that sentence, attributed to the tester. The report id is derived from the tester and report number, so a resend never delivers twice.
// from is the sender of a real tester's report; AI testers have none.
func (s *Service) sendFindingsToAI(ctx context.Context, p *Publish, t *PublishTester, n int, from *ReportSender, mine []PublishFinding) error {
	b, err := s.store.Get(ctx, p.BoxID)
	if err != nil {
		return err
	}
	if len(mine) == 0 {
		return nil
	}
	report := HumanReport{ID: fmt.Sprintf("tester-%s-%d", t.ID, n+1), From: from, Notes: []json.RawMessage{}, Recordings: []json.RawMessage{}, Files: map[string]ReportFile{}}
	var images []MessageImage
	for i, f := range mine {
		note := map[string]any{"id": f.ID, "text": f.Text, "source": map[string]any{"kind": "attachment", "label": t.Name}}
		if f.ImageKey != "" {
			name := fmt.Sprintf("finding_%d", i)
			report.Files[name] = ReportFile{Key: f.ImageKey, ContentType: f.ImageType}
			note["image"] = name
			if len(images) < 4 {
				images = append(images, MessageImage{Key: f.ImageKey, ContentType: f.ImageType})
			}
		}
		raw, _ := json.Marshal(note)
		report.Notes = append(report.Notes, raw)
	}
	_, inserted, summary, err := s.commitReport(ctx, reportTarget{tenantID: p.TenantID, box: b}, &report, images, 0)
	if err != nil {
		return err
	}
	if inserted {
		s.recordNow(ctx, b, eventFields{Kind: EventSay, Summary: summary, Actor: ActorHuman})
		log.Printf("[publish] handed to AI box=%s tester=%s report=%s", b.ID, t.ID, report.ID)
	}
	return nil
}

package boxes

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/lib/pq"

	"github.com/parallel-preview/parallelpreview/drafts"
	"github.com/parallel-preview/parallelpreview/server/lang"
)

// designs.go: screen drafts (designs).
//
// The order of work is a draft first, then building in a box and the review: a new or changed screen is drawn as a draft, which shows in the AI's conversation and in the app at once.
// The AI calls sandbox_draft with JSON only (each phone's screen is a piece of HTML); drafts/render.py checks it and draws the hand-drawn phones as a PNG
// (with each phone's place in the picture, so the app can page through them one by one). It is stored in artifacts and recorded as a version,
// and the tool result carries the picture straight back into the AI's conversation. The app's Ready for you lists designs not final yet, and each design has its own page (/design/<id>).
//
// A design belongs to the account and the AI conversation that draws it, not to a box:
// the same topic in the same account is one design (designs, dsg_…), and each drawing is its next version (design_versions, dsn_…,
// with the agent that drew it). No box is needed to draw, make the next version or take feedback, and designs stay when a box stops or its pictures are cleared. A box is only an optional link:
// recorded when the tool was given a box id (the last one given), and a linked design also shows on that box's page under Draft.
//
// Reports the person sends in the app by circling, talking or typing on a version (POST /v1/designs/:id/reports) carry that version's id in report.reviewId:
// they go into box_messages (without a box), and the adapter binds feedback_review_bindings by the same id, so like a hand-over they wake the conversation that drew the version
// or come along in its next tool answer. Once the AI has changed it, calling again with the same topic makes the next version.
//
// A design stays under Ready for you until it is final (designs_manage.go):
// the person switches it with one tap on the design's page, the AI with sandbox_design_final; a hand-over makes that work's designs final; drawing a new version makes it not final again.
//
// Whoever has the link can see the design's page, so it can be passed on: GET /v1/designs/:id needs no sign-in; the dsg_ id (80 random bits)
// is itself the permission, like /v1/files/:token. Only the account that drew it is owner: it sees the linked box and can circle and report; others see only the design.

const (
	// DesignDraft is the kind of a design (designs.kind): there are only drafts.
	DesignDraft = "draft"

	// DesignIDPrefix starts the id of a design's version; a report whose reviewId starts with it is about a design, not a hand-over.
	DesignIDPrefix = "dsn_"
	// DesignSeriesPrefix starts the id of a design (all versions of one topic); the app's page for it is /design/<id>.
	DesignSeriesPrefix = "dsg_"

	// Each phone of a draft is a piece of HTML (render.py takes up to 30,000 characters a screen and 6 phones a picture), and the number of pictures has no limit, so one draft holds a whole flow.
	// The spec has been through json.Marshal, which turns
	// each < and > of the HTML into 6 characters, so 4 MiB holds about a hundred screens; render.py's MAX_INPUT_BYTES is 5 MiB to match.
	designSpecMax  = 4 << 20
	designTopicMax = 80
	designNoteMax  = 300
	// designsListCap is how many designs GET /v1/designs lists at most (the latest version of each).
	designsListCap = 200
	// designOpenFor is how long a design not final stays under Ready for you, counted from when its latest version was drawn. After that it leaves the list (its page and the box's page still show it)
	// and comes back when the AI draws the next version: when nobody reported on it and no version followed, the work has moved on, and keeping it would only pile up.
	designOpenFor = 3 * 24 * time.Hour
)

// Design is one version (ID) of a design (DesignID).
type Design struct {
	ID       string
	DesignID string
	TenantID string
	// BoxID is the box the design is linked to, empty when none
	BoxID     string
	AgentID   string
	Kind      string
	Topic     string
	Version   int
	Note      string
	Spec      json.RawMessage
	Images    []DesignImage
	CreatedAt time.Time
	// only with a linked box
	BoxName   string
	BoxStatus string
	// Project is the linked box's product (project.go): drafts are grouped with the box they belong to. Empty without a linked box, or when the box does not say
	Project string
	// SeenVersion is the latest version the account has seen in the app (designs_manage.go)
	SeenVersion int
	// Final: the design is final (designs_manage.go); always false for a version just drawn
	Final bool
}

// DesignImage is one picture drawn (stored in designs.images).
type DesignImage struct {
	Key    string `json:"key"`
	Width  int    `json:"width"`
	Height int    `json:"height"`
	// Phones, for drafts: where each phone is on this picture (its frame and the column of notes below it), in pixels, left to right.
	// The app pages through them one by one (tap the right half for the next, the left for the previous). The oldest drafts have none.
	Phones []drafts.Rect `json:"phones,omitempty"`
}

// DesignView is a version of a design as the app and the AI see it: id is this version, designId the design; boxId, boxName and boxStatus only with a linked box.
type DesignView struct {
	ID        string            `json:"id"`
	DesignID  string            `json:"designId"`
	BoxID     string            `json:"boxId,omitempty"`
	Kind      string            `json:"kind"`
	Topic     string            `json:"topic"`
	Version   int               `json:"version"`
	Note      string            `json:"note"`
	CreatedAt string            `json:"createdAt"`
	Images    []DesignImageView `json:"images"`
	BoxName   string            `json:"boxName,omitempty"`
	BoxStatus string            `json:"boxStatus,omitempty"`
	// Project is the linked box's product: the app's Ready for you puts drafts and boxes of the same product together
	Project string `json:"project,omitempty"`
	// Unseen: the account has not seen this version in the app yet (its number is above seen_version), so the app shows a red dot (designs_manage.go)
	Unseen bool `json:"unseen,omitempty"`
	// Final: the design is final, and the app's Ready for you does not list it (designs_manage.go)
	Final bool `json:"final,omitempty"`
}

type DesignImageView struct {
	URL    string        `json:"url"`
	Width  int           `json:"width"`
	Height int           `json:"height"`
	Phones []drafts.Rect `json:"phones,omitempty"`
}

// DesignRenderer draws a screen draft as PNGs; a mistake in the draft itself comes back as *drafts.InputError.
type DesignRenderer interface {
	Render(ctx context.Context, input []byte) (*drafts.Rendered, error)
}

// SetDesignRenderer replaces drafts/render.py (tests).
func (s *Service) SetDesignRenderer(r DesignRenderer) { s.designRenderer = r }

// DesignInput is a draft as the AI sends it.
type DesignInput struct {
	Topic string
	Note  string
	Spec  json.RawMessage
}

// CreateDesign draws a version of a draft and stores it: the next version of this account's design with that topic, whichever box it came from, if any.
// b is the optional linked box (when the tool was given an id): it becomes the design's box, and while it lives the call counts as using it, like any other tool, and goes on its timeline;
// a stopped box is linked all the same and does not stop the drawing. It returns the version and what the renderer gave: the pictures (for the tool result to bring into the AI's conversation) and its notes.
func (s *Service) CreateDesign(ctx context.Context, tenantID string, b *Box, in DesignInput) (*Design, *drafts.Rendered, error) {
	in.Topic = strings.TrimSpace(in.Topic)
	in.Note = strings.TrimSpace(in.Note)
	switch {
	case in.Topic == "":
		return nil, nil, userErr(http.StatusBadRequest, "topic is required: a short name for this design, the same one for every version (\"Box page redesign\")")
	case utf8.RuneCountInString(in.Topic) > designTopicMax:
		return nil, nil, userErr(http.StatusBadRequest, "topic is at most %d characters", designTopicMax)
	case utf8.RuneCountInString(in.Note) > designNoteMax:
		return nil, nil, userErr(http.StatusBadRequest, "note is at most %d characters", designNoteMax)
	case len(in.Spec) == 0 || !json.Valid(in.Spec) || bytes.TrimSpace(in.Spec)[0] != '{':
		return nil, nil, userErr(http.StatusBadRequest, "spec must be a JSON object")
	case len(in.Spec) > designSpecMax:
		return nil, nil, userErr(http.StatusBadRequest, "spec is at most %d KB", designSpecMax>>10)
	}
	if tenantID == "" || (b != nil && b.TenantID != tenantID) {
		return nil, nil, ErrNotFound
	}
	boxID := ""
	if b != nil {
		boxID = b.ID
	}
	ctx = context.WithoutCancel(ctx)
	// The words fixed on the picture (the legend, the "as is" stamp, the overflow warning) follow the language of what the AI wrote on it; the account's language is for when that does not tell
	lang, _ := s.TenantLanguage(ctx, tenantID)
	if _, ok := draftName[lang]; !ok {
		lang = "zh-Hant"
	}
	for attempt := 0; attempt < 3; attempt++ {
		version, err := s.store.nextDesignVersion(ctx, tenantID, in.Topic)
		if err != nil {
			return nil, nil, err
		}
		input, _ := json.Marshal(map[string]any{"topic": in.Topic, "version": version, "note": in.Note, "lang": lang, "spec": in.Spec})
		rendered, err := s.designRenderer.Render(ctx, input)
		var mistake *drafts.InputError
		if errors.As(err, &mistake) {
			return nil, nil, userErr(http.StatusBadRequest, "%s", mistake.Message)
		}
		if err != nil {
			return nil, nil, err
		}
		if len(rendered.Images) == 0 {
			return nil, nil, fmt.Errorf("render produced %d images", len(rendered.Images))
		}
		d := &Design{ID: DesignIDPrefix + NewID(), TenantID: tenantID, BoxID: boxID, AgentID: ConversationIDFrom(ctx), Kind: DesignDraft, Topic: in.Topic,
			Version: version, Note: in.Note, Spec: in.Spec}
		for i, img := range rendered.Images {
			key := DesignImageKey(tenantID, fmt.Sprintf("%s-%d.png", d.ID, i+1))
			if s.artifacts != nil {
				if err := s.artifacts.Put(ctx, key, "image/png", img.Data); err != nil {
					return nil, nil, err
				}
			}
			d.Images = append(d.Images, DesignImage{Key: key, Width: img.Width, Height: img.Height, Phones: img.Phones})
		}
		err = s.store.insertDesign(ctx, d)
		if errors.Is(err, errDesignVersionTaken) {
			// another version of the same topic was stored first: draw again with the next number
			s.deleteDesignImages(ctx, d)
			continue
		}
		if err != nil {
			s.deleteDesignImages(ctx, d)
			return nil, nil, err
		}
		if b != nil && Active(b.Status) {
			if err := s.store.Touch(ctx, b.ID); err != nil {
				log.Printf("[designs] touch %s: %v", b.ID, err)
			}
			s.recordNow(ctx, b, eventFields{Kind: EventSay, Summary: designEventSummary(lang, d)})
		}
		return d, rendered, nil
	}
	return nil, nil, userErr(http.StatusConflict, "another version of %q was saved at the same time; call again", in.Topic)
}

func (s *Service) deleteDesignImages(ctx context.Context, d *Design) {
	if s.artifacts == nil {
		return
	}
	for _, img := range d.Images {
		_ = s.artifacts.Delete(ctx, img.Key)
	}
}

// draftName is "draft" in each language (the same as the tab in the app).
var draftName = map[string]string{
	"zh-Hant": "草稿",
	"ja":      "ラフ",
	"en":      "Draft",
	"ko":      "시안",
	"vi":      "Bản phác thảo",
}

func draftLabel(lang string) string {
	if name, ok := draftName[lang]; ok {
		return name
	}
	return draftName["en"]
}

// designEventSummary is the step on the box's timeline: Draft "Box page redesign" v3, in the account's language.
// Chinese and Japanese quotation marks bring their own space, so none is added; English has straight quotes; the others take lang.Quote's marks with a space on each side.
func designEventSummary(language string, d *Design) string {
	label := draftLabel(language)
	switch language {
	case lang.En:
		return fmt.Sprintf("%s \"%s\" v%d", label, d.Topic, d.Version)
	case lang.ZhHant, lang.Ja:
		return fmt.Sprintf("%s%sv%d", label, lang.Quote(language, d.Topic), d.Version)
	}
	return fmt.Sprintf("%s %s v%d", label, lang.Quote(language, d.Topic), d.Version)
}

// DesignView turns a version into what people see: pictures become presigned URLs.
func (s *Service) DesignView(ctx context.Context, d *Design) DesignView {
	v := DesignView{ID: d.ID, DesignID: d.DesignID, BoxID: d.BoxID, Kind: d.Kind, Topic: d.Topic, Version: d.Version, Note: d.Note,
		CreatedAt: d.CreatedAt.UTC().Format(time.RFC3339), Images: []DesignImageView{}, BoxName: d.BoxName, BoxStatus: d.BoxStatus, Project: d.Project,
		Unseen: d.Version > d.SeenVersion, Final: d.Final}
	for _, img := range d.Images {
		url := ""
		if s.artifacts != nil {
			var err error
			if url, err = s.artifacts.PresignGetStable(ctx, img.Key, presignGetTTL); err != nil {
				log.Printf("[designs] sign %s: %v", img.Key, err)
				continue
			}
		}
		v.Images = append(v.Images, DesignImageView{URL: url, Width: img.Width, Height: img.Height, Phones: img.Phones})
	}
	return v
}

// DesignPageURL is this design's page in the app.
func (s *Service) DesignPageURL(designID string) string { return s.appURL + "/design/" + designID }

// DesignImageKey is where a design's picture lives in artifacts: under the account (counted in its storage, deleted with it), not under any box, so clearing a box's pictures leaves it.
func DesignImageKey(tenantID, name string) string {
	name = strings.NewReplacer("/", "_", "\\", "_", " ", "_").Replace(name)
	return fmt.Sprintf("%sdesigns/%s-%s", TenantPrefix(tenantID), time.Now().UTC().Format("20060102T150405"), name)
}

// DesignSummary is what a card in the list needs: how many drafts (topics, by kind: {"draft": n}) and which step the AI sent last (draft, or review for a hand-over).
type DesignSummary struct {
	Counts map[string]int
	Stage  string
}

// designCols are the columns of a version with its design and linked box (the three tables in designFrom).
const designCols = `v.id, v.design_id, v.tenant_id, COALESCE(d.box_id, ''), v.agent_id, d.kind, d.topic, v.version, v.note, v.spec, v.images, v.created_at,
	COALESCE(b.name, ''), COALESCE(b.status, ''), COALESCE(b.project, ''), d.seen_version, d.final_version >= d.latest_version`

const designFrom = ` FROM design_versions v JOIN designs d ON d.id = v.design_id LEFT JOIN boxes b ON b.id = d.box_id`

func scanDesign(scan func(...any) error) (*Design, error) {
	d := &Design{}
	var spec, images []byte
	if err := scan(&d.ID, &d.DesignID, &d.TenantID, &d.BoxID, &d.AgentID, &d.Kind, &d.Topic, &d.Version, &d.Note, &spec, &images, &d.CreatedAt,
		&d.BoxName, &d.BoxStatus, &d.Project, &d.SeenVersion, &d.Final); err != nil {
		return nil, err
	}
	d.Spec = spec
	if err := json.Unmarshal(images, &d.Images); err != nil {
		return nil, err
	}
	return d, nil
}

func (s *Store) queryDesigns(ctx context.Context, query string, args ...any) ([]*Design, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Design
	for rows.Next() {
		d, err := scanDesign(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// errDesignVersionTaken: another version of the same design was stored under this number first (two conversations drawing the same topic at once).
var errDesignVersionTaken = errors.New("design version taken")

func (s *Store) nextDesignVersion(ctx context.Context, tenantID, topic string) (int, error) {
	var v int
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE((SELECT latest_version FROM designs WHERE tenant_id = $1 AND kind = $2 AND topic = $3), 0) + 1`,
		tenantID, DesignDraft, topic).Scan(&v)
	return v, err
}

// insertDesign stores a version in one transaction: the first one creates the design too; later ones lock the design, check that the number follows, and update the latest number and time,
// linking the box when one is given (without one, the link stays). It fills in d.DesignID, d.BoxID (the existing link when none is given) and d.CreatedAt.
func (s *Store) insertDesign(ctx context.Context, d *Design) error {
	images, err := json.Marshal(d.Images)
	if err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var latest int
	var boxID string
	err = tx.QueryRowContext(ctx, `SELECT id, latest_version, COALESCE(box_id, '') FROM designs
		WHERE tenant_id = $1 AND kind = $2 AND topic = $3 FOR UPDATE`, d.TenantID, d.Kind, d.Topic).Scan(&d.DesignID, &latest, &boxID)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		if d.Version != 1 {
			return errDesignVersionTaken
		}
		d.DesignID = DesignSeriesPrefix + NewID()
		res, err := tx.ExecContext(ctx, `INSERT INTO designs (id, tenant_id, kind, topic, box_id, latest_version)
			VALUES ($1, $2, $3, $4, NULLIF($5, ''), 1) ON CONFLICT (tenant_id, kind, topic) DO NOTHING`, d.DesignID, d.TenantID, d.Kind, d.Topic, d.BoxID)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return errDesignVersionTaken
		}
	case err != nil:
		return err
	case latest+1 != d.Version:
		return errDesignVersionTaken
	}
	if err := tx.QueryRowContext(ctx, `INSERT INTO design_versions (id, design_id, tenant_id, agent_id, version, note, spec, images)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8) RETURNING created_at`,
		d.ID, d.DesignID, d.TenantID, d.AgentID, d.Version, d.Note, []byte(d.Spec), images).Scan(&d.CreatedAt); err != nil {
		return err
	}
	if d.BoxID == "" {
		d.BoxID = boxID
	}
	if _, err := tx.ExecContext(ctx, `UPDATE designs SET latest_version = $2, updated_at = $3, box_id = NULLIF($4, '') WHERE id = $1`,
		d.DesignID, d.Version, d.CreatedAt, d.BoxID); err != nil {
		return err
	}
	return tx.Commit()
}

// BoxDesigns are all versions of the designs linked to this box, newest first (the Draft tab on the box's page).
func (s *Store) BoxDesigns(ctx context.Context, tenantID, boxID string) ([]*Design, error) {
	return s.queryDesigns(ctx, `SELECT `+designCols+designFrom+` WHERE d.tenant_id = $1 AND d.box_id = $2
		ORDER BY v.created_at DESC, v.version DESC LIMIT 500`, tenantID, boxID)
}

// DesignVersions are all versions of a design, newest first (the design's page in the app); it does not look at the account (the link is enough), and returns ErrNotFound when there is no such design.
func (s *Store) DesignVersions(ctx context.Context, designID string) ([]*Design, error) {
	list, err := s.queryDesigns(ctx, `SELECT `+designCols+designFrom+` WHERE d.id = $1
		ORDER BY v.version DESC LIMIT 500`, designID)
	if err == nil && len(list) == 0 {
		return nil, ErrNotFound
	}
	return list, err
}

// LatestDesigns is the latest version of every design in the account, most recently drawn first; designs of stopped boxes are listed too. openOnly keeps those waiting for the person (the app's Ready for you):
// not final, the person has not reported on the latest version, and it was drawn within designOpenFor. Once reported it is the AI's turn, and it leaves the list like a reported hand-over,
// until the AI draws the next version.
func (s *Store) LatestDesigns(ctx context.Context, tenantID string, openOnly bool) ([]*Design, error) {
	return s.queryDesigns(ctx, `SELECT `+designCols+designFrom+` WHERE d.tenant_id = $1 AND v.version = d.latest_version
		AND (NOT $3 OR (d.final_version < d.latest_version AND d.updated_at > $4 AND NOT EXISTS (SELECT 1 FROM box_messages m
			WHERE m.tenant_id = d.tenant_id AND m.design_id = d.id AND m.report_id IS NOT NULL AND m.sender = 'human'
				AND m.report->>'reviewId' = v.id)))
		ORDER BY d.updated_at DESC LIMIT $2`, tenantID, designsListCap, openOnly, time.Now().Add(-designOpenFor))
}

// designTenant is the account a design belongs to (a report's receipt carries only the design id).
func (s *Store) designTenant(ctx context.Context, designID string) (string, error) {
	var tenantID string
	err := s.db.QueryRowContext(ctx, `SELECT tenant_id FROM designs WHERE id = $1`, designID).Scan(&tenantID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	return tenantID, err
}

// DesignSummaries counts the designs linked to a batch of boxes and tells which step each is at (the list is read again every few seconds, so not one query per box).
// The step is what the AI sent last; a hand-over (sandbox_review) last means review. Boxes without linked designs are left out:
// the step shows only on cards of boxes that used the design tools.
func (s *Store) DesignSummaries(ctx context.Context, boxIDs []string) (map[string]*DesignSummary, error) {
	out := map[string]*DesignSummary{}
	if len(boxIDs) == 0 {
		return out, nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT box_id, kind, COUNT(*), MAX(updated_at) FROM designs
		WHERE box_id = ANY($1) GROUP BY box_id, kind`, pq.Array(boxIDs))
	if err != nil {
		return nil, err
	}
	latest := map[string]time.Time{}
	for rows.Next() {
		var boxID, kind string
		var n int
		var at time.Time
		if err := rows.Scan(&boxID, &kind, &n, &at); err != nil {
			rows.Close()
			return nil, err
		}
		sum := out[boxID]
		if sum == nil {
			sum = &DesignSummary{Counts: map[string]int{}}
			out[boxID] = sum
		}
		sum.Counts[kind] = n
		if at.After(latest[boxID]) {
			latest[boxID], sum.Stage = at, kind
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return out, nil
	}
	ids := make([]string, 0, len(out))
	for id := range out {
		ids = append(ids, id)
	}
	rows, err = s.db.QueryContext(ctx, `SELECT box_id, MAX(created_at) FROM reviews WHERE box_id = ANY($1) GROUP BY box_id`, pq.Array(ids))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var boxID string
		var at time.Time
		if err := rows.Scan(&boxID, &at); err != nil {
			return nil, err
		}
		if at.After(latest[boxID]) {
			out[boxID].Stage = "review"
		}
	}
	return out, rows.Err()
}

// designRef is the version a report points to.
type designRef struct {
	Kind, Topic string
	Version     int
}

// designForReport checks, inside the report's transaction (with the design locked), that the version in reviewId belongs to this design.
func designForReport(ctx context.Context, tx *sql.Tx, tenantID, designID, versionID string) (*designRef, error) {
	ref := &designRef{}
	err := tx.QueryRowContext(ctx, `SELECT d.kind, d.topic, v.version FROM designs d JOIN design_versions v ON v.design_id = d.id
		WHERE d.tenant_id = $1 AND d.id = $2 AND v.id = $3`, tenantID, designID, versionID).Scan(&ref.Kind, &ref.Topic, &ref.Version)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, userErr(http.StatusConflict, "that version is not part of this design; keep your draft and reopen the design")
	}
	return ref, err
}

// feedbackText is the line a design report gives the AI: which design, which version, and how to hand over the next one.
func (r *designRef) feedbackText(summary string) string {
	return fmt.Sprintf("Feedback on %s %q v%d: %s. Read the attached report (annotated images, voice transcript, text written on the image in notes[].labels). "+
		"Change it as asked, then call sandbox_%s again with the same topic for the next version.", r.Kind, r.Topic, r.Version, summary, r.Kind)
}

func (a *REST) designViews(c *gin.Context, list []*Design) {
	out := make([]DesignView, 0, len(list))
	for _, d := range list {
		out = append(out, a.svc.DesignView(c.Request.Context(), d))
	}
	c.JSON(http.StatusOK, gin.H{"designs": out})
}

// boxDesigns: GET /v1/boxes/:id/designs, all versions of the designs linked to this box, newest first.
func (a *REST) boxDesigns(c *gin.Context) {
	b := a.ownedBox(c)
	if b == nil {
		return
	}
	list, err := a.svc.store.BoxDesigns(c.Request.Context(), b.TenantID, b.ID)
	if err != nil {
		WriteError(c, err)
		return
	}
	a.designViews(c, list)
}

// designVersions: GET /v1/designs/:id, the design's page in the app: all its versions, newest first, no sign-in needed.
// owner means the caller is signed in and is the account that drew it: only they can circle and report in the app. Others (another account, or not signed in) do not see the linked box,
// nor the red dot and whether it is final (those are the owner's).
// A sign-in that does not check out (expired, or the account service cannot be reached for a moment) counts as not signed in and still sees the design.
func (a *REST) designVersions(c *gin.Context) {
	ctx := c.Request.Context()
	list, err := a.svc.store.DesignVersions(ctx, c.Param("id"))
	if err != nil {
		WriteError(c, err)
		return
	}
	owner := false
	if BearerToken(c.Request) != "" {
		if p, err := a.auth.Authenticate(c.Request); err == nil && p.TenantID == list[0].TenantID {
			owner = true
		}
	}
	out := make([]DesignView, 0, len(list))
	for _, d := range list {
		v := a.svc.DesignView(ctx, d)
		if !owner {
			v.BoxID, v.BoxName, v.BoxStatus, v.Project, v.Unseen, v.Final = "", "", "", "", false, false
		}
		out = append(out, v)
	}
	c.JSON(http.StatusOK, gin.H{"designs": out, "owner": owner})
}

// latestDesigns: GET /v1/designs, the latest version of each; ?status=open only those waiting for the person: not final, and not reported on yet (the app's Ready for you reads it every 5 seconds, without the long list of final ones).
func (a *REST) latestDesigns(c *gin.Context) {
	list, err := a.svc.store.LatestDesigns(c.Request.Context(), principal(c).TenantID, c.Query("status") == "open")
	if err != nil {
		WriteError(c, err)
		return
	}
	a.designViews(c, list)
}

package boxes

import (
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
)

// rest.go — the contract's REST: /v1/boxes, /v1/boxes/{id}/screencast, /v1/boxes/{id}/input,
// /v1/takeovers, /v1/takeovers/{id}/return, /v1/secrets, /v1/versions, /v1/build-cache, /v1/box-access (box URL IP allowlist, box_access.go),
// /v1/replay-renders (rrweb recordings to mp4, replay_renders.go). Identity is decided by the Authenticator (an API key, or an app session).

type REST struct {
	svc   *Service
	auth  Authenticator
	relay *Relay
	// completer is the model endpoint for POST /v1/ai/complete (AI cleanup of voice input), ai_complete.go
	completer *Completer
}

func NewREST(svc *Service, auth Authenticator, relay *Relay) *REST {
	return &REST{svc: svc, auth: auth, relay: relay}
}

func (a *REST) Register(r gin.IRouter) {
	// Unsubscribe link for hand-over reminder mails: no sign-in; the token can only turn off that one account's reminders (review_mail.go)
	r.GET("/review-email/off", a.reviewMailOff)
	r.POST("/review-email/off", a.reviewMailOff)
	// Feedback card embedded in the AI conversation: no sign-in; the token can only see this round's status and paste feedback back into the conversation (feedback_card.go)
	r.GET("/v1/feedback-card", a.feedbackCardState)
	r.POST("/v1/feedback-card/claim", a.feedbackCardClaim)
	r.POST("/v1/feedback-card/sent", a.feedbackCardSent)
	v1 := r.Group("/v1", a.requireTenant)
	v1.GET("/boxes", a.listBoxes)
	v1.POST("/boxes", a.startBox)
	v1.GET("/boxes/:id", a.getBox)
	v1.GET("/boxes/:id/review-access", a.reviewAccessInfo)
	v1.GET("/boxes/:id/events", a.boxEvents)
	v1.GET("/boxes/:id/media", a.boxMedia)
	v1.DELETE("/boxes/:id/media", a.deleteBoxMedia)
	v1.DELETE("/boxes/:id/events", a.deleteBoxEvents)
	v1.GET("/boxes/:id/running", a.boxRunning)
	v1.POST("/boxes/:id/exec", a.execBox)
	v1.GET("/boxes/:id/messages", a.boxMessages)
	v1.POST("/boxes/:id/messages", a.sendBoxMessage)
	v1.POST("/boxes/:id/reports", a.reviewReport, a.sendReport)
	v1.GET("/boxes/:id/designs", a.boxDesigns)
	v1.GET("/designs", a.latestDesigns)
	v1.DELETE("/designs/:id", a.deleteDesign)
	v1.POST("/designs/:id/seen", a.markDesignSeen)
	v1.POST("/designs/:id/final", a.setDesignFinal)
	v1.GET("/designs/:id/reports/:reportId/receipt", a.getDesignReportReceipt)
	v1.GET("/boxes/:id/reports/:reportId/receipt", a.getReportReceipt)
	v1.POST("/feedback-consumers", a.bindFeedbackConsumer)
	v1.POST("/feedback-consumers/claim", a.claimFeedbackBatch)
	v1.POST("/feedback-consumers/:consumerId/claim", a.claimFeedback)
	v1.POST("/feedback-consumers/:consumerId/ack", a.ackFeedback)
	v1.POST("/feedback-consumers/:consumerId/closed", a.ackFeedbackClosed)
	v1.POST("/boxes/:id/view-token", a.viewToken)
	v1.POST("/transcription/token", a.transcriptionToken)
	v1.POST("/ai/complete", a.aiComplete)
	v1.POST("/boxes/:id/takeover", a.startTakeover)
	v1.POST("/boxes/:id/review/done", a.finishReview)
	v1.PUT("/boxes/:id/orientation", a.setOrientation)
	v1.PUT("/boxes/:id/resident", a.setResident)
	v1.POST("/boxes/:id/wake", a.wakeBox)
	v1.POST("/boxes/:id/wake-ahead", a.wakeAheadBox)
	v1.POST("/reviews/wake", a.startReviewWake)
	v1.GET("/reviews/wake", a.reviewWakeStatus)
	v1.POST("/reviews/wake/stop", a.stopReviewWake)
	v1.DELETE("/boxes/:id", a.stopBox)
	v1.POST("/boxes/:id/sync", a.syncBox)
	v1.Any("/boxes/:id/ports/:port/*path", a.portProxy)
	v1.POST("/agents/heartbeat", a.agentHeartbeats)
	v1.POST("/agents/:id/heartbeat", a.agentHeartbeat)
	v1.POST("/agents/:id/leave", a.agentLeave)
	v1.GET("/secrets", a.listSecrets)
	v1.PUT("/secrets/:name", a.putSecret)
	v1.DELETE("/secrets/:name", a.deleteSecret)
	v1.GET("/versions", a.listVersions)
	v1.POST("/versions", a.publishVersion)
	v1.DELETE("/versions/:id", a.deleteVersion)
	v1.DELETE("/build-cache", a.clearBuildCache)
	v1.POST("/replay-renders", a.startReplayRender)
	v1.GET("/replay-renders/:id", a.getReplayRender)
	v1.PUT("/push-devices", a.putPushDevice)
	v1.GET("/box-access", a.getBoxAccess)
	v1.PUT("/box-access", a.putBoxAccess)
	v1.POST("/push-devices/unregister", a.unregisterPushDevice)
	a.registerPersist(v1)
	a.registerPublish(v1)
	a.registerTwin(v1)

	// Short download links handed to the agent: the URL itself is the permission (file_link.go), so no identity.
	r.GET("/v1/files/:token", a.fileLink)
	// A design page can be viewed and commented on with just the link: the dsg_ id itself is the permission, so no identity; sign-in only tells whether it is the drawing account (designs.go),
	// and reports are filed under that account, or as a guest without one (report_sender.go).
	r.GET("/v1/designs/:id", a.designVersions)
	r.GET("/v1/designs/:id/messages", a.designMessages)
	r.POST("/v1/designs/:id/reports", a.sendDesignReport)
	r.POST("/v1/designs/:id/transcription/token", a.designTranscriptionToken)
	// The takeover relay does its own identity: a takeover token (?t=) or a tenant identity both work.
	r.GET("/v1/boxes/:id/screencast", a.relay.Screencast)
	// Speech-to-text: carries the ?t= obtained from POST /v1/transcription/token.
	r.GET("/v1/transcription", a.relay.Transcription)
	r.GET("/v1/boxes/:id/input", a.relay.Input)
	r.POST("/v1/boxes/:id/input", a.relay.Input)
	// The pending-takeover list can upgrade to a WebSocket (the first message authenticates); returning also accepts a takeover token besides a tenant identity.
	r.GET("/v1/takeovers", a.takeovers)
	r.POST("/v1/takeovers/:id/return", a.returnTakeover)
}

func (a *REST) requireTenant(c *gin.Context) {
	if token := BearerToken(c.Request); strings.HasPrefix(token, reportReceiptTokenVersion+".") {
		if !a.authenticateReportReceipt(c, token) {
			c.Abort()
			return
		}
		c.Next()
		return
	}
	if token := BearerToken(c.Request); guestLinkToken(token) {
		if !a.authenticateReview(c, token) {
			c.Abort()
			return
		}
		c.Next()
		return
	}
	if _, ok := a.authenticate(c); !ok {
		c.Abort()
		return
	}
	c.Next()
}

// authenticate verifies the tenant identity and puts it in the context; on failure the response is already written and it returns false.
func (a *REST) authenticate(c *gin.Context) (Principal, bool) {
	return authenticateTenant(c, a.auth)
}

// TenantMiddleware is the tenant check shared by /v1 routes of other packages (environments, connections), the same one as /v1/boxes.
func TenantMiddleware(auth Authenticator) gin.HandlerFunc {
	return func(c *gin.Context) {
		if _, ok := authenticateTenant(c, auth); !ok {
			c.Abort()
			return
		}
		c.Next()
	}
}

// PrincipalOf returns the tenant identity TenantMiddleware put in the context.
func PrincipalOf(c *gin.Context) Principal { return principal(c) }

func authenticateTenant(c *gin.Context, auth Authenticator) (Principal, bool) {
	p, err := auth.Authenticate(c.Request)
	if errors.Is(err, ErrUnauthorized) {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return Principal{}, false
	}
	if err != nil {
		WriteAuthUnavailable(c.Writer, c.Request, err)
		return Principal{}, false
	}
	ctx := WithPrincipal(c.Request.Context(), p)
	// The agent id the adapter sends: who touched the box (Touch) and who opened it (Start) both rely on it.
	ctx = WithAgentID(ctx, CleanAgentID(c.GetHeader(AgentHeader)))
	c.Request = c.Request.WithContext(ctx)
	return p, true
}

func principal(c *gin.Context) Principal {
	p, _ := PrincipalFromContext(c.Request.Context())
	return p
}

// WriteError maps service errors to HTTP status: UserError uses its status, InterruptedError 409, ErrNotFound 404, anything else 500.
func WriteError(c *gin.Context, err error) {
	var ue *UserError
	var ie *InterruptedError
	switch {
	case errors.As(err, &ue):
		c.JSON(ue.Status, gin.H{"error": ue.Msg})
	case errors.As(err, &ie):
		c.JSON(http.StatusConflict, gin.H{"error": ie.Error(), "interrupted": true, "reason": ie.Reason, "box": ie.BoxID})
	case errors.Is(err, ErrNotFound):
		c.JSON(http.StatusNotFound, gin.H{"error": "not found"})
	default:
		log.Printf("[rest] %s %s: %v", c.Request.Method, c.Request.URL.Path, err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "internal error"})
	}
}

func (a *REST) ownedBox(c *gin.Context) *Box {
	if g, guest := reviewGuest(c.Request.Context()); guest {
		b, _, err := a.svc.AuthorizeReviewAccessToken(c.Request.Context(), c.Param("id"), g.token)
		if err != nil {
			WriteError(c, err)
			return nil
		}
		return b
	}
	b, err := a.svc.store.GetOwned(c.Request.Context(), principal(c).TenantID, c.Param("id"))
	if err != nil {
		WriteError(c, err)
		return nil
	}
	return b
}

type boxSummary struct {
	Orientation  string        `json:"orientation"`
	ID           string        `json:"id"`
	Name         string        `json:"name,omitempty"`
	ClientName   string        `json:"clientName,omitempty"`
	OriginURL    string        `json:"originUrl,omitempty"` // address of the AI side that opened the box (the AI client's deep link to its session); the app's "back to the conversation" opens it; hidden from people who came in with a share link
	Status       string        `json:"status"`
	StatusReason string        `json:"statusReason,omitempty"`
	StartedFrom  string        `json:"startedFrom,omitempty"`
	Lifecycle    string        `json:"lifecycle"`
	SceneURL     string        `json:"sceneUrl"`
	WebURL       string        `json:"webUrl,omitempty"`
	TakeoverURL  string        `json:"takeoverUrl"`
	Services     []ServiceView `json:"services"`
	Size         Size          `json:"size"`
	VCPUs        int           `json:"vcpus"`
	MemoryGB     int           `json:"memoryGb"`
	Toolchains   []string      `json:"toolchains,omitempty"`
	CreatedAt    string        `json:"createdAt"`
	ReadyAt      string        `json:"readyAt,omitempty"`
	LastUsedAt   string        `json:"lastUsedAt,omitempty"`
	TerminatedAt string        `json:"terminatedAt,omitempty"`
	// EndedAt is when an ended box (terminated, interrupted) ended; only all=1 returns such boxes;
	// the app uses it to list boxes stopped within 7 days (their screenshots /v1/boxes/{id}/media are kept 30 days, recordings 7 days).
	EndedAt   string    `json:"endedAt,omitempty"`
	LastEvent *BoxEvent `json:"lastEvent,omitempty"`
	Repos     []string  `json:"repos,omitempty"`
	// PosterURL is the last frame kept before freezing: a frozen box has no stream, so without it there would only be a blank.
	PosterURL string `json:"posterUrl,omitempty"`
	// Review is the agent's "this version is ready to review" that is still waiting for the person: the version on the Ready-for-you card (whether it waits is in Waiting).
	// An ended box has nothing waiting (it was closed when the box stopped), so this holds its last hand-over (status done, superseded or cancelled).
	Review *reviewView `json:"review,omitempty"`
	// Publish is only for testers who came in with a link sent out for testing: the reward and how many places are left (publish_access.go).
	Publish *publishGuestView `json:"publish,omitempty"`
	// Waiting is what this box is waiting for the person to do (the single decision in waiting.go): the app home's Ready for you groups by it and sorts by at; absent when not waiting.
	Waiting *BoxWaiting `json:"waiting,omitempty"`
	// FeedbackReviewID is, when no review is waiting, the round that feedback added midway binds to: the latest one already got feedback and the AI has not handed over the next (followUpReviewCond).
	// The app keeps the input box after sending feedback because of it, and follow-up feedback goes back to the original conversation via that round's binding. Ended boxes have none.
	FeedbackReviewID string `json:"feedbackReviewId,omitempty"`
	// ScreenInUse is whether the box's virtual screen currently has anything to see. Boxes running builds or tests are false,
	// so the app should not give them an all-black thumbnail, and people cannot take over.
	ScreenInUse bool `json:"screenInUse"`
	// ScreenActive is the box running with something on screen (regardless of recent changes).
	ScreenActive bool `json:"screenActive"`
	// Goal is what the agent that opened the box says it is meant to build.
	Goal string `json:"goal,omitempty"`
	// Project is which product line the box belongs to (project.go): each section of the app home is split by it; boxes without one go in the last section, "Uncategorized".
	Project string `json:"project,omitempty"`
	// MediaCount is the number of steps with screenshots or recordings (media.go), the card's "Screenshots and recordings · N".
	MediaCount int `json:"mediaCount,omitempty"`
	// Agent is what the AI is doing now (agents.go); stopped boxes have none.
	Agent *AgentView `json:"agent,omitempty"`
	// ReviewBar is set when this box's boxd injects a review-toolbar loader into product pages that only reads the URL fragment (FeatureReviewBar): the browser's Go in must append psbx-review to the product URL.
	ReviewBar bool `json:"reviewBar,omitempty"`
	// ReplayRender is set when the box can play the replay recorded by the toolbar (FeatureReplayRender) and control accepts replay files: only then does the toolbar record and send a replay.
	ReplayRender bool `json:"replayRender,omitempty"`
	// Designs and Stage are the same as in sandbox_status (designs.go): the card's "Draft — Review" and the box page's drafts tab read them.
	Designs map[string]int `json:"designs,omitempty"`
	Stage   string         `json:"stage,omitempty"`
	// Resident is a resident box (PUT /v1/boxes/:id/resident): idle rules do not close it (no archiving); it still freezes when unused and wakes when opened or called.
	Resident bool `json:"resident,omitempty"`
	// ArchivedUntil is how long an archived box's (status archived) cold snapshot is kept: opening it before then restores from the cold snapshot (cold.go).
	ArchivedUntil string `json:"archivedUntil,omitempty"`
}

// reviewView is what the Ready-for-you card needs: the agent's text, when it was handed over, and where tapping it opens.
type reviewView struct {
	ID   string `json:"id"`
	What string `json:"what"`
	URL  string `json:"url"`
	// Screen means this one is tried on the box's screen (phone, desktop app): the app takes the person straight into this box's screen and hands over input,
	// without opening an external browser. URL is then the box's screen page, for old app versions that do not know screen.
	Screen bool `json:"screen,omitempty"`
	// ShotURL is what the product version looked like at hand-over; empty if it could not be shot, leaving the card with text only.
	ShotURL   string `json:"shotUrl,omitempty"`
	CreatedAt string `json:"createdAt"`
	// Status is this one's state: waiting is still waiting for the person; the last one carried by an ended box, or the one carried by a hand-over link, may be done, superseded or cancelled.
	Status string `json:"status,omitempty"`
	// Passed is this one ended by the person pressing "Reviewed, passed" (done and no report received); one ended by sending a report does not count.
	Passed bool `json:"passed,omitempty"`
	// ShareURL is only for people who came in with a hand-over link: when the link follows the same box to a new one, the new one's no-sign-in URL, and the page switches to it (review_access.go reviewLinkFollows).
	ShareURL string `json:"shareUrl,omitempty"`
	// Conversation is which AI conversation this one's feedback goes back to (a remote AI that sent a feedback card): the review page says where it goes before the person sends.
	Conversation *ReviewConversation `json:"conversation,omitempty"`
}

// endedAt returns when an ended box ended; an empty string for live ones.
func endedAt(b *Box) string {
	if b.Status != StatusTerminated && b.Status != StatusInterrupted {
		return ""
	}
	if b.TerminatedAt != nil {
		return fmtTime(b.TerminatedAt)
	}
	return b.UpdatedAt.UTC().Format(time.RFC3339)
}

func (a *REST) summary(b *Box) boxSummary {
	services, webURL := a.svc.ServiceViews(b)
	return boxSummary{
		Orientation: b.Orientation, ScreenInUse: b.ScreenInUse, ScreenActive: screenActive(b), Goal: b.Goal, Project: b.Project,
		ID: b.ID, Name: b.Name, ClientName: b.ClientName, OriginURL: b.OriginURL, Status: PublicStatus(b), StatusReason: b.StatusReason, StartedFrom: b.StartedFrom, Lifecycle: b.Lifecycle,
		SceneURL: a.svc.SceneURL(b), WebURL: webURL, TakeoverURL: a.svc.BoxPageURL(b), Services: services, Size: b.Size.OrOne(),
		VCPUs: b.Size.VCPUs(), MemoryGB: b.Size.MemoryGB(), Toolchains: b.Toolchains,
		CreatedAt: b.CreatedAt.UTC().Format(time.RFC3339), ReadyAt: fmtTime(b.ReadyAt), LastUsedAt: fmtTime(b.LastUsedAt), TerminatedAt: fmtTime(b.TerminatedAt),
		ReviewBar: slices.Contains(b.BoxdFeatures, FeatureReviewBar), ReplayRender: slices.Contains(b.BoxdFeatures, FeatureReplayRender),
		Resident: b.Resident, ArchivedUntil: fmtTime(coldUntilPtr(b)),
	}
}

// coldUntilPtr is the pointer form of ColdUntil for fmtTime: nil when not archived.
func coldUntilPtr(b *Box) *time.Time {
	if !b.Archived() {
		return nil
	}
	t := ColdUntil(b)
	return &t
}

// listBoxes is the app's box list: live boxes by default; archived=1 (newer apps) adds archived ones (status archived, restored from the cold snapshot when tapped).
// Older apps do not know archived and would draw them as running boxes, so they are not included without the parameter.
func (a *REST) listBoxes(c *gin.Context) {
	list, err := a.svc.store.ListShownByTenant(c.Request.Context(), principal(c).TenantID, c.Query("all") == "1", c.Query("archived") == "1")
	if err != nil {
		WriteError(c, err)
		return
	}
	ids := make([]string, 0, len(list))
	for _, b := range list {
		ids = append(ids, b.ID)
	}
	last, err := a.svc.store.LastBoxEvents(c.Request.Context(), ids)
	if err != nil {
		log.Printf("[rest] read latest activity failed: %v", err)
		last = map[string]BoxEvent{}
	}
	repos, err := a.svc.store.BoxRepos(c.Request.Context(), ids)
	if err != nil {
		log.Printf("[rest] read repo list failed: %v", err)
		repos = map[string][]string{}
	}
	mediaCounts, err := a.svc.store.BoxMediaCounts(c.Request.Context(), ids)
	if err != nil {
		log.Printf("[rest] read screenshot and recording counts failed: %v", err)
		mediaCounts = map[string]int{}
	}
	// Fetch all waiting reviews at once and map them back: one query per card would be N queries every time the list reloads (every five seconds).
	waiting, err := a.svc.store.ListWaitingReviews(c.Request.Context(), principal(c).TenantID)
	if err != nil {
		log.Printf("[rest] read waiting reviews failed: %v", err)
		waiting = nil
	}
	byBox := make(map[string]*Review, len(waiting))
	for _, r := range waiting {
		byBox[r.BoxID] = r
	}
	// Ended boxes (only with all=1) carry their last hand-over. Archived boxes are restored on opening, so like live ones they carry only the one still waiting for review:
	// the app puts a box with a review into Ready for you, and passed or voided hand-overs must not stay there.
	var ended []string
	for _, b := range list {
		if endedAt(b) != "" && !b.Archived() {
			ended = append(ended, b.ID)
		}
	}
	if len(ended) > 0 {
		lastReviews, err := a.svc.store.LastReviewsByBox(c.Request.Context(), ended)
		if err != nil {
			log.Printf("[rest] read hand-overs of ended boxes: %v", err)
		}
		for id, r := range lastReviews {
			if _, ok := byBox[id]; !ok {
				byBox[id] = r
			}
		}
	}
	// Live boxes not waiting for review: the round that already got feedback still accepts feedback added midway.
	var open []string
	for _, b := range list {
		if _, ok := byBox[b.ID]; !ok && endedAt(b) == "" {
			open = append(open, b.ID)
		}
	}
	followUps, err := a.svc.store.FollowUpReviewsByBox(c.Request.Context(), principal(c).TenantID, open)
	if err != nil {
		log.Printf("[rest] read hand-overs that accept follow-up feedback: %v", err)
		followUps = map[string]string{}
	}
	reviewIDs := make([]string, 0, len(byBox))
	var doneIDs []string
	for _, r := range byBox {
		reviewIDs = append(reviewIDs, r.ID)
		if r.Status == ReviewDone {
			doneIDs = append(doneIDs, r.ID)
		}
	}
	conversations, err := a.svc.store.ReviewConversations(c.Request.Context(), principal(c).TenantID, reviewIDs)
	if err != nil {
		log.Printf("[rest] read the AI conversations hand-overs go back to: %v", err)
	}
	passed, err := a.svc.store.PassedReviews(c.Request.Context(), principal(c).TenantID, doneIDs)
	if err != nil {
		log.Printf("[rest] read hand-overs ended with Reviewed, passed: %v", err)
	}
	takeovers, err := a.svc.store.aiTakeoversByBox(c.Request.Context(), principal(c).TenantID)
	if err != nil {
		log.Printf("[rest] read AI takeover requests: %v", err)
	}
	agents := a.svc.AgentStates(c.Request.Context(), principal(c).TenantID, list)
	designs, err := a.svc.store.DesignSummaries(c.Request.Context(), ids)
	if err != nil {
		log.Printf("[rest] read design counts failed: %v", err)
		designs = map[string]*DesignSummary{}
	}
	out := make([]boxSummary, 0, len(list))
	for _, b := range list {
		sum := a.summary(b)
		if d := designs[b.ID]; d != nil {
			sum.Designs, sum.Stage = d.Counts, d.Stage
		}
		sum.Agent = agents[b.ID]
		sum.Repos = repos[b.ID]
		sum.MediaCount = mediaCounts[b.ID]
		sum.PosterURL = a.svc.PosterURL(c.Request.Context(), b)
		sum.EndedAt = endedAt(b)
		if e, ok := last[b.ID]; ok {
			ev := e
			sum.LastEvent = &ev
		}
		if r, ok := byBox[b.ID]; ok {
			sum.Review = &reviewView{ID: r.ID, What: r.What, URL: a.svc.ReviewURL(b, r), Screen: r.Screen,
				ShotURL: a.svc.ReviewShotURL(c.Request.Context(), r), CreatedAt: r.CreatedAt.UTC().Format(time.RFC3339), Status: r.Status,
				Passed: passed[r.ID]}
			if conv, ok := conversations[r.ID]; ok {
				sum.Review.Conversation = &conv
			}
		}
		sum.Waiting = boxWaiting(b, byBox[b.ID], takeovers[b.ID])
		sum.FeedbackReviewID = followUps[b.ID]
		out = append(out, sum)
	}
	c.JSON(http.StatusOK, gin.H{"boxes": out})
}

// finishReview is the person saying this version is reviewed; the box leaves Ready for you.
func (a *REST) finishReview(c *gin.Context) {
	b := a.ownedBox(c)
	if b == nil {
		return
	}
	var body struct {
		ReviewID string `json:"reviewId"`
	}
	_ = c.ShouldBindJSON(&body)
	g, guest := reviewGuest(c.Request.Context())
	if guest {
		if body.ReviewID != "" && !g.covers(body.ReviewID) {
			WriteError(c, userErr(http.StatusForbidden, "review access is for another review"))
			return
		}
		body.ReviewID = g.claims.ReviewID
	}
	r, err := a.svc.FinishReview(c.Request.Context(), b, body.ReviewID, a.svc.store.reportSender(c.Request.Context(), a.reportAccount(c), nil))
	if guest && errors.Is(err, ErrNotFound) {
		// Someone else with the same link already sent feedback or passed it: this one already ended, and this person's pass still counts
		if done, gerr := a.svc.GetReview(c.Request.Context(), b, body.ReviewID); gerr == nil && done.Status == ReviewDone {
			r, err = done, nil
		}
	}
	if err != nil {
		WriteError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "reviewId": r.ID})
}

// agentHeartbeat is the adapter reporting "this conversation is still here" every minute; client is the name reported in the MCP handshake (claude-code, codex...).
func (a *REST) agentHeartbeat(c *gin.Context) {
	id := CleanAgentID(c.Param("id"))
	if id == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "agent id: letters, digits, - and _ only, at most 64"})
		return
	}
	var body struct {
		Client string `json:"client"`
	}
	_ = c.ShouldBindJSON(&body)
	if err := a.svc.store.AgentHeartbeat(c.Request.Context(), principal(c).TenantID, id, cleanBoxName(body.Client)); err != nil {
		WriteError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

// agentLeave is the adapter about to exit (the conversation was closed): boxes it touched that were neither handed over nor closed show as "AI stopped" in the list.
func (a *REST) agentLeave(c *gin.Context) {
	id := CleanAgentID(c.Param("id"))
	if id == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "agent id: letters, digits, - and _ only, at most 64"})
		return
	}
	if err := a.svc.store.AgentLeave(c.Request.Context(), principal(c).TenantID, id); err != nil {
		WriteError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

type startBody struct {
	Egress          string        `json:"egress"`
	EgressID        string        `json:"egressId"`
	Persist         []string      `json:"persist"`
	Orientation     string        `json:"orientation"`
	Name            string        `json:"name"`
	Goal            string        `json:"goal"`
	Project         string        `json:"project"`
	Services        []ServiceSpec `json:"services"`
	ExternalBaseURL string        `json:"externalBaseUrl"`
	Secrets         []string      `json:"secrets"`
	IdleTimeoutMin  int           `json:"idleTimeoutMin"`
	Size            Size          `json:"size"`
	Toolchains      []string      `json:"toolchains"`
	Environment     string        `json:"environment"`
}

func (a *REST) startBox(c *gin.Context) {
	var body startBody
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "body: " + err.Error()})
		return
	}
	b, err := a.svc.Start(c.Request.Context(), principal(c), StartRequest{Services: body.Services, ExternalBaseURL: body.ExternalBaseURL, SecretNames: body.Secrets,
		IdleTimeoutMin: body.IdleTimeoutMin, Size: body.Size, Toolchains: body.Toolchains, Name: body.Name, Environment: body.Environment, Goal: body.Goal, Project: body.Project, Orientation: body.Orientation,
		Egress: body.Egress, EgressID: body.EgressID, Persist: body.Persist})
	if err != nil {
		WriteError(c, err)
		return
	}
	v := a.svc.Status(c.Request.Context(), b)
	v.IdleTimeoutNote = IdleTimeoutCapNote(body.IdleTimeoutMin)
	v.OrientationNote = b.OrientationNote
	c.JSON(http.StatusCreated, v)
}

func (a *REST) getBox(c *gin.Context) {
	b := a.ownedBox(c)
	if b == nil {
		return
	}
	c.JSON(http.StatusOK, a.reviewStatus(c, b))
}

func (a *REST) stopBox(c *gin.Context) {
	b := a.ownedBox(c)
	if b == nil {
		return
	}
	linked, _ := a.svc.store.LinkedFrom(c.Request.Context(), b.TenantID, b.ID)
	// Record who stopped it (a person in the app, which API key): only then does the conversation holding the box know on its next call that it did not stop it itself
	client := c.GetHeader("X-Psbx-Client")
	reason := "stopped via API " + a.svc.StopSource(c.Request.Context(), principal(c), client)
	res, err := a.svc.StopAndArchive(c.Request.Context(), b, reason, client)
	if err != nil {
		WriteError(c, err)
		return
	}
	out := gin.H{"ok": true, "id": b.ID, "status": StatusTerminated, "note": res.Note(b.ID)}
	switch {
	case res.Resident:
		out["status"] = PublicStatus(b)
	case res.Archived:
		out["status"] = StatusStopping
		out["keptUntil"] = res.KeptUntil.UTC().Format(time.RFC3339)
	}
	if len(res.Unsaved) > 0 {
		out["unsavedWork"] = res.Unsaved
	}
	if len(linked) > 0 {
		out["linkedFrom"] = linked
	}
	c.JSON(http.StatusOK, out)
}

// syncBox receives a tar.gz (sent by the stdio adapter) and streams it as-is to boxd to extract into /work/<dest>.
func (a *REST) syncBox(c *gin.Context) {
	b := a.ownedBox(c)
	if b == nil {
		return
	}
	dest := strings.TrimSpace(c.Query("dest"))
	if dest == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "dest query parameter is required"})
		return
	}
	res, err := a.svc.Sync(WithToolCall(c.Request.Context()), b, dest, strings.TrimSpace(c.Query("repo")), http.MaxBytesReader(c.Writer, c.Request.Body, 2<<30))
	if err != nil {
		WriteError(c, err)
		return
	}
	c.JSON(http.StatusOK, res)
}

// takeovers returns open takeovers (?all=1 includes history); on WebSocket upgrade it hands off to the Relay for pushes.
func (a *REST) takeovers(c *gin.Context) {
	if websocket.IsWebSocketUpgrade(c.Request) {
		a.relay.TakeoverFeed(c)
		return
	}
	p, ok := a.authenticate(c)
	if !ok {
		return
	}
	ctx := c.Request.Context()
	var list []*Takeover
	var err error
	if c.Query("all") == "1" {
		list, err = a.svc.store.ListTakeovers(ctx, p.TenantID)
	} else {
		list, err = a.svc.store.ListOpenTakeovers(ctx, p.TenantID)
	}
	if err != nil {
		WriteError(c, err)
		return
	}
	views, err := a.relay.takeoverViews(ctx, list)
	if err != nil {
		WriteError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"takeovers": views})
}

// returnTakeover is the person handing back: the Bearer is a tenant identity, or the takeover token carried by a signed-out takeover page.
func (a *REST) returnTakeover(c *gin.Context) {
	var body struct {
		Note  string `json:"note"`
		Force bool   `json:"force"`
	}
	if c.Request.ContentLength != 0 {
		if err := c.ShouldBindJSON(&body); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "body: " + err.Error()})
			return
		}
	}
	ctx := c.Request.Context()
	id := c.Param("id")
	var tenantID string
	p, err := a.auth.Authenticate(c.Request)
	switch {
	case err == nil:
		tenantID = p.TenantID
	case errors.Is(err, ErrUnauthorized):
		t, err := a.svc.store.GetTakeover(ctx, id)
		if err != nil {
			WriteError(c, err)
			return
		}
		b, err := a.svc.store.Get(ctx, t.BoxID)
		if err != nil {
			WriteError(c, err)
			return
		}
		if _, err := a.svc.AuthorizeTakeoverToken(ctx, b, BearerToken(c.Request)); err != nil {
			var ue *UserError
			if errors.As(err, &ue) && ue.Status == http.StatusGone {
				c.JSON(http.StatusConflict, gin.H{"error": ue.Msg, "code": "already_returned"})
				return
			}
			WriteError(c, err)
			return
		}
		tenantID = t.TenantID
	default:
		WriteAuthUnavailable(c.Writer, c.Request, err)
		return
	}
	t, err := a.svc.ReturnTakeover(ctx, tenantID, id, body.Note, body.Force)
	if err != nil {
		var ue *UserError
		if errors.As(err, &ue) && ue.Status == http.StatusConflict {
			c.JSON(http.StatusConflict, gin.H{"error": ue.Msg, "code": "already_returned"})
			return
		}
		WriteError(c, err)
		return
	}
	views, err := a.relay.takeoverViews(ctx, []*Takeover{t})
	if err != nil {
		WriteError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "returnedAt": fmtTime(t.ReturnedAt), "takeover": views[0]})
}

func (a *REST) listSecrets(c *gin.Context) {
	list, err := a.svc.store.ListSecrets(c.Request.Context(), principal(c).TenantID)
	if err != nil {
		WriteError(c, err)
		return
	}
	out := make([]gin.H, 0, len(list))
	for _, m := range list {
		out = append(out, gin.H{"name": m.Name, "createdAt": m.CreatedAt.UTC().Format(time.RFC3339), "updatedAt": m.UpdatedAt.UTC().Format(time.RFC3339)})
	}
	c.JSON(http.StatusOK, gin.H{"secrets": out})
}

func (a *REST) putSecret(c *gin.Context) {
	var body struct {
		Value string `json:"value"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "body: " + err.Error()})
		return
	}
	if err := a.svc.SetSecret(c.Request.Context(), principal(c).TenantID, c.Param("name"), body.Value); err != nil {
		WriteError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "name": c.Param("name")})
}

func (a *REST) deleteSecret(c *gin.Context) {
	if err := a.svc.store.DeleteSecret(c.Request.Context(), principal(c).TenantID, c.Param("name")); err != nil {
		WriteError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

func versionView(v *Version) gin.H {
	return gin.H{"id": v.ID, "service": v.Service, "label": v.Label, "image": v.Image, "gitSha": v.GitSha, "note": v.Note, "createdAt": v.CreatedAt.UTC().Format(time.RFC3339)}
}

func (a *REST) listVersions(c *gin.Context) {
	list, err := a.svc.store.ListVersions(c.Request.Context(), principal(c).TenantID, strings.TrimSpace(c.Query("service")))
	if err != nil {
		WriteError(c, err)
		return
	}
	out := make([]gin.H, 0, len(list))
	for _, v := range list {
		out = append(out, versionView(v))
	}
	c.JSON(http.StatusOK, gin.H{"versions": out})
}

func (a *REST) publishVersion(c *gin.Context) {
	var body struct {
		Service string `json:"service"`
		Label   string `json:"label"`
		Image   string `json:"image"`
		GitSha  string `json:"gitSha"`
		Note    string `json:"note"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "body: " + err.Error()})
		return
	}
	v := &Version{Service: body.Service, Label: body.Label, Image: body.Image, GitSha: body.GitSha, Note: body.Note}
	if err := a.svc.PublishVersion(c.Request.Context(), principal(c).TenantID, v); err != nil {
		WriteError(c, err)
		return
	}
	created, err := a.svc.store.ListVersions(c.Request.Context(), principal(c).TenantID, v.Service)
	if err == nil {
		for _, x := range created {
			if x.ID == v.ID {
				c.JSON(http.StatusCreated, versionView(x))
				return
			}
		}
	}
	c.JSON(http.StatusCreated, gin.H{"id": v.ID, "service": v.Service, "label": v.Label, "image": v.Image})
}

// deleteVersion deletes the version record; when no other version uses the same image tag, the tag in the registry is deleted too (purge.go).
// imageDeleted is whether the tag was deleted; when not, reason says why.
func (a *REST) deleteVersion(c *gin.Context) {
	res, err := a.svc.DeleteVersion(c.Request.Context(), principal(c).TenantID, c.Param("id"))
	if err != nil {
		WriteError(c, err)
		return
	}
	out := gin.H{"ok": true, "imageDeleted": res.ImageDeleted}
	if res.Reason != "" {
		out["reason"] = res.Reason
	}
	c.JSON(http.StatusOK, out)
}

// clearBuildCache deletes all of this account's sandbox_build cache (outputs and records on S3); later builds with the same fingerprint recompile.
func (a *REST) clearBuildCache(c *gin.Context) {
	res, err := a.svc.ClearBuildCache(c.Request.Context(), principal(c).TenantID)
	if err != nil {
		WriteError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "deleted": res.Deleted, "bytes": res.Bytes})
}

// boxEvents returns this box's activity records (newest first).
func (a *REST) boxEvents(c *gin.Context) {
	b := a.ownedBox(c)
	if b == nil {
		return
	}
	limit, _ := strconv.Atoi(c.Query("limit"))
	events, err := a.svc.store.ListBoxEvents(c.Request.Context(), b.ID, limit)
	if err != nil {
		WriteError(c, err)
		return
	}
	a.svc.SignMedia(c.Request.Context(), events)
	c.JSON(http.StatusOK, gin.H{"events": events})
}

// boxMedia is "Screenshots and recordings": this box's steps with pictures, oldest first, at most 200 steps (screenshots within 30 days, recordings within 7 days).
// keepDays is how many days screenshots are kept.
func (a *REST) boxMedia(c *gin.Context) {
	b := a.ownedBox(c)
	if b == nil {
		return
	}
	steps, err := a.svc.store.ListBoxMedia(c.Request.Context(), b.ID, 200)
	if err != nil {
		WriteError(c, err)
		return
	}
	a.svc.SignMedia(c.Request.Context(), steps)
	c.JSON(http.StatusOK, gin.H{"steps": steps, "keepDays": int(mediaRetention / (24 * time.Hour))})
}

// deleteBoxMedia deletes this box's saved screenshots, recordings (including those recorded automatically per step), freeze poster and review card pictures; running and stopped boxes both work.
// People who came in with a share link (review access) are blocked in requireTenant; only the account itself can delete.
func (a *REST) deleteBoxMedia(c *gin.Context) {
	b := a.ownedBox(c)
	if b == nil {
		return
	}
	res, err := a.svc.DeleteBoxMedia(c.Request.Context(), b)
	if err != nil {
		WriteError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "deleted": res.Deleted, "bytes": res.Bytes})
}

// deleteBoxEvents clears this box's activity records (the timeline, sandbox_status steps) and the pictures those steps left.
// Only the account itself can clear them, not people who came in with a review link (reviewAccessAllowed has no entry for this).
func (a *REST) deleteBoxEvents(c *gin.Context) {
	b := a.ownedBox(c)
	if b == nil {
		return
	}
	n, media, err := a.svc.DeleteBoxEvents(c.Request.Context(), b)
	if err != nil {
		WriteError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "deleted": n, "mediaDeleted": media})
}

// viewToken issues a short-lived view-only token: a browser WebSocket cannot carry headers, so the list page's live thumbnails use it.
func (a *REST) viewToken(c *gin.Context) {
	b := a.ownedBox(c)
	if b == nil {
		return
	}
	if g, guest := reviewGuest(c.Request.Context()); guest {
		c.JSON(http.StatusOK, gin.H{"token": g.token, "expiresAt": fmtTime(&g.claims.Exp)})
		return
	}
	exp := a.svc.now().Add(ViewTokenTTL)
	c.JSON(http.StatusOK, gin.H{
		"token":     a.svc.Signer().MintViewToken(b.ID, exp),
		"expiresAt": fmtTime(&exp),
	})
}

// startTakeover lets a person take over on their own initiative (not only through the agent's sandbox_takeover).
// returnCheck (optional) is a bash command run in the box when the person presses hand back; it hands back only on exit code 0 (see Service.RequestCheckedTakeover).
func (a *REST) startTakeover(c *gin.Context) {
	b := a.ownedBox(c)
	if b == nil {
		return
	}
	var body struct {
		Note        string `json:"note"`
		ReturnCheck string `json:"returnCheck"`
	}
	_ = c.ShouldBindJSON(&body)
	if len(body.ReturnCheck) > maxReturnCheck {
		c.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("returnCheck is longer than %d bytes", maxReturnCheck)})
		return
	}
	t, err := a.svc.RequestCheckedTakeover(c.Request.Context(), b, strings.TrimSpace(body.Note), true, strings.TrimSpace(body.ReturnCheck))
	if err != nil {
		WriteError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"takeover": a.relay.takeoverView(t, b.SceneKey, 0, a.svc.tenantLanguage(c.Request.Context(), b.TenantID))})
}

// maxReturnCheck is the length limit of the takeover hand-back check command.
const maxReturnCheck = 8192

// setResident turns resident on or off (PUT /v1/boxes/:id/resident {"resident": true}): idle rules do not close a resident box (no archiving); it still freezes and is not billed when unused,
// and wakes when opened or called; after someone presses done checking, sends feedback, closes or clears it, its review keeps waiting for the next person
// (personClosesReviewSQL, stop.go). For boxes that must stay around without knowing when someone will come, such as a demo box for store reviewers.
// To stop one, turn resident off first.
// People who came in with a share link cannot change it (reviewAccessAllowed has no entry for this).
func (a *REST) setResident(c *gin.Context) {
	b := a.ownedBox(c)
	if b == nil {
		return
	}
	var body struct {
		Resident *bool `json:"resident"`
	}
	if c.ShouldBindJSON(&body) != nil || body.Resident == nil {
		WriteError(c, userErr(400, `send {"resident": true} or {"resident": false}`))
		return
	}
	if !Active(b.Status) {
		WriteError(c, userErr(409, "box %s has ended", b.ID))
		return
	}
	if err := a.svc.store.SetResident(c.Request.Context(), b.ID, *body.Resident); err != nil {
		WriteError(c, err)
		return
	}
	log.Printf("[boxes] box %s resident=%v", b.ID, *body.Resident)
	b.Resident = *body.Resident
	c.JSON(http.StatusOK, a.reviewStatus(c, b))
}

// wakeBox is a person having this box open in the app (box page, hand-over link, Go in, viewing the screen; people who came in with a hand-over link count too): it records that a person is looking (within personSeenFor
// the reaper does not freeze it) and wakes a frozen box — bringing back a phone frozen with it, without taking over or pausing the agent. The app calls it every minute while these pages are open, with body {"presence": true}:
// such check-ins are not recorded as AI usage; calls without it (older apps' "Wake") are recorded as one usage as before.
// Answers fast: awake within wakeAnswerWait (phone reconnected too) returns 200; still thawing, moving hosts or bringing the phone back returns 202 WakeProgress, finishing in the background,
// and the app calls again a few seconds later. Waiting for the phone to reconnect (about 45 seconds for an iPhone, several minutes when moving hosts) would often get the request cut off midway.
// All hosts full returns 503 {error, reason} (same as edge's no_room, host_starting); credits used up returns 402.
func (a *REST) wakeBox(c *gin.Context) {
	b := a.ownedBox(c)
	if b == nil {
		return
	}
	var body struct {
		Presence bool `json:"presence"`
	}
	_ = c.ShouldBindJSON(&body)
	ctx := c.Request.Context()
	if err := a.svc.store.SeePerson(ctx, b.ID); err != nil {
		log.Printf("[boxes] person seen on %s: %v", b.ID, err)
	}
	// A person opened this box: someone with a share link opened that link's one; the account owner opened the one the box is waiting on (review_open.go)
	if g, guest := reviewGuest(ctx); guest {
		a.svc.MarkReviewOpened(ctx, b, g.claims.ReviewID, ReviewOpenedLink)
	} else {
		a.svc.MarkReviewOpened(ctx, b, "", ReviewOpenedApp)
		// One box in a "wake all boxes" round: a person is reviewing, so the others already awake stay awake a while longer (review_wake.go)
		a.svc.extendReviewWake(ctx, b)
	}
	a.answerWake(c, b, body.Presence, func() (*Box, error) { return a.svc.WakeForPerson(ctx, b, !body.Presence) })
}

// startReviewWake is the person pressing "Wake all boxes" in the app's Ready for you (POST /v1/reviews/wake, review_wake.go): returns this round {round}, or the previous round if it is still running.
// App sign-in only: API keys are for the AI, and waking all boxes is a person starting to review; share links cannot use it (not in reviewAccessAllowed). No waiting boxes returns 409.
func (a *REST) startReviewWake(c *gin.Context) {
	p := principal(c)
	if p.KeyID != "" {
		c.JSON(http.StatusForbidden, gin.H{"error": "waking all boxes is for the person in the app, not API keys"})
		return
	}
	round, err := a.svc.StartReviewWake(c.Request.Context(), p.TenantID)
	if err != nil {
		WriteError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"round": round})
}

// stopReviewWake is the person pressing "Stop" for wake all boxes in the app (POST /v1/reviews/wake/stop, review_wake.go): returns the stopped round {round},
// a round already finished is still returned, and null if never pressed. Like starting, app sign-in only.
func (a *REST) stopReviewWake(c *gin.Context) {
	p := principal(c)
	if p.KeyID != "" {
		c.JSON(http.StatusForbidden, gin.H{"error": "waking all boxes is for the person in the app, not API keys"})
		return
	}
	round, err := a.svc.StopReviewWake(c.Request.Context(), p.TenantID)
	if err != nil {
		WriteError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"round": round})
}

// reviewWakeStatus is how far the account's latest wake round has got (GET /v1/reviews/wake): {round}, or null if never pressed.
func (a *REST) reviewWakeStatus(c *gin.Context) {
	round, err := a.svc.ReviewWakeStatus(c.Request.Context(), principal(c).TenantID)
	if err != nil {
		WriteError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"round": round})
}

// wakeAheadBox is the list waking the frozen boxes at the front of Ready for you when the person opens the app (POST /v1/boxes/:id/wake-ahead, wake_ahead.go): the person has not opened it yet,
// so it does not record a person looking, the hand-over being opened, or usage. Share links cannot use it (not in reviewAccessAllowed, 403); not waiting for review or already stopped returns 409,
// two already woken ahead returns 429, otherwise it answers like /wake with presence. Not a parameter on /wake: an old control would ignore the unknown parameter and treat it as a person opening and record usage,
// which happens when the app updates before control; a separate route makes an old control return 404 and do nothing.
func (a *REST) wakeAheadBox(c *gin.Context) {
	b := a.ownedBox(c)
	if b == nil {
		return
	}
	ctx := c.Request.Context()
	a.answerWake(c, b, true, func() (*Box, error) { return a.svc.WakeAhead(ctx, b) })
}

// answerWake wakes in the background, returning 200 if awake within wakeAnswerWait (phone reconnected too), otherwise 202 WakeProgress; with progressOnly, 200 also returns only WakeProgress.
func (a *REST) answerWake(c *gin.Context, b *Box, progressOnly bool, wake func() (*Box, error)) {
	ctx := c.Request.Context()
	type woke struct {
		box *Box
		err error
	}
	done := make(chan woke, 1)
	go func() {
		fresh, err := wake()
		done <- woke{fresh, err}
	}()
	select {
	case r := <-done:
		var we *ThawWaitError
		switch {
		case errors.As(r.err, &we):
			c.JSON(we.Status, gin.H{"error": we.Msg, "reason": we.Reason})
			return
		case r.err != nil:
			WriteError(c, r.err)
			return
		}
		b = r.box
	case <-time.After(wakeAnswerWait):
	}
	p, err := a.svc.WakeProgress(ctx, b.ID)
	if err != nil {
		WriteError(c, err)
		return
	}
	if !p.Awake() {
		c.JSON(http.StatusAccepted, p)
		return
	}
	if progressOnly {
		c.JSON(http.StatusOK, p)
		return
	}
	if fresh, err := a.svc.store.Get(ctx, b.ID); err == nil {
		b = fresh
	}
	c.JSON(http.StatusOK, a.reviewStatus(c, b))
}

// execBox is a command a person runs from the app: a different path from the agent's sandbox_exec, and it runs during a takeover too.
func (a *REST) execBox(c *gin.Context) {
	b := a.ownedBox(c)
	if b == nil {
		return
	}
	var body ExecRequest
	if err := c.ShouldBindJSON(&body); err != nil {
		WriteError(c, userErr(400, "body: %v", err))
		return
	}
	if strings.TrimSpace(body.Cmd) == "" {
		WriteError(c, userErr(400, "cmd is required"))
		return
	}
	res, err := a.svc.ExecHuman(c.Request.Context(), b, body)
	if err != nil {
		WriteError(c, err)
		return
	}
	// actor states that a person ran this command: no screen recording, and the step is recorded as human. Anyone using this route to imitate AI steps can tell from the response that it is the wrong route.
	c.JSON(http.StatusOK, struct {
		ExecResult
		Actor string `json:"actor"`
	}{res, ActorHuman})
}

type messageImageView struct {
	URL string `json:"url"`
}

type messageView struct {
	DeliveredAt *time.Time         `json:"deliveredAt"`
	Report      *HumanReport       `json:"report,omitempty"`
	At          time.Time          `json:"at"`
	Sender      string             `json:"sender"`
	Text        string             `json:"text"`
	Images      []messageImageView `json:"images"`
}

// boxMessages returns this box's two-way messages (newest first); attached images get short-lived URLs.
// People who came in with a hand-over link see only the AI side and reports sent from this device (?guest=<guest id>): the same link may be given to several people, and others' reports are not shown.
func (a *REST) boxMessages(c *gin.Context) {
	b := a.ownedBox(c)
	if b == nil {
		return
	}
	limit, _ := strconv.Atoi(c.Query("limit"))
	msgs, err := a.svc.store.ListBoxMessages(c.Request.Context(), b.ID, limit)
	if err != nil {
		WriteError(c, err)
		return
	}
	viewer := messageViewer{owner: true}
	if _, guest := reviewGuest(c.Request.Context()); guest {
		viewer = messageViewer{guestID: viewerGuestID(c)}
	}
	a.writeMessages(c, filterMessages(msgs, viewer))
}

// designMessages: GET /v1/designs/:id/messages, people's reports on this design (every version), newest first. Readable with the link:
// the drawing account sees all; other accounts see only their own, and signed-out viewers only those sent from this device (?guest=<guest id>, messageViewer in report_sender.go).
// Same format as box messages: the app's design sections and the box section use the same "human" turns and delivery status.
func (a *REST) designMessages(c *gin.Context) {
	ctx := c.Request.Context()
	account, ok := a.optionalAccount(c)
	if !ok {
		return
	}
	tenantID, err := a.svc.store.designTenant(ctx, c.Param("id"))
	if err != nil {
		WriteError(c, err)
		return
	}
	viewer := messageViewer{guestID: viewerGuestID(c)}
	if account != nil {
		viewer = messageViewer{owner: account.TenantID == tenantID, tenantID: account.TenantID}
	}
	if !viewer.owner && viewer.tenantID == "" && viewer.guestID == "" {
		c.JSON(http.StatusOK, gin.H{"messages": []messageView{}})
		return
	}
	limit, _ := strconv.Atoi(c.Query("limit"))
	msgs, err := a.svc.store.ListDesignMessages(ctx, tenantID, c.Param("id"), limit)
	if err != nil {
		WriteError(c, err)
		return
	}
	a.writeMessages(c, filterMessages(msgs, viewer))
}

// writeMessages returns messages as the app sees them: report attachments and message images become short-lived URLs.
func (a *REST) writeMessages(c *gin.Context, msgs []BoxMessage) {
	ctx := c.Request.Context()
	out := make([]messageView, 0, len(msgs))
	for _, m := range msgs {
		report, err := a.svc.HumanReportView(ctx, m.Report)
		if err != nil {
			WriteError(c, err)
			return
		}
		v := messageView{Report: report, DeliveredAt: m.DeliveredAt, At: m.At, Sender: m.Sender, Text: m.Text, Images: []messageImageView{}}
		for _, img := range m.Images {
			url, err := a.svc.MessageImageURL(ctx, img)
			if err != nil {
				WriteError(c, err)
				return
			}
			v.Images = append(v.Images, messageImageView{URL: url})
		}
		out = append(out, v)
	}
	c.JSON(http.StatusOK, gin.H{"messages": out})
}

// sendBoxMessage is a person leaving a message for the agent (multipart: text and up to 4 images); the agent gets it on its next tool call.
func (a *REST) sendBoxMessage(c *gin.Context) {
	b := a.ownedBox(c)
	if b == nil {
		return
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, MessageImagesMax*MessageImageMaxSize+(1<<20))
	form, err := c.MultipartForm()
	if err != nil {
		WriteError(c, userErr(400, "body must be multipart/form-data with text and image fields: %v", err))
		return
	}
	text := ""
	if v := form.Value["text"]; len(v) > 0 {
		text = v[0]
	}
	var uploads []ImageUpload
	for _, fh := range form.File["image"] {
		f, err := fh.Open()
		if err != nil {
			WriteError(c, userErr(400, "image: %v", err))
			return
		}
		data, err := io.ReadAll(io.LimitReader(f, MessageImageMaxSize+1))
		f.Close()
		if err != nil {
			WriteError(c, userErr(400, "image: %v", err))
			return
		}
		uploads = append(uploads, ImageUpload{Data: data})
	}
	if err := a.svc.SendHumanMessage(c.Request.Context(), b, text, uploads); err != nil {
		WriteError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

// boxRunning returns what this box is running now: background jobs, the most CPU-hungry processes, plus the agent's note for this step.
func (a *REST) boxRunning(c *gin.Context) {
	b := a.ownedBox(c)
	if b == nil {
		return
	}
	act, err := a.svc.BoxdActivity(c.Request.Context(), b)
	if err != nil {
		WriteError(c, err)
		return
	}
	c.JSON(http.StatusOK, act)
}

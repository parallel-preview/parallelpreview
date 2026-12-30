package boxes

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestReviewAccessTokenPurposeAndBindings(t *testing.T) {
	s := testSigner(t)
	now := time.Unix(1800000000, 0)
	token := s.MintReviewAccessToken("box-a", "review-a", now.Add(time.Hour))
	claims, err := s.VerifyReviewAccessToken("box-a", token, now)
	if err != nil || claims.BoxID != "box-a" || claims.ReviewID != "review-a" {
		t.Fatal("valid review capability did not verify")
	}
	for _, tc := range []struct {
		name, box, token string
		now              time.Time
		want             error
	}{
		{"another box", "box-b", token, now, ErrTokenBox},
		{"tampered review", "box-a", strings.Replace(token, "review-a", "review-b", 1), now, ErrTokenSig},
		{"tampered box", "box-b", strings.Replace(token, "box-a", "box-b", 1), now, ErrTokenSig},
		{"tampered expiry", "box-a", strings.Replace(token, ".1800003600.", ".1800007200.", 1), now, ErrTokenSig},
		{"expired", "box-a", token, now.Add(time.Hour), ErrTokenExpired},
		{"view purpose", "box-a", s.MintViewToken("box-a", now.Add(time.Hour)), now, ErrTokenFormat},
		{"takeover purpose", "box-a", s.MintTakeoverToken("box-a", now.Add(time.Hour), "review-a"), now, ErrTokenFormat},
		{"transcription purpose", "box-a", s.MintTranscriptionToken("box-a", true, now.Add(time.Hour)), now, ErrTokenFormat},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := s.VerifyReviewAccessToken(tc.box, tc.token, tc.now); !errors.Is(err, tc.want) {
				t.Fatalf("wrong capability verification result: %v", err)
			}
		})
	}
	if s.VerifyViewToken("box-a", token, now) == nil {
		t.Fatal("review capability accepted as generic view token")
	}
	if _, err := s.VerifyTakeoverToken("box-a", token, now); err == nil {
		t.Fatal("review capability accepted as general takeover token")
	}
	if _, _, err := s.VerifyTranscriptionToken(token, now); err == nil {
		t.Fatal("review capability accepted as tenant transcription token")
	}
}

func reviewAccessFixture(t *testing.T) (*harness, *Box, *Review, string) {
	t.Helper()
	h := newHarness(t)
	tenant, _ := seedTenant(t, h.pool, "review-guest-owner", PlanPro, 95001)
	b := h.readyBox(tenant, nil, nil)
	rev := &Review{ID: NewID(), BoxID: b.ID, TenantID: b.TenantID, What: "Try the page and report what happened", Screen: true}
	if _, err := h.store.InsertReview(context.Background(), rev); err != nil {
		t.Fatal(err)
	}
	rev, err := h.store.GetWaitingReviewByBox(context.Background(), b.ID)
	if err != nil {
		t.Fatal(err)
	}
	token := h.svc.ReviewAccessToken(b, rev)
	if token == "" {
		t.Fatal("no review capability issued for waiting review")
	}
	return h, b, rev, token
}

func TestReviewAccessRESTScopeAgainstPostgres(t *testing.T) {
	h, b, rev, token := reviewAccessFixture(t)
	ctx := context.Background()
	// An unrelated takeover must never be disclosed or exchanged by the guest.
	if _, err := h.svc.RequestTakeover(ctx, b, "owner-only takeover", false); err != nil {
		t.Fatal(err)
	}
	if err := h.store.UpsertService(ctx, b.ID, ServiceSpec{Name: "page", Port: 3000, Env: map[string]string{"OWNER_SETTING": "owner-only-setting"}}); err != nil {
		t.Fatal(err)
	}
	if err := h.store.UpsertService(ctx, b.ID, ServiceSpec{Name: "linked", Port: 8080, FromBox: "another-owner-box"}); err != nil {
		t.Fatal(err)
	}
	for _, suffix := range []string{"", "/review-access", "/media", "/events", "/running", "/messages"} {
		status, body := h.call(h.rest, http.MethodGet, "/v1/boxes/"+b.ID+suffix, token, nil, nil)
		if status != http.StatusOK {
			t.Fatalf("allowed GET suffix %q returned HTTP %d", suffix, status)
		}
		if suffix == "" {
			var statusView StatusView
			if json.Unmarshal([]byte(body), &statusView) != nil || statusView.Takeover != nil || statusView.Registry != nil || len(statusView.Links) != 0 || len(statusView.LinkedFrom) != 0 || len(statusView.SecretNames) != 0 || strings.Contains(body, `?t=v1.`) {
				t.Fatal("guest status disclosed general credentials or cross-box metadata")
			}
		}
		if suffix == "/review-access" {
			var meta boxSummary
			if json.Unmarshal([]byte(body), &meta) != nil || meta.Review == nil || meta.Review.ID != rev.ID || !meta.Review.Screen || meta.Review.Status != ReviewWaiting {
				t.Fatal("guest metadata omitted its current waiting screen review")
			}
		}
		if (suffix == "" || suffix == "/review-access") && (strings.Contains(body, "owner-only-setting") || strings.Contains(body, "another-owner-box")) {
			t.Fatal("guest response disclosed environment values or another box")
		}
	}
	if status, _ := h.call(h.rest, http.MethodGet, "/v1/boxes/"+b.ID+"/review-access", "", nil, nil); status != http.StatusUnauthorized {
		t.Fatalf("unauthenticated metadata returned HTTP %d", status)
	}
	if status, body := h.call(h.rest, http.MethodPost, "/v1/boxes/"+b.ID+"/wake", token, nil, nil); status != http.StatusOK || strings.Contains(body, "owner-only-setting") {
		t.Fatalf("guest wake returned HTTP %d or exposed settings", status)
	}
	for _, path := range []string{"/v1/boxes/" + b.ID + "/view-token", "/v1/transcription/token"} {
		status, body := h.call(h.rest, http.MethodPost, path, token, nil, nil)
		var reply struct{ Token string }
		if json.Unmarshal([]byte(body), &reply) != nil || status != http.StatusOK || reply.Token != token {
			t.Fatal("guest token exchange must retain the original review capability")
		}
	}
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/v1/boxes"}, {http.MethodPost, "/v1/boxes"},
		{http.MethodPost, "/v1/boxes/" + b.ID + "/exec"}, {http.MethodDelete, "/v1/boxes/" + b.ID},
		{http.MethodPut, "/v1/boxes/" + b.ID + "/orientation"}, {http.MethodPost, "/v1/boxes/" + b.ID + "/sync"},
		{http.MethodPost, "/v1/boxes/" + b.ID + "/takeover"}, {http.MethodPost, "/v1/boxes/" + b.ID + "/messages"},
		{http.MethodGet, "/v1/secrets"}, {http.MethodPut, "/v1/secrets/EXAMPLE"},
		{http.MethodGet, "/v1/versions"}, {http.MethodPost, "/v1/agents/guest/heartbeat"},
	} {
		status, _ := h.call(h.rest, tc.method, tc.path, token, []byte(`{}`), nil)
		if status != http.StatusForbidden {
			t.Fatalf("forbidden %s action returned HTTP %d", tc.method, status)
		}
	}
	other := h.readyBox(Principal{TenantID: b.TenantID, Plan: PlanPro}, nil, nil)
	if status, _ := h.call(h.rest, http.MethodGet, "/v1/boxes/"+other.ID, token, nil, nil); status != http.StatusUnauthorized {
		t.Fatalf("another box in the same tenant returned HTTP %d", status)
	}
	request := httptest.NewRequest(http.MethodGet, "/", nil)
	request.Header.Set("Authorization", "Bearer "+token)
	if _, err := (fakeKeyAuth{}).Authenticate(request); err == nil {
		t.Fatal("review access became a general API identity")
	}
}

// The box list carries no hand-over link: people get the short link from the AI's hand-over, Ready for you and reminder mails; someone who came in with a link cannot get a link to share on either.
func TestOwnerBoxListCarriesNoReviewShareURLAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	tenant, key := seedTenant(t, h.pool, "review-share-owner", PlanPro, 95002)
	b := h.readyBox(tenant, nil, nil)
	if _, err := h.store.InsertReview(ctx, &Review{ID: NewID(), BoxID: b.ID, TenantID: b.TenantID, What: "Try the page"}); err != nil {
		t.Fatal(err)
	}
	rev, err := h.store.GetWaitingReviewByBox(ctx, b.ID)
	if err != nil {
		t.Fatal(err)
	}
	listed := func() *reviewView {
		t.Helper()
		status, body := h.call(h.rest, http.MethodGet, "/v1/boxes", key, nil, nil)
		var reply struct{ Boxes []boxSummary }
		if status != http.StatusOK || json.Unmarshal([]byte(body), &reply) != nil {
			t.Fatalf("owner list returned HTTP %d", status)
		}
		for _, sum := range reply.Boxes {
			if sum.ID == b.ID {
				return sum.Review
			}
		}
		t.Fatal("box missing from owner list")
		return nil
	}
	if got := listed(); got == nil || got.ShareURL != "" {
		t.Fatalf("owner list carries a share URL: %+v", got)
	}
	token := h.svc.ReviewAccessToken(b, rev)
	if status, body := h.call(h.rest, http.MethodGet, "/v1/boxes/"+b.ID+"/review-access", token, nil, nil); status != http.StatusOK || strings.Contains(body, "shareUrl") {
		t.Fatalf("guest metadata returned HTTP %d or re-shared the link", status)
	}
}

func TestReviewAccessLifetimeAgainstPostgres(t *testing.T) {
	for _, change := range []string{"cancelled", "terminated", "expired", "overlong signed expiry"} {
		t.Run(change, func(t *testing.T) {
			h, b, rev, token := reviewAccessFixture(t)
			ctx := context.Background()
			if _, _, err := h.svc.AuthorizeReviewAccessToken(ctx, b.ID, token); err != nil {
				t.Fatal("waiting review denied")
			}
			switch change {
			case "cancelled":
				_ = h.store.CancelWaitingReviewsByBox(ctx, b.ID, ReviewClosedByStop, "test")
			case "terminated":
				_, _ = h.pool.Exec(`UPDATE boxes SET status='terminated' WHERE id=$1`, b.ID)
			case "expired":
				h.svc.now = func() time.Time { return rev.CreatedAt.Add(ReviewAccessTTL + time.Second) }
			case "overlong signed expiry":
				token = h.signer.MintReviewAccessToken(b.ID, rev.ID, rev.CreatedAt.Add(ReviewAccessTTL+time.Hour))
			}
			if _, _, err := h.svc.AuthorizeReviewAccessToken(ctx, b.ID, token); err == nil {
				t.Fatal("unavailable review capability still authorizes")
			}
			if status, _ := h.call(h.rest, http.MethodGet, "/v1/boxes/"+b.ID, token, nil, nil); status != http.StatusUnauthorized {
				t.Fatalf("unavailable review GET returned HTTP %d", status)
			}
		})
	}
}

// The same link follows the same box's next version: after feedback is sent (ending this one) the AI hands over a new one, or a new one directly replaces this one,
// and someone with the old link opens the new one, with feedback and Passed recorded on it; until the new one is handed over, the link opens the original one.
func TestReviewAccessFollowsTheBoxsNextReviewAgainstPostgres(t *testing.T) {
	for _, how := range []string{"after done", "superseded"} {
		t.Run(how, func(t *testing.T) {
			h, b, rev, token := reviewAccessFixture(t)
			ctx := context.Background()
			if how == "after done" {
				if _, err := h.svc.FinishReview(ctx, b, rev.ID, nil); err != nil {
					t.Fatal(err)
				}
				if _, got, err := h.svc.AuthorizeReviewAccessToken(ctx, b.ID, token); err != nil || got.ID != rev.ID {
					t.Fatalf("a finished review closed the link before a next version exists: %v", err)
				}
			}
			time.Sleep(2 * time.Millisecond)
			next := &Review{ID: NewID(), BoxID: b.ID, TenantID: b.TenantID, What: "next version", Screen: true}
			if _, err := h.store.InsertReview(ctx, next); err != nil {
				t.Fatal(err)
			}
			_, got, err := h.svc.AuthorizeReviewAccessToken(ctx, b.ID, token)
			if err != nil || got.ID != next.ID {
				t.Fatalf("old link did not follow to the next version: %v", err)
			}
			status, raw := h.call(h.rest, http.MethodGet, "/v1/boxes/"+b.ID+"/review-access", token, nil, nil)
			var info struct {
				Review struct {
					ID       string `json:"id"`
					ShareURL string `json:"shareUrl"`
				} `json:"review"`
			}
			if status != http.StatusOK || json.Unmarshal([]byte(raw), &info) != nil || info.Review.ID != next.ID {
				t.Fatalf("review-access with the old link returned HTTP %d %s", status, raw)
			}
			if !strings.Contains(info.Review.ShareURL, "/review/"+b.ID+"/"+next.ID+"#") {
				t.Fatalf("followed review gave no share URL for the next version: %q", info.Review.ShareURL)
			}
			if status := reviewGuestReport(t, h, b, token, "another-review"); status != http.StatusForbidden {
				t.Fatalf("foreign review report through a followed link returned HTTP %d", status)
			}
			if status := reviewGuestReport(t, h, b, token, rev.ID); status != http.StatusOK {
				t.Fatalf("report through the old link returned HTTP %d", status)
			}
			var stored HumanReport
			var payload []byte
			if err := h.pool.QueryRow(`SELECT report FROM box_messages WHERE box_id=$1 ORDER BY at DESC LIMIT 1`, b.ID).Scan(&payload); err != nil || json.Unmarshal(payload, &stored) != nil || stored.ReviewID != next.ID {
				t.Fatal("report through the old link was not recorded on the next version")
			}
		})
	}
}

func TestReviewAccessURLKeepsCapabilityInFragment(t *testing.T) {
	s := NewService(Deps{Signer: testSigner(t), AppURL: "https://app.example.test/", Now: func() time.Time { return time.Unix(1800000000, 0) }})
	b := &Box{ID: "box-a", TenantID: "owner", Status: StatusReady}
	rev := &Review{ID: "review-a", BoxID: b.ID, TenantID: b.TenantID, Status: ReviewWaiting, CreatedAt: s.now()}
	u, err := url.Parse(s.ReviewAccessURL(b, rev))
	if err != nil || u.Path != "/review/box-a/review-a" || u.RawQuery != "" || !strings.HasPrefix(u.Fragment, "rv1.") {
		t.Fatal("review link must carry its capability only in the fragment")
	}
	rev.Status = ReviewDone
	if s.ReviewAccessURL(b, rev) != "" {
		t.Fatal("finished review minted a share link")
	}
}

// Issuing a link and checking a link follow the same rule (reviewLinkOpen): a box still running, or archived (opening it restores the cold snapshot), gets a link;
// one closed without a cold snapshot, interrupted, or stopping does not.
func TestReviewAccessURLFollowsTheBoxsLinkState(t *testing.T) {
	s := NewService(Deps{Signer: testSigner(t), AppURL: "https://app.example.test/", Now: func() time.Time { return time.Unix(1800000000, 0) }})
	for _, tc := range []struct {
		name string
		box  Box
		link bool
	}{
		{"ready", Box{Status: StatusReady}, true},
		{"frozen", Box{Status: StatusFrozen}, true},
		{"archived", Box{Status: StatusTerminated, ColdURI: "s3://cold/box-a/1"}, true},
		{"terminated", Box{Status: StatusTerminated}, false},
		{"interrupted", Box{Status: StatusInterrupted}, false},
		{"stopping", Box{Status: StatusStopping}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := tc.box
			b.ID, b.TenantID = "box-a", "owner"
			rev := &Review{ID: "review-a", BoxID: b.ID, TenantID: b.TenantID, Status: ReviewWaiting, CreatedAt: s.now()}
			if got := s.ReviewAccessURL(&b, rev) != ""; got != tc.link || reviewLinkOpen(&b) != tc.link {
				t.Fatalf("%s box: share link %v, want %v", tc.name, got, tc.link)
			}
		})
	}
}

func reviewGuestReport(t *testing.T, h *harness, b *Box, token, reviewID string) int {
	t.Helper()
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	raw, _ := json.Marshal(HumanReport{ID: "guest-report", ReviewID: reviewID, Text: "The save button works"})
	_ = form.WriteField("report", string(raw))
	_ = form.Close()
	req := httptest.NewRequest(http.MethodPost, "/v1/boxes/"+b.ID+"/reports", &body)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", form.FormDataContentType())
	w := httptest.NewRecorder()
	h.rest.ServeHTTP(w, req)
	return w.Code
}

// Real Postgres/REST and disk-backed multipart processing; the recognizable MP4
// bytes and artifact store are unit fixtures, not an App/native playback E2E.
func TestReviewAccessDiskBackedReportAndAbortCleanupAgainstPostgres(t *testing.T) {
	root := filepath.Join(os.TempDir(), "parallelpreview-e2e")
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	dir, err := os.MkdirTemp(root, "guest-multipart-")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", dir)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	for _, tc := range []struct {
		name, raw string
		status    int
	}{
		{name: "complete large recording", status: http.StatusOK},
		{name: "invalid report JSON", raw: "{", status: http.StatusBadRequest},
		{name: "different review", raw: `{"id":"large-guest-report","reviewId":"another-review","text":"recording"}`, status: http.StatusForbidden},
		{name: "downstream missing attachment", raw: `{"id":"large-guest-report","text":"recording","recordings":[{"video":"missing"}]}`, status: http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, b, rev, token := reviewAccessFixture(t)
			video := make([]byte, 5<<20)
			copy(video[4:8], "ftyp")
			video[len(video)-1] = 0x7b // Confirm the complete file survived the handoff.
			raw := tc.raw
			if raw == "" {
				encoded, err := json.Marshal(HumanReport{ID: "large-guest-report", Text: "Read the complete recording", Recordings: []json.RawMessage{json.RawMessage(`{"id":"large-recording","video":"video","durationMs":13157,"transcript":[{"startMs":4331,"endMs":7031,"text":"still loading"}]}`)}})
				if err != nil {
					t.Fatal(err)
				}
				raw = string(encoded)
			}
			var body bytes.Buffer
			form := multipart.NewWriter(&body)
			if err := form.WriteField("report", raw); err != nil {
				t.Fatal(err)
			}
			part, err := form.CreateFormFile("video", "recording.mp4")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := part.Write(video); err != nil {
				t.Fatal(err)
			}
			if err := form.Close(); err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequest(http.MethodPost, "/v1/boxes/"+b.ID+"/reports", &body)
			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set("Content-Type", form.FormDataContentType())
			if err := req.ParseMultipartForm(4 << 20); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = req.MultipartForm.RemoveAll() })
			file, err := req.MultipartForm.File["video"][0].Open()
			if err != nil {
				t.Fatal(err)
			}
			disk, ok := file.(*os.File)
			if !ok {
				file.Close()
				t.Fatal("large recording fixture did not spill to a real temporary file")
			}
			tempPath := disk.Name()
			file.Close()
			if _, err := os.Stat(tempPath); err != nil {
				t.Fatalf("multipart file missing before handlers: %v", err)
			}
			out := httptest.NewRecorder()
			h.rest.ServeHTTP(out, req)
			if out.Code != tc.status {
				t.Fatalf("large guest report: %d %s; want %d", out.Code, out.Body.String(), tc.status)
			}
			if _, err := os.Stat(tempPath); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("handler did not remove disk multipart file: %v", err)
			}
			messages, err := h.store.ListBoxMessages(context.Background(), b.ID, 10)
			if err != nil {
				t.Fatal(err)
			}
			artifacts := h.svc.artifacts.(*fakeArtifacts)
			if tc.status == http.StatusOK {
				if len(messages) != 1 || messages[0].Report == nil || messages[0].Report.ReviewID != rev.ID {
					t.Fatalf("complete recording did not enter the exact review queue: %+v", messages)
				}
				stored, err := artifacts.Get(context.Background(), messages[0].Report.Files["video"].Key)
				if err != nil || !bytes.Equal(stored, video) {
					t.Fatalf("complete video bytes were not stored: bytes=%d err=%v", len(stored), err)
				}
			} else {
				artifacts.mu.Lock()
				count := len(artifacts.puts)
				artifacts.mu.Unlock()
				if len(messages) != 0 || count != 0 {
					t.Fatalf("aborted recording left a queued report or artifact: messages=%d artifacts=%d", len(messages), count)
				}
			}
		})
	}
}

func TestReviewAccessReportAndDoneAreReviewBoundAgainstPostgres(t *testing.T) {
	h, b, rev, token := reviewAccessFixture(t)
	if status := reviewGuestReport(t, h, b, token, "another-review"); status != http.StatusForbidden {
		t.Fatalf("foreign review report returned HTTP %d", status)
	}
	if status, _ := h.call(h.rest, http.MethodPost, "/v1/boxes/"+b.ID+"/review/done", token, []byte(`{"reviewId":"another-review"}`), nil); status != http.StatusForbidden {
		t.Fatalf("foreign review completion returned HTTP %d", status)
	}
	if status := reviewGuestReport(t, h, b, token, ""); status != http.StatusOK {
		t.Fatalf("current review report returned HTTP %d", status)
	}
	var stored HumanReport
	var raw []byte
	if err := h.pool.QueryRow(`SELECT report FROM box_messages WHERE box_id=$1`, b.ID).Scan(&raw); err != nil || json.Unmarshal(raw, &stored) != nil || stored.ReviewID != rev.ID {
		t.Fatal("report did not bind its original review")
	}
	// Others with the same link may still be trying it: submitting feedback does not take audio away; it is revoked only when the AI hands over the next one, the box stops, or it expires
	if status, _ := h.call(h.rest, http.MethodPost, "/v1/transcription/token", token, nil, nil); status != http.StatusOK {
		t.Fatal("a submitted review took audio away from others holding the link")
	}
}

func TestReviewAccessCompletionDefaultsToBoundReviewAgainstPostgres(t *testing.T) {
	h, b, rev, token := reviewAccessFixture(t)
	status, _ := h.call(h.rest, http.MethodPost, "/v1/boxes/"+b.ID+"/review/done", token, []byte(`{}`), nil)
	if status != http.StatusOK {
		t.Fatalf("guest review completion returned HTTP %d", status)
	}
	var storedStatus string
	err := h.pool.QueryRow(`SELECT status FROM reviews WHERE id=$1`, rev.ID).Scan(&storedStatus)
	if err != nil || storedStatus != ReviewDone {
		t.Fatal("guest completion did not close the bound review")
	}
	if _, got, err := h.svc.AuthorizeReviewAccessToken(context.Background(), b.ID, token); err != nil || got.ID != rev.ID {
		t.Fatalf("one guest's completion closed the link for the others: %v", err)
	}
}

// A hand-over link still opens after its round ends: one ended with "Reviewed, passed" carries passed and the page shows it passed; one ended by a report is not a pass, and the report box stays open for follow-ups.
func TestReviewAccessTellsWhetherTheReviewPassedAgainstPostgres(t *testing.T) {
	read := func(h *harness, b *Box, token string) reviewView {
		t.Helper()
		status, body := h.call(h.rest, http.MethodGet, "/v1/boxes/"+b.ID+"/review-access", token, nil, nil)
		var meta boxSummary
		if status != http.StatusOK || json.Unmarshal([]byte(body), &meta) != nil || meta.Review == nil {
			t.Fatalf("review-access HTTP %d: %s", status, body)
		}
		return *meta.Review
	}
	h, b, _, token := reviewAccessFixture(t)
	if got := read(h, b, token); got.Status != ReviewWaiting || got.Passed {
		t.Fatalf("waiting review: %+v", got)
	}
	if status, _ := h.call(h.rest, http.MethodPost, "/v1/boxes/"+b.ID+"/review/done", token, []byte(`{}`), nil); status != http.StatusOK {
		t.Fatalf("review done HTTP %d", status)
	}
	if got := read(h, b, token); got.Status != ReviewDone || !got.Passed {
		t.Fatalf("passed review: %+v", got)
	}

	h, b, _, token = reviewAccessFixture(t)
	if status := reviewGuestReport(t, h, b, token, ""); status != http.StatusOK {
		t.Fatalf("report HTTP %d", status)
	}
	if got := read(h, b, token); got.Status != ReviewDone || got.Passed {
		t.Fatalf("reported review: %+v", got)
	}
}

func dialReviewGuest(t *testing.T, address string) *websocket.Conn {
	t.Helper()
	conn, reply, err := websocket.DefaultDialer.Dial(address, nil)
	if err != nil {
		status := 0
		if reply != nil {
			status = reply.StatusCode
		}
		t.Fatalf("guest WebSocket handshake returned HTTP %d", status)
	}
	t.Cleanup(func() { conn.Close() })
	return conn
}

func TestReviewAccessRelayScopeAndRevocationAgainstPostgres(t *testing.T) {
	h, b, rev, token := reviewAccessFixture(t)
	h.boxd.mu.Lock()
	h.boxd.holdScreencast = true
	h.boxd.mu.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	relayDone := make(chan struct{})
	go func() { h.relay.Run(ctx); close(relayDone) }()
	defer func() { cancel(); <-relayDone }()
	if _, err := h.svc.Exec(ctx, b, ExecRequest{Cmd: "true"}); err != nil {
		t.Fatal("waiting review alone paused the AI")
	}
	ownerTakeover, err := h.svc.RequestTakeover(ctx, b, "owner-only", false)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h.rest)
	defer srv.Close()
	ws := "ws" + strings.TrimPrefix(srv.URL, "http")
	screen := dialReviewGuest(t, ws+"/v1/boxes/"+b.ID+"/screencast?r="+token)
	for _, kind := range []string{"status", "hello"} {
		msg := readEvent(t, screen)
		if msg["type"] != kind || msg["takeover"] != nil {
			t.Fatal("guest stream disclosed general takeover or omitted handshake")
		}
	}
	if _, err := h.svc.Exec(ctx, b, ExecRequest{Cmd: "true"}); err == nil {
		t.Fatal("AI execution continued while the guest was operating its screen")
	} else {
		var ue *UserError
		if !errors.As(err, &ue) || ue.Status != http.StatusLocked {
			t.Fatalf("guest screen AI lock returned %v", err)
		}
	}
	input := dialReviewGuest(t, ws+"/v1/boxes/"+b.ID+"/input?r="+token)
	status, _ := h.call(h.rest, http.MethodPost, "/v1/boxes/"+b.ID+"/input?r="+token, "", []byte(`{"type":"click","x":10,"y":20}`), nil)
	if status != http.StatusNoContent {
		t.Fatalf("guest input POST HTTP %d", status)
	}
	bad := dialReviewGuest(t, ws+"/v1/boxes/"+b.ID+"/input?r="+strings.Replace(token, rev.ID, "foreign-review", 1))
	if _, code := readUntilClosed(bad, 2*time.Second); code != closeUnauthorized {
		t.Fatalf("tampered review WS close=%d", code)
	}
	ownerToken := h.signer.MintTakeoverToken(b.ID, time.Now().Add(time.Hour), ownerTakeover.ID)
	mixed := dialReviewGuest(t, ws+"/v1/boxes/"+b.ID+"/input?r="+strings.Replace(token, rev.ID, "foreign-review", 1)+"&t="+ownerToken)
	if _, code := readUntilClosed(mixed, 2*time.Second); code != closeUnauthorized {
		t.Fatalf("invalid review fell back to owner auth, WS close=%d", code)
	}
	// One person finishes reviewing; others with the same link can still use the screen (the AI has not handed over the next one)
	otherTask := h.task()
	if _, err := otherTask.svc.FinishReview(ctx, b, rev.ID, nil); err != nil {
		t.Fatal(err)
	}
	if status, _ := h.call(h.rest, http.MethodPost, "/v1/boxes/"+b.ID+"/input?r="+token, "", []byte(`{"type":"click","x":10,"y":20}`), nil); status != http.StatusNoContent {
		t.Fatalf("a finished review closed the screen for others holding the link: HTTP %d", status)
	}
	// This one is closed (same as when the box stops and no longer lets anyone in): open guest connections on every task must be closed
	if _, err := otherTask.pool.Exec(`UPDATE reviews SET status='cancelled' WHERE id=$1`, rev.ID); err != nil {
		t.Fatal(err)
	}
	if _, code := readUntilClosed(screen, 3*time.Second); code != closeReturned {
		t.Fatalf("completed guest screen close=%d", code)
	}
	if _, code := readUntilClosed(input, 3*time.Second); code != closeReturned {
		t.Fatalf("completed guest input close=%d", code)
	}
	if status, _ := h.call(h.rest, http.MethodPost, "/v1/boxes/"+b.ID+"/input?r="+token, "", []byte(`{}`), nil); status != http.StatusUnauthorized {
		t.Fatal("a withdrawn review still accepts input POST")
	}
	for deadline := time.Now().Add(3 * time.Second); h.boxdViewers() != 0 && time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
	}
	if _, err := h.svc.Exec(ctx, b, ExecRequest{Cmd: "true"}); err != nil {
		t.Fatal("AI execution did not resume after the guest screen closed")
	}
}

func TestReviewAccessRelayCannotReachAnotherBoxAgainstPostgres(t *testing.T) {
	h, b, _, token := reviewAccessFixture(t)
	other := h.readyBox(Principal{TenantID: b.TenantID, Plan: PlanPro}, nil, nil)
	srv := httptest.NewServer(h.rest)
	defer srv.Close()
	ws := "ws" + strings.TrimPrefix(srv.URL, "http")
	for _, path := range []string{"/input", "/screencast"} {
		conn := dialReviewGuest(t, ws+"/v1/boxes/"+other.ID+path+"?r="+token)
		if _, code := readUntilClosed(conn, 2*time.Second); code != closeUnauthorized {
			t.Fatalf("cross-box WS close=%d", code)
		}
	}
	if status, _ := h.call(h.rest, http.MethodPost, "/v1/boxes/"+other.ID+"/input?r="+token, "", []byte(`{}`), nil); status != http.StatusUnauthorized {
		t.Fatal("cross-box input POST accepted")
	}
}

func TestReviewAccessTranscriptionRevokesWithReviewAgainstPostgres(t *testing.T) {
	h, b, rev, token := reviewAccessFixture(t)
	h.relay.SetTranscription(echoSpeech{})
	srv := httptest.NewServer(h.rest)
	defer srv.Close()
	ws := "ws" + strings.TrimPrefix(srv.URL, "http")
	conn := dialReviewGuest(t, ws+"/v1/transcription?r="+token)
	_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"input_audio_buffer.append","audio":"AAAA"}`))
	if readEvent(t, conn)["tenant"] != b.TenantID {
		t.Fatal("guest audio did not reach speech to text")
	}
	// Reviewed but others are still trying it: audio still opens
	if _, err := h.svc.FinishReview(context.Background(), b, rev.ID, nil); err != nil {
		t.Fatal(err)
	}
	dialReviewGuest(t, ws+"/v1/transcription?r="+token).Close()
	// Closed only when this one is closed
	if _, err := h.pool.Exec(`UPDATE reviews SET status='cancelled' WHERE id=$1`, rev.ID); err != nil {
		t.Fatal(err)
	}
	if _, code := readUntilClosed(conn, 3*time.Second); code != closeUnauthorized {
		t.Fatalf("withdrawn review transcription close=%d", code)
	}
	_, response, err := websocket.DefaultDialer.Dial(ws+"/v1/transcription?r="+token, nil)
	if err == nil || response == nil || response.StatusCode != http.StatusUnauthorized {
		t.Fatal("a withdrawn review can reopen transcription")
	}
}

// In the browser, "Go in" opens the product with a token only for a boxd that injects the review toolbar: box data carries reviewBar from the features boxd reports.
func TestReviewAccessReportsWhetherTheProductPageGetsTheReviewBar(t *testing.T) {
	h := newHarness(t)
	tenant, _ := seedTenant(t, h.pool, "review-bar-owner", PlanPro, 95002)
	for _, tc := range []struct {
		features []string
		want     bool
	}{
		{[]string{FeatureTargetPort, FeatureScenePorts, FeatureWebMark}, false},
		{[]string{FeatureTargetPort, FeatureScenePorts, FeatureWebMark, FeatureReviewBar}, true},
	} {
		b := h.readyBox(tenant, nil, tc.features)
		rev := &Review{ID: NewID(), BoxID: b.ID, TenantID: b.TenantID, What: "Try the page"}
		if _, err := h.store.InsertReview(context.Background(), rev); err != nil {
			t.Fatal(err)
		}
		rev, err := h.store.GetWaitingReviewByBox(context.Background(), b.ID)
		if err != nil {
			t.Fatal(err)
		}
		status, body := h.call(h.rest, http.MethodGet, "/v1/boxes/"+b.ID+"/review-access", h.svc.ReviewAccessToken(b, rev), nil, nil)
		var meta boxSummary
		if status != http.StatusOK || json.Unmarshal([]byte(body), &meta) != nil || meta.ReviewBar != tc.want {
			t.Fatalf("features %v: reviewBar=%v want %v (HTTP %d)", tc.features, meta.ReviewBar, tc.want, status)
		}
	}
}

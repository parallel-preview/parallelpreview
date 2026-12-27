package mcp

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/parallel-preview/parallelpreview/server/boxes"
	"github.com/parallel-preview/parallelpreview/server/db"
	"github.com/parallel-preview/parallelpreview/server/migrations"
)

// Artifact bytes/signing are a unit fixture; the MCP transport and Postgres are real.
type reportArtifacts struct {
	boxes.Artifacts
	mu   sync.Mutex
	fail bool
	sign int
	puts map[string]string // Put key → contentType + "\n" + content
}

func (a *reportArtifacts) Get(context.Context, string) ([]byte, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.fail {
		return nil, errors.New("image unavailable")
	}
	var frame bytes.Buffer
	if err := png.Encode(&frame, image.NewRGBA(image.Rect(0, 0, 4, 4))); err != nil {
		return nil, err
	}
	return frame.Bytes(), nil
}

func (a *reportArtifacts) PresignGetStable(_ context.Context, key string, _ time.Duration) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.sign++
	return fmt.Sprintf("https://artifacts.example.test/%s?read=%d", key, a.sign), nil
}

func reportMCP(t *testing.T) (*Server, *sql.DB, *boxes.Box, *reportArtifacts) {
	t.Helper()
	uri := os.Getenv("TEST_POSTGRES_URI")
	if uri == "" {
		t.Skip("TEST_POSTGRES_URI not set")
	}
	ctx := context.Background()
	const schema = "control_test_mcp_report"
	pool, err := db.Open(ctx, uri, schema)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.ExecContext(ctx, `DROP SCHEMA IF EXISTS `+schema+` CASCADE`); err != nil {
		t.Fatal(err)
	}
	if err := db.Migrate(ctx, pool, schema, migrations.FS); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(`DROP SCHEMA ` + schema + ` CASCADE`)
		pool.Close()
	})
	for _, q := range []string{
		`INSERT INTO tenants (id, github_user_id, github_login) VALUES ('t-report', 801, 'report'), ('t-other', 802, 'other')`,
		`INSERT INTO member_bindings (tenant_id, member_id) VALUES ('t-report', 'm-report'), ('t-other', 'm-other')`,
		`INSERT INTO boxes (id, tenant_id, status, started_from, lifecycle, claimed_at, scene_host, box_token, scene_key, placement_kind, agent_id, services) VALUES
		 ('reportbox01', 't-report', 'terminated', 'spare', 'spot', now(), 'h1', 'tok1', 'k3y9x2m8p1', 'microvm', 'holder', '[{"name":"web","port":5173,"web":true}]')`,
	} {
		if _, err := pool.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	store := boxes.NewStore(pool)
	artifacts := &reportArtifacts{}
	signer, err := boxes.NewSigner("unit-mcp-report-secret-at-least-16-chars")
	if err != nil {
		t.Fatal(err)
	}
	svc := boxes.NewService(boxes.Deps{Store: store, Artifacts: artifacts, Signer: signer, Domain: "box.test", AppURL: "https://app.example.test", ShortLinks: echoShortLinks{}, Member: store.TenantMember})
	s := New(svc, fakeAuth{keys: map[string]boxes.Principal{"report-key": {TenantID: "t-report"}, "other-key": {TenantID: "t-other"}}}, NewLogsForwarder("", "", "test"), "test")
	b, err := store.GetOwned(ctx, "t-report", "reportbox01")
	if err != nil {
		t.Fatal(err)
	}
	return s, pool, b, artifacts
}

// echoShortLinks stands in for the hosted short-link service: the returned URL carries the creator, the target and
// the key in its query, so tests can read them back from the URL handed out.
type echoShortLinks struct{}

func (echoShortLinks) ShortLink(_ context.Context, member, source, target, key string) (string, error) {
	return "https://pp.example.test/go/" + source + "?" + url.Values{"member": {member}, "to": {target}, "key": {key}}.Encode(), nil
}

func insertReport(t *testing.T, pool *sql.DB, b *boxes.Box, reportID, reviewID string) {
	t.Helper()
	ctx := context.Background()
	report := boxes.HumanReport{
		ID: reportID, ReviewID: reviewID, Text: "登入仍然卡住",
		Notes:      []json.RawMessage{json.RawMessage(`{"image":"frame","text":"看圈選處"}`)},
		Recordings: []json.RawMessage{json.RawMessage(`{"id":"rec-1","video":"video","durationMs":13157,"transcript":[{"startMs":4331,"endMs":7031,"text":"一直 loading"}]}`)},
		Files:      map[string]boxes.ReportFile{"frame": {Key: "frames/1", ContentType: "image/png"}, "video": {Key: "recordings/1", ContentType: "video/mp4"}},
	}
	raw, _ := json.Marshal(report)
	images, _ := json.Marshal([]boxes.MessageImage{{Key: "frames/1", ContentType: "image/png"}})
	tx, err := pool.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `INSERT INTO box_messages (tenant_id,box_id,sender,text,images,report,report_id) VALUES ($1,$2,'human','Review feedback',$3,$4,$5)`, b.TenantID, b.ID, images, raw, reportID); err != nil {
		t.Fatal(err)
	}
	if reviewID != "" {
		if _, err := tx.ExecContext(ctx, `UPDATE reviews SET status='done',closed_at=now() WHERE id=$1 AND box_id=$2`, reviewID, b.ID); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func TestMCPReportReplayAndFailedPreparationAgainstPostgres(t *testing.T) {
	s, pool, b, artifacts := reportMCP(t)
	insertReport(t, pool, b, "report-1", "")
	ctx := boxes.WithAgentID(context.Background(), "holder")
	artifacts.fail = true
	res := s.withMessages(ctx, b, map[string]any{"ok": true})
	if !strings.Contains(string(mustJSON(t, res)), "humanDeliveryError") {
		t.Fatalf("missing attachment must be visible, not silently skipped: %+v", res)
	}
	msgs, err := s.svc.Store().ListBoxMessages(ctx, b.ID, 10)
	if err != nil || len(msgs) != 1 || msgs[0].DeliveredAt != nil {
		t.Fatalf("failed preparation must keep the report pending: %+v %v", msgs, err)
	}
	artifacts.fail = false
	res = s.withMessages(ctx, b, map[string]any{"ok": true})
	if len(res.Content) != 2 || !strings.Contains(string(mustJSON(t, res)), "startMs") {
		t.Fatalf("pending report must carry the inline frame and timed transcript: %+v", res)
	}
	srv := httptest.NewServer(s)
	defer srv.Close()
	var previous string
	for i := 0; i < 2; i++ {
		_, out := rpc(t, srv, "report-key", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"sandbox_report","arguments":{"id":"reportbox01","reportId":"report-1"}}}`)
		result := out["result"].(map[string]any)
		content := result["content"].([]any)
		raw := string(mustJSON(t, result))
		if result["isError"] == true || len(content) != 2 || !strings.Contains(raw, "recordings/1?read=") || !strings.Contains(raw, "startMs") {
			t.Fatalf("durable replay must include files, transcript and image: %v", out)
		}
		if raw == previous {
			t.Fatal("report file URLs must be signed again when reread")
		}
		previous = raw
	}
	_, out := rpc(t, srv, "other-key", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"sandbox_report","arguments":{"id":"reportbox01","reportId":"report-1"}}}`)
	if out["result"].(map[string]any)["isError"] != true {
		t.Fatalf("another tenant must not read the report: %v", out)
	}
	current, err := s.svc.Store().GetOwned(ctx, b.TenantID, b.ID)
	if err != nil || current.AgentID != "holder" {
		t.Fatalf("reading must not claim the box: %+v %v", current, err)
	}
}

func TestMCPWebReviewShareURLIsScopedGuestEntryAgainstPostgres(t *testing.T) {
	s, pool, b, _ := reportMCP(t)
	ctx := context.Background()
	if _, err := pool.Exec(`UPDATE boxes SET status='ready' WHERE id=$1`, b.ID); err != nil {
		t.Fatal(err)
	}
	b.Status = boxes.StatusReady
	r := &boxes.Review{ID: "web-guest-round", BoxID: b.ID, TenantID: b.TenantID, What: "Try the web product", Screen: false, URL: s.svc.SceneURL(b)}
	if _, err := s.svc.Store().InsertReview(ctx, r); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(s)
	defer srv.Close()
	call := func() map[string]any {
		t.Helper()
		_, response := rpc(t, srv, "report-key", `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"sandbox_review","arguments":{"id":"reportbox01","reviewId":"web-guest-round","waitSec":0}}}`)
		result := response["result"].(map[string]any)
		if result["isError"] == true {
			t.Fatalf("web review: %v", response)
		}
		var payload map[string]any
		if err := json.Unmarshal([]byte(result["content"].([]any)[0].(map[string]any)["text"].(string)), &payload); err != nil {
			t.Fatal(err)
		}
		return payload
	}
	waiting := call()
	short, err := url.Parse(waiting["shareUrl"].(string))
	if err != nil || short.Host != "pp.example.test" || short.Path != "/go/review" || short.Query().Get("member") != "m-report" || short.Query().Get("key") != "review:"+r.ID {
		t.Fatalf("the person gets the box owner's short link: %v %v", waiting, err)
	}
	entry, err := url.Parse(short.Query().Get("to"))
	if err != nil || entry.Host != "app.example.test" || entry.Path != "/review/"+b.ID+"/"+r.ID || entry.RawQuery != "" || !strings.HasPrefix(entry.Fragment, "rv1.") {
		t.Fatalf("web product needs its scoped guest App entry: %v %v", waiting, err)
	}
	if stored, err := s.svc.Store().GetReview(ctx, b.TenantID, b.ID, r.ID); err != nil || stored.ShortURL != waiting["shareUrl"] {
		t.Fatalf("the short link is kept so every later hand-out gives the same one: %+v %v", stored, err)
	}
	claims, err := s.svc.Signer().VerifyReviewAccessToken(b.ID, entry.Fragment, time.Now())
	if err != nil || claims.ReviewID != r.ID {
		t.Fatalf("App entry is not bound to this exact review: %+v %v", claims, err)
	}
	if _, authorized, err := s.svc.AuthorizeReviewAccessToken(ctx, b.ID, entry.Fragment); err != nil || authorized.ID != r.ID {
		t.Fatalf("App entry cannot authorize a guest without membership: %+v %v", authorized, err)
	}
	// The review result never gives the AI the bare product URL: the person only gets shareUrl
	if _, ok := waiting["productUrl"]; ok || waiting["open"] != "web" {
		t.Fatalf("the review result must not carry a bare product URL: %v", waiting)
	}
	if _, err := s.svc.FinishReview(ctx, b, r.ID, nil); err != nil {
		t.Fatal(err)
	}
	closed := call()
	if closed["shareUrl"] != s.svc.BoxPageURL(b) || closed["productUrl"] != nil || closed["status"] != "done" {
		t.Fatalf("closed round must not publish a revoked guest capability: %v", closed)
	}
}

func TestMCPReviewProgressBeforeResultAndExactRoundAgainstPostgres(t *testing.T) {
	s, pool, b, _ := reportMCP(t)
	r := &boxes.Review{ID: "review-1", BoxID: b.ID, TenantID: b.TenantID, What: "請走一次登入流程"}
	if _, err := s.svc.Store().InsertReview(context.Background(), r); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(s)
	defer srv.Close()
	_, handed := rpc(t, srv, "report-key", `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"sandbox_review","arguments":{"id":"reportbox01","reviewId":"review-1","waitSec":0}}}`)
	if raw := string(mustJSON(t, handed)); !strings.Contains(raw, "review-1") || !strings.Contains(raw, "waiting") || !strings.Contains(raw, "shareUrl") || strings.Contains(raw, "productUrl") {
		t.Fatalf("an explicit zero wait must hand off immediately with shareUrl only: %v", handed)
	}
	progress := make(chan string, 1)
	result := make(chan map[string]any, 1)
	callErr := make(chan error, 1)
	go func() {
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/mcp", bytes.NewBufferString(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"sandbox_review","arguments":{"id":"reportbox01","reviewId":"review-1","waitSec":5},"_meta":{"progressToken":"wait-1"}}}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("Authorization", "Bearer report-key")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			callErr <- err
			return
		}
		defer resp.Body.Close()
		scanner := bufio.NewScanner(resp.Body)
		for scanner.Scan() {
			if !strings.HasPrefix(scanner.Text(), "data: ") {
				continue
			}
			var event map[string]any
			if err := json.Unmarshal([]byte(strings.TrimPrefix(scanner.Text(), "data: ")), &event); err != nil {
				callErr <- err
				return
			}
			if event["method"] == "notifications/progress" {
				select {
				case progress <- event["params"].(map[string]any)["message"].(string):
				default:
				}
			}
			if event["result"] != nil {
				result <- event["result"].(map[string]any)
				return
			}
		}
		callErr <- scanner.Err()
	}()
	select {
	case message := <-progress:
		if !strings.Contains(message, r.ID) || !strings.Contains(message, "https://") {
			t.Fatalf("progress must expose the exact review and usable entry before the result: %q", message)
		}
	case err := <-callErr:
		t.Fatalf("review transport: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("review did not expose its entry while waiting")
	}
	select {
	case out := <-result:
		t.Fatalf("review returned before the person submitted feedback: %v", out)
	default:
	}
	insertReport(t, pool, b, "report-from-wait", r.ID)
	select {
	case out := <-result:
		raw := string(mustJSON(t, out))
		if out["isError"] == true || !strings.Contains(raw, "report-from-wait") || !strings.Contains(raw, "fromHuman") || len(out["content"].([]any)) != 2 {
			t.Fatalf("foreground result must include the actual report and frame: %v", out)
		}
		var payload map[string]any
		if err := json.Unmarshal([]byte(out["content"].([]any)[0].(map[string]any)["text"].(string)), &payload); err != nil || payload["outcome"] != "report" || payload["status"] != "done" || payload["reportId"] != "report-from-wait" {
			t.Fatalf("report completion outcome: %v %v", payload, err)
		}
	case err := <-callErr:
		t.Fatalf("review transport: %v", err)
	case <-time.After(6 * time.Second):
		t.Fatal("review did not return the submitted report")
	}
	var count int
	if err := pool.QueryRow(`SELECT count(*) FROM reviews WHERE box_id=$1`, b.ID).Scan(&count); err != nil || count != 1 {
		t.Fatalf("resuming must not create another round: %d %v", count, err)
	}
}

func TestReviewCallerBudgetAgainstPostgres(t *testing.T) {
	s, pool, b, _ := reportMCP(t)
	r := &boxes.Review{ID: "budget-round", BoxID: b.ID, TenantID: b.TenantID, What: "Checked the flow"}
	if _, err := s.svc.Store().InsertReview(context.Background(), r); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(`UPDATE reviews SET status='done',closed_at=now() WHERE id=$1`, r.ID); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(s)
	defer srv.Close()
	for _, tc := range []struct {
		name, header string
		requested    *int
		want         int
	}{
		{name: "legacy default", want: 25},
		{name: "legacy explicit cannot override", requested: intPointer(1800), want: 25},
		{name: "configured default", header: "1800", want: 1800},
		{name: "configured explicit short", header: "1800", requested: intPointer(1), want: 1},
		{name: "invalid declaration", header: "oops", requested: intPointer(1800), want: 25},
		{name: "explicit handoff", requested: intPointer(0), want: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := map[string]any{"id": b.ID, "reviewId": r.ID}
			if tc.requested != nil {
				args["waitSec"] = *tc.requested
			}
			raw, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 2, "method": "tools/call", "params": map[string]any{"name": "sandbox_review", "arguments": args}})
			req, _ := http.NewRequest(http.MethodPost, srv.URL+"/mcp", bytes.NewReader(raw))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "application/json, text/event-stream")
			req.Header.Set("Authorization", "Bearer report-key")
			if tc.header != "" {
				req.Header.Set("X-Psbx-Review-Wait-Sec", tc.header)
			}
			res, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer res.Body.Close()
			body, err := io.ReadAll(res.Body)
			if err != nil {
				t.Fatal(err)
			}
			var result map[string]any
			if strings.Contains(res.Header.Get("Content-Type"), "application/json") {
				var event struct {
					Result struct {
						Content []struct {
							Text string `json:"text"`
						} `json:"content"`
					} `json:"result"`
				}
				if err := json.Unmarshal(body, &event); err != nil {
					t.Fatal(err)
				}
				if len(event.Result.Content) > 0 {
					if err := json.Unmarshal([]byte(event.Result.Content[0].Text), &result); err != nil {
						t.Fatal(err)
					}
				}
			}
			scanner := bufio.NewScanner(bytes.NewReader(body))
			for scanner.Scan() {
				line := scanner.Text()
				if !strings.HasPrefix(line, "data: ") {
					continue
				}
				var event struct {
					Result struct {
						Content []struct {
							Text string `json:"text"`
						} `json:"content"`
					} `json:"result"`
				}
				if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &event); err != nil {
					t.Fatal(err)
				}
				if len(event.Result.Content) > 0 {
					if err := json.Unmarshal([]byte(event.Result.Content[0].Text), &result); err != nil {
						t.Fatal(err)
					}
				}
			}
			if err := scanner.Err(); err != nil {
				t.Fatal(err)
			}
			if result["waitSec"] != float64(tc.want) || result["reviewId"] != r.ID || result["callerNote"] == nil {
				t.Fatalf("caller budget must constrain the effective wait with stable round identity: %v", result)
			}
		})
	}
}

func intPointer(v int) *int { return &v }

func TestReviewWaitReservesPreparationTime(t *testing.T) {
	for _, tc := range []struct {
		header string
		want   int
	}{{"", 25}, {"invalid", 25}, {"-1", 25}, {"0", 0}, {"1800", 1800}, {"9000", 1800}} {
		if got := reviewWaitBudget(tc.header); got != tc.want {
			t.Errorf("header %q = %d, want %d", tc.header, got, tc.want)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 34*time.Second)
	defer cancel()
	if got := reviewWaitWithinDeadline(ctx, 25); got > 9 || got < 8 {
		t.Fatalf("slow card preparation must reduce waiting and preserve media preparation: %d", got)
	}
}

// Reading back, by reviewId, a review that already has a report: even with waitSec 0 it returns reportId and
// fromHuman directly, rather than only status done, which would need sandbox_status for the reportId and then
// sandbox_report.
func TestMCPReviewResumeReturnsAFinishedReportWithoutWaitingAgainstPostgres(t *testing.T) {
	s, pool, b, _ := reportMCP(t)
	r := &boxes.Review{ID: "review-z", BoxID: b.ID, TenantID: b.TenantID, What: "Try the login"}
	if _, err := s.svc.Store().InsertReview(context.Background(), r); err != nil {
		t.Fatal(err)
	}
	insertReport(t, pool, b, "report-z", "review-z")
	srv := httptest.NewServer(s)
	defer srv.Close()
	_, out := rpc(t, srv, "report-key", `{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"sandbox_review","arguments":{"id":"reportbox01","reviewId":"review-z","waitSec":0}}}`)
	result := out["result"].(map[string]any)
	raw := string(mustJSON(t, result))
	if result["isError"] == true || !strings.Contains(raw, `\"reportId\": \"report-z\"`) || !strings.Contains(raw, "fromHuman") || !strings.Contains(raw, "登入仍然卡住") || !strings.Contains(raw, "feedbackHandling") {
		t.Fatalf("a resumed review with a report must return it even with waitSec 0: %s", raw)
	}
}

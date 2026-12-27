package mcp

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/parallel-preview/parallelpreview/server/boxes"
)

// tell_test.go: the message the AI relays to the person in handover and design results (tellThePerson). An external account learns
// that something is waiting only from the AI's reply.

// introPrefix starts the introduction used when the account has never opened a handover (no language chosen, so the product name is English).
const introPrefix = "ParallelPreview puts the versions I hand over in one row on the web"

func TestTellThePersonText(t *testing.T) {
	link := "https://app.example.test/review/b1/r1#rv1.x"
	how := boxes.HowItWorksURL("en")
	local := tellThePerson("ParallelPreview", link, how, replyLocal, false, false)
	remote := tellThePerson("ParallelPreview", link, how, replyCard, true, false)
	plain := tellThePerson("ParallelPreview", link, how, replyWait, false, false)
	screen := tellThePerson("ParallelPreview", link, how, replyLocal, false, true)
	for _, text := range []string{local, remote, plain} {
		for _, want := range []string{link, how, "no sign-in", "Laser pointer", "Ask AI to fix", "Reviewed, passed", "Send out to test"} {
			if !strings.Contains(text, want) {
				t.Fatalf("missing %q:\n%s", want, text)
			}
		}
	}
	if !strings.Contains(local, "comes back to this conversation") || strings.Contains(local, "come back here") {
		t.Fatalf("with the local adapter, feedback returns to the conversation by itself, so don't ask the person to come back:\n%s", local)
	}
	if !strings.Contains(remote, "Your feedback comes into this conversation by itself while it is open, and I will make the next version.") {
		t.Fatalf("hosts that show the card (ChatGPT, claude.ai, Codex in the plugin) bring feedback back through the card while the conversation is open; keep one neutral sentence:\n%s", remote)
	}
	if !strings.Contains(plain, "Your feedback reaches me here when I check for it, and I will make the next version.") || strings.Contains(plain, "by itself") {
		t.Fatalf("a direct URL connection without the card: the AI fetches feedback, so don't say it comes back by itself:\n%s", plain)
	}
	// Don't ask the person to do anything: not to come back and say so, not to return to a conversation or keep it open
	for _, text := range []string{local, remote, plain} {
		assertNoNotifyAsk(t, text)
	}
	if strings.HasPrefix(local, introPrefix) || !strings.HasPrefix(remote, introPrefix) {
		t.Fatal("the introduction is added only when the account has never opened a handover")
	}
	if zh := tellThePerson("平行驗收", link, how, replyCard, true, false); !strings.HasPrefix(zh, "平行驗收 puts the versions I hand over") {
		t.Fatalf("the introduction uses the product name in the account's language:\n%s", zh)
	}
	if !strings.Contains(local, "Press Use it") || strings.Contains(screen, "Use it") || !strings.Contains(screen, "screen streamed to you") || !strings.Contains(screen, "Ask AI to fix") {
		t.Fatalf("on the web, Use it opens the product; a link to a box's screen opens the app directly:\n%s\n%s", local, screen)
	}
	design := tellThePersonDesign("https://app.example.test/design/dsg_1", how, replyCard)
	for _, want := range []string{"https://app.example.test/design/dsg_1", how, "screen draft", "no sign-in is needed", "Ask AI to fix", "send this link to someone else", "with who sent it", "comes into this conversation by itself while it is open", "draw the next version"} {
		if !strings.Contains(design, want) {
			t.Fatalf("design text is missing %q:\n%s", want, design)
		}
	}
	plainDesign := tellThePersonDesign("https://app.example.test/design/dsg_1", how, replyWait)
	if !strings.Contains(plainDesign, "Your feedback reaches me here when I check for it, and I will draw the next version.") {
		t.Fatalf("without the card, the design text does not say feedback comes back by itself:\n%s", plainDesign)
	}
	for _, text := range []string{design, plainDesign, tellThePersonDesign("https://app.example.test/design/dsg_1", how, replyLocal)} {
		assertNoNotifyAsk(t, text)
	}
	if strings.Contains(tellThePersonNote, "coming back") {
		t.Fatalf("tellThePersonNote does not mention coming back to this conversation: %s", tellThePersonNote)
	}
}

// assertNoNotifyAsk: text for the person must not ask them to go tell the AI, return to the conversation, keep it open, or wait a minute.
func assertNoNotifyAsk(t *testing.T, text string) {
	t.Helper()
	for _, bad := range []string{"tell me", "come back", "keep it open", "within a minute", "in Codex", "you sent", "I sent my feedback"} {
		if strings.Contains(text, bad) {
			t.Fatalf("must not ask the person to do anything (%q):\n%s", bad, text)
		}
	}
}

func TestRelayNote(t *testing.T) {
	out := map[string]any{"note": "It is at the top of their app now.", "tellThePerson": "x", "unopenedHandovers": 3}
	relayNote(out, false)
	note := out["note"].(string)
	if !strings.HasPrefix(note, tellThePersonNote) || !strings.Contains(note, "It is at the top of their app now.") || !strings.Contains(note, "last 3 handovers") {
		t.Fatalf("the sentence to relay goes before the note and the unopened count after it: %q", note)
	}
	reported := map[string]any{"note": "The person's complete report is attached.", "tellThePerson": "x", "unopenedHandovers": 3}
	relayNote(reported, true)
	if _, ok := reported["tellThePerson"]; ok || reported["unopenedHandovers"] != nil || reported["note"] != "The person's complete report is attached." {
		t.Fatalf("once this round is over, the AI is not asked to relay the link again: %+v", reported)
	}
	plain := map[string]any{"note": "n"}
	relayNote(plain, false)
	if plain["note"] != "n" {
		t.Fatalf("without tellThePerson (a staff account's box) the note is left alone: %+v", plain)
	}
}

// An account that has never opened a handover gets the introduction; with two or more unopened in a row, the AI first asks the
// person whether they got the link.
func TestAddTellThePersonAgainstPostgres(t *testing.T) {
	s, pool, b, _ := reportMCP(t)
	ctx := context.Background()
	for _, q := range []string{
		`INSERT INTO reviews (id, box_id, tenant_id, status, what, created_at, closed_at) VALUES
			('tell-r1', 'reportbox01', 't-report', 'superseded', 'v1', now() - interval '3 hours', now() - interval '2 hours'),
			('tell-r2', 'reportbox01', 't-report', 'superseded', 'v2', now() - interval '2 hours', now() - interval '1 hour')`,
		`INSERT INTO reviews (id, box_id, tenant_id, status, what) VALUES ('tell-r3', 'reportbox01', 't-report', 'waiting', 'v3')`,
	} {
		if _, err := pool.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	r3 := &boxes.Review{ID: "tell-r3", BoxID: b.ID, TenantID: b.TenantID}
	link := "https://app.example.test/review/reportbox01/tell-r3#rv1.x"

	out := map[string]any{}
	s.addTellThePerson(ctx, out, b, r3, link, true, replyCard)
	tell, _ := out["tellThePerson"].(string)
	if !strings.HasPrefix(tell, introPrefix) || !strings.Contains(tell, link) || !strings.Contains(tell, "comes into this conversation by itself while it is open") || strings.Contains(tell, "tell me") {
		t.Fatalf("never opened: introduce; remote only says feedback arrives automatically while the conversation is open, without asking the person to come back: %q", tell)
	}
	if out["unopenedHandovers"] != 2 {
		t.Fatalf("neither of the previous two was opened: %+v", out)
	}
	resumed := map[string]any{}
	s.addTellThePerson(ctx, resumed, b, r3, link, false, replyCard)
	if resumed["unopenedHandovers"] != nil {
		t.Fatalf("coming back to the same handover with reviewId is not a new handover: %+v", resumed)
	}

	if _, err := pool.ExecContext(ctx, `UPDATE reviews SET opened_at = created_at + interval '5 minutes', opened_via = 'link' WHERE id = 'tell-r1'`); err != nil {
		t.Fatal(err)
	}
	out = map[string]any{}
	s.addTellThePerson(boxes.WithAgentID(ctx, "holder"), out, b, r3, link, true, replyLocal)
	tell, _ = out["tellThePerson"].(string)
	if strings.HasPrefix(tell, introPrefix) || !strings.Contains(tell, "comes back to this conversation") || out["unopenedHandovers"] != nil {
		t.Fatalf("one was opened: no introduction; a single unopened one is no reminder; the local adapter does not ask the person to come back: %+v", out)
	}

	staff := *b
	staff.Employee = true
	out = map[string]any{}
	s.addTellThePerson(ctx, out, &staff, r3, link, true, replyCard)
	if len(out) != 0 {
		t.Fatalf("a staff account's box is handed to the person by the hosted service itself: %+v", out)
	}
}

// The ChatGPT phone app waiting a full 10 minutes, and the feedback card's text in five languages: none ask the person to go tell the AI.
func TestNoAskToNotifyAI(t *testing.T) {
	if note := waitHereNote(waitHereWhy(replyWait, remoteCaller{}), 11*time.Minute); strings.Contains(note, "tell the person") || strings.Contains(note, "come back") || !strings.Contains(note, "do not ask the person") {
		t.Fatalf("after a full 10-minute wait, don't ask the person to come back and say so: %s", note)
	}
	for _, bad := range []string{"tell the AI you sent", "跟 AI 說一聲", "送ったことを AI に伝えて", "보냈다고 AI에게 말해", "báo cho AI biết", "Keep this conversation open", "この会話を開いておくと", "이 대화를 열어 두면", "Cứ để cuộc trò chuyện này mở"} {
		if strings.Contains(feedbackCardHTML, bad) {
			t.Fatalf("the feedback card must not ask the person to do anything: %q", bad)
		}
	}
	for _, want := range []string{"這個對話開著時，回饋會自動送進來。", "這張卡暫時連不上，連上後回饋會自動送進來。"} {
		if !strings.Contains(feedbackCardHTML, want) {
			t.Fatalf("feedback card is missing %q", want)
		}
	}
}

// A server on the person's own computer without another address: its links open there and nowhere else, so nothing says "phone".
func TestALinkOnlyThisComputerOpensSaysSo(t *testing.T) {
	const how = "https://parallelpreview.com/docs"
	for link, only := range map[string]bool{
		"http://localhost:7373/review/a/b": true, "http://127.0.0.1:7373/review/a/b": true, "http://a-k.localhost:7373/": true,
		"https://preview.example.com/review/a/b": false, "http://192.168.1.5:7373/review/a/b": false,
	} {
		for _, said := range []string{
			tellThePerson("ParallelPreview", link, how, replyLocal, false, false),
			tellThePerson("ParallelPreview", link, how, replyLocal, false, true),
			tellThePersonDesign(link, how, replyLocal),
		} {
			if strings.Contains(said, "Open it on your phone or computer") == only || strings.Contains(said, "Open it on the computer ParallelPreview runs on") != only {
				t.Errorf("%s: %s", link, said)
			}
		}
	}
}

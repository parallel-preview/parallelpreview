package mcp

import (
	"context"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/parallel-preview/parallelpreview/server/boxes"
	"github.com/parallel-preview/parallelpreview/server/brand"
)

// When credits are about to run out, say so after the tool result; otherwise the person only sees the box suddenly taken away.
func TestCreditsLineWarnsBeforeTheBoxIsFrozen(t *testing.T) {
	// 30 left, burning 60 per hour: gone in half an hour, so warn.
	line := creditsLine(30, 60, false)
	if !strings.Contains(line, "30 left") || !strings.Contains(line, "30m") {
		t.Fatalf("should say how much is left and how long it lasts, got %q", line)
	}
}

func TestCreditsLineSaysNothingWhenThereIsPlentyLeft(t *testing.T) {
	// 600 left, burning 60 per hour: ten hours left, stay quiet.
	if line := creditsLine(600, 60, false); line != "" {
		t.Fatalf("plenty left should not warn, got %q", line)
	}
}

func TestCreditsLineSaysNothingWhenNothingIsRunning(t *testing.T) {
	if line := creditsLine(5, 0, false); line != "" {
		t.Fatalf("nothing burning means no urgency, got %q", line)
	}
}

// Whether credits are used up follows the member service (the wallet's directUseAllowed), not a balance comparison: if the member
// service says used up, say so even with 10 left; if it says there is enough, don't.
func TestCreditsLineFollowsMemberCenter(t *testing.T) {
	if line := creditsLine(10, 0, true); !strings.HasPrefix(line, "credits: none left") {
		t.Fatalf("member service says used up, so say used up, got %q", line)
	}
	if line := creditsLine(0, 0, false); strings.Contains(line, "none left") {
		t.Fatalf("member service says enough, so don't say used up, got %q", line)
	}
	if r := creditsReport(creditsSnapshot{remaining: 10, burn: 60, usedUp: true}); r["runsOutIn"] != nil {
		t.Fatalf("used up per the member service, so no time-left estimate: %v", r)
	}
}

func TestCreditsLineSaysWorkIsKeptWhenThereAreNone(t *testing.T) {
	line := creditsLine(0, 60, true)
	if !strings.Contains(line, "frozen") || !strings.Contains(line, "/work") {
		t.Fatalf("at zero, must say the box is frozen and /work is kept, got %q", line)
	}
	// How long an archive is kept is said as it really is (boxes.ColdRetention), the same for both kinds of account
	for _, l := range []string{line, directCreditsLine(0, 60, true, "HOWTO")} {
		if !strings.Contains(l, "(kept "+durationText(boxes.ColdRetention)+";") {
			t.Fatalf("should say how long the archive is kept, got %q", l)
		}
	}
	// After credits are added, the next call on the box thaws it; no new box is started.
	if strings.Contains(line, "sandbox_start") || !strings.Contains(line, "24 hours") {
		t.Fatalf("must say it is reclaimed after 24 hours and the next call after adding credits thaws it, got %q", line)
	}
}

// The warning goes to whoever is charged: staff accounts always; direct users only once charging starts, plus how to get credits
// (download the app, buy on the web). Work the hosted service does on a member's behalf is always free and gets nothing.
func TestCreditsWarningFollowsWhoIsCharged(t *testing.T) {
	s := &Server{}
	s.SetCredits(func(context.Context, string) (Credits, error) { return Credits{BurnPerHour: 60, UsedUp: true}, nil })
	h := s.withCredits(func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText("ok"), nil
	})
	human := boxes.Principal{TenantID: "t-human"}
	employee := boxes.Principal{TenantID: "t-employee", Employee: true}
	system := boxes.Principal{TenantID: "t-system", System: true}
	call := func(p boxes.Principal) []mcp.Content {
		t.Helper()
		res, err := h(boxes.WithPrincipal(context.Background(), p), mcp.CallToolRequest{})
		if err != nil {
			t.Fatal(err)
		}
		return res.Content
	}
	charging := false
	s.SetDirectCharge(func(context.Context) bool { return charging })
	for _, c := range []struct {
		p    boxes.Principal
		want int
	}{{human, 1}, {employee, 2}, {system, 1}} {
		if got := call(c.p); len(got) != c.want {
			t.Fatalf("before charging starts %+v: result should have %d parts, got %d", c.p, c.want, len(got))
		}
	}
	if got := call(employee); strings.Contains(got[1].(mcp.TextContent).Text, "play.google.com") {
		t.Fatalf("staff warning is unchanged, without the app download: %q", got[1].(mcp.TextContent).Text)
	}

	charging = true
	got := call(human)
	if len(got) != 2 {
		t.Fatalf("once charging starts, direct users are warned too, got %d parts", len(got))
	}
	line := got[1].(mcp.TextContent).Text
	for _, want := range []string{"none left", "/work", "500 free credits", "https://play.google.com/store/apps/details?id=com.parallelsandbox.app", "https://parallelpreview.com/pricing/"} {
		if !strings.Contains(line, want) {
			t.Fatalf("direct user's used-up warning should contain %q, got %q", want, line)
		}
	}
	if !strings.Contains(line, brand.Name+" credits") {
		t.Fatalf("direct users are told about their %s credits: %q", brand.Name, line)
	}
	if got := call(system); len(got) != 1 {
		t.Fatalf("system work is always free and gets no warning, got %d parts", len(got))
	}
	// credits in sandbox_status stay available to everyone
	if _, ok := s.creditsSnapshot(boxes.WithPrincipal(context.Background(), human)); !ok {
		t.Fatal("a person's sandbox_status still has credits")
	}
}

// Direct users' running-low warning: same timing as staff, followed by how to get credits.
func TestDirectCreditsLineWarnsWithLinks(t *testing.T) {
	const howTo = "HOWTO"
	if line := directCreditsLine(30, 60, false, howTo); !strings.Contains(line, "30 left") || !strings.Contains(line, "30m") || !strings.HasSuffix(line, howTo) {
		t.Fatalf("should say how much is left, how long it lasts and how to get credits, got %q", line)
	}
	if line := directCreditsLine(600, 60, false, howTo); line != "" {
		t.Fatalf("plenty left should not warn, got %q", line)
	}
	if line := directCreditsLine(5, 0, false, howTo); line != "" {
		t.Fatalf("nothing burning, no warning, got %q", line)
	}
}

// When rejected for lack of credits (402 INSUFFICIENT_CREDITS), how to get credits is attached even if credits cannot be read;
// the purchase link is the app's billing page.
func TestInsufficientCreditsErrorSaysHowToGetMore(t *testing.T) {
	s := &Server{}
	s.SetDirectCharge(func(context.Context) bool { return true })
	h := s.withCredits(func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultError("INSUFFICIENT_CREDITS: not enough credits"), nil
	})
	res, err := h(boxes.WithPrincipal(context.Background(), boxes.Principal{TenantID: "t-human"}), mcp.CallToolRequest{})
	if err != nil || len(res.Content) != 2 || !strings.Contains(res.Content[1].(mcp.TextContent).Text, "500 free credits") {
		t.Fatalf("a rejection should include how to get credits: %+v %v", res, err)
	}
	ok := s.withCredits(func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultError("box not found"), nil
	})
	if res, _ := ok(boxes.WithPrincipal(context.Background(), boxes.Principal{TenantID: "t-human"}), mcp.CallToolRequest{}); len(res.Content) != 1 {
		t.Fatalf("other errors get nothing: %+v", res.Content)
	}
}

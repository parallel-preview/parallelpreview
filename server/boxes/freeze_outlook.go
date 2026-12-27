package boxes

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/parallel-preview/parallelpreview/server/brand"
)

// freeze_outlook.go — the freeze field of sandbox_status: when the idle rule will freeze this box and what is keeping it
// from freezing right now. Without it, an agent sees a box still ready well past the documented idle time and cannot tell
// that a background Chromium, vite or Gradle is holding it awake.
// It follows the reaper's checkMicroVM rule by rule: blockers with a deadline (background commands, recordings,
// requests through the box's URLs) say how long they hold it; blockers without one (takeover, other boxes linked to
// it, a foreground command) say it waits for them to end.
// When a handed-over version is waiting for review there is a separate rule (reviewFreezeAt): the box freezes
// reviewFreezeAfter after the review or the last call, and background commands, recordings and URL requests do not
// count; review then says when that rule freezes it, and at is whichever of the two comes first.

// FreezeOutlook is the freeze field of sandbox_status.
type FreezeOutlook struct {
	// At is the expected freeze time if nothing changes (no further calls, the same blockers); omitted when a blockedBy has no deadline.
	At string `json:"at,omitempty"`
	// BlockedBy lists what still keeps the box awake past the normal idle threshold; empty means it freezes at at.
	BlockedBy []FreezeBlock `json:"blockedBy,omitempty"`
	// Review is the rule that freezes a box with a waiting review if nobody opens it; omitted when no review is waiting.
	Review *FreezeReview `json:"review,omitempty"`
}

// FreezeReview: if nobody opens the review, the box freezes at At (takeover, the person having it open in the app, a
// foreground command, link and phones still hold it; background commands, recordings and URL requests do not).
type FreezeReview struct {
	At     string `json:"at"`
	Detail string `json:"detail"`
}

// FreezeBlock is one thing keeping the box from freezing. Until is the latest it holds the box (after that it no longer
// counts); absent means it holds until it ends.
type FreezeBlock struct {
	Reason string `json:"reason"`
	Until  string `json:"until,omitempty"`
	Detail string `json:"detail,omitempty"`
}

// freezeOutlook computes the freeze field of sandbox_status; it returns nil for boxes that do not freeze (EC2, stopped,
// already frozen) — only microVM boxes do. h is the boxd health just fetched, or nil if it was not.
func (s *Service) freezeOutlook(ctx context.Context, b *Box, h *Health) *FreezeOutlook {
	if s.freezeAfter <= 0 || b.PlacementKind != PlacementMicroVM || (b.Status != StatusReady && b.Status != StatusTakeover) {
		return nil
	}
	last := lastUse(b)
	at := last.Add(s.freezeAfter)
	// The rule for a waiting review nobody opened: background commands, recordings and URL requests (soft) do not hold it; the rest still do.
	reviewAt, afterReview := s.reviewFreezeAt(ctx, b)
	out := &FreezeOutlook{}
	open, softOpen := false, false // whether any blocker has no deadline (hard and soft tracked separately)
	block := func(reason, detail string, until time.Time) {
		soft := softFreezeBlock(reason)
		fb := FreezeBlock{Reason: reason, Detail: detail}
		if until.IsZero() {
			if soft {
				softOpen = true
			} else {
				open = true
			}
		} else {
			fb.Until = until.UTC().Format(time.RFC3339)
			if until.After(at) {
				at = until
			}
			if !soft && until.After(reviewAt) {
				reviewAt = until
			}
		}
		out.BlockedBy = append(out.BlockedBy, fb)
	}
	takeover := b.Status == StatusTakeover || (h != nil && h.Takeover.Active)
	if !takeover {
		if _, err := s.store.GetOpenTakeoverByBox(ctx, b.ID); err == nil {
			takeover = true
		}
	}
	if takeover {
		block("takeover", "a person has the box's screen; it freezes after they hand it back", time.Time{})
	}
	if b.PersonSeenAt != nil && personSeen(b, s.clock()) {
		block("person", "the person has this box open in the "+brand.Name+" app (box page, review, Use it); it counts as in use until this long after they leave", b.PersonSeenAt.Add(personSeenFor))
	}
	if wokenAhead(b, s.clock()) {
		block("woken_ahead", "the person opened the "+brand.Name+" app (or pressed Wake all boxes) and this box, waiting for them, was woken ahead so it opens without waiting; it is not counted as a use, and it freezes again at this time unless they open it", *b.WokenAheadUntil)
	}
	if h != nil {
		if h.Procs.Foreground > 0 {
			block("foreground", "a sandbox_exec command is still running", time.Time{})
		}
		if h.ServedLinks > 0 {
			block("link", "other boxes are connected to it through a link", time.Time{})
		}
		if h.Procs.Running > 0 && s.backgroundBusy > 0 {
			block("background", "background commands count as activity until this long after your last call", last.Add(s.backgroundBusy))
		} else if h.Procs.Running > 0 {
			block("background", "background commands keep it awake while they run", time.Time{})
		}
		if h.Recording.Active && s.backgroundBusy > 0 {
			block("recording", "a recording is running; it is stopped and kept in /work/.sbx/rec at this time", last.Add(s.backgroundBusy))
		} else if h.Recording.Active {
			block("recording", "a recording is running", time.Time{})
		}
		// Only requests boxd received after the last tool call came in through a URL (a tool call itself also resets idleSec).
		sinceCall := s.clock().Sub(last)
		if h.IdleSec < int(s.freezeAfter.Seconds()) && time.Duration(h.IdleSec)*time.Second+5*time.Second < sinceCall && urlActivityCounts(s.clock(), b, s.urlBusy) {
			until := time.Time{}
			if s.urlBusy > 0 {
				until = last.Add(s.urlBusy)
			}
			block("url", "requests through the box's URLs (an open page, polling) count as activity until this long after your last call", until)
		}
	}
	if devs, err := s.store.ListDevicesForBox(ctx, b.ID); err == nil && len(devs) > 0 {
		block("phone", "an attached phone freezes first, then the box on the next check, about a minute later", time.Time{})
	}
	if afterReview {
		out.Review = &FreezeReview{At: reviewAt.UTC().Format(time.RFC3339), Detail: fmt.Sprintf("a review is waiting: unless the person opens it, the box freezes %s after the review or your last call, whichever is later; "+
			"background commands, recordings and requests through its URLs do not keep it awake then. Opening the review link or your next call wakes it", humanDuration(s.reviewFreezeAfter))}
		// The review rule freezes earlier (or the normal rule waits on a soft blocker with no deadline): at becomes the review
		// rule's time and soft blockers are no longer listed (they do not hold the box).
		if softOpen || reviewAt.Before(at) {
			at, softOpen = reviewAt, false
			hard := out.BlockedBy[:0]
			for _, fb := range out.BlockedBy {
				if !softFreezeBlock(fb.Reason) {
					hard = append(hard, fb)
				}
			}
			out.BlockedBy = hard
		}
	}
	if !open && !softOpen {
		out.At = at.UTC().Format(time.RFC3339)
	}
	return out
}

// softFreezeBlock: the blockers that stop holding the box once a review is waiting and nobody opened it (background commands, recordings, URL requests).
func softFreezeBlock(reason string) bool {
	return reason == "background" || reason == "recording" || reason == "url"
}

// testdbContainerPrefix is the name prefix of containers started by psbx-testdb (psbx-testdb-<name>); their connection details are in /work/.sbx/testdb/<name>.env.
const testdbContainerPrefix = "psbx-testdb-"

// annotateContainers adds envFile to the test databases in running.containers, so an agent returning later does not need
// docker inspect to read the password: sourcing that file gives it DATABASE_URL and the other variables.
func annotateContainers(list []map[string]any) {
	for _, c := range list {
		name, _ := c["name"].(string)
		if db, ok := strings.CutPrefix(name, testdbContainerPrefix); ok && db != "" {
			c["envFile"] = "/work/.sbx/testdb/" + db + ".env"
		}
	}
}

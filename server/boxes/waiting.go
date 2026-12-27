package boxes

import (
	"context"
	"log"
	"slices"
	"time"
)

// waiting.go — the single place that computes the "waiting for the person" row: the app home's Ready for you
// (each box's waiting in REST /v1/boxes, and /v1/designs?status=open) and MCP sandbox_waiting both use it, with the same count and order.
//   - Boxes: not stopped (not stopping, terminated or interrupted; archived ones count, since opening brings them back), and
//     either the AI handed over a review still waiting for the person (reviews.status waiting, kind review), or an AI
//     sandbox_takeover request is still open (waiting: not taken yet; active: taken, not returned; kind takeover).
//     A takeover the person started themselves does not count: nothing is waiting for them.
//   - Designs: not final, the person has not reported on the latest version, and it was drawn within designOpenFor (Store.LatestDesigns openOnly).
// Time: review handover time, takeover request time, or the latest design version's time. Newest first; within the same second boxes come before designs.
// Cleared by: stopping the box (closing the app card, or MCP sandbox_stop: StopAndArchive closes the waiting review too);
// making a design final (SetDesignFinal) or deleting it (DeleteDesign).

const (
	WaitingReview   = "review"
	WaitingTakeover = "takeover"
)

// BoxWaiting is what the box waits for the person to do: review means use the version the AI handed over, takeover means operate the screen the AI asked you to take over. At is the handover or request time.
type BoxWaiting struct {
	Kind string `json:"kind"`
	At   string `json:"at"`
}

// boxWaiting is the single check for whether a box is waiting for the person. review is the box's latest review (one not
// waiting may be passed; its status decides), takeover is the box's open AI takeover request (aiTakeoversByBox).
func boxWaiting(b *Box, review *Review, takeover *Takeover) *BoxWaiting {
	switch PublicStatus(b) {
	case StatusStopping, StatusTerminated, StatusInterrupted:
		return nil
	}
	if review != nil && review.Status == ReviewWaiting {
		return &BoxWaiting{Kind: WaitingReview, At: review.CreatedAt.UTC().Format(time.RFC3339)}
	}
	if takeover != nil && !takeover.ByHuman && takeover.Open() {
		return &BoxWaiting{Kind: WaitingTakeover, At: takeover.CreatedAt.UTC().Format(time.RFC3339)}
	}
	return nil
}

// aiTakeoversByBox returns each of the account's boxes' open AI takeover requests, keeping the newest when a box has several.
func (s *Store) aiTakeoversByBox(ctx context.Context, tenantID string) (map[string]*Takeover, error) {
	list, err := s.ListOpenTakeovers(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	out := map[string]*Takeover{}
	for _, t := range list {
		if t.ByHuman {
			continue
		}
		if cur, ok := out[t.BoxID]; !ok || t.CreatedAt.After(cur.CreatedAt) {
			out[t.BoxID] = t
		}
	}
	return out, nil
}

// WaitingConversation is the AI conversation that handed this over (requested the takeover, drew this design version): id is
// the conversation id, thisConversation means it is the caller, client is which AI (from the feedback card if the conversation sent one, otherwise the box's opening client).
type WaitingConversation struct {
	ID               string `json:"id,omitempty"`
	ThisConversation bool   `json:"thisConversation,omitempty"`
	Client           string `json:"client,omitempty"`
}

// WaitingItem is one thing waiting for the person: a box (type box) or a design (type design).
type WaitingItem struct {
	Type string `json:"type"`
	// At is the handover, takeover request or latest design version time; the list is sorted by it (newest first).
	At string `json:"at"`
	// URL is the link the person opens: the review page for a review (shareUrl, no sign-in needed, can be passed to others), the takeover screen for a takeover, the design page for a design.
	URL string `json:"url"`

	BoxID   string `json:"boxId,omitempty"`
	Name    string `json:"name,omitempty"`
	Goal    string `json:"goal,omitempty"`
	Project string `json:"project,omitempty"`
	// Waiting is what the box waits for: review (use the handed-over version) or takeover (the AI asks you to take over its screen).
	Waiting string `json:"waiting,omitempty"`
	// TakenOver: the person has taken the requested takeover and not returned it yet; the AI is waiting for the return.
	TakenOver bool `json:"takenOver,omitempty"`
	// ReviewID and What describe the handed-over version: sandbox_review's reviewId and what the AI asked the person to try. For a takeover, What is what the AI asked the person to do.
	ReviewID     string               `json:"reviewId,omitempty"`
	What         string               `json:"what,omitempty"`
	BoxStatus    string               `json:"boxStatus,omitempty"`
	Conversation *WaitingConversation `json:"conversation,omitempty"`

	DesignID string `json:"designId,omitempty"`
	Kind     string `json:"kind,omitempty"`
	Topic    string `json:"topic,omitempty"`
	Version  int    `json:"version,omitempty"`

	at time.Time
}

// WaitingList is the sandbox_waiting response: count items, made of boxes boxes and designs designs, items newest first.
type WaitingList struct {
	Count   int           `json:"count"`
	Boxes   int           `json:"boxes"`
	Designs int           `json:"designs"`
	Items   []WaitingItem `json:"items"`
}

// WaitingForPerson is the account's full waiting list, the same as the app home's Ready for you: boxes use the app list's
// scope (live and archived, ListShownByTenant), designs use /v1/designs?status=open. Reads the database only: no boxd calls,
// no thawing, no usage recorded; a review link without a short URL yet gets one through the cross-account bridge (ReviewShareURL).
func (s *Service) WaitingForPerson(ctx context.Context, tenantID string) (*WaitingList, error) {
	list, err := s.store.ListShownByTenant(ctx, tenantID, false, true)
	if err != nil {
		return nil, err
	}
	reviews, err := s.store.ListWaitingReviews(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	reviewByBox := make(map[string]*Review, len(reviews))
	for _, r := range reviews {
		if _, ok := reviewByBox[r.BoxID]; !ok {
			reviewByBox[r.BoxID] = r
		}
	}
	takeovers, err := s.store.aiTakeoversByBox(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	designs, err := s.store.LatestDesigns(ctx, tenantID, true)
	if err != nil {
		return nil, err
	}
	reviewIDs := make([]string, 0, len(reviewByBox))
	for _, r := range reviewByBox {
		reviewIDs = append(reviewIDs, r.ID)
	}
	conversations, err := s.store.ReviewConversations(ctx, tenantID, reviewIDs)
	if err != nil {
		log.Printf("[waiting] read the AI conversations reviews return to: %v", err)
	}
	caller := AgentIDFrom(ctx)
	conversation := func(agentID, client string) *WaitingConversation {
		if agentID == "" && client == "" {
			return nil
		}
		return &WaitingConversation{ID: agentID, ThisConversation: agentID != "" && agentID == caller, Client: client}
	}

	res := &WaitingList{Items: []WaitingItem{}}
	for _, b := range list {
		r, t := reviewByBox[b.ID], takeovers[b.ID]
		w := boxWaiting(b, r, t)
		if w == nil {
			continue
		}
		item := WaitingItem{Type: "box", At: w.At, BoxID: b.ID, Name: b.Name, Goal: b.Goal, Project: b.Project, Waiting: w.Kind, BoxStatus: PublicStatus(b)}
		switch w.Kind {
		case WaitingReview:
			share, err := s.ReviewShareURL(ctx, b, r)
			if err != nil {
				return nil, err
			}
			item.at, item.ReviewID, item.What, item.URL = r.CreatedAt, r.ID, r.What, share
			client := b.ClientName
			if conv, ok := conversations[r.ID]; ok {
				client = conv.Client
			}
			item.Conversation = conversation(r.AgentID, client)
		case WaitingTakeover:
			item.at, item.What, item.URL, item.TakenOver = t.CreatedAt, t.Note, s.TakeoverURL(b, t), t.Status == TakeoverActive
			item.Conversation = conversation(b.AgentID, b.ClientName)
		}
		res.Items = append(res.Items, item)
		res.Boxes++
	}
	for _, d := range designs {
		res.Items = append(res.Items, WaitingItem{Type: "design", At: d.CreatedAt.UTC().Format(time.RFC3339), URL: s.DesignPageURL(d.DesignID),
			DesignID: d.DesignID, Kind: d.Kind, Topic: d.Topic, Version: d.Version, BoxID: d.BoxID, Project: d.Project,
			Conversation: conversation(d.AgentID, ""), at: d.CreatedAt})
		res.Designs++
	}
	// Compare to the second like the app does (the app receives times to the second)
	slices.SortStableFunc(res.Items, func(a, b WaitingItem) int {
		return b.at.Truncate(time.Second).Compare(a.at.Truncate(time.Second))
	})
	res.Count = len(res.Items)
	return res, nil
}

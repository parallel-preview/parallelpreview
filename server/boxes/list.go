package boxes

import (
	"context"
	"fmt"
	"log"
	"slices"
	"time"
)

// list.go — sandbox_list: the tenant's box list for the agent (link's fromBox needs a box id, and boxes opened by teammates must be visible too).
// Database reads only: no boxd calls, no thawing, no usage recorded, so listing never keeps any box awake a minute longer.

// BoxListItem is one box in the list.
type BoxListItem struct {
	ID         string        `json:"id"`
	Name       string        `json:"name,omitempty"`
	Goal       string        `json:"goal,omitempty"`
	Project    string        `json:"project,omitempty"`
	Status     string        `json:"status"`
	Agent      *AgentView    `json:"agent,omitempty"`
	Placement  string        `json:"placement,omitempty"`
	Size       Size          `json:"size"`
	ClientName string        `json:"clientName,omitempty"`
	CreatedAt  string        `json:"createdAt"`
	LastUsedAt string        `json:"lastUsedAt,omitempty"`
	SceneURL   string        `json:"sceneUrl,omitempty"`
	WebURL     string        `json:"webUrl,omitempty"`
	Services   []ServiceView `json:"services"`
	LinkedFrom []LinkRef     `json:"linkedFrom,omitempty"`

	// RecentNotes are the notes of the last few steps (oldest first), showing what the box is doing and which resources it uses without a sandbox_status per box.
	RecentNotes []string `json:"recentNotes,omitempty"`

	// StopsAt, RestorableUntil and Resident are the same as in sandbox_status (retention.go).
	StopsAt         string `json:"stopsAt,omitempty"`
	RestorableUntil string `json:"restorableUntil,omitempty"`
	Resident        bool   `json:"resident,omitempty"`
}

// BoxList is the sandbox_list response: most recently used first, at most boxListCap boxes; note says how many were left out.
type BoxList struct {
	Boxes []BoxListItem `json:"boxes"`
	Note  string        `json:"note,omitempty"`
}

const boxListCap = 100

// ListBoxes lists the tenant's boxes. Every key of the same account sees the same list, so it includes boxes opened by teammates.
// By default it lists live and archived boxes (status archived, restored from a cold snapshot when opened; other terminated and
// interrupted boxes are excluded); all also lists ended ones. Sorted by last use (never-used boxes by ready time, then creation time).
func (s *Service) ListBoxes(ctx context.Context, tenantID string, all bool) (*BoxList, error) {
	list, err := s.store.ListShownByTenant(ctx, tenantID, all, true)
	if err != nil {
		return nil, err
	}
	// linkedFrom is computed from the same list instead of one query per box: like Store.LinkedFrom, it only counts links from live boxes, oldest first.
	linked := map[string][]LinkRef{}
	for i := len(list) - 1; i >= 0; i-- {
		b := list[i]
		if !Active(b.Status) {
			continue
		}
		for _, sp := range b.Services {
			if sp.FromBox != "" {
				linked[sp.FromBox] = append(linked[sp.FromBox], LinkRef{BoxID: b.ID, BoxName: b.Name, Status: b.Status, Name: sp.Name, Port: sp.Port, FromPort: sp.FromPort})
			}
		}
	}
	slices.SortStableFunc(list, func(a, b *Box) int { return lastUse(b).Compare(lastUse(a)) })
	res := &BoxList{Boxes: []BoxListItem{}}
	if n := len(list); n > boxListCap {
		more := fmt.Sprintf("%d more", n-boxListCap)
		if n >= listByTenantLimit {
			more = fmt.Sprintf("at least %d more", n-boxListCap)
		}
		res.Note = fmt.Sprintf("Showing the %d most recently used boxes; %s are not listed.", boxListCap, more)
		list = list[:boxListCap]
	}
	agents := s.AgentStates(ctx, tenantID, list)
	ids := make([]string, 0, len(list))
	for _, b := range list {
		ids = append(ids, b.ID)
	}
	notes, err := s.store.RecentNotes(ctx, ids, recentNotesShown)
	if err != nil {
		log.Printf("[boxes] read recent notes: %v", err)
	}
	for _, b := range list {
		services, webURL := s.ServiceViews(b)
		if services == nil {
			services = []ServiceView{}
		}
		item := BoxListItem{
			ID: b.ID, Name: b.Name, Goal: b.Goal, Project: b.Project, Status: PublicStatus(b), Agent: agents[b.ID], Placement: b.PlacementKind, Size: b.Size.OrOne(), ClientName: b.ClientName,
			CreatedAt: b.CreatedAt.UTC().Format(time.RFC3339), LastUsedAt: fmtTime(b.LastUsedAt),
			SceneURL: s.SceneURL(b), WebURL: webURL, Services: services, LinkedFrom: linked[b.ID], RecentNotes: notes[b.ID], Resident: b.Resident,
		}
		if at := s.StopsAt(b); !at.IsZero() {
			item.StopsAt = at.UTC().Format(time.RFC3339)
		}
		if until := s.restorableUntil(b); !until.IsZero() {
			item.RestorableUntil = until.UTC().Format(time.RFC3339)
		}
		res.Boxes = append(res.Boxes, item)
	}
	return res, nil
}

// EnvironmentBox is another live box on the same environment: who is using it, for what, and what it recently ran in the background.
// dev holds shared real data, so when results do not match, first check whether another box is writing to it.
type EnvironmentBox struct {
	ID         string     `json:"id"`
	Name       string     `json:"name,omitempty"`
	Goal       string     `json:"goal,omitempty"`
	Status     string     `json:"status"`
	Agent      *AgentView `json:"agent,omitempty"`
	LastUsedAt string     `json:"lastUsedAt,omitempty"`
	// Background lists commands started with background in recent steps (the note, or the command when there is no note), newest first; they may no longer be running.
	Background []string `json:"background,omitempty"`
}

// environmentBoxBackground is the max background commands listed per box; environmentBoxLookback is how many steps to look back.
const (
	environmentBoxBackground = 3
	environmentBoxLookback   = 30
)

// EnvironmentBoxes lists the other live boxes attached to the same environment (except is the caller's own box). Database reads only: no boxd calls, no thawing, no usage recorded.
func (s *Service) EnvironmentBoxes(ctx context.Context, tenantID, environmentID, except string) []EnvironmentBox {
	if environmentID == "" {
		return nil
	}
	list, err := s.store.ListActiveByEnvironment(ctx, tenantID, environmentID)
	if err != nil {
		return nil
	}
	list = slices.DeleteFunc(list, func(b *Box) bool { return b.ID == except })
	slices.SortStableFunc(list, func(a, b *Box) int { return lastUse(b).Compare(lastUse(a)) })
	agents := s.AgentStates(ctx, tenantID, list)
	out := make([]EnvironmentBox, 0, len(list))
	for _, b := range list {
		item := EnvironmentBox{ID: b.ID, Name: b.Name, Goal: b.Goal, Status: b.Status, Agent: agents[b.ID], LastUsedAt: fmtTime(b.LastUsedAt)}
		if events, err := s.store.ListBoxEvents(ctx, b.ID, environmentBoxLookback); err == nil {
			for _, e := range events {
				if e.Kind != EventExec || e.Detail != DetailBackground || adapterNoise(e) {
					continue
				}
				what := e.Note
				if what == "" {
					what = e.Summary
				}
				item.Background = append(item.Background, what)
				if len(item.Background) == environmentBoxBackground {
					break
				}
			}
		}
		out = append(out, item)
	}
	return out
}

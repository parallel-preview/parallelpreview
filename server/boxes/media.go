package boxes

import (
	"context"
	"log"
	"regexp"
	"slices"
	"time"
)

// media.go — the screen captured for every step ("see what it did, step by step").
//
// exec: newer boxd (FeatureCapture) records the screen while it changes during the step and takes a picture at the end. exec
// returns to the agent immediately as usual; control asks the box in the background to upload the files and attaches them to
// that exec event. The agent does not need to remember to capture anything, and the person reviewing has a picture for
// every step.
// sandbox_shot: pictures and recordings the agent takes itself are recorded as a shot event right away. The self-test
// recording before handover also carries a screenshot per step (selftest.go).
// Files live under tenants/ (counted toward storage). Recordings are kept 7 days; screenshots are kept 30 days with their
// step (mediaRetention in events.go; the weekly report reads last week's screenshots).
// The reaper deletes the files when it deletes events or drops expired recordings (reaper.go cleanEvents).

// stepCaptureTimeout: the longest to wait in the background for a step's capture (the box takes up to 45 seconds to finish,
// plus the upload).
const stepCaptureTimeout = 3 * time.Minute

var captureIDRe = regexp.MustCompile(`^[0-9a-f]{12}$`)

// wantsCapture: only for foreground commands on boxes that support it. A background command (a dev server) runs for hours;
// that is not a "step".
func wantsCapture(b *Box, req ExecRequest) bool {
	return !req.Background && slices.Contains(b.BoxdFeatures, FeatureCapture)
}

// collectStepCapture asks the box to upload a step's recording and final picture and attaches them to that event. Failures
// are only logged: the capture is supplementary and does not affect the step.
func (s *Service) collectStepCapture(b Box, eventID int64, captureID string) {
	if eventID == 0 || !captureIDRe.MatchString(captureID) {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), stepCaptureTimeout)
	defer cancel()
	videoKey := ArtifactKey(b.TenantID, b.ID, "steps", captureID+".mp4")
	shotKey := ArtifactKey(b.TenantID, b.ID, "steps", captureID+".jpg")
	videoURL, err := s.boxFiles.PresignPut(ctx, videoKey, presignPutTTL)
	if err != nil {
		log.Printf("[media] %s: presign upload URL: %v", b.ID, err)
		return
	}
	shotURL, err := s.boxFiles.PresignPut(ctx, shotKey, presignPutTTL)
	if err != nil {
		log.Printf("[media] %s: presign upload URL: %v", b.ID, err)
		return
	}
	res, err := s.boxd.CaptureUpload(ctx, &b, b.BoxToken, captureID, videoURL, shotURL)
	if err != nil {
		log.Printf("[media] %s: fetch the capture of step %d: %v", b.ID, eventID, err)
		return
	}
	if res.Error != "" {
		log.Printf("[media] %s: part of the capture of step %d was not uploaded: %s", b.ID, eventID, res.Error)
	}
	var media []StepMedia
	if res.Video != nil {
		media = append(media, StepMedia{Kind: MediaVideo, Key: videoKey, Bytes: res.Video.Bytes, DurationSec: res.Video.DurationSec})
	}
	if res.Shot != nil {
		media = append(media, StepMedia{Kind: MediaImage, Key: shotKey, Bytes: res.Shot.Bytes})
	}
	if len(media) == 0 {
		return
	}
	if err := s.store.SetBoxEventMedia(ctx, eventID, media); err != nil {
		log.Printf("[media] %s: record the capture of step %d: %v", b.ID, eventID, err)
		for _, m := range media {
			_ = s.artifacts.Delete(ctx, m.Key)
		}
	}
}

// SignMedia replaces the media in events with download URLs for the app. URLs signed within the same time window are
// identical, so the app re-reading every few seconds does not keep re-downloading images.
func (s *Service) SignMedia(ctx context.Context, events []BoxEvent) {
	for i := range events {
		events[i].Media = append(events[i].Media, s.signStepMedia(ctx, events[i].stored)...)
	}
}

// signStepMedia signs a step's media; any that cannot be signed is skipped and only logged.
func (s *Service) signStepMedia(ctx context.Context, stored []StepMedia) []MediaView {
	out := []MediaView{}
	for _, m := range stored {
		url, err := s.artifacts.PresignGetStable(ctx, m.Key, presignGetTTL)
		if err != nil {
			log.Printf("[media] presign download URL %s: %v", m.Key, err)
			continue
		}
		out = append(out, MediaView{Kind: m.Kind, URL: url, Bytes: m.Bytes, DurationSec: m.DurationSec, AtMs: m.AtMs, Note: m.Note,
			Width: m.Width, Height: m.Height, Detail: m.Detail, Looks: m.Looks})
	}
	return out
}

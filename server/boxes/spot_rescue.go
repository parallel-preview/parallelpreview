package boxes

// spot_rescue.go — the three things control does when a microVM host is reclaimed by spot.
//
//  1. Rescued boxes are recorded as frozen: on the two-minute notice hostd itself freezes running boxes, frees
//     their slots and exports them to S3 (internal/hostd/spot.go in the sandbox server), and those boxes show up
//     parked in the heartbeat; each heartbeat's reconciliation (hostvms.go) records them as frozen so their export
//     location can be recorded (RecordParkedExports only records frozen boxes). As with idle-frozen boxes, losing
//     the host after an export is not an interruption: the next operation imports from S3 onto another host.
//  2. For boxes that cannot be saved whole, /work can at least be recovered: hostd first saves each running box's
//     /work to s3://<artifacts bucket>/frozen/<box>/work/work.tar.gz (skipping dependencies, caches and large
//     files). After the box is interrupted, sandbox_get/sandbox_pull of /work return that copy, and the
//     interruption error says it exists and when it was saved.
//  3. When a box will no longer answer, long calls waiting on it (exec, sync, get…) end at once (boxCalls): when
//     the machine is taken, packets just vanish and the connection takes a long time to drop, which can hang a
//     call such as sandbox_sync for the MCP client's full 1800-second timeout.

import (
	"context"
	"errors"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/lib/pq"
)

// spotRescueReason is the status_reason of a box hostd rescued and control records as frozen.
const spotRescueReason = "spot: its host is being reclaimed; frozen and saved to S3 to resume on another host"

// ---- The saved /work ----

// SavedWorkKey is the key where hostd saves this box's /work before a spot reclaim (in the artifacts bucket; hostd's workSaveURI).
func SavedWorkKey(boxID string) string { return "frozen/" + boxID + "/work/work.tar.gz" }

// ObjectInfo is one object on S3.
type ObjectInfo struct {
	Key          string
	Size         int64
	LastModified time.Time
}

// savedWorkStore finds the newest object under a prefix in the artifacts S3 (the saved /work reports when it was saved).
type savedWorkStore interface {
	LatestUnder(ctx context.Context, prefix string) (ObjectInfo, bool, error)
}

// LatestUnder returns the most recently modified object under prefix, or false if there is none. Only the first
// page is read (a saved /work has a single file under its prefix).
func (a *S3Artifacts) LatestUnder(ctx context.Context, prefix string) (ObjectInfo, bool, error) {
	page, err := a.client.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String(a.bucket), Prefix: aws.String(prefix)})
	if err != nil {
		return ObjectInfo{}, false, err
	}
	var best ObjectInfo
	found := false
	for _, obj := range page.Contents {
		at := aws.ToTime(obj.LastModified)
		if !found || at.After(best.LastModified) {
			best = ObjectInfo{Key: aws.ToString(obj.Key), Size: aws.ToInt64(obj.Size), LastModified: at}
			found = true
		}
	}
	return best, found, nil
}

// savedWork finds the /work saved before a spot reclaim; only microVM boxes have one. It returns false when none
// is found (not saved, or an S3 error).
func (s *Service) savedWork(ctx context.Context, b *Box) (ObjectInfo, bool) {
	ws, ok := s.artifacts.(savedWorkStore)
	if !ok || b.PlacementKind != PlacementMicroVM {
		return ObjectInfo{}, false
	}
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	obj, found, err := ws.LatestUnder(cctx, SavedWorkKey(b.ID))
	if err != nil {
		log.Printf("[boxes] look up the saved /work of %s: %v", b.ID, err)
		return ObjectInfo{}, false
	}
	return obj, found && obj.Size > 0
}

// withSavedWork adds to an interruption error that /work was saved and when, so the agent knows it can be
// recovered and which later changes were lost.
func (s *Service) withSavedWork(ctx context.Context, b *Box, err error) error {
	var ie *InterruptedError
	if !errors.As(err, &ie) {
		return err
	}
	if obj, ok := s.savedWork(ctx, b); ok {
		at := obj.LastModified
		ie.WorkSavedAt = &at
	}
	return err
}

// isWorkRoot reports whether sandbox_get/sandbox_pull asks for the whole /work (an interrupted box can only return
// the saved copy as a whole).
func isWorkRoot(p string) bool {
	switch strings.TrimSpace(p) {
	case "/work", "/work/", ".", "./":
		return true
	}
	return false
}

// savedWorkDownload returns the saved /work as the result of sandbox_get for the whole /work: a tar.gz with work/
// at the top, the same as the box packs a directory.
func (s *Service) savedWorkDownload(ctx context.Context, b *Box) (Download, bool) {
	obj, ok := s.savedWork(ctx, b)
	if !ok {
		return Download{}, false
	}
	url, err := s.artifacts.PresignGet(ctx, obj.Key, presignGetTTL)
	if err != nil {
		log.Printf("[boxes] presign the saved /work of %s: %v", b.ID, err)
		return Download{}, false
	}
	return Download{URL: url, Name: "work.tar.gz", Bytes: obj.Size, ContentType: "application/gzip", Archive: true,
		ExpiresAt: s.now().Add(presignGetTTL).UTC().Format(time.RFC3339)}, true
}

// ---- Long calls waiting on a box ----

// boxCalls tracks the long calls on this control task that wait on a box, and cancels them once the box will no longer answer (boxGone).
// When this task marks the box interrupted or frozen they are cancelled on the spot (cancelBoxCalls); when another task does, the boxes table is checked every callWatchEvery.
// Nothing is checked while there are no long calls.
type boxCalls struct {
	mu      sync.Mutex
	byBox   map[string]map[*boxCall]struct{}
	polling bool
	every   time.Duration // table check interval; 0 means callWatchEvery (tests shorten it)
}

type boxCall struct {
	cancel context.CancelCauseFunc
}

const callWatchEvery = 5 * time.Second

// errBoxGone is why a long call was cancelled: the box will no longer answer (mapBoxdError returns an error for the box's current state).
var errBoxGone = errors.New("the box will not answer: it was interrupted, stopped or frozen")

// boxGone reports that a box in this state will not answer calls in flight (the VM is gone or frozen, or the host is gone). A stopping box still answers:
// whoever stops it is saving persistent folders on it (stop), and asks boxd to shut down and the VM to be reclaimed only after that. The VM is reclaimed outright, so connections of calls still waiting
// do not drop, and they are cancelled here once it is marked terminated.
func boxGone(status string) bool {
	return Final(status) || status == StatusFrozen
}

// watchBoxCall returns a ctx for a long call that is cancelled once the box will no longer answer. Call the returned done when finished.
func (s *Service) watchBoxCall(ctx context.Context, boxID string) (context.Context, func()) {
	cctx, cancel := context.WithCancelCause(ctx)
	call := &boxCall{cancel: cancel}
	c := &s.calls
	c.mu.Lock()
	if c.byBox == nil {
		c.byBox = map[string]map[*boxCall]struct{}{}
	}
	if c.byBox[boxID] == nil {
		c.byBox[boxID] = map[*boxCall]struct{}{}
	}
	c.byBox[boxID][call] = struct{}{}
	start := !c.polling
	c.polling = true
	c.mu.Unlock()
	if start {
		go s.pollBoxCalls()
	}
	return cctx, func() {
		c.mu.Lock()
		if m := c.byBox[boxID]; m != nil {
			delete(m, call)
			if len(m) == 0 {
				delete(c.byBox, boxID)
			}
		}
		c.mu.Unlock()
		cancel(nil)
	}
}

// cancelBoxCalls cancels every long call in flight for this box on this task.
func (s *Service) cancelBoxCalls(boxID string) {
	c := &s.calls
	c.mu.Lock()
	defer c.mu.Unlock()
	for call := range c.byBox[boxID] {
		call.cancel(errBoxGone)
	}
}

func (s *Service) pollBoxCalls() {
	c := &s.calls
	for {
		c.mu.Lock()
		every := c.every
		c.mu.Unlock()
		if every <= 0 {
			every = callWatchEvery
		}
		time.Sleep(every)
		c.mu.Lock()
		if len(c.byBox) == 0 {
			c.polling = false
			c.mu.Unlock()
			return
		}
		ids := make([]string, 0, len(c.byBox))
		for id := range c.byBox {
			ids = append(ids, id)
		}
		c.mu.Unlock()
		s.checkBoxCalls(context.Background(), ids)
	}
}

// checkBoxCalls checks these boxes' states once and cancels the long calls of those that will no longer answer.
func (s *Service) checkBoxCalls(ctx context.Context, ids []string) {
	cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	statuses, err := s.store.BoxStatuses(cctx, ids)
	if err != nil {
		log.Printf("[boxes] check boxes with calls in flight: %v", err)
		return
	}
	for id, status := range statuses {
		if boxGone(status) {
			s.cancelBoxCalls(id)
		}
	}
}

// BoxStatuses returns these boxes' current states (id → status); missing boxes are left out.
func (s *Store) BoxStatuses(ctx context.Context, ids []string) (map[string]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, status FROM boxes WHERE id = ANY($1)`, pq.Array(ids))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var id, status string
		if err := rows.Scan(&id, &status); err != nil {
			return nil, err
		}
		out[id] = status
	}
	return out, rows.Err()
}

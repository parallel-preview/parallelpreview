package boxes

import (
	"context"
	"errors"
	"log"
	"sync"
	"time"
)

// person_waits.go — when a person opens a frozen or archived box in the app and no host has room right now (/wake returns
// 503), control remembers that someone is waiting and wakes the box itself once a host has room, so the person does not have
// to keep the app open and retry (the app stops calling /wake when it goes to the background).
// A box is waited for when capacity_waits has it (recorded by wakeNoRoom when it did not fit), a person opened it after it was
// frozen or archived (person_seen_at), and the last open is within personWaitFor. Waking takes the same path as the app's
// /wake (WakeForPerson): one thaw per box at a time, one usage record.
// If it still does not fit, the wait is refreshed (the host pool launches hosts for the slots still waited for) without
// asking hostd.

const (
	// personWaitFor: after the person last had this box open in the app, they count as still waiting for it to wake for this
	// long (the same as the idle time after the app stops checking in).
	personWaitFor = 30 * time.Minute
	// personWaitEvery: how often to check whether waited-for boxes fit.
	personWaitEvery = 10 * time.Second
	// personWaitBatch: the most boxes checked per round.
	personWaitBatch = 50
)

// PersonWaits returns ids of boxes a person is waiting to wake that still do not fit, longest-waiting first.
func (s *Store) PersonWaits(ctx context.Context, waitFor, window time.Duration, limit int) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT b.id FROM boxes b JOIN capacity_waits w ON w.wait_key = b.id
		WHERE w.last_at > now() - $2::interval AND b.person_seen_at > now() - $1::interval
		AND ((b.status = 'frozen' AND b.person_seen_at > b.frozen_at)
			OR (b.status = 'terminated' AND b.cold_uri <> '' AND b.person_seen_at > COALESCE(b.cold_at, b.frozen_at, b.terminated_at)))
		ORDER BY w.first_at, b.id LIMIT $3`, waitFor.String(), window.String(), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// PersonWaker is the background job that wakes boxes a person is waiting for (runs on the leader).
type PersonWaker struct {
	svc      *Service
	interval time.Duration
	mu       sync.Mutex
	waking   map[string]bool
}

func NewPersonWaker(svc *Service) *PersonWaker {
	return &PersonWaker{svc: svc, interval: personWaitEvery, waking: map[string]bool{}}
}

func (w *PersonWaker) Run(ctx context.Context) {
	t := time.NewTicker(w.interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			w.Once(ctx)
		}
	}
}

// Once runs one round: boxes a host can fit are woken in the background (one wake per box at a time); the rest have their
// wait refreshed.
func (w *PersonWaker) Once(ctx context.Context) {
	if w.svc.microvm == nil {
		return
	}
	ids, err := w.svc.store.PersonWaits(ctx, personWaitFor, DemandWindow, personWaitBatch)
	if err != nil {
		log.Printf("[boxes] list boxes a person is waiting for: %v", err)
		return
	}
	for _, id := range ids {
		w.mu.Lock()
		busy := w.waking[id]
		w.mu.Unlock()
		if busy {
			continue
		}
		b, err := w.svc.store.Get(ctx, id)
		if err != nil {
			log.Printf("[boxes] box %s a person is waiting for: %v", id, err)
			continue
		}
		features := requiredHostFeatures(b.Egress)
		if b.Archived() {
			features = coldHostFeatures(b)
		}
		if !w.svc.microvm.HasCapacity(ctx, b.Size, features...) {
			if err := w.svc.store.RecordWait(ctx, b.ID, b.Size, features...); err != nil {
				log.Printf("[boxes] record box %s waiting for room: %v", b.ID, err)
			}
			continue
		}
		w.mu.Lock()
		w.waking[id] = true
		w.mu.Unlock()
		go w.wake(b)
	}
}

// wake wakes one box a person is waiting for. If it does not fit (ThawWaitError), wakeNoRoom has already refreshed the wait
// and the next round checks again; for any other failure (credits used up, box stopped) it stops retrying on the person's
// behalf until they open the box again.
func (w *PersonWaker) wake(b *Box) {
	defer func() {
		w.mu.Lock()
		delete(w.waking, b.ID)
		w.mu.Unlock()
	}()
	ctx := context.Background()
	_, err := w.svc.WakeForPerson(ctx, b, false)
	var we *ThawWaitError
	switch {
	case err == nil:
		log.Printf("[boxes] box %s woke up for the person waiting for it in the app", b.ID)
	case errors.As(err, &we):
	default:
		log.Printf("[boxes] box %s a person is waiting for could not be woken (%v); not retrying until they open it again", b.ID, err)
		if err := w.svc.store.ClearWait(ctx, b.ID); err != nil {
			log.Printf("[boxes] clear the wait of box %s: %v", b.ID, err)
		}
	}
}

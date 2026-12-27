package screen

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"
)

// Manager keeps the open tester screens of one machine by id: at most Max at a time, and a screen unused for
// IdleMax is closed (whoever drove it may have gone away without closing it).
type Manager struct {
	Options
	// Max is how many screens may be open at once (one Chromium is about 300 MB); 0 is 6.
	Max int
	// IdleMax closes a screen nobody used for that long; 0 is 15 minutes.
	IdleMax time.Duration

	mu   sync.Mutex
	list map[string]*Screen
}

var (
	// ErrBusy: Max screens are open already.
	ErrBusy = errors.New("too many tester screens are open; close one first")
	// ErrNoScreen: no screen with that id (it was closed or never opened).
	ErrNoScreen = errors.New("no tester screen with that id (it was closed or never opened)")
)

func (m *Manager) max() int {
	if m.Max > 0 {
		return m.Max
	}
	return 6
}

func (m *Manager) idleMax() time.Duration {
	if m.IdleMax > 0 {
		return m.IdleMax
	}
	return 15 * time.Minute
}

// Open opens a new screen and returns its first shot. A screen already open with the same id is closed first:
// running a tester again means a fresh browser.
func (m *Manager) Open(_ context.Context, req OpenRequest) (*Shot, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	m.Close(context.Background(), req.ID)
	m.mu.Lock()
	if m.list == nil {
		m.list = map[string]*Screen{}
	}
	if len(m.list) >= m.max() {
		m.mu.Unlock()
		return nil, fmt.Errorf("%w (%d open)", ErrBusy, m.max())
	}
	// hold the place while the browser starts: the limit counts screens being opened too
	m.list[req.ID] = &Screen{id: req.ID, used: time.Now()}
	m.mu.Unlock()
	s, shot, err := Open(m.Options, req)
	m.mu.Lock()
	defer m.mu.Unlock()
	if err != nil {
		delete(m.list, req.ID)
		return nil, err
	}
	m.list[req.ID] = s
	return shot, nil
}

// Act does one step on screen id.
func (m *Manager) Act(_ context.Context, id string, step Step) (*Shot, error) {
	m.mu.Lock()
	s := m.list[id]
	m.mu.Unlock()
	if s == nil || s.c == nil {
		return nil, ErrNoScreen
	}
	return s.Act(step)
}

// Close closes screen id; closing one that is not open is fine.
func (m *Manager) Close(_ context.Context, id string) error {
	m.mu.Lock()
	s := m.list[id]
	delete(m.list, id)
	m.mu.Unlock()
	if s != nil {
		s.Close()
	}
	return nil
}

// CloseAll closes every screen.
func (m *Manager) CloseAll() {
	m.mu.Lock()
	all := m.list
	m.list = nil
	m.mu.Unlock()
	for _, s := range all {
		s.Close()
	}
}

// SweepLoop closes idle screens every minute until ctx ends, then closes them all.
func (m *Manager) SweepLoop(ctx context.Context) {
	tick := time.NewTicker(time.Minute)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			m.CloseAll()
			return
		case <-tick.C:
		}
		m.mu.Lock()
		var idle []string
		for id, s := range m.list {
			if s.cmd != nil && time.Since(s.LastUsed()) > m.idleMax() {
				idle = append(idle, id)
			}
		}
		m.mu.Unlock()
		for _, id := range idle {
			log.Printf("[screen] tester screen %s idle for %s, closing", id, m.idleMax())
			_ = m.Close(context.Background(), id)
		}
	}
}

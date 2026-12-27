package boxes

import (
	"context"
	"errors"
	"slices"
	"sort"
	"time"
)

// procs.go — list, stop and wait for background commands (to exit, or to become ready).
//
// boxd provides all three (GET /procs, DELETE /procs/{id}); exposing them to the agent means it
// does not need pkill -f, whose pattern also matches the shell running it: the whole command gets
// SIGTERM and the output of what already ran is lost.
// The same goes for "wait until the background job finishes": without a tool the agent writes its own for loop with sleep.
//
// Newer boxd (feature exec-id) also numbers foreground commands (execId): when a result never came back, the same operations can look it up, wait for it and stop it.
// All these calls count as using the box (Touch): an agent that only waits on a long job via sandbox_procs wait must not be treated as gone by the idle rules.

// ProcWaitMax is the longest a wait for a background command to finish lasts. Running past it returns the current state, not an error:
// the caller can check running and decide whether to keep waiting, instead of being tied up by a single call.
const ProcWaitMax = 10 * time.Minute

// ProcListOptions filters sandbox_procs list. By default it returns only commands still running, without logTail:
// returning the whole history (hundreds of entries with 16 KB tails each) buries the entry being looked for.
type ProcListOptions struct {
	All       bool   // also return commands that have finished
	BgID      string // return only this one (running or not); includes logTail by default
	TailBytes int    // last bytes of logTail per entry; 0 means none (ProcTailBytes when bgId is given)
}

// ProcList is the result of sandbox_procs list: background commands, the foreground commands running now (on a shared box this shows what other conversations are running),
// and how many finished background commands were left out (without that count a crashed dev server vanishes from the list and looks like it never started).
type ProcList struct {
	Procs      []ProcStatus
	Foreground []ProcStatus
	Hidden     int
}

// ListProcs returns this box's background commands, ordered by start time (oldest first).
func (s *Service) ListProcs(ctx context.Context, b *Box, opt ProcListOptions) (ProcList, error) {
	if err := s.ready(ctx, b); err != nil {
		return ProcList{}, err
	}
	defer s.touchAfterProcs(ctx, b)
	tail := clampProcTail(opt.TailBytes)
	if opt.BgID != "" {
		if tail == 0 {
			tail = ProcTailBytes
		}
		st, err := s.boxd.Proc(ctx, b, b.BoxToken, opt.BgID, ProcQuery{Tail: tail})
		if err != nil {
			return ProcList{}, s.mapProcError(ctx, b, opt.BgID, err)
		}
		return ProcList{Procs: []ProcStatus{st}}, nil
	}
	ask := tail
	if ask == 0 {
		ask = -1
	}
	all, fg, err := s.boxd.Procs(ctx, b, b.BoxToken, ask)
	if err != nil {
		return ProcList{}, s.mapBoxdError(ctx, b, err)
	}
	out := ProcList{Procs: make([]ProcStatus, 0, len(all)), Foreground: fg}
	for _, st := range all {
		if !st.Running && !opt.All {
			out.Hidden++
			continue
		}
		if tail == 0 {
			st.LogTail = "" // older boxd does not understand tail=-1
		} else if len(st.LogTail) > tail {
			st.LogTail = st.LogTail[len(st.LogTail)-tail:]
		}
		out.Procs = append(out.Procs, st)
	}
	sort.SliceStable(out.Procs, func(i, j int) bool {
		if out.Procs[i].StartedAt != out.Procs[j].StartedAt {
			return out.Procs[i].StartedAt < out.Procs[j].StartedAt
		}
		return out.Procs[i].BgID < out.Procs[j].BgID
	})
	return out, nil
}

// StopProc stops a command (a background bgId or a foreground execId) and returns its state once stopped (logTail carries the last tailBytes; 0 means ProcTailBytes).
func (s *Service) StopProc(ctx context.Context, b *Box, bgID string, tailBytes int) (ProcStatus, error) {
	if bgID == "" {
		return ProcStatus{}, userErr(400, "bgId is required: list them first with action list")
	}
	if err := s.ready(ctx, b); err != nil {
		return ProcStatus{}, err
	}
	defer s.touchAfterProcs(ctx, b)
	if err := s.boxd.KillProc(ctx, b, b.BoxToken, bgID); err != nil {
		return ProcStatus{}, s.mapProcError(ctx, b, bgID, err)
	}
	st, err := s.boxd.Proc(ctx, b, b.BoxToken, bgID, ProcQuery{Tail: procTail(tailBytes)})
	if err != nil {
		// Stopped but the state could not be read back is not a failure: what was asked for is done.
		return ProcStatus{BgID: bgID, Running: false}, nil
	}
	return st, nil
}

// WaitUntil is what sandbox_procs wait waits for: exit by default; UntilReady waits for readiness (the port accepts connections or the log line appears), and also returns if the command exits first.
const (
	UntilExit  = "exit"
	UntilReady = "ready"
)

// ProcWait holds the sandbox_procs wait parameters. If ReadyPort/ReadyLog is given, it sets that readiness condition on the background command (and Until becomes ready).
// ReturnBy is the latest time the caller must have a reply (for clients whose single call cannot last as long as Timeout): if it comes before Timeout, it wins.
type ProcWait struct {
	Timeout   time.Duration
	ReturnBy  time.Time
	TailBytes int
	Until     string
	ReadyPort int
	ReadyLog  string
}

// FeatureProcReady: boxd can watch readiness conditions of background commands (readyPort, readyLog).
const FeatureProcReady = "proc-ready"

// WaitProc waits for a command to exit (or become ready) for at most timeout (0 means ProcWaitMax, which is also the cap), and never past ReturnBy if set.
// If it is still running (not yet ready) when time runs out, it returns the current state (Running still true), not an error.
func (s *Service) WaitProc(ctx context.Context, b *Box, bgID string, w ProcWait) (ProcStatus, error) {
	if bgID == "" {
		return ProcStatus{}, userErr(400, "bgId is required: list them first with action list")
	}
	if w.ReadyPort != 0 || w.ReadyLog != "" {
		w.Until = UntilReady
	}
	switch w.Until {
	case "", UntilExit, UntilReady:
	default:
		return ProcStatus{}, userErr(400, "until must be exit or ready")
	}
	timeout := w.Timeout
	if timeout <= 0 || timeout > ProcWaitMax {
		timeout = ProcWaitMax
	}
	if err := s.ready(ctx, b); err != nil {
		return ProcStatus{}, err
	}
	if w.Until == UntilReady && !slices.Contains(b.BoxdFeatures, FeatureProcReady) {
		return ProcStatus{}, userErr(409, "box %s runs an older image that cannot watch for readiness; wait for the port or log line yourself, or start a new box", b.ID)
	}
	defer s.touchAfterProcs(ctx, b)
	// Thawing may have used up part of the time: only what is left can be waited, and the state is checked at least once
	if !w.ReturnBy.IsZero() {
		timeout = min(timeout, max(time.Until(w.ReturnBy), 0))
	}
	deadline := s.now().Add(timeout)
	q := ProcQuery{Tail: procTail(w.TailBytes), ReadyPort: w.ReadyPort, ReadyLog: w.ReadyLog}
	for {
		st, err := s.boxd.Proc(ctx, b, b.BoxToken, bgID, q)
		if err != nil {
			return ProcStatus{}, s.mapProcError(ctx, b, bgID, err)
		}
		// The readiness condition only needs to be set once; later polls only read the state.
		q.ReadyPort, q.ReadyLog = 0, ""
		if w.Until == UntilReady && st.Running && st.ReadyWhen == "" {
			return st, userErr(400, "command %s was started without readyPort or readyLog: pass one of them with this wait", bgID)
		}
		done := !st.Running || (w.Until == UntilReady && st.Ready)
		if done || !s.now().Before(deadline) {
			return st, nil
		}
		select {
		case <-ctx.Done():
			return ProcStatus{}, ctx.Err()
		case <-time.After(procPollEvery):
		}
	}
}

// touchAfterProcs: sandbox_procs calls count as using the box (like every other tool), so the idle rules do not freeze it while an agent waits on a long job.
func (s *Service) touchAfterProcs(ctx context.Context, b *Box) {
	_ = s.store.Touch(context.WithoutCancel(ctx), b.ID)
}

// mapProcError: when the id is not found, explain the likely reasons; everything else goes through mapBoxdError.
func (s *Service) mapProcError(ctx context.Context, b *Box, id string, err error) error {
	var be *BoxdError
	if errors.As(err, &be) && be.Status == 404 {
		if slices.Contains(b.BoxdFeatures, FeatureExecID) {
			return userErr(404, "box %s: bgId not found: %s is not a background command or a foreground execId of this box (foreground results are kept for the last 200 commands)", b.ID, id)
		}
		return userErr(404, "box %s: bgId not found (this box runs an older image: it forgets its commands when boxd restarts, and foreground execIds cannot be looked up)", b.ID)
	}
	return s.mapBoxdError(ctx, b, err)
}

const (
	// ProcTailBytes is the default logTail length for stop, wait and list with a bgId.
	// boxd counts it in bytes, not lines.
	ProcTailBytes = 4 << 10
	// ProcTailMax caps tailBytes; it equals boxd's default log tail size.
	ProcTailMax   = 16 << 10
	procPollEvery = 2 * time.Second
)

func clampProcTail(n int) int {
	if n <= 0 {
		return 0
	}
	return min(n, ProcTailMax)
}

// procTail is the logTail that stop/wait ask for: ProcTailBytes if none was given.
func procTail(n int) int {
	if n = clampProcTail(n); n == 0 {
		return ProcTailBytes
	}
	return n
}

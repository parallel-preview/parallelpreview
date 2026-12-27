package boxes

import "fmt"

// state.go — box states (contract): spare → claimed → ready → takeover (optional) → stopping → terminated; interrupted can happen at any time.
// This is control's authoritative state machine; the status column of the boxes table only changes to what Next returns. The one exception is
// restore: a box closed by the idle rule whose S3 export is still kept goes terminated → frozen (Store.Revive; the conditions are in that UPDATE,
// see retention.go), and then recovers like any frozen box.

const (
	StatusSpare       = "spare"
	StatusClaimed     = "claimed"
	StatusReady       = "ready"
	StatusTakeover    = "takeover"
	StatusFrozen      = "frozen"
	StatusStopping    = "stopping"
	StatusTerminated  = "terminated"
	StatusInterrupted = "interrupted"
	// StatusArchived is not a database status: it is the status that the API, MCP and app show for an archived box (Box.Archived, terminated plus a cold snapshot).
	StatusArchived = "archived"
)

const (
	LifecycleSpot     = "spot"
	LifecycleOnDemand = "on_demand"

	StartedFromSpare    = "spare"
	StartedFromCold     = "cold"
	StartedFromSnapshot = "snapshot"
)

type Event string

const (
	EvClaim         Event = "claim"          // tenant claims: spare → claimed
	EvReady         Event = "ready"          // boxd claim succeeded: claimed → ready (re-claims of ready and takeover keep their state)
	EvRelease       Event = "release"        // claim failed, put back: claimed → spare
	EvTakeoverOpen  Event = "takeover_open"  // sandbox_takeover: ready → takeover
	EvTakeoverClose Event = "takeover_close" // handed back, expired, cancelled: takeover → ready
	EvFreeze        Event = "freeze"         // microVM idle freeze: ready → frozen
	EvThaw          Event = "thaw"           // resume: frozen → ready
	EvStop          Event = "stop"           // sandbox_stop, idle timeout, grace period after credits ran out: → stopping
	EvTerminated    Event = "terminated"     // machine shut down: stopping → terminated; a spare that fails to boot also goes here
	EvInterrupt     Event = "interrupt"      // spot reclaim, machine gone: any non-final state → interrupted
)

type TransitionError struct {
	From  string
	Event Event
}

func (e *TransitionError) Error() string {
	return fmt.Sprintf("box in status %s does not accept %s", e.From, e.Event)
}

// Next returns the state after the event; an event already reached returns the same state (a resend is a no-op).
func Next(cur string, ev Event) (string, error) {
	if ev == EvInterrupt {
		if cur == StatusTerminated {
			return cur, &TransitionError{From: cur, Event: ev}
		}
		return StatusInterrupted, nil
	}
	switch cur {
	case StatusSpare:
		switch ev {
		case EvClaim:
			return StatusClaimed, nil
		case EvRelease:
			return StatusSpare, nil
		case EvStop:
			return StatusStopping, nil
		case EvTerminated:
			return StatusTerminated, nil
		}
	case StatusClaimed:
		switch ev {
		case EvClaim:
			return StatusClaimed, nil
		case EvReady:
			return StatusReady, nil
		case EvRelease:
			return StatusSpare, nil
		case EvStop:
			return StatusStopping, nil
		}
	case StatusReady:
		switch ev {
		case EvReady, EvThaw:
			return StatusReady, nil
		case EvTakeoverOpen:
			return StatusTakeover, nil
		case EvTakeoverClose:
			return StatusReady, nil
		case EvFreeze:
			return StatusFrozen, nil
		case EvStop:
			return StatusStopping, nil
		}
	case StatusFrozen:
		switch ev {
		case EvFreeze:
			return StatusFrozen, nil
		case EvThaw:
			return StatusReady, nil
		case EvStop:
			return StatusStopping, nil
		}
	case StatusTakeover:
		switch ev {
		case EvTakeoverOpen:
			return StatusTakeover, nil
		case EvReady: // boxd restarted during a takeover and re-claimed: the takeover is still open, so it stays takeover
			return StatusTakeover, nil
		case EvTakeoverClose:
			return StatusReady, nil
		case EvStop:
			return StatusStopping, nil
		}
	case StatusStopping:
		switch ev {
		case EvStop:
			return StatusStopping, nil
		case EvTerminated:
			return StatusTerminated, nil
		}
	case StatusInterrupted:
		switch ev {
		case EvTerminated:
			return StatusInterrupted, nil
		}
	case StatusTerminated:
		switch ev {
		case EvTerminated, EvStop:
			return StatusTerminated, nil
		}
	}
	return cur, &TransitionError{From: cur, Event: ev}
}

// Active are the states that occupy a machine and count toward tenant usage: claimed, ready, takeover, stopping.
func Active(status string) bool {
	switch status {
	case StatusClaimed, StatusReady, StatusTakeover, StatusFrozen, StatusStopping:
		return true
	}
	return false
}

// Final are the states whose machine should be closed and no longer metered.
func Final(status string) bool {
	return status == StatusTerminated || status == StatusInterrupted
}

// Operable are the states in which a tenant can exec, sync, get, wire and shot a box.
func Operable(status string) bool {
	return status == StatusReady || status == StatusTakeover
}

// outwardStatus is the status seen by whoever uses the box (people, URLs, links, ports): a ready box the reaper is freezing (held by BeginFreeze,
// snapshot not saved yet) counts as frozen, since it cannot take requests and must be woken after the freeze finishes (ready's waitFreezing).
// The freeze and thaw flows themselves follow the stored status.
func outwardStatus(status string, freezing bool) string {
	if freezing && status == StatusReady {
		return StatusFrozen
	}
	return status
}

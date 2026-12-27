package box

import "fmt"

// State is a box's lifecycle: spare → claimed → ready → takeover (optional) → stopping → terminated, and it can move
// to interrupted at any time. booting is the internal state after boot and before reporting to control succeeds.
// takeover is not a separate state: a ready box shows as takeover while someone is connected to the takeover screen.
type State string

const (
	StateBooting     State = "booting"
	StateSpare       State = "spare"
	StateClaimed     State = "claimed"
	StateReady       State = "ready"
	StateTakeover    State = "takeover"
	StateStopping    State = "stopping"
	StateTerminated  State = "terminated"
	StateInterrupted State = "interrupted"
)

type Event string

const (
	EvReported    Event = "reported"
	EvClaim       Event = "claim"
	EvApplied     Event = "applied"
	EvApplyFailed Event = "apply_failed"
	EvShutdown    Event = "shutdown"
	EvCleaned     Event = "cleaned"
	EvInterrupt   Event = "interrupt"
)

type TransitionError struct {
	From  State
	Event Event
}

func (e *TransitionError) Error() string {
	return fmt.Sprintf("box state %s does not accept %s", e.From, e.Event)
}

// Next returns the state after the event. Receiving again an event the state has already reached is a no-op (returns the same state).
func Next(cur State, ev Event) (State, error) {
	switch cur {
	case StateBooting:
		switch ev {
		case EvReported:
			return StateSpare, nil
		case EvClaim:
			return StateClaimed, nil
		case EvShutdown:
			return StateStopping, nil
		case EvInterrupt:
			return StateInterrupted, nil
		}
	case StateSpare:
		switch ev {
		case EvReported:
			return StateSpare, nil
		case EvClaim:
			return StateClaimed, nil
		case EvShutdown:
			return StateStopping, nil
		case EvInterrupt:
			return StateInterrupted, nil
		}
	case StateClaimed:
		switch ev {
		case EvReported:
			return StateClaimed, nil
		case EvApplied:
			return StateReady, nil
		case EvApplyFailed:
			return StateSpare, nil
		case EvShutdown:
			return StateStopping, nil
		case EvInterrupt:
			return StateInterrupted, nil
		}
	case StateReady:
		switch ev {
		case EvReported:
			return StateReady, nil
		case EvShutdown:
			return StateStopping, nil
		case EvInterrupt:
			return StateInterrupted, nil
		}
	case StateStopping:
		switch ev {
		case EvReported, EvShutdown:
			return StateStopping, nil
		case EvCleaned:
			return StateTerminated, nil
		case EvInterrupt:
			return StateInterrupted, nil
		}
	case StateInterrupted:
		switch ev {
		case EvReported, EvShutdown, EvCleaned, EvInterrupt:
			return StateInterrupted, nil
		}
	case StateTerminated:
		switch ev {
		case EvReported, EvCleaned:
			return StateTerminated, nil
		}
	}
	return cur, &TransitionError{From: cur, Event: ev}
}

// Claimable reports whether a box in this state can be claimed.
func Claimable(s State) bool { return s == StateBooting || s == StateSpare }

// Final reports whether the box has reached the end (control should reclaim the machine).
func Final(s State) bool { return s == StateTerminated || s == StateInterrupted }

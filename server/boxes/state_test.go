package boxes

import (
	"errors"
	"testing"
)

func TestStateHappyPath(t *testing.T) {
	steps := []struct {
		ev   Event
		want string
	}{
		{EvClaim, StatusClaimed},
		{EvReady, StatusReady},
		{EvTakeoverOpen, StatusTakeover},
		{EvTakeoverClose, StatusReady},
		{EvStop, StatusStopping},
		{EvTerminated, StatusTerminated},
	}
	cur := StatusSpare
	for _, s := range steps {
		next, err := Next(cur, s.ev)
		if err != nil || next != s.want {
			t.Fatalf("%s + %s = %s (%v), want %s", cur, s.ev, next, err, s.want)
		}
		cur = next
	}
}

func TestStateInterruptFromAnywhereExceptTerminated(t *testing.T) {
	for _, st := range []string{StatusSpare, StatusClaimed, StatusReady, StatusTakeover, StatusStopping, StatusInterrupted} {
		next, err := Next(st, EvInterrupt)
		if err != nil || next != StatusInterrupted {
			t.Errorf("%s + interrupt = %s (%v)", st, next, err)
		}
	}
	if _, err := Next(StatusTerminated, EvInterrupt); err == nil {
		t.Error("terminated must not become interrupted")
	}
}

func TestStateIdempotentAndInvalid(t *testing.T) {
	for _, c := range []struct {
		from string
		ev   Event
	}{
		{StatusClaimed, EvClaim}, {StatusReady, EvReady}, {StatusTakeover, EvReady}, {StatusTakeover, EvTakeoverOpen}, {StatusStopping, EvStop}, {StatusTerminated, EvTerminated}, {StatusInterrupted, EvTerminated},
	} {
		next, err := Next(c.from, c.ev)
		if err != nil || next != c.from {
			t.Errorf("%s + %s should be a no-op, got %s (%v)", c.from, c.ev, next, err)
		}
	}
	for _, c := range []struct {
		from string
		ev   Event
	}{
		{StatusSpare, EvReady}, {StatusSpare, EvTakeoverOpen}, {StatusClaimed, EvTakeoverOpen}, {StatusReady, EvClaim},
		{StatusTerminated, EvClaim}, {StatusInterrupted, EvReady}, {StatusStopping, EvTakeoverOpen}, {StatusReady, EvRelease},
	} {
		_, err := Next(c.from, c.ev)
		var te *TransitionError
		if !errors.As(err, &te) {
			t.Errorf("%s + %s must be rejected, got %v", c.from, c.ev, err)
		}
	}
}

func TestStatePredicates(t *testing.T) {
	if !Active(StatusClaimed) || !Active(StatusStopping) || Active(StatusSpare) || Active(StatusTerminated) {
		t.Error("Active")
	}
	if !Final(StatusTerminated) || !Final(StatusInterrupted) || Final(StatusReady) {
		t.Error("Final")
	}
	if !Operable(StatusReady) || !Operable(StatusTakeover) || Operable(StatusClaimed) {
		t.Error("Operable")
	}
}

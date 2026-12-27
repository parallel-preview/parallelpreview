package box

import "testing"

func TestStateMachine(t *testing.T) {
	cases := []struct {
		from State
		ev   Event
		want State
		err  bool
	}{
		{StateBooting, EvReported, StateSpare, false},
		{StateBooting, EvClaim, StateClaimed, false},
		{StateBooting, EvShutdown, StateStopping, false},
		{StateBooting, EvInterrupt, StateInterrupted, false},
		{StateBooting, EvApplied, StateBooting, true},
		{StateSpare, EvClaim, StateClaimed, false},
		{StateSpare, EvReported, StateSpare, false},
		{StateSpare, EvApplied, StateSpare, true},
		{StateClaimed, EvApplied, StateReady, false},
		{StateClaimed, EvApplyFailed, StateSpare, false},
		{StateClaimed, EvClaim, StateClaimed, true},
		{StateClaimed, EvReported, StateClaimed, false},
		{StateReady, EvClaim, StateReady, true},
		{StateReady, EvShutdown, StateStopping, false},
		{StateReady, EvInterrupt, StateInterrupted, false},
		{StateReady, EvReported, StateReady, false},
		{StateStopping, EvCleaned, StateTerminated, false},
		{StateStopping, EvShutdown, StateStopping, false},
		{StateStopping, EvClaim, StateStopping, true},
		{StateInterrupted, EvShutdown, StateInterrupted, false},
		{StateInterrupted, EvClaim, StateInterrupted, true},
		{StateTerminated, EvClaim, StateTerminated, true},
		{StateTerminated, EvShutdown, StateTerminated, true},
		{StateTerminated, EvInterrupt, StateTerminated, true},
		{StateTerminated, EvReported, StateTerminated, false},
	}
	for _, c := range cases {
		got, err := Next(c.from, c.ev)
		if (err != nil) != c.err || got != c.want {
			t.Errorf("Next(%s, %s) = %s, err=%v; want %s err=%v", c.from, c.ev, got, err, c.want, c.err)
		}
	}
}

func TestStateHelpers(t *testing.T) {
	for _, s := range []State{StateBooting, StateSpare} {
		if !Claimable(s) {
			t.Errorf("%s should be claimable", s)
		}
	}
	for _, s := range []State{StateClaimed, StateReady, StateStopping, StateTerminated, StateInterrupted} {
		if Claimable(s) {
			t.Errorf("%s should not be claimable", s)
		}
	}
	if !Final(StateTerminated) || !Final(StateInterrupted) || Final(StateReady) {
		t.Error("Final wrong")
	}
}

func TestStateFullLifecycle(t *testing.T) {
	s := StateBooting
	for _, ev := range []Event{EvReported, EvClaim, EvApplied, EvShutdown, EvCleaned} {
		var err error
		if s, err = Next(s, ev); err != nil {
			t.Fatalf("%s: %v", ev, err)
		}
	}
	if s != StateTerminated {
		t.Fatalf("got %s", s)
	}
}

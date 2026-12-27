package boxes

import (
	"errors"
	"strings"
	"testing"
)

const spotWarning = `{"version":"0","id":"1","detail-type":"EC2 Spot Instance Interruption Warning","source":"aws.ec2","account":"123456789012",
"time":"2026-09-16T04:00:00Z","region":"ap-northeast-1","resources":["arn:aws:ec2:ap-northeast-1:123456789012:instance/i-abc"],
"detail":{"instance-id":"i-abc","instance-action":"terminate"}}`

func TestParseEC2EventSpotWarning(t *testing.T) {
	ev, err := ParseEC2Event([]byte(spotWarning))
	if err != nil {
		t.Fatal(err)
	}
	if ev.InstanceID != "i-abc" || ev.InstanceAction != "terminate" || ev.DetailType != EventSpotInterruption {
		t.Fatalf("%+v", ev)
	}
	reason := ev.InterruptionReason()
	if !strings.HasPrefix(reason, "spot interruption: terminate at 2026-09-16T04:00:00Z") {
		t.Fatalf("reason %q", reason)
	}
}

func TestParseEC2EventStateChange(t *testing.T) {
	for state, want := range map[string]string{"terminated": "instance terminated outside control", "stopped": "instance stopped outside control", "running": "", "pending": ""} {
		raw := `{"detail-type":"EC2 Instance State-change Notification","source":"aws.ec2","time":"2026-09-16T04:00:00Z","detail":{"instance-id":"i-1","state":"` + state + `"}}`
		ev, err := ParseEC2Event([]byte(raw))
		if err != nil {
			t.Fatal(err)
		}
		if got := ev.InterruptionReason(); got != want {
			t.Errorf("state %s: reason %q want %q", state, got, want)
		}
	}
}

func TestParseEC2EventRebalanceAndIgnored(t *testing.T) {
	ev, err := ParseEC2Event([]byte(`{"detail-type":"EC2 Instance Rebalance Recommendation","source":"aws.ec2","detail":{"instance-id":"i-1"}}`))
	if err != nil || ev.InterruptionReason() != "" {
		t.Fatalf("rebalance must parse with no interruption: %v %q", err, ev.InterruptionReason())
	}
	_, err = ParseEC2Event([]byte(`{"detail-type":"Scheduled Event","source":"aws.events","detail":{}}`))
	if !errors.Is(err, ErrEventIgnored) {
		t.Fatalf("unknown type must be ignored: %v", err)
	}
	if _, err := ParseEC2Event([]byte(`{"detail-type":"EC2 Spot Instance Interruption Warning","source":"aws.other","detail":{"instance-id":"i-1"}}`)); err == nil {
		t.Fatal("wrong source must fail")
	}
	if _, err := ParseEC2Event([]byte(`{"detail-type":"EC2 Spot Instance Interruption Warning","source":"aws.ec2","detail":{}}`)); err == nil {
		t.Fatal("missing instance-id must fail")
	}
	if _, err := ParseEC2Event([]byte(`not json`)); err == nil {
		t.Fatal("bad json must fail")
	}
}

// The event's machine is not a box (a host and the like): answer 200 and ignore it, so EventBridge does not send it again.
func TestEventsIgnoreInstanceThatIsNotABoxAgainstPostgres(t *testing.T) {
	h := newHarness(t)
	if code, body := h.call(h.internal, "POST", "/v1/internal/events", "", []byte(spotWarning), map[string]string{"X-Event-Token": "event-token"}); code != 200 || !strings.Contains(body, "unknown instance i-abc") {
		t.Fatalf("a machine that is not a box should be ignored: %d %s", code, body)
	}
}

package boxes

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// spot.go — EC2 events EventBridge sends to control (API destination, POST /v1/internal/events).
// Only three detail-types are accepted: the two-minute spot interruption warning, instance state changes, and rebalance recommendations (logged only).

const (
	EventSpotInterruption = "EC2 Spot Instance Interruption Warning"
	EventStateChange      = "EC2 Instance State-change Notification"
	EventRebalance        = "EC2 Instance Rebalance Recommendation"
)

type EC2Event struct {
	DetailType     string
	InstanceID     string
	InstanceAction string
	State          string
	Time           time.Time
}

var ErrEventIgnored = errors.New("event type not handled")

// ParseEC2Event parses an EventBridge event JSON; returns ErrEventIgnored for unknown detail-types and an error if instance-id is missing.
func ParseEC2Event(raw []byte) (EC2Event, error) {
	var env struct {
		DetailType string          `json:"detail-type"`
		Source     string          `json:"source"`
		Time       time.Time       `json:"time"`
		Detail     json.RawMessage `json:"detail"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return EC2Event{}, fmt.Errorf("event is not JSON: %w", err)
	}
	ev := EC2Event{DetailType: env.DetailType, Time: env.Time}
	switch env.DetailType {
	case EventSpotInterruption, EventStateChange, EventRebalance:
	default:
		return ev, ErrEventIgnored
	}
	if env.Source != "aws.ec2" {
		return ev, fmt.Errorf("event source %q is not aws.ec2", env.Source)
	}
	var detail struct {
		InstanceID     string `json:"instance-id"`
		InstanceAction string `json:"instance-action"`
		State          string `json:"state"`
	}
	if err := json.Unmarshal(env.Detail, &detail); err != nil {
		return ev, fmt.Errorf("event detail: %w", err)
	}
	if detail.InstanceID == "" {
		return ev, errors.New("event detail has no instance-id")
	}
	ev.InstanceID = detail.InstanceID
	ev.InstanceAction = detail.InstanceAction
	ev.State = detail.State
	return ev, nil
}

// InterruptionReason turns the event into boxes.status_reason text; an empty string means the event should not mark the box interrupted.
func (e EC2Event) InterruptionReason() string {
	switch e.DetailType {
	case EventSpotInterruption:
		action := e.InstanceAction
		if action == "" {
			action = "terminate"
		}
		return "spot interruption: " + action + " at " + e.Time.UTC().Format(time.RFC3339)
	case EventStateChange:
		switch e.State {
		case "shutting-down", "terminated", "stopping", "stopped":
			return "instance " + e.State + " outside control"
		}
	}
	return ""
}

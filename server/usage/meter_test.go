package usage

import (
	"math"
	"testing"
	"time"
)

func TestRuntimeMinutes(t *testing.T) {
	from := time.Date(2026, 9, 16, 12, 0, 0, 0, time.UTC)
	if m, ok := RuntimeMinutes(from, from.Add(90*time.Second)); !ok || math.Abs(m-1.5) > 1e-9 {
		t.Fatalf("%v %v", m, ok)
	}
	if m, ok := RuntimeMinutes(from, from.Add(time.Hour)); !ok || m != 60 {
		t.Fatalf("%v %v", m, ok)
	}
	if _, ok := RuntimeMinutes(from, from); ok {
		t.Fatal("zero duration must produce no event")
	}
	if _, ok := RuntimeMinutes(from.Add(time.Second), from); ok {
		t.Fatal("negative duration must produce no event")
	}
	if m, _ := RuntimeMinutes(from, from.Add(1234567*time.Nanosecond)); m != 0.000021 {
		t.Fatalf("rounded to six decimals, got %v", m)
	}
}

func TestUnitsAndKinds(t *testing.T) {
	for kind, unit := range map[string]string{KindBoxRuntimeSpot: UnitMinute, KindBoxRuntimeOnDemand: UnitMinute, KindBoxEgress: UnitByte, KindLogWrite: UnitByte, KindLogStorage: UnitByteHour, KindArtifactStorage: UnitByteHour, "x": ""} {
		if UnitFor(kind) != unit {
			t.Errorf("UnitFor(%s) = %s", kind, UnitFor(kind))
		}
	}
	if RuntimeKind("spot", "ec2") != KindBoxRuntimeSpot || RuntimeKind("on_demand", "ec2") != KindBoxRuntimeOnDemand || RuntimeKind("", "") != KindBoxRuntimeSpot || RuntimeKind("spot", "microvm") != KindBoxRuntimeMicroVM {
		t.Error("RuntimeKind")
	}
}

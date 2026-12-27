package usage

import (
	"context"
	"fmt"
	"math"
)

// rates.go: usage event kinds and units (matching the usage_events CHECK constraints) and the rate lookup interface.
// The rate table is usage_rates; credits.Rates implements Rates: cost = quantity × usd_per_unit,
// credits = cost / 0.001. Meter computes no money itself; it only hands quantities to Rates.

const (
	KindBoxRuntimeSpot       = "box_runtime_spot"
	KindBoxRuntimeOnDemand   = "box_runtime_on_demand"
	KindBoxRuntimeMicroVM    = "box_runtime_microvm"
	KindDeviceRuntimeAndroid = "device_runtime_android"
	KindDeviceRuntimeIOS     = "device_runtime_ios"
	KindBoxEgress            = "box_egress"
	KindLogWrite             = "log_write"
	KindLogStorage           = "log_storage"
	KindArtifactStorage      = "artifact_storage"
	// KindEgressIP counts the minutes an account has a box with a dedicated egress IP running, once however many boxes
	// run at the same time (written with the same span as runtime; frozen time is not counted).
	KindEgressIP = "egress_ip"

	UnitMinute   = "minute"
	UnitByte     = "byte"
	UnitByteHour = "byte_hour"
)

// Rates returns the cost and credits of a usage quantity; credits.Rates implements it.
type Rates interface {
	Cost(ctx context.Context, kind string, quantity float64) (costUSD, credits float64, err error)
}

func UnitFor(kind string) string {
	switch kind {
	case KindBoxRuntimeSpot, KindBoxRuntimeOnDemand, KindBoxRuntimeMicroVM,
		KindDeviceRuntimeAndroid, KindDeviceRuntimeIOS, KindEgressIP:
		return UnitMinute
	case KindBoxEgress, KindLogWrite:
		return UnitByte
	case KindLogStorage, KindArtifactStorage:
		return UnitByteHour
	}
	return ""
}

// RuntimeKind picks the rate by placement and instance lifecycle: microVM has one row per slot; EC2 is spot or
// on-demand.
func RuntimeKind(lifecycle, placement string) string {
	if placement == "microvm" {
		return KindBoxRuntimeMicroVM
	}
	if lifecycle == "on_demand" {
		return KindBoxRuntimeOnDemand
	}
	return KindBoxRuntimeSpot
}

// FixedRates are rates that need no database: kind -> USD per unit. cost = quantity × USD per unit,
// credits = cost / 0.001 (rounded to 0.0001 credits, the precision of usage_events.credits). Used by self-hosted
// installs and tests; the hosted service uses its billing rate table.
type FixedRates map[string]float64

func (r FixedRates) Cost(_ context.Context, kind string, quantity float64) (costUSD, credits float64, err error) {
	perUnit, ok := r[kind]
	if !ok {
		return 0, 0, fmt.Errorf("usage: no rate for %s", kind)
	}
	costUSD = quantity * perUnit
	return costUSD, math.Round(costUSD/0.001*10000) / 10000, nil
}

// SeedRates are the values the hosted service's rate table is seeded with (matching its usage_rates). Tests use them
// to compute expected credits.
var SeedRates = FixedRates{
	KindBoxRuntimeSpot:       0.00111,
	KindBoxRuntimeOnDemand:   0.003565,
	KindBoxEgress:            0.000000000106170773506164550800,
	KindArtifactStorage:      0.000000000000031894608719708168,
	KindBoxRuntimeMicroVM:    0.000483333333333333330000000000,
	KindDeviceRuntimeAndroid: 0.000916666666666666670000000000,
	KindDeviceRuntimeIOS:     0.001,
	KindEgressIP:             0.000083333333333333333333000000,
}

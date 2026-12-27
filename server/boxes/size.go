package boxes

import (
	"database/sql/driver"
	"fmt"
	"math"
	"strconv"
	"strings"
)

// Size is a slot count: a box takes 0.5, 1, 2 or 4 slots, or a sum of slots (a host may report 3.5 used or free). The value is the slot count
// itself, so Size(2) is two slots; every multiple of half a slot is exact in float64, so sums and comparisons have no error.
// One slot is 2 vCPU + 8 GiB; half a slot is 1 vCPU + 2 GiB (Firecracker vCPUs must be whole numbers), for running one Chromium or a small script.
// The API, the database (numeric) and hostd all write it as the slot number.
type Size float64

const (
	SizeHalf Size = 0.5
	SizeOne  Size = 1
)

// Valid: greater than 0 and a multiple of half a slot.
func (s Size) Valid() bool {
	half := float64(s) * 2
	return s > 0 && half == math.Trunc(half) && half <= math.MaxInt32
}

// SlotsSize turns an integer slot setting (HOST_SLOTS, HOST_POOL_HEADROOM) into a Size.
func SlotsSize(n int) Size { return Size(n) }

// OrOne: unset (0) means 1 slot.
func (s Size) OrOne() Size {
	if s <= 0 {
		return SizeOne
	}
	return s
}

func (s Size) String() string { return strconv.FormatFloat(float64(s), 'f', -1, 64) }

// VCPUs and MemoryGB are the resources a VM of this size gets (matching microvm/versions.env).
func (s Size) VCPUs() int {
	if s.OrOne() == SizeHalf {
		return HalfVCPUs
	}
	return UnitVCPUs * int(s.OrOne())
}

func (s Size) MemoryGB() int {
	if s.OrOne() == SizeHalf {
		return HalfMemoryGB
	}
	return UnitMemoryGB * int(s.OrOne())
}

// Value stores the slot count in the database (boxes.size, capacity_waits.size and hosts.slots_* are all numeric).
func (s Size) Value() (driver.Value, error) { return float64(s), nil }

// Scan reads numeric (lib/pq gives []byte like "0.5", "14") or an integer.
func (s *Size) Scan(src any) error {
	switch v := src.(type) {
	case nil:
		*s = 0
	case int64:
		*s = Size(v)
	case float64:
		*s = Size(v)
	case []byte:
		f, err := strconv.ParseFloat(strings.TrimSpace(string(v)), 64)
		if err != nil {
			return fmt.Errorf("size %q: %w", v, err)
		}
		*s = Size(f)
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
		if err != nil {
			return fmt.Errorf("size %q: %w", v, err)
		}
		*s = Size(f)
	default:
		return fmt.Errorf("size: unsupported type %T", src)
	}
	return nil
}

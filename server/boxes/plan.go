package boxes

import "strings"

// plan.go — plan names and box sizes. There is no cap on concurrent boxes: credits and free host slots are the only limits.

const (
	PlanFree = "free"
	PlanPro  = "pro"
	PlanMax  = "max"
)

// PlanRank orders plans: max > pro > everything else. Plans other than free are written by the cloud edition's billing; self-hosted deployments are always free.
func PlanRank(plan string) int {
	switch plan {
	case PlanMax:
		return 2
	case PlanPro:
		return 1
	default:
		return 0
	}
}

// DevMemberPrefix is the member id prefix of the cloud edition's member service test site.
const DevMemberPrefix = "dev:"

// BoxSizes are the slot counts a box can take (matches VM_SIZES in microvm/versions.env). One slot is 2 vCPU + 8 GiB; a half slot is 1 vCPU + 2 GiB.
// The cap is 4 because hosts are r8id.2xlarge (7 slots) and an 8-slot box would not fit; it does not depend on the plan.
var BoxSizes = []Size{SizeHalf, SizeOne, 2 * SizeOne, 4 * SizeOne}

// One slot's spec, matching VM_VCPUS and VM_MEM_MIB in microvm/versions.env; the half slot matches VM_HALF_VCPUS and VM_HALF_MEM_MIB.
const (
	UnitVCPUs    = 2
	UnitMemoryGB = 8
	HalfVCPUs    = 1
	HalfMemoryGB = 2
)

func ValidSize(n Size) bool {
	for _, s := range BoxSizes {
		if s == n {
			return true
		}
	}
	return false
}

// sizesText lists the sizes for error messages: 0.5, 1, 2, 4.
func sizesText() string {
	parts := make([]string, len(BoxSizes))
	for i, s := range BoxSizes {
		parts[i] = s.String()
	}
	return strings.Join(parts, ", ")
}

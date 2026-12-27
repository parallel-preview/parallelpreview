package boxes

import (
	"os"
	"slices"
	"strings"
	"testing"
)

// Before deploying control, deploy.sh compares the current image's boxd features with boxd-features.required, so control never ships
// ahead of an image that lacks what it needs (which would make boxes fail to start). The list must match the boxd features control checks:
// a missing one is not caught by the deploy; an extra one blocks the deploy on something that does not exist.
func TestDeployRequiredBoxdFeatures(t *testing.T) {
	raw, err := os.ReadFile("../boxd-features.required")
	if err != nil {
		t.Fatal(err)
	}
	var listed []string
	for _, line := range strings.Split(string(raw), "\n") {
		if line, _, _ = strings.Cut(line, "#"); strings.TrimSpace(line) != "" {
			listed = append(listed, strings.TrimSpace(line))
		}
	}
	// FeatureReviewBar only tells the app whether to include the fragment; images reporting review-hello lack it (services.go), so it does not block deploys.
	used := []string{FeatureTargetPort, FeatureAddrPerName, FeatureScenePorts, FeatureLink, FeatureEndpoints, FeatureTakeOver,
		FeatureCapture, FeatureWebMark, featureScreenOrientation, FeatureReplayRender}
	slices.Sort(listed)
	slices.Sort(used)
	if !slices.Equal(listed, used) {
		t.Fatalf("boxd-features.required = %v\ncontrol uses       = %v", listed, used)
	}
}

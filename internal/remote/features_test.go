package remote

import (
	"slices"
	"strings"
	"testing"
)

// A feature a release's project needs (projectFeatures) is one the server's devopsy reports,
// and is added to what the session checks beside its scripts' own needs, where an older
// server refuses it before the upload.
func TestProjectFeatures(t *testing.T) {
	t.Parallel()
	if !slices.Contains(strings.Fields(FeaturesList()), UIDsFeature) {
		t.Errorf("%s is not reported: %s", UIDsFeature, FeaturesList())
	}
	also := append(NeedsOf("devopsy --say info x"), UIDsFeature)
	if !slices.Contains(also, "say") || !slices.Contains(also, UIDsFeature) {
		t.Errorf("needs %v", also)
	}
	if got := needsLine("true\n", also...); !strings.Contains(got, UIDsFeature) {
		t.Errorf("the prelude's line %q lacks %s", got, UIDsFeature)
	}
}

package remote

import (
	"slices"
	"testing"
)

// Review round 1 (Opus): sync-start-left is needed by what calls --sync-services start-left, a
// sync's holder and a release that syncs, whatever kind or key, and by no other script: an older
// child refuses those in their prelude, before anything stops, and runs everything else.
func TestReview1OpusSyncStartLeftNeededByWhatCallsIt(t *testing.T) {
	t.Parallel()
	needing := []string{"activate+sync", "sync only", "holder", "holder plain", "holder keyed"}
	for name, s := range allScripts() {
		if got := slices.Contains(Needs(s), SyncStartLeftFeature); got != slices.Contains(needing, name) {
			t.Errorf("%s: needs %s %v, want %v", name, SyncStartLeftFeature, got, !got)
		}
	}
}

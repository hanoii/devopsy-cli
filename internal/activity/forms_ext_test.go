package activity_test

import (
	"testing"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/door"
	"github.com/hanoii/devopsy-cli/internal/remote"
)

// The forms that copy a pattern another package owns, which imports this one, take what it
// takes: a name (remote.ValidName), an invocation's id (remote.SyncIDPattern), a release's id
// (remote.ReleaseIDFormat), a project user's id (door.ValidProjectID).
func TestFormsTakeWhatTheirOwnersTake(t *testing.T) {
	t.Parallel()
	words := []string{"shop", "a-b", "a--b", "-a", "A", "a_b", "a1", "1764597611.3fa2c1", "1764597611.3FA2C1", "1.abcdef",
		"20261201120000", "2026120112000", "00000000000000aa", "00000000000000AA", "0000000000000aa", ""}
	for _, w := range words {
		if activity.Fits("for", w) != (remote.ValidName(w) && len(w) <= 63) {
			t.Errorf("name %q: %v", w, activity.Fits("for", w))
		}
		if activity.Fits("op", w) != remote.SyncIDPattern.MatchString(w) {
			t.Errorf("op %q: %v", w, activity.Fits("op", w))
		}
		if activity.Fits("release", w) != remote.ReleaseIDFormat.MatchString(w) {
			t.Errorf("release %q: %v", w, activity.Fits("release", w))
		}
		if activity.Fits("project", w) != door.ValidProjectID(w) {
			t.Errorf("project %q: %v", w, activity.Fits("project", w))
		}
	}
}

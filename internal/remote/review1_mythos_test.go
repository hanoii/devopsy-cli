package remote

import (
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/activity"
)

// What a session claims of who runs it and of its CI run is what a line's by and run take: one
// form each (activity.Forms), whoever checks it.
//
// Found in review 1: claimedBy and claimedRun checked by and run on their own; they are the
// forms' (activity.Fits).
func TestReview1MythosASessionsClaimsAreALinesForms(t *testing.T) {
	t.Parallel()
	for _, by := range []string{"ci@example.com", "two words", strings.Repeat("a", 256), strings.Repeat("a", 257), "line\nbreak", "a‮b", "a\xffb"} {
		if claimedBy(by) != activity.Fits("by", by) {
			t.Errorf("by %q: a session's claim %v, a line's form %v", by, claimedBy(by), activity.Fits("by", by))
		}
	}
	for _, run := range []string{"https://ci.example.com/runs/1", "http://ci.example.com/runs/1", "https://ci.example.com/a b",
		"https://ci.example.com/" + strings.Repeat("a", 300), "https://ci.example.com/‮", "https://ci.example.com/\xff"} {
		if claimedRun(run) != activity.Fits("run", run) {
			t.Errorf("run %q: a session's claim %v, a line's form %v", run, claimedRun(run), activity.Fits("run", run))
		}
	}
}

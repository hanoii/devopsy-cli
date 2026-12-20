package remote

import (
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/activity"
)

// What a session claims of who runs it and of its CI run is what a line's by and run take: one
// form each (activity.Forms), whoever checks it.
//
// Bug, review 1: claimedBy and claimedRun check by and run on their own, with caps of their own,
// beside the forms the writer holds every script's line to (activity.Formed), and they differ: a
// by or a run holding a bidi control, or a byte that is no UTF-8, is a session's claim, kept on
// the lines Go writes, and off its form, dropped from the lines that session's scripts write. One
// check written twice, as commandName (commandForm) and sshFrom (fromForm) are in cmd/devopsy,
// against the forms' own rule: a writer that checks a field of its own drifts from the others.
func TestReview1MythosASessionsClaimsAreALinesForms(t *testing.T) {
	t.Parallel()
	for _, by := range []string{"ci@example.com", "two words", strings.Repeat("a", byMax), strings.Repeat("a", byMax+1), "line\nbreak", "a‮b", "a\xffb"} {
		if claimedBy(by) != activity.Fits("by", by) {
			t.Errorf("by %q: a session's claim %v, a line's form %v", by, claimedBy(by), activity.Fits("by", by))
		}
	}
	for _, run := range []string{"https://ci.example.com/runs/1", "http://ci.example.com/runs/1", "https://ci.example.com/a b",
		"https://ci.example.com/" + strings.Repeat("a", runMax), "https://ci.example.com/‮", "https://ci.example.com/\xff"} {
		if claimedRun(run) != activity.Fits("run", run) {
			t.Errorf("run %q: a session's claim %v, a line's form %v", run, claimedRun(run), activity.Fits("run", run))
		}
	}
}

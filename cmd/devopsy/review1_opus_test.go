package main

import (
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/activity"
)

// Review round 1 (Opus) of feat/activity-syncs: failing tests that prove bugs, each named in
// its comment.

// syncEnd is the last end of kind on env among ls, nil with none.
func syncEnd(ls []activity.Line, kind, env string) *activity.Line {
	for i := len(ls) - 1; i >= 0; i-- {
		if l := ls[i]; l.Kind == kind && l.Env == env && l.Phase == activity.PhaseEnd {
			return &ls[i]
		}
	}
	return nil
}

// Bug: a sync's holder killed outright in its run step, after a complete copy (its mark
// cleared, its record gone), is swept by the next lock-taker as cut "before anything was
// copied: nothing changed" (sweptAt's AtBefore): the child holds the parent's data. A reset
// killed there would read the same over a wiped and replaced child.
func TestReview1OpusHolderKilledInRunStepSweptAsBefore(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "linux" {
		t.Skip("FAKE_KILL_RUN reads /proc")
	}
	s, host := activitySetup(t)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("dev (%d):\n%s", code, out)
	}
	killed := filepath.Join(t.TempDir(), "killed")
	out, _ := s.run([]string{"FAKE_KILL_RUN=" + killed}, "@dev", "--sync", "--yes")
	if !fileExists(killed) {
		t.Fatalf("the holder's run step never ran:\n%s", out)
	}
	if next, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("the next release (%d):\n%s", code, next)
	}
	l := syncEnd(activityLines(t, host), activity.KindSync, "shop/dev")
	if l == nil || l.Result != activity.ResultCut {
		t.Fatalf("the killed holder's end: %+v\n%s", l, out)
	}
	if l.At == activity.AtBefore || strings.Contains(l.Msg, "nothing changed") {
		t.Errorf("a holder killed past its complete copy is swept as cut before it copied: at %q, %q", l.At, l.Msg)
	}
}

// Bug: a release that syncs, whose child's services did not start again after a complete copy,
// now exits remote.LeftDownExit (7) to the operator and says "the sync failed (7)":
// childFinish returns LeftDownExit for the holder's activity, and the activation keeps it as
// its status (runStretch removes LeftDownFile but leaves the code), a code between devopsy's
// pieces only reaching the operator. Before the branch it exited 1.
func TestReview1OpusReleaseSyncLeftDownExitReachesOperator(t *testing.T) {
	t.Parallel()
	s, _ := activitySetup(t)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("dev (%d):\n%s", code, out)
	}
	out, code := s.run([]string{"FAIL_START=shop-dev"}, "@dev", "--release-sync", "--yes")
	if code != 1 || strings.Contains(out, "failed (7)") {
		t.Errorf("a release whose sync left the child's services down (%d), want 1:\n%s", code, out)
	}
}

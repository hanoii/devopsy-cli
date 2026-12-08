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

// Bug: Docker not answering on the parent while the push reads its labels is no refusal (what
// keeps a check from telling is a failure, internals/activity.md), yet the push ends refused:
// pushChecks wraps every error of cli.SyncServices in report.Refused at its call, where the rule
// is "marked where it is made, never by a caller" (cli.SyncServices marks its own refusals and
// leaves compose's failure unmarked). The holder then ends refused too: PushRefusedExit carries
// any failure of the push's checks that exits 1, which the holder reads as a refusal.
func TestReview1OpusPushLabelsReadFailureEndsRefused(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("dev (%d):\n%s", code, out)
	}
	// The parent's compose config fails in the push alone (its DEVOPSY_SYNC_TO_DIR), and only
	// as cli.SyncServices reads it, from current with devopsy's compose file (pushChecks' label
	// read): the data's windows read before it (ParentData, from the release's directory, or
	// current with no second file) still answer.
	write(t, s.log+".shop-prod", `if [ -n "${DEVOPSY_SYNC_TO_DIR:-}" ] && [ "$1" = compose ]; then
  case " $* " in *"/current/.devopsy/compose.yaml -f "*" config "*) echo "Cannot connect to the Docker daemon at unix:///var/run/docker.sock. Is the docker daemon running?" >&2; exit 1 ;; esac
fi
`, 0o644)
	out, _ := s.run(nil, "@dev", "--sync", "--yes")
	ls := activityLines(t, host)
	push, holder := syncEnd(ls, activity.KindPush, "shop/prod"), syncEnd(ls, activity.KindSync, "shop/dev")
	if push == nil || push.Result != activity.ResultFailed {
		t.Errorf("the push whose labels' read failed: %+v, want failed\n%s", push, out)
	}
	if holder == nil || holder.Result == activity.ResultRefused {
		t.Errorf("the holder of a push whose labels' read failed: %+v, want no refusal\n%s", holder, out)
	}
}

// Bug: Docker not answering on the parent while the push reads its data's windows ends the
// push refused, saying the parent's data changed while the sync waited: ParentData swallows
// its listing's failure (a warning, "") and pushChecks takes the sum's difference for a
// refusal, now marked report.Refused, so the activity logs a refusal for a Docker that did not
// answer.
func TestReview1OpusPushDataSumFailureEndsRefused(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("dev (%d):\n%s", code, out)
	}
	write(t, s.log+".shop-prod", pushConfigFails, 0o644)
	out, _ := s.run(nil, "@dev", "--sync", "--yes")
	push := syncEnd(activityLines(t, host), activity.KindPush, "shop/prod")
	if push == nil || push.Result != activity.ResultFailed {
		t.Errorf("the push whose data's windows did not read: %+v, want failed\n%s", push, out)
	}
}

// pushConfigFails is a fake docker's part (sourced) failing compose config in a push.
const pushConfigFails = `if [ -n "${DEVOPSY_SYNC_TO_DIR:-}" ] && [ "$1" = compose ]; then
  case " $* " in *" config "*) echo "Cannot connect to the Docker daemon at unix:///var/run/docker.sock. Is the docker daemon running?" >&2; exit 1 ;; esac
fi
`

// leftDownNoted is whether ls has a left-down note on env.
func leftDownNoted(ls []activity.Line, env string) bool {
	for _, l := range ls {
		if l.Kind == activity.KindLeftDown && l.Env == env {
			return true
		}
	}
	return false
}

// Bug: services a sync stopped that did not start again are noted only after a complete copy:
// internals/activity.md's rule is "noted once found ... and its end carries them too, whatever
// its result". The push whose copy failed and whose parent's services did not start again
// ends failed with no left-down note and no down (finish passes down only when copied); the
// holder whose push failed before writing, the child's services not started again by its
// abort, ends with neither either (syncBlock reads LeftDownExit from finish go alone, and
// childFinish names nothing on abort), its end then saying nothing was copied while its
// services are down.
func TestReview1OpusLeftDownUnnotedWithoutCopy(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("dev (%d):\n%s", code, out)
	}
	before := len(activityLines(t, host))
	out, _ := s.run([]string{"FAIL_RSYNC=23", "FAIL_START=shop-prod"}, "@dev", "--sync", "--yes")
	ls := activityLines(t, host)[before:]
	if push := syncEnd(ls, activity.KindPush, "shop/prod"); push == nil || len(push.Down) == 0 || !leftDownNoted(ls, "shop/prod") {
		t.Errorf("a push whose copy failed, the parent's services not started again: its end %+v, a left-down note %v\n%s", push, leftDownNoted(ls, "shop/prod"), out)
	}
	if left := fakeDown(s, "shop-prod"); len(left) == 0 {
		t.Fatalf("the parent's services all run: the case is not staged")
	}
	if out, code := s.run(nil, "@prod", "--release"); code != 0 {
		t.Fatalf("prod again (%d):\n%s", code, out)
	}
	if out, code := s.run(nil, "@dev", "--sync", "--yes"); code != 0 {
		t.Fatalf("dev synced again (%d):\n%s", code, out)
	}
	before = len(activityLines(t, host))
	out, _ = s.run([]string{"FAIL_STOP=shop-prod", "FAIL_START=shop-dev"}, "@dev", "--sync", "--yes")
	ls = activityLines(t, host)[before:]
	if left := fakeDown(s, "shop-dev"); len(left) == 0 {
		t.Fatalf("the child's services all run: the case is not staged\n%s", out)
	}
	if holder := syncEnd(ls, activity.KindSync, "shop/dev"); holder == nil || len(holder.Down) == 0 || !leftDownNoted(ls, "shop/dev") {
		t.Errorf("a holder whose push failed, the child's services not started again: its end %+v, a left-down note %v\n%s", holder, leftDownNoted(ls, "shop/dev"), out)
	}
}

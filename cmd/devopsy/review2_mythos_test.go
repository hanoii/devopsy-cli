package main

import (
	"path/filepath"
	"regexp"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/activity"
)

// Review round 2 (Mythos). BUG: a finish abort whose labels do not read restores nothing and
// names nothing down. --sync-services finish abort|partial returns at cli.SyncServices'
// failure, before childFinish (runSyncServices handles that failure for finish go alone), so
// what the holder's prepare stopped stays down with no remote.LeftDownFile, and the holder,
// which drops that exit (sync_finish "$sync_word" || true), ends by the push's answer alone:
// refused here ("refused before anything changed"), cancelled after an interrupt, failed in
// its copy after a failed push, none with a left-down note or the services on its end.
//
// What it keeps true once fixed: a sync whose push refused either starts again what it stopped
// on the child, or ends failed with those services on its end and in one left-down note, as
// every other path that leaves them down does (TestActivityOfSyncsLeavingServicesDown).
func TestActivityOfAFinishAbortWhoseLabelsDoNotRead(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	s.releaseProd(nil)
	// A stream the parent has no export for, the child with its import: the push refuses, its
	// checks past the child's list (TestActivityOfSyncs).
	write(t, filepath.Join(s.dot, "capabilities", "data", "import"), "#!/bin/sh\ncat >/dev/null\n", 0o755)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("dev (%d):\n%s", code, out)
	}
	s.labels("FAKE_DB=stream+own")
	// The child's compose config fails for the devopsy that runs its finish alone: its prepare
	// and its list read the labels, its finish does not (a project's env capability or compose
	// failing for a moment).
	unread := filepath.Join(t.TempDir(), "unread")
	write(t, s.log+".shop-dev", "FAKE_DB=stream+own\n"+`case "$*" in *" config --format json")
  case "$({ tr '\0' ' ' <"/proc/$PPID/cmdline"; } 2>/dev/null || ps -o args= -p "$PPID" 2>/dev/null)" in
    *"--sync-services finish "*) : >`+unread+`; FAIL_CONFIG=shop-dev ;;
  esac ;;
esac
`, 0o644)
	s.logs()
	before := len(activityLines(t, host))
	out, code := s.run(nil, "@dev", "--sync", "--yes")
	ls := activityLines(t, host)[before:]
	docker, _ := s.logs()
	if !fileExists(unread) || !regexp.MustCompile(`(?m)^shop-dev .* stop `).MatchString(docker) {
		t.Fatalf("the child's finish read its labels (%v), or its prepare stopped nothing: the case is not staged (%d)\n%s", !fileExists(unread), code, out)
	}
	end := syncEnd(ls, activity.KindSync, "shop/dev")
	if end == nil {
		t.Fatalf("no end of the sync (%d):\n%s", code, out)
	}
	down := fakeDown(s, "shop-dev")
	if len(down) == 0 {
		// Started again from the record alone: nothing is down, and nothing changed.
		return
	}
	if notes := notesOf(ls, activity.KindLeftDown, "shop/dev"); end.Result != activity.ResultFailed || len(end.Down) == 0 || len(notes) != 1 {
		t.Errorf("a sync whose push refused, its finish abort's labels not read: %v stay down, and it ends %s (%q) with down %v and %d left-down notes (%d)\n%s",
			down, end.Result, end.Msg, end.Down, len(notes), code, out)
	}
}

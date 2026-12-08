package main

import (
	"path/filepath"
	"regexp"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/remote"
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

// Review round 2 (Mythos). BUG: the sweep judges a reset cut in its wipe by the wipe's file
// alone (sweptAt), the one judgment of a holder left that is not by id. remote.SyncWipingFile
// stays from a reset cut in its wipe until a reset completes one, so a later reset killed
// before its claim (waiting for its lock behind the first, or in its prepare) is swept as cut
// in its wipe too, though it changed nothing: the wipe is the other's, whose files (or the mark
// a settle made of them) name its id.
//
// What it keeps true once fixed: a reset is swept in its wipe only when the files or the mark
// beside the wipe's file are its own, by id; another's, it was cut before anything was copied.
func TestActivitySweepOfAResetBesideAnothersWipe(t *testing.T) {
	t.Parallel()
	env, host := activityHost(t)
	for _, c := range []struct {
		what  string
		files map[string]string
	}{
		{"another reset's files", map[string]string{remote.SyncWipingFile: "", remote.SyncStartedFile: "vm1:prod 1764500000.000001\n"}},
		{"another reset's mark, its files settled", map[string]string{remote.SyncWipingFile: "", remote.SyncIncompleteFile: remote.IncompleteLine("2026-11-30 09:00:00", "vm1:prod", remote.IncompleteCopy, "the reset from vm1:prod was cut in its wipe", "1764500000.000001")}},
	} {
		base := t.TempDir()
		for name, text := range c.files {
			write(t, filepath.Join(base, name), text, 0o600)
		}
		l := sweptRecord(t, env, host, base, activity.KindReset, time.Now().Add(-time.Minute), `,"op":"1764597611.3fa2c1","parent":"vm1:prod"`)
		if l.At != activity.AtBefore {
			t.Errorf("a reset killed before its claim beside %s: swept at %q (%q), want %q", c.what, l.At, l.Msg, activity.AtBefore)
		}
	}
}

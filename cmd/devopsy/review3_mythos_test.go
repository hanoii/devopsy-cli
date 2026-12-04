package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/remote"
)

// Bug (review round 3): a full restore killed in its data step, on an environment an earlier
// operation left marked, is swept as cut "before its switch: nothing live changed". The sweep
// takes a mark for the restore's own only when its since is not before the restore's start
// (ownMark, round 2's fix), and the restore's first write keeps the since of the mark it
// replaces (markIncomplete: "an earlier mark gives its time"). So the restore run again over
// its own earlier mark, which that mark's fix offers, or run over an import's mark, both of
// which it is allowed to, writes a restore's mark that reads as written before it started.
//
// A restore's mark of its own snapshot, written by its data step's first write, is its own
// whatever time it kept: the cut is in its data, as --status says.
func TestActivitySweepARestoreCutInItsDataOverAnEarlierMark(t *testing.T) {
	t.Parallel()
	env, host := activityHost(t)
	gone := exec.Command("true")
	if err := gone.Run(); err != nil {
		t.Fatal(err)
	}
	dead := gone.Process.Pid
	const snapshot = "20261130090000"
	for name, earlier := range map[string]string{
		"an import's":          remote.IncompleteLine("2026-11-30 09:00:00", "db", remote.IncompleteImport, "it failed or was cut after its first write: its data may be partial"),
		"its own, cut earlier": remote.IncompleteLine("2026-11-30 09:00:00", snapshot, remote.IncompleteRestore, "it failed or was cut after its first write: its data may be partial"),
	} {
		base := t.TempDir()
		write(t, filepath.Join(base, remote.SyncIncompleteFile), earlier, 0o600)
		if err := os.Symlink(filepath.Join("releases", "r1", remote.CodeDir), filepath.Join(base, "current")); err != nil {
			t.Fatal(err)
		}
		// The restore: started a minute ago, its record there, then its data step's first write,
		// which marks the environment (restoreData), and the kill.
		record := filepath.Join(base, activity.RecordName(activity.KindRestore, dead))
		write(t, record, `{"t":"`+activity.Time(time.Now().Add(-time.Minute))+`","kind":"restore","phase":"start","release":"r2","snapshot":"`+snapshot+`","pid":`+strconv.Itoa(dead)+"}\n", 0o600)
		if err := markIncomplete(base, snapshot, remote.IncompleteRestore, "it failed or was cut after its first write: its data may be partial", false); err != nil {
			t.Fatal(err)
		}
		if m := remote.ParseMark(readString(filepath.Join(base, remote.SyncIncompleteFile))); !m.IsRestore() || m.From != snapshot {
			t.Fatalf("over %s mark, the restore's first write left %+v, want its own mark", name, m)
		}
		before := len(activityLines(t, host))
		if out, code := sweepOf(t, env, base); code != 0 || out != "" {
			t.Fatalf("(%d): %q", code, out)
		}
		ls := activityLines(t, host)
		if len(ls) != before+1 || ls[len(ls)-1].Result != activity.ResultCut {
			t.Fatalf("over %s mark: %d lines more, want the restore's cut", name, len(ls)-before)
		}
		if l := ls[len(ls)-1]; l.At != activity.AtData {
			t.Errorf("a restore killed in its data step, over %s mark: cut at %q (%q), want %q", name, l.At, l.Msg, activity.AtData)
		}
	}
}

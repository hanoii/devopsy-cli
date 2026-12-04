package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/remote"
)

// review3DeadPid is a pid whose process is gone, for a record a killed script left.
func review3DeadPid(t *testing.T) int {
	t.Helper()
	gone := exec.Command("true")
	if err := gone.Run(); err != nil {
		t.Fatal(err)
	}
	return gone.Process.Pid
}

// review3Swept sweeps base, where a killed operation of kind left its record (started at
// start, its release r2, current r1: cut before its switch), and returns its end.
func review3Swept(t *testing.T, env []string, host, base, kind string, start time.Time, more string) activity.Line {
	t.Helper()
	dead := review3DeadPid(t)
	if err := os.Symlink(filepath.Join("releases", "r1", remote.CodeDir), filepath.Join(base, "current")); err != nil {
		t.Fatal(err)
	}
	record := filepath.Join(base, activity.RecordName(kind, dead))
	write(t, record, `{"t":"`+activity.Time(start)+`","kind":"`+kind+`","phase":"start"`+more+`,"pid":`+strconv.Itoa(dead)+"}\n", 0o600)
	before := len(activityLines(t, host))
	if out, code := sweepOf(t, env, base); code != 0 || out != "" {
		t.Fatalf("(%d): %q", code, out)
	}
	ls := activityLines(t, host)
	if len(ls) != before+1 || ls[len(ls)-1].Result != activity.ResultCut {
		t.Fatalf("a %s killed: %d lines more, want its cut", kind, len(ls)-before)
	}
	return ls[len(ls)-1]
}

// Review 3 (bug the branch adds, round 2's ownMark): a full restore cut in its data over a mark
// that was there before it keeps that mark's since, since markIncomplete keeps an earlier
// mark's time for every code but an import's. So the restore its own fix offers ("run it
// again: --snapshots restore <id>") over an earlier restore's mark, and a restore over an
// import's mark (the import's fix), both write the mark at their first write, yet ownMark reads
// it as written before they started: the sweep words the cut "before its switch: nothing live
// changed", while --status says the restore's mark (its data incomplete, nothing runs on it).
func TestReview3SweepRestoreOverAnEarlierMark(t *testing.T) {
	t.Parallel()
	env, host := activityHost(t)
	earlier := time.Now().UTC().Add(-time.Hour).Format("2006-01-02 15:04:05")
	for _, c := range []struct{ what, code, from string }{
		{"an earlier restore's mark of the same snapshot", remote.IncompleteRestore, "20261130090000"},
		{"an import's mark", remote.IncompleteImport, "db"},
	} {
		base := t.TempDir()
		write(t, filepath.Join(base, remote.SyncIncompleteFile), remote.IncompleteLine(earlier, c.from, c.code, "it failed or was cut after its first write: its data may be partial"), 0o600)
		start := time.Now().Add(-time.Minute)
		// The restore's first write marks the environment as its own (snapshot_restore.go), then
		// the restore is killed outright (a reboot) in its data, before its switch.
		if err := markIncomplete(base, "20261130090000", remote.IncompleteRestore, "it failed or was cut after its first write: its data may be partial", false); err != nil {
			t.Fatal(err)
		}
		mark := remote.ParseMark(readString(filepath.Join(base, remote.SyncIncompleteFile)))
		l := review3Swept(t, env, host, base, activity.KindRestore, start, `,"release":"r2","snapshot":"20261130090000"`)
		if l.At != activity.AtData {
			t.Errorf("a restore cut in its data over %s (its mark now %s, since %s): cut at %q, %q; want %q", c.what, mark.Code, mark.Since, l.At, l.Msg, activity.AtData)
		}
	}
}

// Review 3 (bug the branch adds, against the agreed design): a --no-code restore killed in its
// data, its own restore mark left, or with what its release snapshot's stopped pass stopped left
// down, is swept with no "at" ("the restore of snapshot <id>'s data was cut off"): sweptAt
// returns none for restore-data, though the design words a restore-data's cut from the marks
// --status reads for it, as a full restore's. CutWords' AtData words a kind other than restore
// as "cut off in its sync", so restore-data would need words of its own there too.
func TestReview3SweepRestoreDataCutWhereStatusSays(t *testing.T) {
	t.Parallel()
	env, host := activityHost(t)
	for _, c := range []struct {
		file, at, words string
	}{
		{remote.SyncIncompleteFile, activity.AtData, "until a restore completes"},
		{remote.SyncStateFile, activity.AtStopped, "with what it stopped down"},
	} {
		base := t.TempDir()
		start := time.Now().Add(-time.Minute)
		switch c.file {
		case remote.SyncIncompleteFile:
			if err := markIncomplete(base, "20261130090000", remote.IncompleteRestore, "it failed or was cut after its first write: its data may be partial", false); err != nil {
				t.Fatal(err)
			}
		default:
			write(t, filepath.Join(base, c.file), "stop app\n", 0o600)
		}
		l := review3Swept(t, env, host, base, activity.KindRestoreData, start, `,"release":"r1","snapshot":"20261130090000"`)
		if l.At != c.at || !strings.Contains(l.Msg, c.words) {
			t.Errorf("a --no-code restore cut, %s left: cut at %q, %q; want %q, words with %q", c.file, l.At, l.Msg, c.at, c.words)
		}
	}
}

// Review 3 (bug the branch adds): a run step failing past the switch sets the end's result to
// back ("<prev> is live again") as soon as current goes back, before the restart that would make
// it so has run. Whatever ends the script under set -e from there (here the warning right after
// it failing to write, as a full disk fails every --say into the server's log) writes that end,
// while the restart's mark stays and --status says the restart was cut off with its run step
// perhaps never run. With no result set until the restart's outcome, act_ph=live leaves the end
// to the sweep, which words it as --status does (at restart).
func TestReview3BackSetBeforeTheRestartRan(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	s.releaseProd(nil)
	// The server's devopsy, its warning that current went back failing as a write does.
	replaceFake(t, filepath.Join(filepath.Dir(s.root), "bin", "devopsy"), "#!/bin/sh\ncase \"$*\" in *'--say warning'*'current is back to'*) exit 1 ;; esac\nexec "+remote.Quote(binary)+" \"$@\"\n")
	once := filepath.Join(t.TempDir(), "failed-once")
	before := len(activityLines(t, host))
	out, code := s.run([]string{"FAKE_FAIL_ONCE=" + once}, "@prod", "--release")
	if code == 0 {
		t.Fatalf("the release went through:\n%s", out)
	}
	base := filepath.Join(s.root, "shop", "prod")
	mark := readString(filepath.Join(base, remote.ActivatingFile))
	ops := opsSummary(t, activityLines(t, host), before)
	if strings.Contains(mark, "\trestart\t") && strings.Contains(strings.Join(ops, "\n"), " end back ") {
		t.Errorf("its restart's mark kept (%q: --status says the restart was cut off), its end says the release before is live again: %q\n%s", mark, ops, out)
	}
}

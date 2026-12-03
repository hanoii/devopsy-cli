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

// Review round 2 (Mythos), bug: an operation still open whose start was not read (--since
// shorter than it has been running, or its start in a rotated file the age does not reach) is a
// row with no words: the record holds its start's fields without its msg, which only Encode
// sets on the log's line, and the reader prints the record as it is (activity.OpenLine). The
// row says its kind and "running", and neither its release nor its snapshot; --json's "open",
// which the docs call the operation's start, has an empty msg. Here a release's record as its
// start wrote it, listed as openRecords lists it, alone.
func TestReview2OpenRecordAloneSaysWhatItIs(t *testing.T) {
	t.Parallel()
	env, _ := activityHost(t)
	record := filepath.Join(t.TempDir(), activity.RecordName(activity.KindRelease, 4242))
	write(t, record+activity.NewSuffix, "", 0o600)
	if out, code := activityWrite(t, env, "start", activity.KindRelease, "--record", record, "--pid", "4242", "--env", "shop/prod", "--release", "20261201140023"); code != 0 {
		t.Fatalf("the start (%d): %s", code, out)
	}
	start, ok := activity.ReadRecord(record)
	if !ok {
		t.Fatal("no record after its start")
	}
	ops := activityOps(activityEntries(activity.OpenLine(activity.OpenRunning, start)))
	if len(ops) != 1 {
		t.Fatalf("%d rows, want the open operation's", len(ops))
	}
	if c := ops[0].cells(time.UTC); c[3] != activity.OpenRunning || !strings.Contains(c[6], "20261201140023") {
		t.Errorf("an open release with no start read is %q, its words %q: want running, and its release named", c[3], c[6])
	}
}

// Review round 2 (Mythos), bug: the sweep takes any mark in the environment for the swept
// operation's own (sweptAt: state.partial), and words it by the operation's kind
// (activity.CutWords). A full restore runs on a marked environment (it is one of the ways out
// of an import's mark), and so does a release that syncs (on a child a restore left marked):
// killed outright before its switch, in its images' fetch, it is ended as cut "in its data:
// nothing runs on it until a restore completes" (or "in its sync ... until a sync completes"),
// though it never reached its data, and the mark, which --status reads as the import's (or the
// restore's) with that one's ways out, was there before it started. A mark of a kind the
// operation cannot leave is never its own.
func TestReview2SweepTakesAnothersMarkForItsOwn(t *testing.T) {
	t.Parallel()
	env, host := activityHost(t)
	gone := exec.Command("true")
	if err := gone.Run(); err != nil {
		t.Fatal(err)
	}
	dead := gone.Process.Pid
	for _, c := range []struct{ kind, more, mark, from string }{
		{activity.KindRestore, `,"snapshot":"20261130090000"`, remote.IncompleteImport, "db"},
		{activity.KindRelease, "", remote.IncompleteRestore, "20261101000000"},
	} {
		base := t.TempDir()
		write(t, filepath.Join(base, remote.SyncIncompleteFile), remote.IncompleteLine("2026-11-30 09:00:00", c.from, c.mark, "it failed or was cut after its first write: its data may be partial"), 0o600)
		if err := os.Symlink(filepath.Join("releases", "r1", remote.CodeDir), filepath.Join(base, "current")); err != nil {
			t.Fatal(err)
		}
		record := filepath.Join(base, activity.RecordName(c.kind, dead))
		write(t, record, `{"t":"2026-12-01T14:02:11.412Z","kind":"`+c.kind+`","phase":"start","release":"r2"`+c.more+`,"pid":`+strconv.Itoa(dead)+"}\n", 0o600)
		before := len(activityLines(t, host))
		if out, code := sweepOf(t, env, base); code != 0 || out != "" {
			t.Fatalf("(%d): %q", code, out)
		}
		ls := activityLines(t, host)
		if len(ls) != before+1 || ls[len(ls)-1].Result != activity.ResultCut {
			t.Fatalf("a %s killed on a mark of %s: %d lines more, want its cut", c.kind, c.mark, len(ls)-before)
		}
		if l := ls[len(ls)-1]; l.At == activity.AtData {
			t.Errorf("a %s killed before its switch, on a mark an earlier %s of %s left: cut at %q, %q", c.kind, c.mark, c.from, l.At, l.Msg)
		}
	}
}

package main

import (
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/cli"
	"github.com/hanoii/devopsy-cli/internal/remote"
)

// Review 3 bug: a data hook's own import of a custom service inside its sync brings the service
// up for its import (upFor) and, where the record keeps it down (prior.stops), leaves it up:
// complete skips its down() for a service in the record, a plain import's rule (its
// restoreServices then starts the whole record), while inside its sync it starts only what it
// stopped itself. The sync then ends partial, and db runs on its data under the mark, the record
// still naming it stopped.
func TestReview3OpusAHooksImportLeavesUpWhatTheRecordKeepsDown(t *testing.T) {
	t.Parallel()
	s, _ := activitySetup(t)
	caps := filepath.Join(s.dot, "capabilities", "data")
	write(t, filepath.Join(caps, "export"), "#!/bin/sh\necho \"dump of $1\"\n", 0o755)
	// app's import hook imports db itself (its stream carries db's dump too), which completes,
	// then fails loading app: the sync's copy does not complete.
	write(t, filepath.Join(caps, "import"), "#!/bin/sh\ncat >/dev/null\n[ \"$1\" = app ] || exit 0\nprintf 'rows\\n' | devopsy --import db --yes || exit 9\necho \"own import done\" >>\"$DOCKER_LOG\"\nexit 1\n", 0o755)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("dev (%d):\n%s", code, out)
	}
	// The parent streams app alone; the child imports db as a stream too, its hook's own.
	write(t, s.log+".shop-prod", "FAKE_APP=stream\nFAKE_DB=keep\n", 0o644)
	write(t, s.log+".shop-dev", "FAKE_APP=stream\nFAKE_DB=stream\n", 0o644)
	dev := filepath.Join(s.root, "shop", "dev")
	// An earlier sync's mark, and db, which it left stopped, kept down by it.
	write(t, filepath.Join(dev, remote.SyncIncompleteFile), remote.IncompleteLine("2026-11-30 09:00:00", "devopsy@one:prod", remote.IncompleteCopy, "the copy from devopsy@one:prod was cut: the data is partly the parent's, partly what it was", ""), 0o644)
	write(t, filepath.Join(dev, remote.SyncStateFile), "stop db\n", 0o644)
	write(t, s.log+".stopped.shop-dev", "db\n", 0o644)
	s.logs()
	out, code := s.run(nil, "@dev", "--sync", "--yes")
	d, _ := s.logs()
	m := readMark(dev)
	if code == 0 || m == nil || !strings.Contains(d, "own import done\n") {
		t.Fatalf("a sync whose app hook imports db itself, then fails (%d), left the mark %+v: the case is not staged\n%s\n%s", code, m, out, d)
	}
	rec, _ := readSyncRecord(filepath.Join(dev, "current"))
	if stopped := strings.Fields(readString(s.log + ".stopped.shop-dev")); !slices.Contains(stopped, "db") {
		t.Errorf("a partial sync whose hook's own import of db completed: db, which the record keeps down under the mark (%s, record %v), runs (stopped: %v)\n%s", m.Code, rec.stops, stopped, out)
	}
}

// Review 3 bug: a Go operation's end and its exit read a door's wait that ran out apart. resultOf
// reads the door's mark (waitMarked) as busy at any site before the first change, while failErr
// exits 75 only where the site marked it (lockGaveUp): a project user's import whose second load,
// the uid map it takes after the tar's check (ownMap), or the ps its stop starts with
// (stopSet's upServices, every in-process compose call loads the project), meets the door's wait
// running out ends busy with exit 1. a842df8 marked the check phase's load alone.
func TestReview3OpusBusyEndsWith75(t *testing.T) {
	t.Parallel()
	// A project's load whose ask for the uids ran out, as setUIDs returns it (exitOf).
	load := &cli.ExitError{Code: 1, Err: fmt.Errorf("the uids of shop/prod: %w", doorSaid("the door gave no uids", waitRanOut))}
	for _, err := range []error{
		// runImport's ownMap, in its tar phase.
		fmt.Errorf("this environment's own uids, which its data takes: %w: nothing imported", load),
		// stopSet's upServices, before anything stops (before).
		fmt.Errorf("docker compose ps: %w: nothing imported", load),
	} {
		result, _ := resultOf(err, false, phaseTar)
		if code := failErr(err); (result == activity.ResultBusy) != (code == remote.LockGaveUpExit) {
			t.Errorf("%v: ends %s with exit %d: busy is exit %d, and exit %d busy", err, result, code, remote.LockGaveUpExit, remote.LockGaveUpExit)
		}
	}
}

// Review 3 bug: a cut that stopped nothing on a partly synced child still owns the sync's stops
// when the sync's partial recorded them as plain stop lines: endWriters stops what ran on the
// imported data (recordStops, no own line), and cutStops drops only own lines, so an export
// killed before it stopped anything is swept stopped under the mark, never before (Decided 59).
func TestReview3OpusACutOwnsNoStopTheSyncsPartialRecorded(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	caps := filepath.Join(s.dot, "capabilities", "data")
	write(t, filepath.Join(caps, "export"), "#!/bin/sh\necho \"dump of $1\"\n", 0o755)
	// db's import fails: the copy does not complete, and the partial ends what ran on db.
	write(t, filepath.Join(caps, "import"), "#!/bin/sh\ncat >/dev/null\nexit 1\n", 0o755)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("dev (%d):\n%s", code, out)
	}
	s.labels("FAKE_DB=stream")
	out, code := s.run(nil, "@dev", "--sync", "--yes")
	dev := filepath.Join(s.root, "shop", "dev")
	rec, _ := readSyncRecord(filepath.Join(dev, "current"))
	if m := readMark(dev); code == 0 || m == nil || len(rec.stops) == 0 || len(rec.own) > 0 {
		t.Fatalf("a sync whose db import failed (%d) left the mark %+v and the record's stops %v, own %v: the case is not staged\n%s", code, m, rec.stops, rec.own, out)
	}
	// An export of db killed outright in its checks, before it stopped anything: its record alone.
	dead := goneProcess(t)
	write(t, filepath.Join(dev, activity.RecordName(activity.KindExport, dead)), `{"t":"2026-12-01T14:02:11.412Z","op":"1764597611.000009","kind":"export","phase":"start","env":"shop/dev","service":"db","pid":`+strconv.Itoa(dead)+"}\n", 0o600)
	before := len(activityLines(t, host))
	_, said, _ := s.runIO(nil, nil, "@dev", "--export", "app")
	var cut *activity.Line
	for _, l := range activityLines(t, host)[before:] {
		if l.Kind == activity.KindExport && l.Phase == activity.PhaseEnd && l.Result == activity.ResultCut && l.Pid == dead {
			cut = &l
		}
	}
	if cut == nil {
		t.Fatalf("the next export swept no cut export:\n%s", said)
	}
	if cut.At != activity.AtBefore {
		t.Errorf("an export killed before it stopped anything, on a child whose sync's partial stopped %v: cut at %q (mark %q), %q; want %q", rec.stops, cut.At, cut.Mark, cut.Msg, activity.AtBefore)
	}
}

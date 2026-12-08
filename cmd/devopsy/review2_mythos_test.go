package main

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/remote"
)

// A data hook's own import inside its sync is part of that sync (importOnTarget's inSync: it goes
// on under the sync's mark and writes none of its own, "the sync's end decides"): what the sync
// stopped stays down through it, and down for good where the sync then ends partial, since a
// partial copy keeps everything off the data.
//
// BUG (review 2, Mythos): the hook's import ends as any import (importRun.complete), whose
// restoreServices starts every stop line of the record, the sync's own among them, and takes
// them from the record. So db and app, stopped by the sync's prepare, start in the middle of the
// sync, while app's own import hook still runs; and when that hook then fails, the sync ends
// partial, its mark kept, with db running on the partial copy and no stop line left to say the
// sync ever stopped it (endWriters stops only the stream's own service again). Under an earlier
// sync's mark this is new with the import going on there (it was refused before); with no mark
// it is main's too.
func TestReview2AHooksImportStartsNothingItsSyncStopped(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name   string
		marked bool
	}{{"under an earlier sync's mark", true}, {"with no mark", false}} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			s, _ := activitySetup(t)
			caps := filepath.Join(s.dot, "capabilities", "data")
			write(t, filepath.Join(caps, "export"), "#!/bin/sh\n[ \"$1\" != app ] || devopsy --export db >\"$DOCKER_LOG.db\"\necho \"dump of $1\"\n", 0o755)
			// app's import hook imports db itself, which completes, then fails loading app.
			write(t, filepath.Join(caps, "import"), "#!/bin/sh\ncat >/dev/null\n[ \"$1\" = app ] || exit 0\ndevopsy --import db --yes <\"$DOCKER_LOG.db\" || exit 9\necho \"own import done\" >>\"$DOCKER_LOG\"\nexit 1\n", 0o755)
			s.releaseProd(nil)
			if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
				t.Fatalf("dev (%d):\n%s", code, out)
			}
			s.labels("FAKE_APP=stream\nFAKE_DB=mnt")
			// The child's side stops both for a copy into it.
			write(t, s.log+".shop-dev", "FAKE_APP=stream+import\nFAKE_DB=mnt+import\n", 0o644)
			dev := filepath.Join(s.root, "shop", "dev")
			if c.marked {
				write(t, filepath.Join(dev, remote.SyncIncompleteFile), remote.IncompleteLine("2026-11-30 09:00:00", "devopsy@one:prod", remote.IncompleteCopy, "the copy from devopsy@one:prod was cut: the data is partly the parent's, partly what it was", ""), 0o644)
			}
			s.logs()
			out, code := s.run(nil, "@dev", "--sync", "--yes")
			d, _ := s.logs()
			m := readMark(dev)
			if code == 0 || m == nil || m.IsImport() || !strings.Contains(d, "own import done\n") || !strings.Contains(d, " stop db app\n") {
				t.Fatalf("a sync whose app import hook imports db itself, then fails (%d), left the mark %+v: the case is not staged\n%s\n%s", code, m, out, d)
			}
			// What the sync stopped is still stopped: the fake docker's own state, and the record.
			stopped := strings.Fields(readString(s.log + ".stopped.shop-dev"))
			rec, _ := readSyncRecord(filepath.Join(dev, "current"))
			if len(stopped) != 2 || len(rec.stops) != 2 {
				t.Errorf("a partial sync whose hook's own import of db completed: of db and app, which the sync stopped, %v are still stopped and the record names %v: db runs on a partial copy under the mark (%s)\n%s", stopped, rec.stops, m.Code, out)
			}
			for _, l := range strings.Split(d, "\n") {
				if strings.HasPrefix(l, "shop-dev compose ") && strings.Contains(l, " start ") {
					t.Errorf("the hook's own import started what its sync stopped: %s", l[strings.Index(l, " start "):])
				}
			}
		})
	}
}

// A sync runs on a child under an import's mark to complete it (its copy carries the marked
// service), and a data hook's own import inside that sync is part of it, as under a sync's mark
// (importOnTarget's inSync): the sync has claimed the child, and its end decides.
//
// BUG (review 2, Mythos): inSync is read only under a sync's mark. Under an import's mark of
// another service the hook's own import is refused ("only app can be imported until one does"),
// and under a restore's mark always, though this very sync is what completes either: the hook
// fails, the sync ends partial and writes its own mark, and only the sync run again, now under a
// sync's mark, goes through. The fix of round 1 reached the mark's kind, not its cause: an
// import its sync claimed the child for needs no mark of its own, whatever mark is there.
func TestReview2AHooksImportGoesOnUnderTheMarkItsSyncCompletes(t *testing.T) {
	t.Parallel()
	s, _ := activitySetup(t)
	caps := filepath.Join(s.dot, "capabilities", "data")
	write(t, filepath.Join(caps, "export"), "#!/bin/sh\n[ \"$1\" != app ] || devopsy --export db >\"$DOCKER_LOG.db\"\necho \"dump of $1\"\n", 0o755)
	write(t, filepath.Join(caps, "import"), "#!/bin/sh\ncat >/dev/null\n[ \"$1\" != app ] || devopsy --import db --yes <\"$DOCKER_LOG.db\"\n", 0o755)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("dev (%d):\n%s", code, out)
	}
	s.labels("FAKE_APP=stream\nFAKE_DB=mnt")
	dev := filepath.Join(s.root, "shop", "dev")
	// An import of app into dev was cut: its mark, which a sync that copies app completes.
	write(t, filepath.Join(dev, remote.SyncIncompleteFile), remote.IncompleteLine("2026-11-30 09:00:00", "app", remote.IncompleteImport, "it failed or was cut after its first write: its data may be partial", "1764400000.000001"), 0o644)
	out, code := s.run(nil, "@dev", "--sync", "--yes")
	if m := readMark(dev); code != 0 || m != nil {
		t.Errorf("a sync over an import's mark of app, whose app hook imports db itself (%d), left the mark %+v; want it complete, the mark gone:\n%s", code, m, out)
	}
}

// A sync that ended partial leaves what it stopped down under its mark, each stop line its own
// by its id (an own line), until a sync completes. An operation killed outright on that
// environment afterwards, having stopped nothing, is swept as cut before it changed anything:
// the lines left are the sync's, by their id, never its own.
//
// BUG (review 2, Mythos): since the left lines print under a mark (CutLines) and every kind but
// a sync reads them all as its own (sweptAt's leftStops, stoppedUnder), an export, an import, a
// push or a release killed on a partly synced child is swept "stopped", its words "with what it
// stopped down: the data's mark keeps it down", though an own line gives every stop to the
// mark's sync. Before, a mark hid the lines and these said "before". A sweep by existence where
// an id exists.
func TestReview2ACutUnderASyncsMarkOwnsNoStopOfThatSync(t *testing.T) {
	t.Parallel()
	env, host := activityHost(t)
	const sync = "1764500000.000001"
	for _, c := range []struct{ kind, more string }{
		{activity.KindExport, `,"service":"db"`},
		{activity.KindImport, `,"service":"db"`},
		{activity.KindPush, `,"child":"vm2:dev"`},
		{activity.KindRelease, `,"release":"r2"`},
	} {
		base := t.TempDir()
		// What a sync whose copy failed leaves, as its own end writes it.
		write(t, filepath.Join(base, remote.SyncIncompleteFile), remote.IncompleteLine("2026-11-30 09:00:00", "vm1:prod", remote.IncompleteCopy, "the copy from vm1:prod was cut: the data is partly the parent's, partly what it was", sync), 0o600)
		write(t, filepath.Join(base, remote.SyncStateFile), "stop db\nstop app\nown "+sync+" db\nown "+sync+" app\n", 0o600)
		l := sweptRecord(t, env, host, base, c.kind, time.Now().Add(-time.Minute), `,"op":"1764597611.3fa2c1"`+c.more)
		if l.At != activity.AtBefore || l.Mark != "" {
			t.Errorf("a %s killed where a partial sync's own stops stay down under its mark: at %q, mark %q, %q; want %q, the stops the sync's by their id", c.kind, l.At, l.Mark, l.Msg, activity.AtBefore)
		}
	}
}

// A removal's record holds the ids removed so far from its start on (runSnapshotsRemove resets
// it, then sets it as each goes), and every end of a removal says so: "nothing removed", or
// "after it removed <ids>". Its cut, which the sweep words from that record, says the same.
//
// BUG (review 2, Mythos): the cut's words take the record's ids for the ids asked (dataCutWords,
// "removing snapshots <ids> was cut off"): a removal killed before any went reads "removing
// snapshots  was cut off", naming none and never saying nothing went, and one killed once the
// first of two went reads as if that removal was what was cut, where it is the one that went.
func TestReview2ARemovalsCutSaysWhatWent(t *testing.T) {
	t.Parallel()
	env, host := activityHost(t)
	for _, c := range []struct{ more, want string }{
		{``, "nothing removed"},
		{`,"changed":["20261201000000"]`, "removed 20261201000000"},
	} {
		l := sweptRecord(t, env, host, t.TempDir(), activity.KindSnapshotRemove, time.Now().Add(-time.Minute), `,"op":"1764597611.3fa2c1"`+c.more)
		if strings.Contains(l.Msg, "  ") || !strings.Contains(l.Msg, c.want) {
			t.Errorf("a removal killed with %q in its record says %q; want it to say %q, as its other ends do", c.more, l.Msg, c.want)
		}
	}
}

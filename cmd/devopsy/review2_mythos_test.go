package main

import (
	"path/filepath"
	"strings"
	"testing"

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

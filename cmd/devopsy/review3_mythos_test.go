package main

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/remote"
)

// Review 3 bug: a data hook's own import inside its sync starts a service its own sync stopped
// and leaves it running. worker (a stream, devopsy.data.stop never) is stopped by the sync as a
// dependent of db, which the sync copies; the import of worker stops nothing itself, so it brings
// worker up for its hook (upFor), and complete then skips the stop that puts it back, since the
// record names worker (prior.stops): a plain import's rule, whose restoreServices starts the whole
// record next. Inside its sync nothing else follows, so worker runs through the rest of the copy,
// and under the mark once the sync ends partial, the record still naming it stopped.
func TestReview3MythosAHooksImportLeavesUpWhatItsSyncStopped(t *testing.T) {
	t.Parallel()
	s, _ := activitySetup(t)
	caps := filepath.Join(s.dot, "capabilities", "data")
	write(t, filepath.Join(caps, "export"), "#!/bin/sh\necho \"dump of $1\"\n", 0o755)
	// app's import hook imports worker itself, which completes, then fails loading app: the
	// sync's copy does not complete.
	write(t, filepath.Join(caps, "import"), "#!/bin/sh\ncat >/dev/null\n[ \"$1\" = app ] || exit 0\nprintf 'rows\\n' | devopsy --import worker --yes || exit 9\necho \"own import done\" >>\"$DOCKER_LOG\"\nexit 1\n", 0o755)
	// worker is a service of both releases, which fetch its image.
	s.labels("FAKE_WORKER=none")
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("dev (%d):\n%s", code, out)
	}
	// db stops for a copy of its own data, and worker, which depends on it, with it.
	s.labels("FAKE_APP=stream\nFAKE_DB=mnt+own\nFAKE_WORKER=stream")
	dev := filepath.Join(s.root, "shop", "dev")
	s.logs()
	out, code := s.run(nil, "@dev", "--sync", "--yes")
	d, _ := s.logs()
	m := readMark(dev)
	rec, _ := readSyncRecord(filepath.Join(dev, "current"))
	if code == 0 || m == nil || m.IsImport() || !strings.Contains(d, "own import done\n") || !slices.Contains(rec.stops, "worker") {
		t.Fatalf("a sync that stops worker with db, whose app hook imports worker itself, then fails (%d), left the mark %+v and the record's stops %v: the case is not staged\n%s\n%s", code, m, rec.stops, out, d)
	}
	if stopped := strings.Fields(readString(s.log + ".stopped.shop-dev")); !slices.Contains(stopped, "worker") {
		t.Errorf("a partial sync whose hook's own import of worker completed: worker, which the sync stopped and its record keeps down under the mark (%s, record %v), runs (stopped: %v)\n%s", m.Code, rec.stops, stopped, out)
	}
}

// Review 3 bug: a data hook's own export killed with its push (a reboot of the parent's server)
// claims the push's stops. A hook's export shares its sync's op as a hook's import does, and its
// own stops are plain stop lines as an import's are, but cutStops gives the stop lines its op's
// own lines name to an import alone: the export, which stopped nothing, is swept stopped, with
// what its push stopped (on a child, what its sync's holder did).
func TestReview3MythosAHooksExportCutOwnsNoStopOfItsSync(t *testing.T) {
	t.Parallel()
	env, host := activityHost(t)
	const sync = "1764597611.3fa2c1"
	base := t.TempDir()
	// What a push killed outright leaves on the parent: its stops, its own by its id.
	write(t, filepath.Join(base, remote.SyncStateFile), "stop db\nstop app\nown "+sync+" db\nown "+sync+" app\n", 0o600)
	l := sweptRecord(t, env, host, base, activity.KindExport, time.Now().Add(-time.Minute), `,"op":"`+sync+`","service":"db"`)
	if l.At != activity.AtBefore {
		t.Errorf("a hook's own export killed with its push, having stopped nothing: at %q, %q; want %q, the stops its push's by their own lines", l.At, l.Msg, activity.AtBefore)
	}
}

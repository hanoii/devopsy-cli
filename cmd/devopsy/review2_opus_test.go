package main

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/remote"
)

// Review 2 (Opus), bug: a data hook's own import inside its sync, going on under the sync's mark
// (importOnTarget's inSync, round 1), completes as a plain import does (importRun.complete):
// restoreServices starts every stop line of the record, the earlier sync's that the mark keeps
// down and this sync's own, and takes them from the record, in the middle of the sync, before
// its finish lands the data's history and gives the volumes their owners. The mark says nothing
// runs on the data until a sync completes. Here the sync then fails: only its finish partial
// stopping everything again (endWriters) puts app back down. An import inside its sync should
// start only what it stopped itself, the record's stops left to its sync's finish. On main the
// same import ran with no mark (a first sync), and was refused under one.
func TestReview2HooksImportUnderItsSyncsMarkStartsNothingItKeepsDown(t *testing.T) {
	t.Parallel()
	s, _ := activitySetup(t)
	caps := filepath.Join(s.dot, "capabilities", "data")
	write(t, filepath.Join(caps, "export"), "#!/bin/sh\n[ \"$1\" != db ] || devopsy --export app >\"$DOCKER_LOG.app\"\necho \"dump of $1\"\n", 0o755)
	// db's import hook imports app itself, then fails: the sync's copy does not complete.
	write(t, filepath.Join(caps, "import"), "#!/bin/sh\ncat >/dev/null\n[ \"$1\" != db ] || { devopsy --import app --yes <\"$DOCKER_LOG.app\"; exit 1; }\n", 0o755)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("dev (%d):\n%s", code, out)
	}
	s.labels("FAKE_DB=stream")
	dev := filepath.Join(s.root, "shop", "dev")
	// An earlier sync's mark, and what it left stopped, which the mark keeps down.
	write(t, filepath.Join(dev, remote.SyncIncompleteFile), remote.IncompleteLine("2026-11-30 09:00:00", "devopsy@one:prod", remote.IncompleteCopy, "the copy from devopsy@one:prod was cut: the data is partly the parent's, partly what it was", ""), 0o644)
	write(t, filepath.Join(dev, remote.SyncStateFile), "stop app\n", 0o644)
	write(t, s.log+".stopped.shop-dev", "app\n", 0o644)
	out, code := s.run(nil, "@dev", "--sync", "--yes")
	if code == 0 || readMark(dev) == nil || !strings.Contains(out, "imported app") {
		t.Fatalf("a sync whose hook fails after its own import of app (%d) left no mark: the case is not staged\n%s", code, out)
	}
	for _, l := range strings.Split(readString(s.log), "\n") {
		if strings.HasPrefix(l, "shop-dev compose ") && strings.HasSuffix(l, " start app") {
			t.Errorf("app, kept down by the mark, was started inside the sync by its hook's own import (%q), the sync then failing:\n%s", l, out)
		}
	}
}

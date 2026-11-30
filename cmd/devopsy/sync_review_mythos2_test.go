package main

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/remote"
)

// Review round 2 (mythos2), a bug: docs/local.md says of exit 75 "a wait for a lock or another
// process gave up; nothing changed, run it again", and a script takes it so. A sync whose copy
// completed and whose landing then finds the server's images held exits 75
// (remote.LockGaveUpExit, syncBlock's status) with the child's data the parent's, its mark
// written and its services down: a change, so its exit is 1, a failure as any other past a
// change.
func TestSyncLandingHeldIsNoLockGiveUp(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("dev's release (%d):\n%s", code, out)
	}
	dev := filepath.Join(s.root, "shop", "dev")
	// The server's images held from the copy's first write on: the shared take of the image
	// lock (fd 8) fails once the holder took the sync's record, at once, with no wait.
	shared := filepath.Join(filepath.Dir(s.root), "bin")
	bin := filepath.Join(t.TempDir(), "bin")
	write(t, filepath.Join(bin, "flock"), "#!/bin/sh\ncase \"$*\" in *\"-s 8\") [ ! -e "+remote.Quote(filepath.Join(dev, remote.SyncTakenFile))+" ] || exit 1 ;; esac\nexec "+filepath.Join(shared, "flock")+" \"$@\"\n", 0o755)
	out, code := s.run([]string{"PATH=" + bin + ":" + shared + ":/usr/bin:/bin"}, "@dev", "--sync", "--yes")
	if !strings.Contains(out, "the copy is complete, but the server's images stayed held") {
		t.Fatalf("the sync's landing was not held (%d):\n%s", code, out)
	}
	if _, _, mc, _ := remote.ParseIncomplete(readString(filepath.Join(dev, remote.SyncIncompleteFile))); mc != remote.IncompleteFinish {
		t.Fatalf("the mark: %q", readString(filepath.Join(dev, remote.SyncIncompleteFile)))
	}
	if code == remote.LockGaveUpExit {
		t.Errorf("a sync that copied the data and marked the child exits %d, the code the docs give for nothing changed:\n%s", code, out)
	}
}

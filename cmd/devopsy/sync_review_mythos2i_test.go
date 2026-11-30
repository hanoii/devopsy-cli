package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Bug (review round 2, mythos2i): --sync into a child never released is refused, as it must
// be, but by the write of what the child inherits, which now runs on every sync before the
// holder and takes the child's release lock first, making the environment's directory
// (releaseLock with create, a first release's): an environment nobody released now exists on
// the server, its .lock in it. The holder refused before any lock and left nothing. And the one
// refusal is said as two errors, the server's and then the operator's "could not write".
func TestSyncIntoAChildNeverReleasedLeavesNothing(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	out, code := s.run(nil, "@dev", "--sync", "--yes")
	if code == 0 || !strings.Contains(out, "has no current release") {
		t.Fatalf("--sync into a child never released (%d):\n%s", code, out)
	}
	if _, err := os.Stat(filepath.Join(s.root, "shop", "dev")); !os.IsNotExist(err) {
		left, _ := filepath.Glob(filepath.Join(s.root, "shop", "dev", "*"))
		t.Errorf("--sync into a child never released made its directory on the server (%v), holding %v:\n%s", err, left, out)
	}
	if n := strings.Count(out, "devopsy: error: "); n != 1 {
		t.Errorf("--sync into a child never released says %d errors for one refusal:\n%s", n, out)
	}
}

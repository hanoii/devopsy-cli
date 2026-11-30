package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/remote"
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

// Bug (review round 2, mythos2i): a server whose release root is missing refuses a release
// before anything is made there (--server-ready, the upload's first step), with the way to
// set it up. A child's first release that syncs gets past that: the write of what it
// inherits, which now runs before every such upload, makes the environment's directory
// first (mkdir -p, the release root with it), so the upload finds a root it takes for the
// deploy user's and the release goes on in a root --server-setup never made. Not new in
// kind: on main the copy of parent.env made the root the same way across servers, a release
// that does not sync included, which is refused again now that the copy is gone; the write
// is what still gets past the check, now on every first release that syncs. Seen on two
// machines too.
func TestFirstReleaseThatSyncsRefusesAMissingReleaseRoot(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	tmp := filepath.Dir(s.root)
	// The child's server, two, has its own config: a release root nobody made.
	home2, root2 := filepath.Join(tmp, "home2"), filepath.Join(tmp, "srv2")
	write(t, filepath.Join(home2, "config.yaml"), "releases:\n  root: "+root2+"\n", 0o644)
	shared, err := syncBinOnce()
	if err != nil {
		t.Fatal(err)
	}
	// A session's destination is a word before its script, the last one.
	s.fake("fakessh", "#!/bin/sh\nfor a; do [ -z \"${p+x}\" ] || [ \"$p\" != devopsy@two ] || export DEVOPSY_HOME="+remote.Quote(home2)+"; p=$a; done\n"+
		"exec "+remote.Quote(filepath.Join(shared, "fakessh"))+" \"$@\"\n")
	env := []string{"DEVOPSY_SERVER_PROD=devopsy@one"}
	out, code := s.run(env, "@devopsy@two:dev", "--release-no-sync")
	if _, err := os.Stat(root2); code == 0 || !strings.Contains(out, "is missing: nothing released") || !os.IsNotExist(err) {
		t.Fatalf("a first release that does not sync, the release root missing (%d, the root: %v):\n%s", code, err, out)
	}
	out, code = s.run(env, "@devopsy@two:dev", "--release")
	if code == 0 || !strings.Contains(out, "is missing: nothing released") {
		t.Errorf("a first release that syncs, the release root missing, is not refused for it (%d):\n%s", code, out)
	}
	if _, err := os.Stat(root2); !os.IsNotExist(err) {
		left, _ := filepath.Glob(filepath.Join(root2, "*", "*", "*"))
		t.Errorf("a first release that syncs made the release root the server's setup never made (%v), holding %v", err, left)
	}
}

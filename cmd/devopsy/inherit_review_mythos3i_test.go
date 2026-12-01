package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/remote"
)

// Bug (review round 3, mythos3i): the write of what a child inherits takes every exit of its
// script but ssh's 255 for a refusal the script said (saidAbove), and says its own line as
// info, the outcome. A script that fails with no word of devopsy's (the shell's own failure
// under set -e: a file it cannot write, a full disk) then fails the command with no error at
// all, only the shell's line and an info line, where "error means the command fails". Before
// that change the operator's line was the error, and main's test of this very case
// (TestInheritNothingFailureSaysItsExit) asked for "devopsy: error: "; the rebuild onto main
// dropped the level from what it checks. Skipped as root, which writes into a read-only
// directory; the checks run as a plain user.
func TestInheritWriteThatFailsWithoutWordsSaysAnError(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("root writes into a read-only directory")
	}
	s := newSyncSetup(t)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release"); code != 0 {
		t.Fatalf("dev's release (%d):\n%s", code, out)
	}
	s.logs()
	shared := filepath.Join(s.root, "shop", "dev", "shared")
	if err := os.Chmod(shared, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(shared, 0o755) })
	out, code := s.run(nil, "@dev", "--inherit")
	if code == 0 {
		t.Fatalf("--inherit went through with the child's shared/ read-only:\n%s", out)
	}
	if !strings.Contains(out, "devopsy: error: ") {
		t.Errorf("--inherit failed (%d) on a write its script said nothing of, and no line of devopsy's is an error:\n%s", code, out)
	}
}

// Bug (review round 3, mythos3i): a sync, and a release that syncs, whose wait for the child's
// release lock gave up with nothing changed exits 1, where main exits remote.LockGaveUpExit,
// the code the docs give for "run it again" (docs/local.md). The write of what the child
// inherits is now every sync's first wait for that lock, and it turns every exit of its
// script, the wait's give-up included, into its own failure (saidAbove, 1); on main the first
// wait was the holder's or the upload's, whose exit passes through. --inherit, whose only wait
// it is, exits 1 on main too.
func TestSyncWhoseLockWaitGaveUpExitsAsEveryWaitDoes(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release"); code != 0 {
		t.Fatalf("dev's first release (%d):\n%s", code, out)
	}
	// The child's release lock never comes: flock on fd 9 fails at once, with a wait and without.
	s.fake("flock", "#!/bin/sh\necho \"flock $*\" >> \"$DOCKER_LOG\"\ncase \"$*\" in '-n 9'|'-w 600 9') exit 1 ;; esac\nexit 0\n")
	for _, args := range [][]string{{"--sync", "--yes"}, {"--release-sync", "--yes"}} {
		out, code := s.run(nil, append([]string{"@dev"}, args...)...)
		if !strings.Contains(out, "did not end in 10 minutes") {
			t.Fatalf("%s: the wait for dev's lock did not give up (%d):\n%s", args[0], code, out)
		}
		if code != remote.LockGaveUpExit {
			t.Errorf("%s, its wait for dev's lock given up and nothing changed: exit %d, want %d as main and the docs have it:\n%s", args[0], code, remote.LockGaveUpExit, out)
		}
	}
}

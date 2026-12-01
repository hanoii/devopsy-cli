package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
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

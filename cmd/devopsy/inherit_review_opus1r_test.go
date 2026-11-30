package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Review round 1 (opus1r), bug: --inherit into a child whose parent inherits nothing empties
// the child's shared/inherit.env; when that write's script fails on its own (exit 1, no ssh
// error), runInherit wraps the nil error with %w (b6d007d, which turned %v into %w), and the
// operator reads "(%!w(<nil>), 1)" in the message. Skipped as root, which writes into a
// read-only directory; the checks run as a plain user.
func TestReviewOpus1rInheritEmptyFailureSaysNoVerbError(t *testing.T) {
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
	if strings.Contains(out, "%!") {
		t.Errorf("the failure says a formatting error of Go's, a nil error wrapped with %%w:\n%s", out)
	}
}

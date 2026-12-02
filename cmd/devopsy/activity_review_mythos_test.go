package main

import (
	"path/filepath"
	"strings"
	"testing"
)

// Bug: W0016 outlives what it warns of, and its fix does not end it. The count of lines not
// taken goes only when a later line goes through, and a --server-setup with nothing to change
// writes none: after a disk full for a moment, --server-info warns that the log takes no lines
// while it takes them, through the --server-setup its fix names, until the next command that
// happens to write a line (today the next upgrade's apply).
//
// What it keeps true: once the log takes lines again, the warning's own fix ends the warning.
func TestActivityUnwrittenEndsWithItsFix(t *testing.T) {
	t.Parallel()
	s, _ := setupServer(t)
	if out, code := s.run(nil, "@devopsy@one:", "--server-setup", "--yes", "--root", s.root); code != 0 {
		t.Fatalf("(%d):\n%s", code, out)
	}
	// A line the log did not take, the log taking lines again since.
	write(t, filepath.Join(filepath.Dir(s.root), "home", activityUnwritten), "x", 0o600)
	if out, _ := s.run(nil, "@devopsy@one:", "--server-info"); !strings.Contains(out, "W0016") {
		t.Fatalf("no W0016 with a line counted:\n%s", out)
	}
	if out, code := s.run(nil, "@devopsy@one:", "--server-setup", "--yes"); code != 0 {
		t.Fatalf("its fix (%d):\n%s", code, out)
	}
	if out, _ := s.run(nil, "@devopsy@one:", "--server-info"); strings.Contains(out, "W0016") {
		t.Errorf("W0016 after its fix, on a log that takes lines:\n%s", out)
	}
}

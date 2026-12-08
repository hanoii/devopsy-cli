package main

import (
	"os"
	"path/filepath"
	"testing"
)

// A record goes only once it holds no line (syncRecord.empty), whoever ends its last: a
// release's record live and done keep what a finish could not make (its make lines), which
// only a settle or a finish go makes.
func TestReleaseRecordKeepsMakeLines(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	cwd := filepath.Join(base, "current")
	if err := os.MkdirAll(cwd, 0o755); err != nil {
		t.Fatal(err)
	}
	record := filepath.Join(base, syncState)
	for _, how := range []string{"live", "done"} {
		write(t, record, "make db\n", 0o644)
		if err := releaseRecord(cwd, how, t.TempDir()); err != nil || readString(record) != "make db\n" {
			t.Errorf("a release's record %s over a make line: %q (%v)", how, readString(record), err)
		}
	}
}

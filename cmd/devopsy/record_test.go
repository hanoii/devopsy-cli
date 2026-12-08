package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/remote"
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

// A record's first and sync lines are facts of a sync running: a settle that finds no sync's
// files drops them, the record going with them when they were all it held (an abort with the
// record alone, a completed restore, leave them), and one that finds a sync's files keeps them.
func TestSettleDropsALoneSyncsFacts(t *testing.T) {
	t.Parallel()
	for _, syncing := range []bool{false, true} {
		base := t.TempDir()
		cwd := filepath.Join(base, "current")
		if err := os.MkdirAll(cwd, 0o755); err != nil {
			t.Fatal(err)
		}
		record := filepath.Join(base, syncState)
		write(t, record, "first\nsync 9.9\n", 0o644)
		if syncing {
			write(t, filepath.Join(base, remote.SyncStartedFile), "devopsy@one:prod 9.9\n", 0o644)
		}
		err := settleStops(cwd, base)
		if kept := fileExists(record); err != nil || kept != syncing {
			t.Errorf("a settle with a sync's files %v over a record of its facts alone: kept %v (%v): %q", syncing, kept, err, readString(record))
		}
	}
}

// A holder killed outright right after its prepare wrote the sync's facts leaves the record holding
// them alone: the next release settles (settleNeeded reads them), and the settle drops them.
func TestReleaseSettlesALoneSyncsFacts(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("dev (%d):\n%s", code, out)
	}
	record := filepath.Join(s.root, "shop", "dev", syncState)
	for _, facts := range []string{"sync 9.9\n", "first\n"} {
		write(t, record, facts, 0o644)
		if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 || fileExists(record) {
			t.Errorf("the next release over a record holding %q (%d): %q\n%s", facts, code, readString(record), out)
		}
	}
}

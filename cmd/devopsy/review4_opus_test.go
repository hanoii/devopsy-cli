package main

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/remote"
)

// Review round 4 (Opus). Bug: a restore that completes removes the record whole, never through
// syncRecord.save, so what it did not start goes with it. 5a02bd1 moved every removal to save
// (Decided 39: "a completed restore's whole removal included"), but restoreServices' own end still
// writes the make lines alone or removes the file, dropping a killed take's snapshot lines (and
// writer lines, another sync's own lines). Here a take killed in its stopped pass left db down
// and its line; the import's settle fails to start db, once (a snapshot line that fails to start
// fails the settle, which ImportScript's settleSync goes on past, || true); the import of app then
// completes, and its restore removes the record: db stays down, --status names nothing, and no
// settle ever starts it. The same end follows a sync's finish abort with its labels read after a
// prepare whose settle failed so.
func TestReview4CompletedRestoreKeepsWhatItDidNotStart(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	base := filepath.Join(s.root, "shop", "prod")
	write(t, filepath.Join(base, remote.SyncStateFile), "snapshot 20261201000000 db\n", 0o644)
	write(t, s.log+".stopped.shop-prod", "db\n", 0o644)
	// db's first start fails (the fake's FAIL_START, for that call alone): the settle's.
	write(t, s.log+".shop-prod", "case \"$*\" in *\" start db\") [ -e \"$DOCKER_LOG.db-failed\" ] || { : >\"$DOCKER_LOG.db-failed\"; FAIL_START=shop-prod; } ;; esac\n", 0o644)
	_, errs, code := s.runIO(nil, tarOf(t, map[string]string{"storage/new.txt": "new\n"}), "@prod", "--import", "app", "--yes")
	if code != 0 || !fileExists(s.log+".db-failed") || !strings.Contains(readString(s.log+".stopped.shop-prod"), "db\n") {
		t.Fatalf("the import did not complete past a settle that failed to start db (%d): the case is not staged\n%s", code, errs)
	}
	if rec := readString(filepath.Join(base, remote.SyncStateFile)); !strings.Contains(rec, "snapshot 20261201000000 db\n") {
		t.Errorf("the import's completed restore removed the killed take's line, db still down: no settle starts it and --status names nothing (record %q)\n%s", rec, errs)
	}
}

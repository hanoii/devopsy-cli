package main

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/images"
)

// Review round 4 (opus4x), bug: a --sync (or --reset) refused by the
// holder's img sync-check ends on two errors, the check's own ("the child
// would run the parent's data on an image its version does not allow:
// nothing changed") and the holder's "error: nothing changed" after it
// (internal/remote/sync.go, HolderScript, `[ "$sc" = 0 ] || { devopsy
// --say error "nothing changed"; ... }`). A release that syncs, refused by
// the same check, ends on one (not_live's "said"). Seen by hand too.
func TestReviewOpus4xSyncCheckRefusalOneError(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	write(t, s.log+".shop-prod", "FAKE_DB_VERSION=12\n", 0o644)
	s.releaseProd(nil)
	// db ran at 12 on prod's data (img ran, which the fakes' containers do
	// not make).
	write(t, filepath.Join(s.root, "shop", "prod", images.HistoryFile), "1\tdb\tran\tshop-prod-db\tsha256:b\t\t12\t\n", 0o644)
	write(t, s.log+".shop-dev", "FAKE_DB_VERSION=11\n", 0o644)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("dev's release (%d):\n%s", code, out)
	}
	s.logs()
	for _, flag := range []string{"--sync", "--reset"} {
		out, code := s.run(nil, "@dev", flag, "--yes")
		if code == 0 || !strings.Contains(out, "devopsy.data.version=11 is lower than the parent's data's version, 12") {
			t.Fatalf("%s below the parent's data's version (%d):\n%s", flag, code, out)
		}
		if n := strings.Count(out, "devopsy: error: "); n != 1 {
			t.Errorf("%s refused by img sync-check says %d errors, want 1:\n%s", flag, n, out)
		}
	}
}

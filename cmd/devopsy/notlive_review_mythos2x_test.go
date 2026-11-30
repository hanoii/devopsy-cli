package main

import (
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/images"
)

// Review round 2 (mythos2x): a release whose fetch chain is refused by
// devopsy's own check (img check: a data service below its data's version)
// says that check's error, then not_live's "its images' fetch failed" as a
// second error: the fetch never ran, and the one error is the check's.
func TestReviewFetchChainRefusalSaysOneError(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd([]string{"FAKE_DB_VERSION=12"})
	write(t, s.root+"/shop/prod/"+images.HistoryFile, "1\tdb\tran\tshop-prod-db\tsha256:b\t\t12\t\n", 0o644)
	out, code := s.run([]string{"FAKE_DB_VERSION=11"}, "@prod", "--release")
	if code == 0 || !strings.Contains(out, "devopsy.data.version=11 is lower than its data's version, 12") {
		t.Fatalf("a release below its data's version (%d):\n%s", code, out)
	}
	if n := strings.Count(out, "devopsy: error: "); n != 1 || strings.Contains(out, "its images' fetch failed") {
		t.Errorf("a release img check refused says %d errors, the second blaming a fetch that never ran:\n%s", n, out)
	}
}

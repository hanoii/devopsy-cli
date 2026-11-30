package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/remote"
)

// Review round 2 (opus2x), bug: --releases remove failed without a terminal offers the same
// command with --yes (yesFix) while its refusal never shows what "failed" picks: the question
// it skips is the one place the releases are listed (ReleasesGrid), so the fix offered removes
// releases the operator never saw. The refusal should name them, as typeToGoOn's refusals
// carry what they would do.
func TestReviewOpus2xReleasesRemoveFailedRefusalNamesThem(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	rels := filepath.Join(s.root, "shop", "prod", "releases")
	cur := strings.TrimPrefix(s.current("prod"), "releases/")
	ids := []string{"19990101000000", "19990102000000"}
	for _, id := range ids {
		if err := os.CopyFS(filepath.Join(rels, id), os.DirFS(filepath.Join(rels, cur))); err != nil {
			t.Fatal(err)
		}
		write(t, filepath.Join(rels, id, remote.FailedFile), "", 0o644)
	}
	out, code := s.run(nil, "@prod", "--releases", "remove", "failed")
	if code == 0 || !strings.Contains(out, "$ devopsy @prod --releases remove failed --yes\n") {
		t.Fatalf("no-terminal refusal (%d):\n%s", code, out)
	}
	for _, id := range ids {
		if !strings.Contains(out, id) {
			t.Errorf("the refusal offers --yes without naming release %s, which it removes:\n%s", id, out)
		}
	}
}

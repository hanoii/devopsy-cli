package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/testfile"
)

// BUG (review round 1): the image-mode warning of uncommitted changes names the release's
// DEVOPSY_RELEASE_COMMIT, and takes whether to warn from the second reading of git while the
// commit stays the first's. A repository with no commit yet whose local before step makes the
// first one and leaves a change outside .devopsy/ is warned with an empty value,
// "(DEVOPSY_RELEASE_COMMIT=)": the release is recorded with no commit and sets no such
// variable, so the warning names a variable the release never gives.
func TestReleaseImageModeWarningNamesNoEmptyCommit(t *testing.T) {
	t.Parallel()
	s := gitSetup(t, "image", "first", "git add -A && git commit -qm first && echo x >index.php", "")
	os.RemoveAll(filepath.Join(s.project, ".git"))
	testfile.Git(t, s.project, "init", "-q")
	out, code := s.run(testfile.GitIdentity, "@prod", "--release")
	if code != 0 {
		t.Fatalf("the release (%d):\n%s", code, out)
	}
	if r, _ := s.releaseRecord(); r.Commit != "" {
		t.Fatalf("recorded %+v, want no commit", r)
	}
	if strings.Contains(out, "DEVOPSY_RELEASE_COMMIT=)") {
		t.Errorf("a warning names DEVOPSY_RELEASE_COMMIT with no value:\n%s", out)
	}
}

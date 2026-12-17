package remote

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/testfile"
)

// BUG (review round 2): rev-parse --verify --quiet exits 1, silent, when it cannot read a tree
// on the way to the path (an object missing, as a corrupt repository or a partial clone that
// cannot fetch leaves), as it does for a path HEAD does not hold; status, which compares the
// index through its cache-tree, exits 0 there. NewRecord takes that for "the commit does not
// hold the project" and the release goes out with no commit and no word, or is refused as not
// committed: git failing taken for a commit missing, which internals/releases.md says never
// happens. Told apart by ls-tree, which fails on a tree it cannot read and lists nothing for a
// path HEAD does not hold.
func TestNewRecordFailsWhereGitCannotReadTheCommit(t *testing.T) {
	t.Parallel()
	repo := t.TempDir()
	app := filepath.Join(repo, "sites", "app")
	write(t, filepath.Join(app, ".devopsy", "compose.yaml"), "services: {}\n")
	testfile.Git(t, repo, "init", "-q")
	testfile.Git(t, repo, "add", "-A")
	testfile.Git(t, repo, "commit", "-qm", "c")
	// The tree above the project's: git cannot tell whether the commit holds it.
	tree := strings.TrimSpace(testfile.Git(t, repo, "rev-parse", "HEAD:sites"))
	if err := os.Remove(filepath.Join(repo, ".git", "objects", tree[:2], tree[2:])); err != nil {
		t.Fatal(err)
	}
	if r, err := NewRecord(repoAt(app), ModeImage, func(string) string { return "" }); err == nil {
		t.Errorf("sites' tree unreadable: no error, recorded %+v", r)
	}
}

// BUG (review round 2): RepositoryOf tells an outer repository by comparing git's top with the
// project's root through EvalSymlinks, which keeps the case the path was typed in. On a
// case-insensitive filesystem (macOS's default) a project reached as ~/work/shop when its
// directory is Shop is its own repository's top, while git prints the top in the directory's
// own case: RepositoryOf says outer, and the refusals tell a project that is its repository's
// top that it is in another repository, offering git init in a repository. os.SameFile tells
// one directory whatever its spelling.
func TestRepositoryOfAPathInAnotherCase(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	root := filepath.Join(base, "Shop")
	write(t, filepath.Join(root, ".devopsy", "compose.yaml"), "services: {}\n")
	typed := filepath.Join(base, "shop")
	if _, err := os.Stat(typed); err != nil {
		t.Skip("a case-sensitive filesystem")
	}
	testfile.Git(t, root, "init", "-q")
	top, outer, err := RepositoryOf(repoAt(typed))
	if err != nil || outer {
		t.Errorf("%s, its repository's top typed in another case: top %s, outer %v, %v", typed, top, outer, err)
	}
}

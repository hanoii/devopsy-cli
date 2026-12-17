package cli

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/gitrepo"
	"github.com/hanoii/devopsy-cli/internal/testfile"
)

// BUG (review round 3): committedFile asks rev-parse --verify --quiet HEAD:<path> alone, which
// exits 1, silent, both for a path HEAD does not hold and for a tree on the way git cannot read
// (an object missing, as a corrupt repository or a partial clone that cannot fetch leaves).
// headHolds (internal/remote) confirms such a no with ls-tree since round 2; committedFile does
// not, so --context-hash says "dockerfile .devopsy/Dockerfile is not committed" for a
// Dockerfile that is committed, git failing taken for a file missing.
func TestContextHashUnreadableTreeIsGitFailing(t *testing.T) {
	t.Parallel()
	r := hashRepo(t)
	tree := strings.TrimSpace(testfile.Git(t, r.root, "rev-parse", "HEAD:.devopsy"))
	if err := os.Remove(filepath.Join(r.root, ".git", "objects", tree[:2], tree[2:])); err != nil {
		t.Fatal(err)
	}
	_, err := r.hashErr("")
	var git *gitrepo.Error
	if !errors.As(err, &git) {
		t.Errorf(".devopsy's tree unreadable: not git failing, %v", err)
	}
}

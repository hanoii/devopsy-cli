package gitrepo

import (
	"path/filepath"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/testfile"
)

// BUG (review round 1): Has takes exit 1 for a no only when git wrote nothing on stderr, and
// git writes its warnings there whatever a lookup answers. An operator whose git config holds a
// setting git warns of on every command (core.fsyncObjectFiles, deprecated since git 2.36), or
// who runs with GIT_TRACE, gets an error for every no: --context-hash fails for any service
// without both of its dockerignore files, which it hashed before, and a release of a project
// its repository's commit does not hold is refused as git failing.
func TestHasTakesANoThroughGitsWarnings(t *testing.T) {
	t.Parallel()
	repo := t.TempDir()
	testfile.Git(t, repo, "init", "-q")
	write(t, filepath.Join(repo, "a"), "a\n")
	testfile.Git(t, repo, "add", "a")
	testfile.Git(t, repo, "commit", "-qm", "c")
	// The operator's config, given through the environment: git's config files are off.
	r := At(repo, environ("GIT_CONFIG_COUNT=2", "GIT_CONFIG_KEY_1=core.fsyncObjectFiles", "GIT_CONFIG_VALUE_1=true"))
	if ok, err := r.Has("rev-parse", "--verify", "--quiet", "HEAD:a"); !ok || err != nil {
		t.Errorf("a committed file: %v, %v", ok, err)
	}
	if ok, err := r.Has("rev-parse", "--verify", "--quiet", "HEAD:missing"); ok || err != nil {
		t.Errorf("a missing file, git warning of its config: %v, %v", ok, err)
	}
}

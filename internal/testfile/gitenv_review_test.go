package testfile

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// BUG (review round 1): GitEnv keeps the GIT_* variables of the environment it is given, and
// Git gives it the test binary's. Git runs a hook in a linked worktree, where this repository's
// branches are worked, with GIT_DIR and GIT_INDEX_FILE absolute: tests run from one (a
// pre-commit, a pre-push) send every helper's git init, add -A and commit to the developer's
// own repository, a commit of a test's files landing on the branch, and Repo.In takes every
// directory for a repository.
func TestGitEnvDropsTheCallersRepository(t *testing.T) {
	t.Parallel()
	run := func(dir string, env []string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir, cmd.Env = dir, env
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v in %s: %v\n%s", args, dir, err, out)
		}
	}
	// The developer's repository, whose hook started the tests.
	theirs := t.TempDir()
	run(theirs, GitEnv(os.Environ()), "init", "-q")
	hook := append(os.Environ(), "GIT_DIR="+filepath.Join(theirs, ".git"), "GIT_INDEX_FILE="+filepath.Join(theirs, ".git", "index"))

	dir := t.TempDir()
	run(dir, GitEnv(hook), "init", "-q")
	if _, err := os.Stat(filepath.Join(dir, ".git")); err != nil {
		t.Errorf("git init in %s under a hook's environment made no repository there: it ran on %s", dir, theirs)
	}
}

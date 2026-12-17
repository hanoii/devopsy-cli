package testfile

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// GitEnv keeps the developer's git out of a test's: a git hook's GIT_DIR and GIT_INDEX_FILE (a
// pre-commit or a pre-push run in a linked worktree sets them absolute), which would send a
// test's git to the developer's own repository, and the global ignore git reads by default
// ($XDG_CONFIG_HOME/git/ignore) whatever config file it reads, which would change what a test's
// git adds and what a release's ls-files and status list.
func TestGitEnv(t *testing.T) {
	t.Parallel()
	run := func(dir string, env []string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir, cmd.Env = dir, env
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("git %v in %s: %v", args, dir, err)
		}
		return string(out)
	}

	t.Run("a hook's repository", func(t *testing.T) {
		t.Parallel()
		theirs := t.TempDir()
		run(theirs, GitEnv(os.Environ()), "init", "-q")
		hook := append(os.Environ(), "GIT_DIR="+filepath.Join(theirs, ".git"), "GIT_INDEX_FILE="+filepath.Join(theirs, ".git", "index"))
		dir := t.TempDir()
		run(dir, GitEnv(hook), "init", "-q")
		if _, err := os.Stat(filepath.Join(dir, ".git")); err != nil {
			t.Errorf("git init in %s under a hook's environment made no repository there: it ran on %s", dir, theirs)
		}
	})

	t.Run("the default global ignore", func(t *testing.T) {
		t.Parallel()
		xdg := t.TempDir()
		if err := os.MkdirAll(filepath.Join(xdg, "git"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(xdg, "git", "ignore"), []byte("dev.txt\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		repo := t.TempDir()
		if err := os.WriteFile(filepath.Join(repo, "dev.txt"), []byte("x\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		env := GitEnv(append(os.Environ(), "XDG_CONFIG_HOME="+xdg))
		run(repo, env, "init", "-q")
		if out := run(repo, env, "ls-files", "--others", "--exclude-standard"); strings.TrimSpace(out) != "dev.txt" {
			t.Errorf("the developer's default ignore applied: untracked %q", out)
		}
	})
}

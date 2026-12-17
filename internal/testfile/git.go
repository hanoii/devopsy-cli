package testfile

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// GitConfigOff is the environment that keeps the developer's git config out of a test's git,
// the test's own and the devopsy it runs: the global and system files, and the global ignore
// git reads by default whatever config file it reads ($XDG_CONFIG_HOME/git/ignore), set through
// git's own environment config rather than XDG_CONFIG_HOME, which devopsy reads for its own
// config. A developer's commit.gpgsign, status.showUntrackedFiles or ignored files would
// otherwise change a result. A test adding config of its own through GIT_CONFIG_COUNT keeps
// core.excludesFile at index 0 and sets its own from index 1, the count raised to match.
var GitConfigOff = []string{"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1",
	"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=core.excludesFile", "GIT_CONFIG_VALUE_0=/dev/null"}

// GitIdentity is a commit's author and committer, for a git whose config has none.
var GitIdentity = []string{"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com"}

// GitEnv is environ without its GIT_* variables, with git's config off (GitConfigOff) and a
// commit's identity (GitIdentity): a git hook that runs the tests (a pre-commit, a pre-push)
// sets GIT_DIR and GIT_INDEX_FILE, which would send a test's git to the developer's repository.
func GitEnv(environ []string) []string {
	var env []string
	for _, kv := range environ {
		if !strings.HasPrefix(kv, "GIT_") {
			env = append(env, kv)
		}
	}
	return append(append(env, GitConfigOff...), GitIdentity...)
}

// Git runs git with args in dir, under GitEnv of the test's environment, and is its stdout,
// failing t when git fails.
func Git(t testing.TB, dir string, args ...string) string {
	t.Helper()
	out, err := GitOutput(dir, args...)
	if err != nil {
		t.Fatalf("git %s in %s: %v", strings.Join(args, " "), dir, err)
	}
	return out
}

// GitOutput is Git for a test that goes on when git fails (for example a tag a shallow checkout
// lacks): git's stdout, or an error holding its stderr. dir "" is the test's own directory.
func GitOutput(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = GitEnv(os.Environ())
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("%w\n%s", err, stderr.String())
	}
	return string(out), nil
}

// GitAllowlist makes dir a repository with one commit, its .gitignore ignoring everything at
// its top but itself and keep (names at the top), as a home directory kept in git: a project
// below it that keep does not name is in a repository whose commit never holds it.
func GitAllowlist(t testing.TB, dir string, keep ...string) {
	t.Helper()
	Git(t, dir, "init", "-q")
	ignore := "/*\n!/.gitignore\n"
	for _, k := range keep {
		ignore += "!/" + k + "\n"
	}
	if err := Write(filepath.Join(dir, ".gitignore"), []byte(ignore), 0o644); err != nil {
		t.Fatal(err)
	}
	Git(t, dir, "add", ".gitignore")
	Git(t, dir, "commit", "-qm", "allowlist")
}

// GitBroken makes dir a repository where git fails, at any uid: its .git a file naming a
// directory that is gone, as a worktree or a submodule copied elsewhere leaves.
func GitBroken(t testing.TB, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := Write(filepath.Join(dir, ".git"), []byte("gitdir: "+filepath.Join(dir, "gone")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

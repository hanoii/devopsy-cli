package testfile

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

// GitConfigOff is the environment that keeps git's global and system config out of a test's git,
// the test's own and the devopsy it runs: a developer's commit.gpgsign,
// status.showUntrackedFiles or core.excludesFile would otherwise change a result.
var GitConfigOff = []string{"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1"}

// GitIdentity is a commit's author and committer, for a git whose config has none.
var GitIdentity = []string{"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com"}

// GitEnv is environ with git's config off (GitConfigOff) and a commit's identity (GitIdentity).
func GitEnv(environ []string) []string {
	return append(append(append([]string{}, environ...), GitConfigOff...), GitIdentity...)
}

// Git runs git with args in dir, under GitEnv of the test's environment, and is its stdout,
// failing t when git fails.
func Git(t testing.TB, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = GitEnv(os.Environ())
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("git %s in %s: %v\n%s", strings.Join(args, " "), dir, err, stderr.String())
	}
	return string(out)
}

package remote

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/report"
	"github.com/hanoii/devopsy-cli/internal/testfile"
)

// BUG (review round 1): the git init a build-mode release offers for a project in no
// repository holds the project's path as it is written, so for a path a shell reads (a space)
// the command, copied, fails or makes another directory a repository; a path in an offered
// command is quoted (QuoteWord). The same command is written at three sites: here, in
// ignoredProject and in cmd/devopsy's commitless.
func TestFilesOffersAGitInitThatRunsCopied(t *testing.T) {
	t.Parallel()
	root := filepath.Join(t.TempDir(), "my app")
	write(t, filepath.Join(root, ".devopsy", "compose.yaml"), "services: {}\n")
	_, err := Files(repoAt(root), ModeBuild)
	offered := ""
	for _, r := range report.Remedies(err) {
		for _, c := range r.Cmds {
			if strings.HasPrefix(c, "git init ") {
				offered = c
			}
		}
	}
	if offered == "" {
		t.Fatalf("no git init offered: %v, %v", err, report.Remedies(err))
	}
	// Copied into a shell, in any directory.
	sh := exec.Command("sh", "-c", offered)
	sh.Dir = t.TempDir()
	sh.Env = testfile.GitEnv(os.Environ())
	out, runErr := sh.CombinedOutput()
	if !repoAt(root).In() {
		t.Errorf("%q, copied, left %s in no repository: %v\n%s", offered, root, runErr, out)
	}
}

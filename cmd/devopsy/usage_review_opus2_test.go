package main

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/cli"
	"github.com/hanoii/devopsy-cli/internal/remote"
)

// Review (opus2, round 2): a usage error of a local command line is checked after
// cli.Build has loaded the project and run its env capability (computeEnv), so the
// project's own program runs before devopsy refuses a typo, and an env capability that
// fails turns the usage error into its exit 1: devopsy --nope, --env x, a word that is
// no command and --context-hash a b all exit 1 here, and the capability ran for each.
// Outside a project, devopsy --nope exits 1 with ".devopsy/ not found", where --status x
// there is a usage error: the lone flag is checked only once a project loaded.
func TestReviewUsageBeforeEnvCapability(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dot := filepath.Join(root, ".devopsy")
	ran := filepath.Join(root, "ran")
	write(t, filepath.Join(dot, "compose.yaml"), "services:\n  a:\n    image: busybox:1.37\n", 0o644)
	write(t, filepath.Join(dot, "capabilities", "env", "compute"), "#!/bin/sh\ntouch "+ran+"\necho 'vault unreachable' >&2\nexit 1\n", 0o755)
	for _, args := range [][]string{{"--nope"}, {"--env", "x"}, {"frobnicate"}, {"--context-hash", "a", "b"}} {
		_ = os.Remove(ran)
		out, code := runDevopsy(t, root, nil, args...)
		if code != cli.UsageCode {
			t.Errorf("%v: exit %d, want %d:\n%s", args, code, cli.UsageCode, out)
		}
		if _, err := os.Stat(ran); err == nil {
			t.Errorf("%v: the env capability ran before the usage error", args)
		}
	}
	if out, code := runDevopsy(t, t.TempDir(), nil, "--nope"); code != cli.UsageCode {
		t.Errorf("--nope outside a project: exit %d, want %d:\n%s", code, cli.UsageCode, out)
	}
}

// Review (opus2, round 2): failErr exits remote.LockGaveUpExit for any waitEnded in an
// error's chain, which docs/local.md says is "nothing changed, run it again". An import's
// landing (importRun.complete, data.go) wraps the image lock's give-up with %w after the
// data is in, its services down under the mark, its fix --resolved: it exits 75, and a
// caller that runs it again on 75, as the doc says, imports again over the mark.
func TestReviewGiveUpAfterAChangeIsNoRetry(t *testing.T) {
	t.Parallel()
	gaveUp := waitEnded("the server's images still held by a removal after 10 minutes")
	err := fmt.Errorf("the import of %s completed, but %w: what it stopped stays down, and the mark until an import of %s completes", "db", gaveUp, "db")
	if got := failErr(err); got == remote.LockGaveUpExit {
		t.Errorf("an import that completed, its landing's wait given up: exit %d, which says nothing changed", got)
	}
}

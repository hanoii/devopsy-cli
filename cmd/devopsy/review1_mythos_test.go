package main

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/images"
	"github.com/hanoii/devopsy-cli/internal/remote"
)

// A review's tests, round 1: each fails on the branch it reviewed and names the bug it proves,
// and before the merge moves into the file of what it covers.

// loadRefusedBy is a release of shop/prod under a release root of its own, and the environment
// of a project user's devopsy in it whose door, behind sudo, refuses every ask with the exit in
// the file exit, saying one error line: what a load's ask for the uids meets (askDoorUIDs).
func loadRefusedBy(t *testing.T) (base, rel string, env []string, exit string) {
	t.Helper()
	root := t.TempDir()
	base = filepath.Join(root, "shop", "prod")
	rel = filepath.Join(base, "releases", "1")
	write(t, filepath.Join(rel, remote.CodeDir, ".devopsy", "compose.yaml"), "services:\n  web:\n    image: busybox:1.37\n", 0o644)
	write(t, filepath.Join(rel, remote.TargetEnvFile), "COMPOSE_PROJECT_NAME='shop-prod'\nDEVOPSY_PROJECT='shop'\nDEVOPSY_ENVIRONMENT='prod'\n", 0o644)
	// The images the release fetched, as its listing has them: --check-images compares them.
	write(t, filepath.Join(rel, images.ListFile), "busybox:1.37\tsha256:"+strings.Repeat("1", 64)+"\tweb\n", 0o644)
	bin := t.TempDir()
	exit = filepath.Join(t.TempDir(), "exit")
	// docker is the door's client, and devopsy the one a listing runs (images.ListCompose).
	for _, name := range []string{"docker", "devopsy"} {
		if err := os.Symlink(binary, filepath.Join(bin, name)); err != nil {
			t.Fatal(err)
		}
	}
	write(t, filepath.Join(bin, "sudo"), `#!/bin/sh
while [ "$1" != `+doorFlag+` ]; do shift; done
echo 'devopsy: error: the door on the uids, in its own words' >&2
exit $(cat `+exit+`)
`, 0o755)
	// The release root is the home, as with no releases: root set, and the compose name is in
	// the environment, as a script's call of a check has it (devopsyCommand).
	return base, rel, []string{"PATH=" + bin + ":/usr/bin:/bin", remote.CheckCodesEnv + "=1", "HOME=" + root, "COMPOSE_PROJECT_NAME=shop-prod"}, exit
}

// The bug: the branch says every check a release's script runs exits remote.LockGaveUpExit when
// its load's ask of the door's uids waited out (internals/activity.md), but only the checks that
// load in their own process and end in failCheck do. The images' check, the first of every
// release's fetch (img_checked check), and --check-images, a reload's first check, list the
// release's services through a devopsy of their own (the listing's `devopsy -- config`), whose
// load fails with 1 whatever the door's kind was: the check exits 1 and the activity ends
// failed for a wait, as before the branch. --check-names drops its load's failure whole
// (cli.ProjectConflict and cli.NetworkConflicts answer nil for a config that does not read):
// it passes, exit 0, having said the door's error twice, while checkExit's comment names it as
// the case its wait-before-refusal order is for.
func TestEveryChecksLoadWaitIsBusy(t *testing.T) {
	t.Parallel()
	if syscall.Access(dockerSocket, 2) == nil {
		t.Skip("this user reaches Docker's socket: its docker is no door")
	}
	base, rel, env, exit := loadRefusedBy(t)
	write(t, exit, strconv.Itoa(doorWaitRanOut)+"\n", 0o644)
	for _, check := range [][]string{
		{"--images", "--name", "shop-prod", "check", rel},
		{"--check-images"},
		{"--check-names", base},
		// The control: a check that loads in its own process, as the branch's test has it.
		{"--check-mounts"},
	} {
		out, got := runDevopsy(t, filepath.Join(rel, remote.CodeDir), env, check...)
		if got != remote.LockGaveUpExit {
			t.Errorf("%s, its load's wait of the door's ran out: exit %d, want %d, said:\n%s", check[0], got, remote.LockGaveUpExit, out)
		}
	}
}

// The bug: internals/door.md says a uids refusal the door said is the load's outcome
// (saidAbove), info after the door's error, and so it is where failErr says the load's failure
// (a check, a step of devopsy's own). A command that goes through cli.Build in run (compose's,
// a project command, --env, --shell) says a cli.ExitError with report.Fail, whatever it holds,
// so every such command of a project user's says the outcome as a second error: one refusal,
// two errors, the second without its cause.
func TestLoadsDoorRefusalIsOneError(t *testing.T) {
	t.Parallel()
	if syscall.Access(dockerSocket, 2) == nil {
		t.Skip("this user reaches Docker's socket: its docker is no door")
	}
	_, rel, env, exit := loadRefusedBy(t)
	write(t, exit, strconv.Itoa(doorAskRefused)+"\n", 0o644)
	for _, args := range [][]string{{"--", "ps"}, {"--env"}, {"--shell"}} {
		out, got := runDevopsy(t, filepath.Join(rel, remote.CodeDir), env, args...)
		if got != 1 || strings.Count(out, "devopsy: error: ") != 1 || !strings.Contains(out, "devopsy: error: the door on the uids, in its own words\n") {
			t.Errorf("%s, the door refusing its uids: exit %d, want 1 with the door's error alone as an error, said:\n%s", strings.Join(args, " "), got, out)
		}
	}
}

// The bug: the door's answer by kind has two readers in one check. judgeExit gives each kind of
// the judge's refusal its check exit (remote.CheckRefusedExit, remote.CheckStartAgain,
// remote.LockGaveUpExit, 1); askDoorUIDs, the load's ask that comes first, keeps the wait alone
// and reads a refusal and one for now as what kept it from telling. So --check-start exits 1
// where the door refused its first ask for now (the user's keys changed during the request,
// stillAsked, asked at every request's start), and the restart after a failed release says to
// fix something and release again where the same refusal of its judge says to try again; and a
// refusal of that ask (a user with no key left) is no refusal of the check's, against
// internals/door.md, which has the activity tell a refusal from a wait or a failure, "a check's
// load included".
func TestCheckStartsLoadReadsTheDoorsKindsAsItsJudge(t *testing.T) {
	t.Parallel()
	if syscall.Access(dockerSocket, 2) == nil {
		t.Skip("this user reaches Docker's socket: its docker is no door")
	}
	_, rel, env, exit := loadRefusedBy(t)
	for _, c := range []struct{ door, want int }{
		{doorAskRefused, remote.CheckRefusedExit},
		{doorForNow, remote.CheckStartAgain},
		// The controls: the two kinds the load's ask and the judge read alike.
		{doorWaitRanOut, remote.LockGaveUpExit},
		{doorCouldNotTell, 1},
	} {
		write(t, exit, strconv.Itoa(c.door)+"\n", 0o644)
		if out, got := runDevopsy(t, filepath.Join(rel, remote.CodeDir), env, remote.CheckStartFlag); got != c.want {
			t.Errorf("the door's exit %d for the load's ask: the check exits %d, want %d as for its judge's, said:\n%s", c.door, got, c.want, out)
		}
	}
}

package main

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/remote"
)

// Bug (review 1, Opus): a registry that answers and refuses the project's logins (403) reads as
// one no request reached when the words it sends back hold Go's for a request with no answer.
// buildx prints the registry's own message ("denied: ...") under its status line, and noAnswer
// matches anywhere in what buildx said, so the registry, which the project names, picks the
// door's kind (doorCouldNotTell, `failed`) over the refusal (doorAskRefused, `refused`) and its
// fix. The words below are buildx's own (v0.33) for such a registry, its message on the second
// line.
func TestRegistryRefusalWithGoWordsInItsMessageStaysARefusal(t *testing.T) {
	t.Parallel()
	said := "ERROR: unexpected status from HEAD request to https://registry.example.com/v2/shop/web/manifests/1: 403 Forbidden\n" +
		"denied: Head \"https://registry.example.com/v2/x\": dial tcp: lookup registry.example.com: no such host\n"
	refused := registryFailed(errors.New("its registry did not serve the image to this project's logins"))
	if k := doorKindOf(registryError([]byte(said), refused)); k != refusedToFix {
		t.Errorf("a registry's 403 read as kind %d, want the refusal's, %d", k, refusedToFix)
	}
	// A request that got no answer stays one (the control).
	unreached := "ERROR: failed to do request: Head \"https://registry.example.com/v2/shop/web/manifests/1\": dial tcp: lookup registry.example.com: no such host\n"
	if k := doorKindOf(registryError([]byte(unreached), refused)); k != couldNotTell {
		t.Errorf("an unreachable registry read as kind %d, want %d", k, couldNotTell)
	}
}

// Bug (review 1, Opus): internals/door.md says the uids ask a release's load makes exits by the
// kind of what refused it so that "the activity [tells] a refusal from a wait or a failure, a
// check's load included", and the restart "try again" from a fix; askDoorUIDs keeps only the
// wait (waitEnded) and drops the other kinds, so a check whose load the door refuses exits 1
// (`failed`) where the judge's same refusal exits remote.CheckRefusedExit (`refused`), and a
// refusal for now 1 where the judge's exits remote.CheckStartAgain: two readers of the door's
// kinds (judgeExit, askDoorUIDs) that disagree.
func TestChecksLoadRefusalIsRefused(t *testing.T) {
	t.Parallel()
	if syscall.Access(dockerSocket, 2) == nil {
		t.Skip("this user reaches Docker's socket: its docker is no door")
	}
	root := t.TempDir()
	rel := filepath.Join(root, "shop", "prod", "releases", "1")
	code := filepath.Join(rel, remote.CodeDir)
	write(t, filepath.Join(code, ".devopsy", "compose.yaml"), "services:\n  web:\n    image: busybox:1.37\n", 0o644)
	write(t, filepath.Join(rel, remote.TargetEnvFile), "COMPOSE_PROJECT_NAME='shop-prod'\nDEVOPSY_PROJECT='shop'\nDEVOPSY_ENVIRONMENT='prod'\n", 0o644)
	bin, exit := t.TempDir(), filepath.Join(t.TempDir(), "exit")
	if err := os.Symlink(binary, filepath.Join(bin, "docker")); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(bin, "sudo"), `#!/bin/sh
while [ "$1" != `+doorFlag+` ]; do shift; done
echo 'devopsy: error: the door says no' >&2
exit $(cat `+exit+`)
`, 0o755)
	env := []string{"PATH=" + bin + ":/usr/bin:/bin", remote.CheckCodesEnv + "=1"}
	for _, c := range []struct {
		check      string
		door, want int
	}{
		{"--check-start", doorAskRefused, remote.CheckRefusedExit},
		{"--check-start", doorForNow, remote.CheckStartAgain},
		{"--missing-vars", doorAskRefused, remote.CheckRefusedExit},
		{"--check-mounts", doorAskRefused, remote.CheckRefusedExit},
	} {
		write(t, exit, strconv.Itoa(c.door)+"\n", 0o644)
		out, got := runDevopsy(t, code, env, c.check)
		if got != c.want || strings.Count(out, "devopsy: error: ") != 1 {
			t.Errorf("%s, the door's uids exiting %d: exit %d, want %d, said:\n%s", c.check, c.door, got, c.want, out)
		}
	}
}

// Bug (review 1, Opus): the branch says every check exits busy for a wait of its load's
// (checkExit's comment names cli.ProjectConflict's load), but --check-names' checks swallow a
// load that fails (ComposeConfig's error, read as "leave it to the release's up"), so a wait of
// the door's for the uids there is said as the door's error and the check exits 0: an error
// said, and the release goes on.
func TestCheckNamesLoadWaitIsBusy(t *testing.T) {
	t.Parallel()
	if syscall.Access(dockerSocket, 2) == nil {
		t.Skip("this user reaches Docker's socket: its docker is no door")
	}
	root := t.TempDir()
	base := filepath.Join(root, "shop", "prod")
	rel := filepath.Join(base, "releases", "1")
	code := filepath.Join(rel, remote.CodeDir)
	write(t, filepath.Join(code, ".devopsy", "compose.yaml"), "services:\n  web:\n    image: busybox:1.37\n", 0o644)
	write(t, filepath.Join(rel, remote.TargetEnvFile), "COMPOSE_PROJECT_NAME='shop-prod'\nDEVOPSY_PROJECT='shop'\nDEVOPSY_ENVIRONMENT='prod'\n", 0o644)
	bin := t.TempDir()
	if err := os.Symlink(binary, filepath.Join(bin, "docker")); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(bin, "sudo"), `#!/bin/sh
echo 'devopsy: error: refused for now: the uid claims'"'"' lock still held: try again' >&2
exit `+strconv.Itoa(doorWaitRanOut)+`
`, 0o755)
	env := []string{"PATH=" + bin + ":/usr/bin:/bin", remote.CheckCodesEnv + "=1"}
	out, got := runDevopsy(t, code, env, "--check-names", base)
	if got != remote.LockGaveUpExit {
		t.Errorf("--check-names, the door's uids a wait that ran out: exit %d, want %d, said:\n%s", got, remote.LockGaveUpExit, out)
	}
}

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/cli"
	"github.com/hanoii/devopsy-cli/internal/remote"
)

// Review round 3 (opus3): the exit of an address the project lacks hangs on whether the
// address also reads as a server, not on what failed. The same typo of an environment's name
// exits 2 bare (@prd, which reads as a server named alone) and 1 with its server (@<server>:prd),
// though c12bbe6 says an environment the project lacks exits 1 "whether or not the address
// reads as a server". Outside a project, an alias's name that is not configured exits 2 when it
// holds a . or _ (it fails the environment's grammar, said as an environment's) and 1 without.
func TestReviewOpus3AddressExitByWhatFailed(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	_, bare := s.run(nil, "@prd", "--releases")
	_, served := s.run(nil, "@devopsy@one:prd", "--releases")
	if bare != served {
		t.Errorf("an environment the project lacks: @prd exits %d, @devopsy@one:prd exits %d", bare, served)
	}
	dir := t.TempDir()
	_, dotted := runDevopsy(t, dir, nil, "@shop.prd", "--releases")
	_, plain := runDevopsy(t, dir, nil, "@shopprd", "--releases")
	if dotted != plain {
		t.Errorf("an alias that is not configured, outside a project: @shop.prd exits %d, @shopprd exits %d", dotted, plain)
	}
}

// Review round 3 (opus3): a project command's scope (cli.CheckCommand: needy needs a target,
// aimed runs only on a target) is a usage error Build says after the env capability, so the
// project's program runs first, and a capability that fails turns the usage error into its 1.
// 82322bb moved --env's words, --context-hash's and an unknown word before it (typed), not this.
func TestReviewOpus3CommandScopeBeforeEnvCapability(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dot := filepath.Join(root, ".devopsy")
	ran := filepath.Join(root, "ran")
	write(t, filepath.Join(dot, "compose.yaml"), "services:\n  a:\n    image: busybox:1.37\n", 0o644)
	write(t, filepath.Join(dot, "capabilities", "env", "compute"), "#!/bin/sh\ntouch "+ran+"\necho 'vault unreachable' >&2\nexit 1\n", 0o755)
	write(t, filepath.Join(dot, "commands", "needy"), "#!/bin/sh\n## Needs a target\n## Needs: target\necho ran\n", 0o755)
	write(t, filepath.Join(dot, "commands", "aimed"), "#!/bin/sh\n## Runs on a target\n## Run: target\necho ran\n", 0o755)
	for _, args := range [][]string{{"needy"}, {"aimed"}} {
		_ = os.Remove(ran)
		out, code := runDevopsy(t, root, nil, args...)
		if code != cli.UsageCode {
			t.Errorf("%v: exit %d, want %d:\n%s", args, code, cli.UsageCode, out)
		}
		if _, err := os.Stat(ran); err == nil {
			t.Errorf("%v: the env capability ran before the usage error", args)
		}
	}
}

// Review round 3 (opus3): the scripts' image_lock returns remote.LockGaveUpExit when Docker
// does not answer an exclusive take, with no wait at all, so --destroy (and --releases remove)
// exits 75, the code docs/local.md gives only to a wait that gave up, run it again. The Go
// take of the same lock (imagesLock.take) fails 1 there: the two drift.
func TestReviewOpus3DockerDownIsNoLockGiveUp(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	shared := filepath.Join(filepath.Dir(s.root), "bin")
	bin := filepath.Join(t.TempDir(), "bin")
	write(t, filepath.Join(bin, "docker"), "#!/bin/sh\n[ \"$1\" != version ] || exit 1\nexec "+filepath.Join(shared, "docker")+" \"$@\"\n", 0o755)
	out, code := s.run([]string{"PATH=" + bin + ":" + shared + ":/usr/bin:/bin"}, "@prod", "--destroy", "--yes")
	if !strings.Contains(out, "Docker is not answering") {
		t.Fatalf("the destroy did not find Docker down (%d):\n%s", code, out)
	}
	if code == remote.LockGaveUpExit {
		t.Errorf("Docker not answering exits %d, the code for a lock wait that gave up:\n%s", code, out)
	}
}

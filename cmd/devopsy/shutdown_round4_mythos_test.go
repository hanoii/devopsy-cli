package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/setup"
	"github.com/hanoii/devopsy-cli/internal/testfile"
)

// A project user's environments are <project>/[<instance>/]<environment>, the instance and the
// environment its own to name, so the user of project shop has shop/admin/prod, whose compose
// name, shop-admin-prod, is the one of the deploy user's project shop-admin's prod. What a cut
// left in the deploy user's environment decides how its project starts, whatever a project
// user's environments are named: a project user's answer decides only how its own project starts
// (internals/door.md).
func TestShutdownStartReadsADeployUsersCutWhateverAProjectUsersIsNamed(t *testing.T) {
	t.Parallel()
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	home, config, bin, state := filepath.Join(tmp, "home"), filepath.Join(tmp, "config"), filepath.Join(tmp, "bin"), filepath.Join(tmp, "state")
	// The deploy user's project shop-admin, and the project user's shop, its tree elsewhere,
	// with an instance admin: both prod environments are shop-admin-prod to compose.
	own, tree := filepath.Join(home, "shop-admin", "prod"), filepath.Join(tmp, "users", "shop")
	for _, d := range []string{config, state, filepath.Join(tmp, "space"), filepath.Join(own, "releases"), filepath.Join(tree, "admin", "prod", "releases"), filepath.Join(tree, "prod", "releases")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write(t, filepath.Join(config, remote.ConfigFile), "door:\n  space: "+filepath.Join(tmp, "space")+"\n  users:\n    devopsy-shop: {project: shop, tree: "+tree+"}\n", 0o644)
	record := setup.ShutdownRecordPath(filepath.Join(config, remote.ConfigFile))
	write(t, record, "a1\nb2\n", 0o600)
	log := filepath.Join(state, "docker.log")
	container := func(id, project, service, more string) string {
		return `{"id":"` + id + `","restart":"unless-stopped","running":false,"health":"","labels":{"com.docker.compose.project":"` + project + `","com.docker.compose.service":"` + service + `"` + more + `}}`
	}
	write(t, filepath.Join(bin, "docker"), "#!/bin/sh\n"+testfile.Waits+`echo "$*" >>`+log+`
case "$*" in
  'info --format {{json .}}') echo '{"Name":"'"$(hostname)"'","SecurityOptions":["name=seccomp,profile=builtin"]}' ;;
  'inspect --type container --format '*)
    for id in "$@"; do
      case "$id" in
        a1) echo '`+container("a1", "shop-admin-prod", "app", "")+`' ;;
        b2) echo '`+container("b2", "shop-prod", "web", `,"devopsy.door":"devopsy-shop"`)+`' ;;
      esac
    done ;;
  'start a1'|'compose -p shop-prod start -- web') ;;
  *) echo "unexpected: $*" >&2; exit 9 ;;
esac
`, 0o755)
	// The deploy user's shop-admin/prod has a sync's mark, the project user's shop/admin/prod none.
	write(t, filepath.Join(own, remote.SyncIncompleteFile), "2026-01-01T00:00:00Z\tcopy\tvm1:prod\n", 0o600)
	write(t, filepath.Join(tmp, "host", setup.ShutdownGate), gateMark, 0o644)
	// sudo -n -u <user> <devopsy> <flag> ...: the reads run as the test's own user, on the project
	// user's tree as it is.
	write(t, filepath.Join(bin, "sudo"), "#!/bin/sh\nshift 3\nexec \"$@\"\n", 0o755)

	ctx, cancel := context.WithTimeout(context.Background(), 2*startWait)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, remote.ShutdownStepFlag, "start")
	cmd.WaitDelay = time.Second
	cmd.Dir = home
	cmd.Env = []string{"PATH=" + bin + ":" + fakeBin(t) + ":/usr/bin:/bin", "HOME=" + home, remote.HostRootEnv + "=" + filepath.Join(tmp, "host"), "DEVOPSY_HOME=" + config}
	var out lockedBuffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("the start: %v\n%s", err, out.String())
	}
	calls := readString(log)
	if strings.Contains(calls, "compose -p shop-admin-prod ") || !strings.Contains(calls, "start a1\n") {
		t.Errorf("shop-admin-prod, the deploy user's with a sync's mark, not started by its container's id: %s", calls)
	}
	if !strings.Contains(calls, "compose -p shop-prod start -- web\n") {
		t.Errorf("shop-prod, the project user's with no cut, not started through compose: %s", calls)
	}
}

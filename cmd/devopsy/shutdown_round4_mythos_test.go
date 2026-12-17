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

// Review round 4 (Mythos), a bug: the start keeps the environments it locks by compose name
// alone (startEnvs), the deploy user's first, then each project user's as that user answers
// them, and an answer of the same compose name replaces the deploy user's entry. A project
// user's environments are <project>/[<instance>/]<environment>, the instance and the
// environment its own to name, so the user of project shop answers shop/admin/prod, whose
// compose name, shop-admin-prod, is the one of the deploy user's project shop-admin's prod. The
// deploy user's project then finds an entry of another user's and gets no hold at all
// (holdEnvs): it starts through compose with no release lock, beside whatever release or sync
// runs there, and with no look at what a cut left there, so compose starts the services a cut
// sync stopped. A project user's answer decides how the deploy user's project starts, where it
// may only decide how its own does (internals/door.md).
//
// A deploy user's project starts under its own environment's release lock, whatever a project
// user's environments are named.
func TestShutdownStartLocksADeployUsersEnvironmentWhateverAProjectUsersIsNamed(t *testing.T) {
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
  # Held until the test looked at the environment's lock.
  'compose -p shop-admin-prod start -- app') : >`+state+`/app.began; waitFor `+state+`/app.go ;;
  'compose -p shop-prod start -- web'|'start b2') ;;
  *) echo "unexpected: $*" >&2; exit 9 ;;
esac
`, 0o755)
	// sudo -n -u <user> <devopsy> <flag> ...: the read and the hold run as the test's own user,
	// on the project user's tree as it is.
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
	ended := make(chan error, 1)
	go func() { ended <- cmd.Wait() }()
	for deadline := time.Now().Add(startWait); !fileExists(filepath.Join(state, "app.began")); {
		select {
		case err := <-ended:
			t.Fatalf("the start ended (%v) before compose started shop-admin-prod:\n%s\n%s", err, out.String(), readString(log))
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("no start of shop-admin-prod through compose:\n%s\n%s", out.String(), readString(log))
		}
		time.Sleep(10 * time.Millisecond)
	}
	if lockFree(t, own) {
		t.Errorf("shop-admin/prod's release lock, the deploy user's, is free while compose starts shop-admin-prod: the project user's shop/admin/prod, of the same compose name, took its place\n%s", out.String())
	}
	write(t, filepath.Join(state, "app.go"), "", 0o644)
	if err := <-ended; err != nil {
		t.Fatalf("the start: %v\n%s", err, out.String())
	}
	if calls := readString(log); !strings.Contains(calls, "compose -p shop-admin-prod start -- app\n") {
		t.Errorf("shop-admin-prod not started through compose: %s", calls)
	}
}

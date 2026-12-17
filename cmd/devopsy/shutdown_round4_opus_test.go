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

// A project user's read of its environments runs as that user, its process that user's to trace
// and its tree that user's to fill: it delays that user's projects alone, never the deploy
// user's (the proxy among them). Here the project user's read hangs, and app-prod, the deploy
// user's, starts well before that read's bound.
func TestShutdownStartNotHeldByAProjectUsersRead(t *testing.T) {
	t.Parallel()
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	home, config, bin, state := filepath.Join(tmp, "home"), filepath.Join(tmp, "config"), filepath.Join(tmp, "bin"), filepath.Join(tmp, "state")
	tree := filepath.Join(tmp, "users", "shop")
	for _, d := range []string{config, state, filepath.Join(tmp, "space"), filepath.Join(home, "app", "prod", "releases"), filepath.Join(tree, "prod", "releases")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write(t, filepath.Join(config, "config.yaml"), "door:\n  space: "+filepath.Join(tmp, "space")+"\n  users:\n    devopsy-shop: {project: shop, tree: "+tree+"}\n", 0o644)
	record := setup.ShutdownRecordPath(filepath.Join(config, remote.ConfigFile))
	write(t, record, "a1\nb2\n", 0o600)
	log := filepath.Join(state, "docker.log")
	container := func(id, project, service, more string) string {
		return `{"id":"` + id + `","restart":"unless-stopped","running":false,"health":"","labels":{"com.docker.compose.project":"` + project + `","com.docker.compose.service":"` + service + `"` + more + `}}`
	}
	write(t, filepath.Join(bin, "docker"), "#!/bin/sh\n"+`echo "$*" >>`+log+`
case "$*" in
  'info --format {{json .}}') echo '{"Name":"'"$(hostname)"'","SecurityOptions":["name=seccomp,profile=builtin"]}' ;;
  'inspect --type container --format '*)
    for id in "$@"; do
      case "$id" in
        a1) echo '`+container("a1", "app-prod", "app", "")+`' ;;
        b2) echo '`+container("b2", "shop-prod", "web", `,"devopsy.door":"devopsy-shop"`)+`' ;;
      esac
    done ;;
  'compose -p app-prod start -- app'|'start b2') ;;
  *) echo "unexpected: $*" >&2; exit 9 ;;
esac
`, 0o755)
	// The project user's read of its environments hangs until the test lets it go.
	write(t, filepath.Join(bin, "sudo"), "#!/bin/sh\n"+testfile.Waits+`echo "$*" >>`+filepath.Join(state, "sudo.log")+`
waitFor `+filepath.Join(state, "sudo.go")+` 60
exit 1
`, 0o755)
	ctx, cancel := context.WithTimeout(context.Background(), 2*startWait)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, remote.ShutdownStepFlag, "start")
	cmd.WaitDelay = time.Second
	cmd.Dir = home
	cmd.Env = []string{"PATH=" + bin + ":" + fakeBin(t) + ":/usr/bin:/bin", "HOME=" + home, remote.HostRootEnv + "=" + filepath.Join(tmp, "host"), "DEVOPSY_HOME=" + config}
	var out lockedBuffer
	cmd.Stdout, cmd.Stderr = &out, &out
	began := time.Now()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	ended := make(chan error, 1)
	go func() { ended <- cmd.Wait() }()
	started := func() bool { return strings.Contains(readString(log), "compose -p app-prod start -- app\n") }
	for !started() && time.Since(began) < 10*time.Second {
		time.Sleep(50 * time.Millisecond)
	}
	if !started() {
		t.Errorf("app-prod, the deploy user's, not started 10 seconds into the start, a project user's read of its environments hanging (asked: %q)\n%s", readString(filepath.Join(state, "sudo.log")), out.String())
	}
	write(t, filepath.Join(state, "sudo.go"), "", 0o644)
	if err := <-ended; err != nil {
		t.Fatalf("the start: %v\n%s", err, out.String())
	}
	if !started() {
		t.Errorf("app-prod never started:\n%s", out.String())
	}
}

package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/setup"
	"github.com/hanoii/devopsy-cli/internal/testfile"
)

// The start through the binary, on a release root as a server has it, which no other test
// reaches (the unit tests give the step its environments, and the end-to-end test's projects are
// no environments): the step finds the deploy user's environments itself, by the compose names
// their containers carry, an instance's included, and at the start after a shutdown (the gate
// closed) starts by its container's id, never through compose, an environment a cut sync left
// its mark in. Everything started, the record goes and the gate opens.
func TestShutdownStartFindsTheEnvironmentsOfTheReleaseRoot(t *testing.T) {
	t.Parallel()
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	home, config, bin, state := filepath.Join(tmp, "home"), filepath.Join(tmp, "config"), filepath.Join(tmp, "bin"), filepath.Join(tmp, "state")
	app, shop, blog := filepath.Join(home, "app", "prod"), filepath.Join(home, "shop", "prod"), filepath.Join(home, "blog", "eu", "prod")
	for _, d := range []string{config, state, filepath.Join(app, "releases"), filepath.Join(shop, "releases"), filepath.Join(blog, "releases")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write(t, filepath.Join(shop, remote.SyncIncompleteFile), "2026-01-01T00:00:00Z\tcopy\tvm1:prod\n", 0o644)
	record := setup.ShutdownRecordPath(filepath.Join(config, remote.ConfigFile))
	write(t, record, "a1\nb2\nc3\n", 0o600)
	log := filepath.Join(state, "docker.log")
	container := func(id, project, service string) string {
		return `{"id":"` + id + `","restart":"unless-stopped","running":false,"health":"","labels":{"com.docker.compose.project":"` + project + `","com.docker.compose.service":"` + service + `"}}`
	}
	write(t, filepath.Join(bin, "docker"), "#!/bin/sh\n"+testfile.Waits+`echo "$*" >>`+log+`
case "$*" in
  'info --format {{json .}}') echo '{"Name":"'"$(hostname)"'","SecurityOptions":["name=seccomp,profile=builtin"]}' ;;
  'inspect --type container --format '*)
    for id in "$@"; do
      case "$id" in
        a1) echo '`+container("a1", "app-prod", "app")+`' ;;
        b2) echo '`+container("b2", "shop-prod", "web")+`' ;;
        c3) echo '`+container("c3", "blog-eu-prod", "web")+`' ;;
      esac
    done ;;
  'compose -p app-prod start -- app'|'compose -p blog-eu-prod start -- web'|'start b2') ;;
  *) echo "unexpected: $*" >&2; exit 9 ;;
esac
`, 0o755)
	gate := filepath.Join(tmp, "host", setup.ShutdownGate)
	write(t, gate, gateMark, 0o644)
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
	calls := func() []string { return strings.Split(strings.TrimSpace(readString(log)), "\n") }
	got := calls()
	for _, want := range []string{"compose -p app-prod start -- app", "compose -p blog-eu-prod start -- web", "start b2"} {
		if !slices.Contains(got, want) {
			t.Errorf("no %q: %v\n%s", want, got, out.String())
		}
	}
	if slices.ContainsFunc(got, func(c string) bool { return strings.HasPrefix(c, "compose -p shop-prod ") }) {
		t.Errorf("shop-prod, which a cut sync left its mark in, started through compose: %v", got)
	}
	if fileExists(record) {
		t.Errorf("the record left after a start that started everything: %q\n%s", readString(record), out.String())
	}
	if gateClosed(gate) {
		t.Errorf("the gate still closed after the start\n%s", out.String())
	}
}

package remote

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Review round 2 (mythos2x): a release whose fetch is interrupted says "the images' fetch was
// interrupted", its error, then not_live's "its images' fetch failed (130)", a second one:
// not_live is told what failed for every failure of the fetch's chain, the ones that said
// their own error among them (the interrupt, img check's refusal, the judge of the images'
// labels, the image lock's wait given up).
func TestReviewInterruptedFetchSaysOneError(t *testing.T) {
	t.Parallel()
	bin := t.TempDir()
	write(t, filepath.Join(bin, "devopsy"), `#!/bin/sh
if [ "$1" = --release-settings ]; then printf 'root=%s\nimages=%s\nkeep=5\nmax_keep=5\n' "$FAKE_ROOT" "$FAKE_ROOT"; exit; fi
id=$(pwd -P); id=${id%/code}; id=${id##*/}
mkdir -p "$FAKE_ROOT/images"
case "$*" in
  "-- config --format json"|"-- --profile * config --format json") printf '%s' '`+cfgJSON("app-prod-app", "mariadb:11")+`' ;;
  "-- --profile * pull --ignore-buildable") echo "$id" >"$FAKE_ROOT/images/mariadb:11" ;;
  "-- build --pull") touch "$FAKE_ROOT/building"; sleep 30; exit 1 ;;
esac
exit 0
`)
	fakeImageTools(t, bin)
	root := t.TempDir()
	tg := &Target{Name: "prod", Path: "app/prod", Mode: ModeBuild}
	write(t, filepath.Join(root, tg.Path, "releases", "1", CodeDir, ".devopsy", "compose.yaml"), "services: {}\n")
	cmd := exec.Command("sh", "-c", ActivateScript(tg, "1", false, "app-prod", Phases{Run: []string{"deploy"}}, nil))
	cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin", "FAKE_ROOT=" + root}
	var buf bytes.Buffer
	cmd.Stdout, cmd.Stderr = &buf, &buf
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	for start := time.Now(); time.Since(start) < startWait; time.Sleep(50 * time.Millisecond) {
		if _, err := os.Stat(filepath.Join(root, "building")); err == nil {
			break
		}
	}
	if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	out := buf.String()
	if cmd.ProcessState.ExitCode() != 130 || !strings.Contains(out, "devopsy: error: the images' fetch was interrupted") {
		t.Fatalf("the fetch was not interrupted as set up (%d):\n%s", cmd.ProcessState.ExitCode(), out)
	}
	if n := strings.Count(out, "devopsy: error: "); n != 1 {
		t.Errorf("an interrupted fetch says %d errors, want its own alone:\n%s", n, out)
	}
}

package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/remote"
)

// Review round 3 (Opus), bug: flagKept opens what is at the log's directory's path, following a
// link and without O_NONBLOCK, before it knows it is a directory: a pipe there (or a link to
// one, which activityRead refuses as no directory) holds the setup's facts in that open, so
// --server-setup and --server-info hang where they should say the refusal, as the writer and
// the reader take no pipe (openRegular).
func TestServerSetupFactsNeverWaitOnAPipeAtTheLogsDirectory(t *testing.T) {
	t.Parallel()
	s, host := setupServer(t)
	dir := filepath.Join(host, activity.Dir)
	if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(dir, 0o644); err != nil {
		t.Skipf("no pipe here: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c := exec.CommandContext(ctx, binary, remote.ServerSetupFlag, "facts")
	c.Dir, c.Env, c.Stdin = s.project, s.env, strings.NewReader("")
	out, err := c.CombinedOutput()
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		t.Fatalf("the setup's facts still wait after 5s on a pipe at %s:\n%s", activity.Dir, out)
	}
	if err != nil || !strings.Contains(string(out), activity.Dir+" is no directory") {
		t.Errorf("(%v):\n%s", err, out)
	}
}

// Review round 3 (Opus), bug: under --upgrade, whose apply says every failure as a warning
// and exits 0, the activity log's root run says its own failures as errors (refuse, chattr,
// usermod, and hostPut's put of the rotation, each an echoLine at ErrorLevel): "error" then
// stands beside an exit 0. Here chattr +a refused on a server that keeps the flag.
func TestUpgradeSaysTheLogsFailureAsAWarning(t *testing.T) {
	t.Parallel()
	s, _ := setupServer(t)
	write(t, filepath.Join(filepath.Dir(s.root), "home", "server.yaml"), "devopsy: 0.1.0\n", 0o600)
	replaceFake(t, filepath.Join(filepath.Dir(s.root), "bin", "chattr"), `#!/bin/sh
case $1 in +a) echo "chattr: Operation not permitted while setting flags on $2" >&2; exit 1 ;; esac
`)
	out, code := s.run(nil, remote.ServerSetupFlag, "apply", "--upgrade")
	if code != 0 || !strings.Contains(out, "append-only") {
		t.Fatalf("the flag's failure not said (%d):\n%s", code, out)
	}
	if strings.Contains(out, "devopsy: error: ") {
		t.Errorf("an error said by an --upgrade that exits %d:\n%s", code, out)
	}
}

// Review round 3 (Opus), bug: the activity log's root run's lines are worded once the run
// ended (applyActivity reads its stdout after it), while its errors (stderr) are said as they
// come, so a failure shows before the changes the run made ahead of it: here "could not make
// it append-only" before "made the activity log". --project-users setup's run, the same
// pattern, says each line as the run prints it (lineWriter), in order with its errors.
func TestServerSetupSaysTheLogsLinesInTheRunsOrder(t *testing.T) {
	t.Parallel()
	s, _ := setupServer(t)
	replaceFake(t, filepath.Join(filepath.Dir(s.root), "bin", "chattr"), `#!/bin/sh
case $1 in +a) exit 1 ;; esac
`)
	out, code := s.run(nil, "@devopsy@one:", "--server-setup", "--yes", "--root", s.root)
	made, failed := strings.Index(out, "made the activity log "+activity.Path), strings.Index(out, "error: devopsy could not make ")
	if code != 1 || made < 0 || failed < 0 {
		t.Fatalf("(%d):\n%s", code, out)
	}
	if failed < made {
		t.Errorf("the flag's failure said before the log it failed on was said made:\n%s", out)
	}
}

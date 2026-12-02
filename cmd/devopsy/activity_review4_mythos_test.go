package main

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/setup"
)

// Review round 4 (Mythos), bug: the order of a root run's lines rests on a race. Round 3 says
// the run's changes as it prints them, "in order with its failures", but the changes reach
// devopsy through a pipe that a goroutine reads (lineWriter) while the failures go straight
// to devopsy's stderr, the run's own: a failure said after a change shows before it whenever
// that goroutine is not scheduled between the two writes.
// TestServerSetupSaysTheLogsLinesInTheRunsOrder fails so on Linux under load (as the runner's
// user on 10 cores: 18 of 480 runs with 24 at once, 1 of 160 with 8 at once, none of 20
// alone). Here the reader is held over that moment, which no
// scheduler promises it is not: on a log to give back, chattr -a stops the devopsy that reads
// the run, the run prints the log given back and says chattr +a's failure, and the rotation's
// check lets the reader go. The log is said given back before the flag's failure only when
// both travel one way. The setup's own root run (rootSetupRun, a pipe each for stdout and
// stderr) and the door's (applyDoorSetup) are built the same.
func TestServerSetupSaysTheLogsLinesInOrderWithItsReaderHeld(t *testing.T) {
	t.Parallel()
	s, host := setupServer(t)
	if out, code := s.run(nil, "@devopsy@one:", "--server-setup", "--yes", "--root", s.root); code != 0 {
		t.Fatalf("(%d):\n%s", code, out)
	}
	// A log to give back (its mode lost) and a rotation to write, whose check runs last.
	if err := os.Chmod(filepath.Join(host, activity.Path), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(host, setup.LogrotateFile)); err != nil {
		t.Fatal(err)
	}
	held := filepath.Join(host, "held")
	// The run's shell is the fake docker's own process, its parent the devopsy that reads it.
	s.fake("chattr", `#!/bin/sh
h=$DEVOPSY_INTERNAL_HOST_ROOT
case $1 in
  -a) rm -f "$h/append-only"
    p=$(ps -o ppid= -p "$PPID" | tr -d ' ')
    echo "$p" >"$h/held"
    kill -STOP "$p" ;;
  +a) exit 1 ;;
esac
`)
	s.fake("logrotate", `#!/bin/sh
p=$(cat "$DEVOPSY_INTERNAL_HOST_ROOT/held" 2>/dev/null) && kill -CONT "$p"
exit 0
`)
	// Whatever the run does, the reader goes on: no test waits on a stopped process.
	let := func() {
		if b, err := os.ReadFile(held); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil && pid > 1 {
				_ = syscall.Kill(pid, syscall.SIGCONT)
			}
		}
	}
	guard := time.AfterFunc(startWait, let)
	defer guard.Stop()
	defer let()
	out, code := s.run(nil, "@devopsy@one:", "--server-setup", "--yes")
	if !fileExists(held) {
		t.Fatalf("chattr -a never ran, so nothing held the run's reader (%d):\n%s", code, out)
	}
	given, failed := strings.Index(out, "gave "+activity.Path+" back to the deploy user"), strings.Index(out, "error: devopsy could not make ")
	if code != 1 || given < 0 || failed < 0 {
		t.Fatalf("(%d):\n%s", code, out)
	}
	if failed < given {
		t.Errorf("the flag's failure said before the log it failed on was said given back, the run's reader held between the two:\n%s", out)
	}
}

// Review round 4 (Mythos), bug: under --upgrade a root run's own failure names no way out.
// Every failure --upgrade's apply words itself carries the fix "run --server-setup for this
// server" (applySetup's say), which is how an operator who upgraded learns that the server's
// setup is behind and what brings it up. Since round 3 a failure the root script said itself
// (scriptExit: a put refused or not written, a step that failed) is only counted (failRun),
// so nothing after the script's warning names --server-setup: the upgrade exits 0 on a
// warning with no fix and no outcome, the one failure of an --upgrade that says so little.
func TestUpgradeNamesServerSetupAfterARootRunsOwnFailure(t *testing.T) {
	t.Parallel()
	s, host := setupServer(t)
	if out, code := s.run(nil, "@devopsy@one:", "--server-setup", "--yes", "--root", s.root); code != 0 {
		t.Fatalf("(%d):\n%s", code, out)
	}
	// The log's flag lost, the one thing this --upgrade has to put back, and chattr refusing it.
	if err := os.Remove(filepath.Join(host, "append-only")); err != nil {
		t.Fatal(err)
	}
	s.fake("chattr", `#!/bin/sh
case $1 in +a) echo "chattr: Operation not permitted while setting flags on $2" >&2; exit 1 ;; esac
`)
	out, code := s.run(nil, remote.ServerSetupFlag, "apply", "--upgrade")
	if code != 0 || !strings.Contains(out, "devopsy: warning: devopsy could not make ") || !strings.Contains(out, "append-only") {
		t.Fatalf("the flag's failure not said as a warning (%d):\n%s", code, out)
	}
	if !strings.Contains(out, "--server-setup") {
		t.Errorf("a root run's own failure under --upgrade names no way out, where every failure its apply words itself says to run --server-setup:\n%s", out)
	}
}

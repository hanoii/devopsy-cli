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
	"github.com/hanoii/devopsy-cli/internal/setup"
)

// Review round 4 (Mythos), bug: the order of a root run's lines rests on a race. Round 3 says
// the run's changes as it prints them, "in order with its failures", but the changes reach
// devopsy through a pipe that a goroutine reads (lineWriter) while the failures go straight
// to devopsy's stderr, the run's own: a failure said after a change shows before it whenever
// that goroutine is not scheduled between the two writes.
// TestServerSetupSaysTheLogsLinesInTheRunsOrder fails so on Linux under load (5 of 480 runs,
// 24 at once, as the runner's user). Here the reader is held over that moment, which no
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

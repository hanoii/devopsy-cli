package main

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

// Review round 2 (opus2i), a bug: Ctrl-C while a --sync waits for the child's release lock is
// taken by devopsy, which says it and ends 130, as it was when the holder's was the sync's
// first wait. With the inherited variables' write now on every sync, its gated session is
// that wait, and nothing handles the signal there: devopsy dies of it without a word.
func TestSyncInterruptWhileItsInheritWriteWaits(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release"); code != 0 {
		t.Fatalf("dev's first release (%d):\n%s", code, out)
	}
	// The child's release lock held by another session until busy goes.
	busy := filepath.Join(t.TempDir(), "busy")
	write(t, busy, "", 0o644)
	s.fake("flock", "#!/bin/sh\necho \"flock $*\" >> \"$DOCKER_LOG\"\nif [ -e \"$FAKE_LOCK_BUSY\" ]; then\n  case \"$*\" in\n    '-n 9') exit 1 ;;\n    '-w 600 9') while [ -e \"$FAKE_LOCK_BUSY\" ]; do sleep 0.1; done ;;\n  esac\nfi\nexit 0\n")
	cmd := exec.Command(binary, "@dev", "--sync", "--yes")
	cmd.Dir = s.project
	cmd.Env = append(append([]string{}, s.env...), "FAKE_LOCK_BUSY="+busy)
	cmd.Stdin = strings.NewReader("")
	var errs bytes.Buffer
	cmd.Stdout, cmd.Stderr = &errs, &errs
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.WaitDelay = time.Second
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer os.Remove(busy)
	for start := time.Now(); !strings.Contains(errs.String(), "waiting for the release running on"); time.Sleep(50 * time.Millisecond) {
		if time.Since(start) > startWait {
			_ = cmd.Process.Kill()
			t.Fatalf("the sync never waited for dev's lock:\n%s", errs.String())
		}
	}
	_ = cmd.Process.Signal(syscall.SIGINT)
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		os.Remove(busy)
		<-done
	}
	if code := cmd.ProcessState.ExitCode(); code != 130 || !strings.Contains(errs.String(), "interrupted") {
		t.Errorf("Ctrl-C while the sync waits for dev's lock (exit %d, -1 is killed by the signal):\n%s", code, errs.String())
	}
}

// Review round 2 (opus2i), a bug: --sync into a child never released fails before anything is
// made on its server, as the holder's check of its current release did. The inherited
// variables' write, now on every sync and before the holder, takes the child's release lock
// with create (InheritWriteScript's releaseLock(false, true)) before it checks the current
// release, so it leaves the child's directory with its .lock behind, and says the failure
// twice (the server's "has no current release", then "could not write ... inherited
// variables (1)").
func TestSyncIntoAChildNeverReleasedMakesNothing(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	out, code := s.run(nil, "@dev", "--sync", "--yes")
	if code == 0 {
		t.Fatalf("--sync into dev, never released (%d):\n%s", code, out)
	}
	if _, err := os.Stat(filepath.Join(s.root, "shop", "dev")); err == nil {
		t.Errorf("--sync into dev, never released, made its directory on the server:\n%s", out)
	}
}

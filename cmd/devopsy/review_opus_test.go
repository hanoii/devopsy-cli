package main

import (
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/testfile"
)

// Review round 1 (fix/log-leftovers), bug: a take waits for its operator's beat (waitBeat) with
// the release and sync locks still held, though past its stopped pass they guard nothing (the
// services run again, the take's tars hold the snapshot lock alone): an operator that went
// silent there (a laptop asleep) keeps every release and every sync of the environment waiting
// for the watcher's quiet time, up to waitBeat's own bound when the watcher is gone. Before the
// branch the take dropped both right after its stopped pass. The real flock (Linux).
func TestReviewOpusTakeBeatWaitHoldsNoReleaseLock(t *testing.T) {
	t.Parallel()
	flock, err := exec.LookPath("flock")
	if err != nil {
		t.Skip("no flock")
	}
	s := newSyncSetup(t)
	s.releaseProd(nil)
	started := filepath.Join(t.TempDir(), "started")
	t.Cleanup(func() { write(t, started+".go", "", 0o644) })
	take, takeOut := s.start([]string{"FAKE_SLOW_TAR=" + started, "FAKE_REAL_FLOCK=" + flock}, nil, "@prod", "--snapshot")
	t.Cleanup(func() { _ = syscall.Kill(-take.Process.Pid, syscall.SIGKILL); _ = take.Wait() })
	waitFile(t, started, "the take's stopped pass", startWait, func() string { return takeOut.String() })
	// The operator frozen during the stopped pass: no beat, no answer, its pipe still open.
	if err := syscall.Kill(take.Process.Pid, syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	write(t, started+".go", "", 0o644)
	base := filepath.Join(s.root, "shop", "prod")
	for start := time.Now(); ; time.Sleep(50 * time.Millisecond) {
		if next, _ := filepath.Glob(filepath.Join(base, ".devopsy-watch.*.next")); len(next) > 0 {
			break
		}
		if time.Since(start) > startWait {
			t.Fatalf("the take never waited for its operator's beat:\n%s", readString(s.log))
		}
	}
	// Free within a few seconds: the fake tar's timer (testfile.Waits) holds what it inherited
	// for a second past its wait; the take would hold them for the watcher's quiet time.
	for _, lock := range []string{".lock", ".devopsy-sync.lock"} {
		for start := time.Now(); exec.Command(flock, "-n", filepath.Join(base, lock), "true").Run() != nil; time.Sleep(100 * time.Millisecond) {
			if time.Since(start) > 5*time.Second {
				t.Errorf("%s held while the take, past its stopped pass, waits for a silent operator", lock)
				break
			}
		}
	}
}

// Review round 1 (fix/log-leftovers), bug: remote.Call sets Live on a BeatMarker even when its
// answer's write failed, the pipe closed by a first Ctrl-C already: the server never got the
// byte, its watcher took the pipe's end for a session gone and cancelled the take, while the
// operator, having said the server cancels it, then says it goes on by itself (or went on). The
// same for an activation, a reload and a --no-code restore. Here the marker is held on its way
// to the operator (a round trip) while the Ctrl-C comes.
func TestReviewOpusCtrlCBeforeTheBeatReachedTheOperator(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	tmp := t.TempDir()
	hold := filepath.Join(tmp, "hold")
	t.Cleanup(func() { write(t, hold+".go", "", 0o644) })
	// The fake ssh, a watched session's stderr held at its BeatMarker line until hold.go exists.
	wrapper := filepath.Join(tmp, "holdssh")
	write(t, wrapper, `#!/bin/sh
`+testfile.Waits+`case "$*" in *DEVOPSY_INTERNAL_WATCH=1*) ;; *) exec "$REVIEW_REAL_SSH" "$@" ;; esac
fifo=$REVIEW_HOLD.fifo
mkfifo "$fifo"
exec 3<&0
"$REVIEW_REAL_SSH" "$@" <&3 2>"$fifo" &
pid=$!
exec 3<&-
while IFS= read -r l || [ -n "$l" ]; do
  case $l in *devopsy-internal-beat*) : >"$REVIEW_HOLD"; waitFor "$REVIEW_HOLD.go" 20 ;; esac
  printf '%s\n' "$l" >&2
done <"$fifo"
wait "$pid"
`, 0o755)
	take, takeOut := s.start([]string{"DEVOPSY_SSH_COMMAND=" + wrapper, "REVIEW_REAL_SSH=" + filepath.Join(filepath.Dir(s.log), "bin", "fakessh"), "REVIEW_HOLD=" + hold}, nil, "@prod", "--snapshot")
	t.Cleanup(func() { _ = syscall.Kill(-take.Process.Pid, syscall.SIGKILL); _ = take.Wait() })
	waitFile(t, hold, "the take's beat", startWait, func() string { return takeOut.String() })
	_ = take.Process.Signal(syscall.SIGINT)
	base := filepath.Join(s.root, "shop", "prod")
	for start := time.Now(); ; time.Sleep(50 * time.Millisecond) {
		fired, _ := filepath.Glob(filepath.Join(base, ".devopsy-watch.*.fired"))
		if len(fired) > 0 && strings.Contains(takeOut.String(), "the server cancels the snapshot") {
			break
		}
		if time.Since(start) > startWait {
			t.Fatalf("the Ctrl-C never cancelled the take:\n%s", takeOut)
		}
	}
	write(t, hold+".go", "", 0o644)
	_ = take.Wait()
	out := takeOut.String()
	m := snapshotID.FindStringSubmatch(out)
	if m == nil {
		t.Fatalf("the take named no snapshot:\n%s", out)
	}
	s.waitReleaseTars()
	landed := fileExists(filepath.Join(base, "snapshots", m[1]))
	if !landed && (strings.Contains(out, "goes on by itself") || strings.Contains(out, "and went on")) {
		t.Errorf("snapshot %s cancelled on the server, while its operator said it goes on:\n%s", m[1], out)
	}
}

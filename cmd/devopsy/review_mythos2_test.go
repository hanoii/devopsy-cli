package main

import (
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/remote"
)

// markUnwritten is the environment of a run whose failed mark cannot be written, as on a disk
// with no free inode, and whose run step fails once.
func markUnwritten(t *testing.T, s *syncSetup) []string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "bin")
	write(t, filepath.Join(bin, "touch"), "#!/bin/sh\ncase \"$*\" in *"+remote.FailedFile+"*) echo \"touch: cannot touch '$1': No space left on device\" >&2; exit 1 ;; esac\nexec /usr/bin/touch \"$@\"\n", 0o755)
	env := []string{"FAKE_FAIL_ONCE=" + filepath.Join(t.TempDir(), "failed-once")}
	for _, kv := range s.env {
		if p, ok := strings.CutPrefix(kv, "PATH="); ok {
			env = append(env, "PATH="+bin+":"+p)
		}
	}
	return env
}

// Bug (review round 2, of the fix for a failed run step whose mark cannot be written,
// activation.failure): the release is left as one cut off past its switch so that it is never
// brought back unmarked, where "a rollback could pick it", but nothing ever marks it failed. What
// finishes the cut (the release again, as --status offers) leaves it a release that went live and
// stayed: the next rollback goes to it, the release whose run step failed, and keep counts it.
// The fix says the error and leaves the cause: the mark is never written, by this activation or
// by whatever takes the lock next.
func TestReleaseLeftUnmarkedIsNoRollbacksTarget(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	// A rollback's steps are its release's: every release here has one.
	conf := filepath.Join(s.dot, "config.yaml")
	write(t, conf, strings.Replace(readString(conf), "  release: deploy\n", "  release: deploy\n  rollback: deploy\n", 1), 0o644)
	s.releaseProd(nil)
	good := s.current("prod")
	out, code := s.run(markUnwritten(t, s), "@prod", "--release")
	failed := s.current("prod")
	base := filepath.Join(s.root, "shop", "prod")
	if code == 0 || failed == good || !fileExists(filepath.Join(base, remote.ActivatingFile)) || fileExists(filepath.Join(base, failed, remote.FailedFile)) {
		t.Fatalf("a release whose run step failed and whose failed mark is not written (%d), current %s (was %s):\n%s", code, failed, good, out)
	}
	// What --status offers for the cut: the release again, the disk writable again.
	if out, code := s.run(nil, "@prod", "--release"); code != 0 || s.current("prod") == failed {
		t.Fatalf("the release over the cut one (%d):\n%s", code, out)
	}
	out, code = s.run(nil, "@prod", "--rollback", "--yes")
	if now := s.current("prod"); now == failed {
		t.Errorf("a rollback (%d) went to %s, the release whose run step failed and that could not be marked failed, want %s, the last that went live and stayed:\n%s", code, failed, good, out)
	}
}

// Bug (review round 2, of the take's release and sync locks let go before it waits for its
// beat): from there to its tars a take still needs the release it was taken in (its snapshot
// log, which followOutput makes and follows by name; the shell's own directory, where its tar
// step starts, is that release's too), and nothing holds it. An
// operator silent for less than the quiet time (a laptop asleep a few seconds, a network stall)
// while a release goes through and prunes that release (keep: 1) answers its beat to a take that
// then ends with the shell's own words ("cannot create .../devopsy-log-snapshot: Directory
// nonexistent"), exit 2, no error of devopsy's, its snapshot not taken until the next take
// finishes it. With the locks held to the beat's answer the release waited, and with them let go
// right before followOutput, as before the beat, no release fits in between. The real flock
// (Linux).
func TestTakeWaitingForItsBeatKeepsItsRelease(t *testing.T) {
	t.Parallel()
	flock, err := exec.LookPath("flock")
	if err != nil {
		t.Skip("no flock")
	}
	s := newSyncSetup(t)
	s.envConfig("prod", "{releases: {keep: 1}}")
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
	// A release meanwhile, which prunes the release the take was taken in. Waited for well
	// under the watcher's quiet time: one that waits for the take's locks goes on after it.
	release, releaseOut := s.start([]string{"FAKE_REAL_FLOCK=" + flock}, nil, "@prod", "--release")
	released := make(chan struct{})
	go func() { _ = release.Wait(); close(released) }()
	select {
	case <-released:
	case <-time.After(15 * time.Second):
	}
	// The operator back: its next beat reaches the watcher, and the take goes on.
	if err := syscall.Kill(take.Process.Pid, syscall.SIGCONT); err != nil {
		t.Fatal(err)
	}
	_ = take.Wait()
	<-released
	s.waitReleaseTars()
	out := takeOut.String()
	m := snapshotID.FindStringSubmatch(out)
	if m == nil {
		t.Fatalf("the take named no snapshot:\n%s", out)
	}
	if code := take.ProcessState.ExitCode(); code != 0 || !fileExists(filepath.Join(base, "snapshots", m[1])) {
		t.Errorf("a take whose operator answered its beat ended %d, snapshot %s in place: %v, after a release pruned its release while it waited:\n%s\nthe release:\n%s",
			code, m[1], fileExists(filepath.Join(base, "snapshots", m[1])), out, releaseOut)
	}
}

// Bug (review round 2, of the same fix): a full restore whose run step failed takes down what the
// step started before anything else, "never left running on the restored data" (restoreDown in
// activation.failure), its restore mark kept, under which --status says nothing runs. The branch
// for a failed mark that cannot be written leaves before it, though Docker answers there (unlike
// the branch it copies, where Docker does not): what the failed step started keeps running on the
// restored data, under a mark that says nothing does.
func TestRestoreLeftUnmarkedTakesDownWhatItsRunStepStarted(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	out, code := s.run(nil, "@prod", "--snapshot")
	m := snapshotID.FindStringSubmatch(out)
	if code != 0 || m == nil {
		t.Fatalf("the take (%d):\n%s", code, out)
	}
	s.waitReleaseTars()
	s.logs()
	out, code = s.run(markUnwritten(t, s), "@prod", "--snapshots", "restore", m[1], "--yes")
	docker, _ := s.logs()
	if code == 0 || !fileExists(filepath.Join(s.root, "shop", "prod", remote.ActivatingFile)) {
		t.Fatalf("a restore whose run step failed and whose failed mark is not written (%d):\n%s", code, out)
	}
	// The down a restore's failed run step is followed by where its mark is written.
	if !strings.Contains(docker, " down --remove-orphans") {
		t.Errorf("a restore whose run step failed (%d) left what the step started running on the restored data, no down among its docker calls:\n%s", code, out)
	}
}

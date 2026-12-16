package main

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/remote"
)

// failedMarkUnwritten is PATH with a touch first that fails on a release's failed mark, as on a
// disk with no free inode, for s's runs.
func failedMarkUnwritten(t *testing.T, s *syncSetup) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "bin")
	write(t, filepath.Join(bin, "touch"), "#!/bin/sh\ncase \"$*\" in *"+remote.FailedFile+"*) echo \"touch: cannot touch '$1': No space left on device\" >&2; exit 1 ;; esac\nexec /usr/bin/touch \"$@\"\n", 0o755)
	for _, kv := range s.env {
		if p, ok := strings.CutPrefix(kv, "PATH="); ok {
			return "PATH=" + bin + ":" + p
		}
	}
	t.Fatal("no PATH in the setup's environment")
	return ""
}

// Review round 2, bug: a take cancelled at its beat (its operator never heard its stopped pass
// end, told the snapshot may not be taken) leaves its <id>.tmp complete, and the next holder of
// the snapshot lock finishes it (snapshotLeftovers: "finishing snapshot <id>, cut off before its
// rename"). The operator who takes it again, as the words lead to, gets both snapshots, the
// cancelled one counting toward keep and pruning an older one: the take is cancelled only until
// the next take.
func TestReviewOpus2CancelledTakeNotFinishedByTheNext(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	out, code := s.run([]string{"FAKE_SSH_CUT_AT=the services stopped"}, "@prod", "--snapshot")
	m := snapshotID.FindStringSubmatch(out)
	if code != sshLost || m == nil || !strings.Contains(out, "before the stopped pass ended") {
		t.Fatalf("a take lost during its stopped pass (%d):\n%s", code, out)
	}
	s.waitReleaseTars()
	// Taken again, as its operator was told it may not be taken.
	again, code := s.run(nil, "@prod", "--snapshot")
	if code != 0 {
		t.Fatalf("the take again (%d):\n%s", code, again)
	}
	if fileExists(filepath.Join(s.root, "shop", "prod", "snapshots", m[1])) {
		t.Errorf("snapshot %s, cancelled at its beat, landed with the next take:\n%s\nthen:\n%s", m[1], out, again)
	}
}

// Review round 2, bug: a full restore whose run step fails and whose release cannot be marked
// failed (no free inode) is left cut off past its switch (activation.failure), skipping
// restoreDown: what the failed run step started stays running on the restored data under the
// restore's mark, which the rule for a failed restore's run step forbids (firstDown; Docker
// answers here, unlike the branch where it does not).
func TestReviewOpus2RestoreMarkUnwrittenTakesItsRunStepDown(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	write(t, filepath.Join(s.dot, "commands", "deploy"), "#!/bin/sh\necho \"deploy in $COMPOSE_PROJECT_NAME\"\n[ -z \"${FAKE_UP_THEN_FAIL:-}\" ] || { devopsy up -d --wait app db; exit 3; }\n", 0o755)
	s.releaseProd(nil)
	out, code := s.run(nil, "@prod", "--snapshot")
	m := snapshotID.FindStringSubmatch(out)
	if code != 0 || m == nil {
		t.Fatalf("take (%d):\n%s", code, out)
	}
	path := failedMarkUnwritten(t, s)
	s.logs()
	out, code = s.run([]string{path, "FAKE_UP_THEN_FAIL=1"}, "@prod", "--snapshots", "restore", m[1], "--yes")
	if code == 0 || !strings.Contains(out, "could not be marked failed") {
		t.Fatalf("a restore whose run step fails, its mark unwritten (%d):\n%s", code, out)
	}
	stopped := append(strings.Fields(readString(s.log+".stopped.shop-prod")), strings.Fields(readString(s.log+".down.shop-prod"))...)
	if !slices.Contains(stopped, "db") || !slices.Contains(stopped, "app") {
		t.Errorf("the failed run step's services left running on the restored data, under its mark (stopped: %v):\n%s", stopped, out)
	}
}

// Review round 2, bug: a release whose run step failed and whose failed mark could not be written
// is left cut off past its switch, so that a rollback cannot pick it (activation.failure's
// comment); but the fix --status offers for a cut release, releasing it again, leaves it unmarked
// below the new one, and the next --rollback goes back to the release whose run step failed. The
// fact that it failed is in no file.
func TestReviewOpus2UnmarkedFailedReleaseNeverRolledBackTo(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.envConfig("prod", "{rollback: deploy}")
	s.releaseProd(nil)
	out, code := s.run([]string{failedMarkUnwritten(t, s), "FAKE_FAIL_ONCE=" + filepath.Join(t.TempDir(), "failed-once")}, "@prod", "--release")
	if code == 0 || !strings.Contains(out, "could not be marked failed") {
		t.Fatalf("a release whose run step fails, its mark unwritten (%d):\n%s", code, out)
	}
	failed := s.current("prod")
	status, _ := s.run(nil, "@prod", "--status")
	if !strings.Contains(status, "--release") {
		t.Fatalf("--status offers no release again for the cut release:\n%s", status)
	}
	// The fix --status offers, once the disk has inodes again.
	s.releaseProd(nil)
	out, code = s.run(nil, "@prod", "--rollback", "--yes")
	if s.current("prod") == failed {
		t.Errorf("rolled back (%d) to %s, the release whose run step failed:\n%s", code, failed, out)
	}
}

// Review round 2, bug: a release whose beat's byte went out but never reached the server (the
// connection lost on its way) is cancelled there, nothing live changed, while its operator says
// it was at or past its switch: the gap the take's words were hedged for (lostAfter, pointing to
// --snapshots), left in the release's words (releaseWords) and the restore's (restoreWords), the
// same pattern fixed in one place. The ssh here stops relaying the session's stdin before it
// passes the beat's marker on, then hears nothing more, and ends 255 with the script. Its relay
// is killed by SIGKILL: devopsy runs its ssh with TERM ignored, which cat keeps.
func TestReviewOpus2ReleaseLostAtItsBeatSaysWhatIsKnown(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	before := s.current("prod")
	tmp := t.TempDir()
	wrapper := filepath.Join(tmp, "cutssh")
	write(t, wrapper, `#!/bin/sh
case "$*" in *DEVOPSY_INTERNAL_WATCH=1*) ;; *) exec "$REVIEW_REAL_SSH" "$@" ;; esac
err=$REVIEW_DIR/err.$$ in=$REVIEW_DIR/in.$$
mkfifo "$err" "$in"
"$REVIEW_REAL_SSH" "$@" <"$in" 2>"$err" &
pid=$!
exec 3<&0 4>"$in"
cat <&3 >&4 &
relay=$!
exec 3<&-
cut=
while IFS= read -r l || [ -n "$l" ]; do
  [ -z "$cut" ] || continue
  case $l in *`+remote.BeatMarker+`*) kill -9 $relay 2>/dev/null; cut=1 ;; esac
  printf '%s\n' "$l" >&2
done <"$err"
wait "$pid"
kill -9 $relay 2>/dev/null
echo "Read from remote host one: Operation timed out" >&2
exit 255
`, 0o755)
	out, code := s.run([]string{remote.HeartbeatEveryEnv + "=1", "DEVOPSY_SSH_COMMAND=" + wrapper, "REVIEW_REAL_SSH=" + filepath.Join(filepath.Dir(s.log), "bin", "fakessh"), "REVIEW_DIR=" + tmp}, "@prod", "--release")
	if code != sshLost || !strings.Contains(out, "images fetched") {
		t.Fatalf("a release lost at its beat (%d):\n%s", code, out)
	}
	s.waitReleaseTars()
	if s.current("prod") == before && strings.Contains(out, "at or past its switch") {
		t.Errorf("the release was cancelled there (current still %s), its operator saying it was at or past its switch:\n%s", before, out)
	}
}

// Review round 2, bug: a take cancelled at its beat's own bound, its session alive (its watcher
// killed outright), exits 130 (snapshot.go's waitBeat gone), devopsy's code for an interrupt,
// though nothing was interrupted, where a reload's, a --no-code restore's and a sync holder's
// same branch exit 1: the same pattern with two exits. 20 s, waitBeat's bound.
func TestReviewOpus2TakeCancelledAtItsBeatsBoundExits1(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "linux" {
		t.Skip("the watcher is found through /proc")
	}
	s := newSyncSetup(t)
	s.releaseProd(nil)
	started := filepath.Join(t.TempDir(), "started")
	t.Cleanup(func() { write(t, started+".go", "", 0o644) })
	take, out := s.start([]string{remote.HeartbeatEveryEnv + "=1", "FAKE_SLOW_TAR=" + started}, nil, "@prod", "--snapshot")
	waitFile(t, started, "the take's stopped pass", startWait, func() string { return out.String() + readString(s.log) })
	armed := filepath.Join(s.root, "shop", "prod", ".devopsy-watch.")
	killed := 0
	procs, _ := filepath.Glob("/proc/[0-9]*/cmdline")
	for _, f := range procs {
		line, _ := os.ReadFile(f)
		if bytes.Contains(line, []byte(remote.WatchSessionFlag+"\x00")) && bytes.Contains(line, []byte("\x00"+armed)) {
			if pid, err := strconv.Atoi(filepath.Base(filepath.Dir(f))); err == nil && syscall.Kill(pid, syscall.SIGKILL) == nil {
				killed++
			}
		}
	}
	if killed != 1 {
		_ = take.Process.Kill()
		t.Fatalf("%d watchers of the take found and killed, want 1:\n%s", killed, out)
	}
	write(t, started+".go", "", 0o644)
	done := make(chan struct{})
	go func() { _ = take.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(startWait):
		_ = take.Process.Kill()
		<-done
		t.Fatalf("the take never ended:\n%s", out)
	}
	if code := take.ProcessState.ExitCode(); code == 130 {
		t.Errorf("a take cancelled by its beat's own bound, never interrupted, exits 130:\n%s", out)
	}
}

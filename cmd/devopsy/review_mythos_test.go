package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/remote"
)

// Review round 1 (fix/log-leftovers), bug: the failed mark has a second write, past the switch
// (activation.failure, `touch "$rel/devopsy-failed"` once the run step failed), still under set
// -e, the pattern not_live's fix took out of one site only. Where the mark cannot be written (a
// disk with no free inode, which is also what fails a run step) the shell ends there with
// touch's words, the release's last: no error of devopsy's, the operator never told that the
// release whose run step failed is left current, cut off past its switch, the release before
// not brought back. Whatever the way out (the release before brought back, or the release left
// as one cut off, said, as where Docker does not answer), devopsy says the error; a mark only
// skipped (`|| true`) would leave a failed release live to a later rollback. Here the run step
// fails once, so a restart of the release before would go through.
func TestReviewMythosRunFailedWithoutItsMark(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	bin := filepath.Join(t.TempDir(), "bin")
	write(t, filepath.Join(bin, "touch"), "#!/bin/sh\ncase \"$*\" in *"+remote.FailedFile+"*) echo \"touch: cannot touch '$1': No space left on device\" >&2; exit 1 ;; esac\nexec /usr/bin/touch \"$@\"\n", 0o755)
	var path string
	for _, kv := range s.env {
		if p, ok := strings.CutPrefix(kv, "PATH="); ok {
			path = p
		}
	}
	out, code := s.run([]string{"PATH=" + bin + ":" + path, "FAKE_FAIL_ONCE=" + filepath.Join(t.TempDir(), "failed-once")}, "@prod", "--release")
	if code == 0 || strings.Count(out, "devopsy: error: ") != 1 {
		t.Errorf("a release whose run step failed, its mark not written (%d), current %s: no error of devopsy's, the shell's words its last:\n%s", code, s.current("prod"), out)
	}
}

// Review round 1 (fix/log-leftovers), bug: sectionLine tells a log's unended last line by a
// command substitution of its last byte (`[ -z "$(tail -c 1 <log>)" ]`), which a shell empties
// for a NUL as for a newline (dash and bash drop NUL bytes there). A part cut on a NUL (a step
// printing binary killed mid-write, a file's tail a crash left zeroed) still holds the next
// part's section line on its tail, so --log merges the two, the bug sectionLine is for. Counting
// the newline itself (`tail -c 1 <log> | wc -l`) reads the byte without a shell's rules.
func TestReviewMythosLogPartAfterALineCutOnANul(t *testing.T) {
	t.Parallel()
	if exec.Command("/bin/sh", "-c", "PATH=/usr/bin:/bin tail --version").Run() != nil {
		t.Skip("no GNU tail: followOutput writes no log")
	}
	s := newSyncSetup(t)
	s.releaseProd(nil)
	log := filepath.Join(s.root, "shop", "prod", s.current("prod"), remote.SnapshotLogFile)
	take := func() string {
		t.Helper()
		out, code := s.run(nil, "@prod", "--snapshot")
		m := snapshotID.FindStringSubmatch(out)
		if code != 0 || m == nil {
			t.Fatalf("take (%d):\n%s", code, out)
		}
		return m[1]
	}
	take()
	f, err := os.OpenFile(log, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("a line cut on a NUL\x00"); err != nil {
		t.Fatal(err)
	}
	f.Close()
	id := take()
	for _, p := range logPartsOf([]byte(readString(log)), nil, "") {
		if p.tag == "snapshot."+id {
			return
		}
	}
	t.Errorf("the take's part, after a line cut on a NUL, has no section line of its own:\n%q", readString(log))
}

// Review round 1 (fix/log-leftovers), bug: a take's way out of its beat (waitBeat's gone, `{
// act_result cancelled; exit 130; }`) says nothing, where a reload's and a --no-code restore's
// say an error. Before the branch only a session its watcher took for gone got there, so nobody
// read it; through waitBeat a take whose watcher was killed outright (the OOM killer) gets
// there too, by its own bound, its session alive and its operator having answered the beat: the
// take, which finished before the branch (a plain rename disarmed it), is cancelled past its
// stopped pass with no word, the operator's devopsy exiting 130 as if interrupted. The wait is
// waitBeat's bound, 20 s here, by design (TestWaitBeatWithoutWatcher).
func TestReviewMythosTakeCancelledByItsOwnBoundSaysSo(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "linux" {
		t.Skip("the watcher is found through /proc")
	}
	s := newSyncSetup(t)
	s.releaseProd(nil)
	started := filepath.Join(t.TempDir(), "started")
	t.Cleanup(func() { write(t, started+".go", "", 0o644) })
	// Held in its stopped pass (no mirror: its tars are written while stopped).
	take, out := s.start([]string{remote.HeartbeatEveryEnv + "=1", "FAKE_SLOW_TAR=" + started}, nil, "@prod", "--snapshot")
	waitFile(t, started, "the take's stopped pass", startWait, func() string { return out.String() + readString(s.log) })
	// Its watcher, killed outright.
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
	if code := take.ProcessState.ExitCode(); code != 0 && !strings.Contains(out.String(), "devopsy: error: ") {
		t.Errorf("a take cancelled by its beat's own bound, its session alive, ended %d with no error said:\n%s", code, out)
	}
}

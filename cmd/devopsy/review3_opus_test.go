package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/remote"
)

// Bug (review round 3): a push interrupted on its own server (a signal to the push there, the
// operator untouched) before anything was copied ends the push cancelled and its sync refused.
// exitRefusing gives one exit, remote.PushRefusedExit, to a push that ends refused and to one
// that ends cancelled, so the operator answers the holder remote.PushRefused for both, and the
// holder ends refused. docs/activity.md says of a sync: "Interrupted before anything was
// copied, both end cancelled."
func TestReview3PushInterruptedOnItsServerEndsBothCancelled(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "linux" {
		t.Skip("finds the push by its command line in /proc")
	}
	s, host := activitySetup(t)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("dev (%d):\n%s", code, out)
	}
	s.logs()
	dir := t.TempDir()
	wait, pidFile := filepath.Join(dir, "check"), filepath.Join(dir, "push")
	// The parent's reflink check names the devopsy that runs it: the push.
	write(t, s.log+".shop-prod", `case "$*" in "run "*"-reflink "*) echo "$PPID" >`+pidFile+` ;; esac`+"\n", 0o644)
	before := len(activityLines(t, host))
	outFile, err := os.CreateTemp(t.TempDir(), "out")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(binary, "@dev", "--sync", "--yes")
	cmd.Dir, cmd.Stdin, cmd.Stdout, cmd.Stderr = s.project, strings.NewReader(""), outFile, outFile
	cmd.Env = append(append([]string{}, s.env...), "FAKE_REFLINK=1", "FAKE_RUN_WAIT="+wait, "FAKE_RUN_WAIT_ON=-reflink ")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	defer func() {
		write(t, wait+".go", "", 0o644)
		select {
		case <-done:
		case <-time.After(startWait):
			_ = cmd.Process.Kill()
			<-done
		}
	}()
	waitFile(t, wait, "the push's reflink check", startWait, func() string { return readString(outFile.Name()) })
	pid, _ := strconv.Atoi(strings.TrimSpace(readString(pidFile)))
	cmdline, _ := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/cmdline")
	if pid <= 1 || !strings.Contains(string(cmdline), "--sync-push") {
		t.Fatalf("the reflink check's parent is no push (%d %q): the case is not staged\n%s", pid, cmdline, readString(outFile.Name()))
	}
	// A signal to the push alone, as one on the parent's server would send it.
	if err := syscall.Kill(pid, syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(startWait):
		t.Fatalf("the sync never ended:\n%s", readString(outFile.Name()))
	}
	ls := activityLines(t, host)[before:]
	got := strings.Join(opsSummary(t, ls, 0), "\n")
	push, sync := syncEnd(ls, activity.KindPush, "shop/prod"), syncEnd(ls, activity.KindSync, "shop/dev")
	switch {
	case push == nil || push.Result != activity.ResultCancelled:
		t.Fatalf("the push did not end cancelled: the case is not staged\n%s\n%s", got, readString(outFile.Name()))
	case sync == nil || sync.Result != activity.ResultCancelled:
		t.Errorf("a push interrupted on its server before anything was copied: its sync does not end cancelled as the push does\n%s\n%s", got, readString(outFile.Name()))
	}
}

// Bug (review round 3): the parent's start gate refusing a push (a bind source leading out of
// its entry through a link, the parent's set running) is no refusal: checkStartBinds' error is
// not marked a refusal where it is made (report.Refused), so the push ends failed in its stop
// exiting 1, the operator answers abort with an error of its own, and the holder ends failed
// with another: three errors for one refusal, as before round 2's fix, whose commit names the
// start gate among the refusals past the checks it made end refused.
func TestReview3PushRefusedByTheParentsStartGateEndsRefused(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	write(t, s.log+".shop-prod", "FAKE_APP_MOUNT2=/storage/public\n", 0o644)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("dev (%d):\n%s", code, out)
	}
	if err := os.Symlink("/", filepath.Join(s.mnt("prod"), "storage", "public")); err != nil {
		t.Fatal(err)
	}
	s.logs()
	before := len(activityLines(t, host))
	out, _ := s.run(nil, "@dev", "--sync", "--yes")
	docker, _ := s.logs()
	if !strings.Contains(out, "nothing started") || strings.Contains(readString(s.log+".stopped.shop-prod"), "db") {
		t.Fatalf("the parent's start gate did not refuse before its stop: the case is not staged\n%s\n%s", out, docker)
	}
	got := strings.Join(opsSummary(t, activityLines(t, host)[before:], 0), "\n")
	if want := "sync start | push start | push end refused exit=" + strconv.Itoa(remote.PushRefusedExit) + " | sync end refused exit=1"; got != want || strings.Count(out, "devopsy: error: ") != 1 {
		t.Errorf("a sync refused by the parent's start gate, %d errors:\n%s\nwant:\n%s\n%s", strings.Count(out, "devopsy: error: "), got, want, out)
	}
}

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

// Review round 4 (Opus). Bug: a restore that completes removes the record whole, never through
// syncRecord.save, so what it did not start goes with it. 5a02bd1 moved every removal to save
// (Decided 39: "a completed restore's whole removal included"), but restoreServices' own end still
// writes the make lines alone or removes the file, dropping a killed take's snapshot lines (and
// writer lines, another sync's own lines). Here a take killed in its stopped pass left db down
// and its line; the import's settle fails to start db, once (a snapshot line that fails to start
// fails the settle, which ImportScript's settleSync goes on past, || true); the import of app then
// completes, and its restore removes the record: db stays down, --status names nothing, and no
// settle ever starts it. The same end follows a sync's finish abort with its labels read after a
// prepare whose settle failed so.
func TestReview4CompletedRestoreKeepsWhatItDidNotStart(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	base := filepath.Join(s.root, "shop", "prod")
	write(t, filepath.Join(base, remote.SyncStateFile), "snapshot 20261201000000 db\n", 0o644)
	write(t, s.log+".stopped.shop-prod", "db\n", 0o644)
	// db's first start fails (the fake's FAIL_START, for that call alone): the settle's.
	write(t, s.log+".shop-prod", "case \"$*\" in *\" start db\") [ -e \"$DOCKER_LOG.db-failed\" ] || { : >\"$DOCKER_LOG.db-failed\"; FAIL_START=shop-prod; } ;; esac\n", 0o644)
	_, errs, code := s.runIO(nil, tarOf(t, map[string]string{"storage/new.txt": "new\n"}), "@prod", "--import", "app", "--yes")
	if code != 0 || !fileExists(s.log+".db-failed") || !strings.Contains(readString(s.log+".stopped.shop-prod"), "db\n") {
		t.Fatalf("the import did not complete past a settle that failed to start db (%d): the case is not staged\n%s", code, errs)
	}
	if rec := readString(filepath.Join(base, remote.SyncStateFile)); !strings.Contains(rec, "snapshot 20261201000000 db\n") {
		t.Errorf("the import's completed restore removed the killed take's line, db still down: no settle starts it and --status names nothing (record %q)\n%s", rec, errs)
	}
}

// Review round 4 (Opus). Bug: a push signalled on its own server past its first change as it
// counts it, with nothing written into the child, ends failed while its sync ends cancelled: two
// ends of one sync disagree. 2f97045 has the operator answer a push's 130 SyncCancel, which the
// holder reads as a cancel where nothing was written, but the push counts its first change before
// the child's claim (op.changed, set before every stream's import and the first receive session
// across servers), so it exits 130 as failed, never cancelled. Decided 41 says such a push ends
// both sides cancelled; before 2f97045 the operator answered abort and both ended failed. Here db
// is a stream and nothing is rsynced: the child's import waits in its up, before its claim, when
// the push gets SIGTERM.
func TestReview4PushSignalledBeforeTheChildsClaimEndsAsItsSync(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "linux" {
		t.Skip("finds the push by its process tree in /proc")
	}
	s, host := activitySetup(t)
	caps := filepath.Join(s.dot, "capabilities", "data")
	write(t, filepath.Join(caps, "export"), "#!/bin/sh\necho dump of $1\n", 0o755)
	write(t, filepath.Join(caps, "import"), "#!/bin/sh\ncat >/dev/null\n", 0o755)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("dev (%d):\n%s", code, out)
	}
	s.logs()
	up := filepath.Join(t.TempDir(), "up")
	write(t, s.log+".shop-prod", "FAKE_APP=keep\nFAKE_DB=stream\n", 0o644)
	write(t, s.log+".shop-dev", "FAKE_APP=keep\nFAKE_DB=stream\nFAKE_UP_WAIT="+up+"\n", 0o644)
	before := len(activityLines(t, host))
	outFile, err := os.CreateTemp(t.TempDir(), "out")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(binary, "@dev", "--sync", "--yes")
	cmd.Dir, cmd.Stdin, cmd.Stdout, cmd.Stderr = s.project, strings.NewReader(""), outFile, outFile
	cmd.Env = append([]string{}, s.env...)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	defer func() {
		write(t, up+".go", "", 0o644)
		select {
		case <-done:
		case <-time.After(startWait):
			_ = cmd.Process.Kill()
			<-done
		}
	}()
	waitFile(t, up, "the child's import's up", startWait, func() string { return readString(outFile.Name()) })
	// The push is an ancestor of the import's devopsy, which ran the up.
	push := 0
	pid, _ := strconv.Atoi(strings.TrimSpace(readString(up)))
	for p := pid; p > 1 && push == 0; {
		if cmdline, _ := os.ReadFile("/proc/" + strconv.Itoa(p) + "/cmdline"); strings.Contains(string(cmdline), "--sync-push") {
			push = p
		}
		stat := readString("/proc/" + strconv.Itoa(p) + "/stat")
		f := strings.Fields(stat[strings.LastIndexByte(stat, ')')+1:])
		if len(f) < 2 {
			break
		}
		p, _ = strconv.Atoi(f[1])
	}
	if push == 0 {
		t.Fatalf("no push above the import's up (%d): the case is not staged\n%s", pid, readString(outFile.Name()))
	}
	if err := syscall.Kill(push, syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	write(t, up+".go", "", 0o644)
	select {
	case <-done:
	case <-time.After(startWait):
		t.Fatalf("the sync never ended:\n%s", readString(outFile.Name()))
	}
	ls := activityLines(t, host)[before:]
	got := strings.Join(opsSummary(t, ls, 0), "\n")
	pe, se := syncEnd(ls, activity.KindPush, "shop/prod"), syncEnd(ls, activity.KindSync, "shop/dev")
	switch {
	case pe == nil || se == nil || fileExists(filepath.Join(s.root, "shop", "dev", remote.SyncIncompleteFile)):
		t.Fatalf("the sync did not end with nothing written: the case is not staged\n%s\n%s", got, readString(outFile.Name()))
	case pe.Result != se.Result:
		t.Errorf("a push signalled before the child's claim ends %s, its sync %s: one sync, two outcomes\n%s\n%s", pe.Result, se.Result, got, readString(outFile.Name()))
	}
}

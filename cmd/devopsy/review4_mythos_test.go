package main

import (
	"bytes"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/remote"
)

// An import killed outright once it stopped its services, before its first write, is ended cut
// by its own script with what it stopped down: the stop lines it wrote name its own record (its
// stopper, as the process wrote it, never staged), which is what the sweep gives it.
func TestReview4MythosAnImportKilledPastItsStopOwnsItsStops(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	s.releaseProd(nil)
	data := tarOf(t, map[string]string{"db/ibdata": "rows\n"})
	held := filepath.Join(t.TempDir(), "stopped")
	before := len(activityLines(t, host))
	cmd, out := s.start([]string{"FAKE_STOPPED_WAIT=" + held}, data, "@prod", "--import", "db", "--yes")
	waitFile(t, held, "the import's stop of its services", startWait, out.String)
	pid, err := strconv.Atoi(strings.TrimSpace(readString(held)))
	if err != nil {
		t.Fatalf("the import's pid: %v", err)
	}
	base := filepath.Join(s.root, "shop", "prod")
	rec := readString(filepath.Join(base, remote.SyncStateFile))
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	write(t, held+".go", "", 0o644)
	_ = cmd.Wait()
	if !strings.Contains(rec, " "+activity.RecordID(activity.KindImport, pid)+"\n") {
		t.Errorf("the import (pid %d) recorded its stops as %q: none names its own record", pid, rec)
	}
	end := syncEnd(activityLines(t, host)[before:], activity.KindImport, "shop/prod")
	if end == nil || end.Result != activity.ResultCut || end.At != activity.AtStopped {
		t.Errorf("an import killed once it stopped its services, before its first write, ends %+v; want cut at %q\n%s", end, activity.AtStopped, out.String())
	}
	if left := fakeDown(s, "shop-prod"); len(left) > 0 || readMark(base) != nil {
		t.Errorf("its script left %v down and the mark %+v: it wrote nothing\n%s", left, readMark(base), out.String())
	}
}

// Review 4 bug: an import that brought its service up for itself (a custom stream that was down
// before), ended before its first write (its session gone), and whose stop of that service then
// fails, ends cancelled: before() reads what bringBack left down but drops its exit, so the
// failure of down() is said and then forgotten. Past the write the same failure ends the import
// failed in its start (complete); before it, the end says nothing changed while the service the
// import started may still run.
func TestReview4MythosAnImportCancelledWhoseOwnUpStaysUpIsNoCancel(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	caps := filepath.Join(s.dot, "capabilities", "data")
	write(t, filepath.Join(caps, "export"), "#!/bin/sh\necho \"dump of $1\"\n", 0o755)
	write(t, filepath.Join(caps, "import"), "#!/bin/sh\ncat >/dev/null\n", 0o755)
	s.releaseProd(nil)
	s.labels("FAKE_DB=stream")
	// Both down before it: nothing for its stop set to stop, and db its own to bring up and
	// stop again.
	write(t, s.log+".stopped.shop-prod", "app\ndb\n", 0o644)
	prod := filepath.Join(s.root, "shop", "prod", "current")
	before := len(activityLines(t, host))
	// Its session ends before the go to write: no byte after its end line.
	cmd := exec.Command(binary, "--import", "db", "--yes")
	cmd.Dir, cmd.Stdin = prod, bytes.NewReader([]byte("dump of db\nEND"))
	cmd.Env = append(append([]string{}, s.env...), "PWD="+prod, "COMPOSE_PROJECT_NAME=shop-prod", remote.ImportEndEnv+"=END", "FAIL_STOP=shop-prod")
	out, _ := cmd.CombinedOutput()
	d, _ := s.logs()
	if !strings.Contains(d, " up -d --wait --no-deps db") || !strings.Contains(d, " stop db") {
		t.Fatalf("the import neither brought db up nor stopped it again: the case is not staged\n%s\n%s", out, d)
	}
	end := syncEnd(activityLines(t, host)[before:], activity.KindImport, "shop/prod")
	if end == nil {
		t.Fatalf("no end of the import:\n%s", out)
	}
	if end.Result == activity.ResultCancelled {
		t.Errorf("an import whose stop of the service it brought up failed ends %s (%q): what it started may still run\n%s", end.Result, end.Msg, out)
	}
}

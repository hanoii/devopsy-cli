package main

import (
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

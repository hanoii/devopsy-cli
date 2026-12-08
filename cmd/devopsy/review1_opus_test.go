package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/remote"
)

// Review 1 (Opus), a bug: a take with neither a mirror nor reflinks (the plain take, every
// server's on ext4) renames its snapshot into place inside its stopped pass, past that pass's
// point of no return (snapshotStopped ignores signals once its tars are written). Its watcher
// taking the session for gone from there to the script's disarm writes the cancelled end, and the
// script then exits 130 before its tar step (decided 14): the log says cancelled while the
// snapshot is in place, said taken, and its pruning never ran. Decided 14 counts on a .tmp left
// for the next take, which a mirror take leaves and the plain take does not.
//
// Here the test is the watcher, as TestActivityOfTakesCancelled's: it takes the armed file and
// writes the cancelled end while the stopped pass's stop is held, and sends no signal, which is
// what the step sees once past its point of no return (it ignores the watcher's TERM there).
func TestReview1OpusPlainTakeCancelledWithItsSnapshotInPlace(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	s.releaseProd(nil)
	base := filepath.Join(s.root, "shop", "prod")
	hold := filepath.Join(t.TempDir(), "stop")
	before := len(activityLines(t, host))
	cmd, said := s.start([]string{"FAKE_STOP_WAIT=" + hold}, nil, "@prod", "--snapshot")
	waitFile(t, hold, "the stopped pass's stop", startWait, said.String)
	armed, _ := filepath.Glob(filepath.Join(base, ".devopsy-watch.*[0-9]"))
	records, _ := filepath.Glob(filepath.Join(base, activity.RecordPrefix+activity.KindSnapshot+".*[0-9]"))
	if len(armed) != 1 || len(records) != 1 {
		write(t, hold+".go", "", 0o644)
		_ = cmd.Wait()
		t.Fatalf("armed %v, records %v:\n%s", armed, records, said.String())
	}
	if err := os.Rename(armed[0], armed[0]+".fired"); err != nil {
		t.Fatal(err)
	}
	if out, code := activityWrite(t, s.env, "end", "--record", records[0], "--result", activity.ResultCancelled); code != 0 {
		t.Fatalf("the watcher's end (%d): %s", code, out)
	}
	write(t, hold+".go", "", 0o644)
	_ = cmd.Wait()
	e := syncEnd(activityLines(t, host)[before:], activity.KindSnapshot, "shop/prod")
	var inPlace []string
	ents, _ := os.ReadDir(filepath.Join(base, "snapshots"))
	for _, d := range ents {
		if d.IsDir() && remote.ReleaseIDFormat.MatchString(d.Name()) {
			inPlace = append(inPlace, d.Name())
		}
	}
	if e != nil && e.Result == activity.ResultCancelled && len(inPlace) > 0 {
		t.Errorf("a plain take whose watcher fired before its disarm ends cancelled (exit %d) with snapshot %v in place:\n%s",
			cmd.ProcessState.ExitCode(), inPlace, said.String())
	}
}

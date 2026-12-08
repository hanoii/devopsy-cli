package main

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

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

// Review 1 (Opus), a bug: --snapshot-step remove, a Go operation (snapshot-remove), never catches
// signals (no interruptible(), which section 14 asks of it: cancelled before its first change,
// failed past it, its context checked between ids, and which startOp's comment says its caller
// has). A SIGTERM, or a SIGPIPE at its next line once its session is gone (an operator's Ctrl-C
// while it waits for the image lock up to 10 minutes), kills it with no end written: its start
// is left to the next sweep's cut. Its ids removed are set on its record only after the last id
// and the pruning (op.set), so that cut cannot say which went, though internals/activity.md and
// its history say the record learns them as it goes.
func TestReview1OpusSnapshotRemoveSignalledEndsItself(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	s.releaseProd(nil)
	out, code := s.run(nil, "@prod", "--snapshot")
	m := snapshotID.FindStringSubmatch(out)
	if code != 0 || m == nil {
		t.Fatalf("take (%d):\n%s", code, out)
	}
	base := filepath.Join(s.root, "shop", "prod")
	lock, err := os.OpenFile(filepath.Join(s.root, remote.ImagesLock), os.O_WRONLY|os.O_CREATE, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	before := len(activityLines(t, host))
	cmd, said := s.start(nil, nil, "@prod", "--snapshots", "remove", "--yes", m[1])
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	// The removal's own pid is its record's (startOp), once it waits for the image lock.
	pid := 0
	for start := time.Now(); pid == 0; time.Sleep(50 * time.Millisecond) {
		if strings.Contains(said.String(), "waiting for the server's images") {
			records, _ := filepath.Glob(filepath.Join(base, activity.RecordPrefix+activity.KindSnapshotRemove+".*[0-9]"))
			if len(records) == 1 {
				pid, _ = strconv.Atoi(records[0][strings.LastIndex(records[0], ".")+1:])
			}
		}
		if time.Since(start) > startWait {
			_ = syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
			<-done
			t.Fatalf("the removal never waited for the image lock:\n%s", said.String())
		}
	}
	if err := syscall.Kill(pid, syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(startWait):
		_ = syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
		<-done
		t.Fatalf("the removal went on after its SIGTERM:\n%s", said.String())
	}
	_ = syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
	e := syncEnd(activityLines(t, host)[before:], activity.KindSnapshotRemove, "shop/prod")
	if e == nil || e.Result != activity.ResultCancelled {
		t.Errorf("a removal signalled while it waited for the image lock, nothing removed, ends %+v, not cancelled:\n%s", e, said.String())
	}
}

// Review 1 (Opus), a bug: under a mark, remote.CutLines prints the mark and no left line, so an
// export killed outright with what it stopped down is swept at before, "with nothing left
// stopped: nothing changed", while its stop is still in the record and settleStops starts
// nothing under a mark (it stays down until the mark's import completes). An export runs under
// another's mark (an import of app that did not complete: it warns and goes on). The sync's twin
// reads its own stops by id under a mark and says the mark keeps them down (sweptAt's left-own,
// syncCutWords); the export's and the import's plain stop lines have no such reading.
func TestReview1OpusExportCutUnderAMarkSaysNothingLeftStopped(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	s.releaseProd(nil)
	base := filepath.Join(s.root, "shop", "prod")
	write(t, filepath.Join(base, remote.SyncIncompleteFile), remote.IncompleteLine("2026-11-30 09:00:00", "app", remote.IncompleteImport, "it failed", "1764597611.000009"), 0o644)
	if _, errs, code := s.runIO([]string{"FAKE_KILL_EXPORT=1"}, nil, "@prod", "--export", "db"); code == 0 {
		t.Fatalf("an export killed in its tar exits 0:\n%s", errs)
	}
	if rec := readString(filepath.Join(base, remote.SyncStateFile)); !strings.Contains(rec, "stop db") {
		t.Fatalf("the killed export left no stop of db in the record (%q): the case is not staged", rec)
	}
	before := len(activityLines(t, host))
	_, out, code := s.runIO(nil, nil, "@prod", "--export", "db")
	var cut *activity.Line
	for _, l := range activityLines(t, host)[before:] {
		if l.Kind == activity.KindExport && l.Phase == activity.PhaseEnd && l.Result == activity.ResultCut {
			cut = &l
		}
	}
	if cut == nil || cut.At == activity.AtBefore {
		t.Errorf("an export killed with db stopped under an import's mark is swept as %+v: nothing left stopped (%d)\n%s", cut, code, out)
	}
}

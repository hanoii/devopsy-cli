package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/remote"
)

// Review round 4, a bug: a reader's lock makes the sweep skip a cut record, for good as far as
// its words go. A read of the open records (--activity, --activity-read: activity.OpenRecord)
// tests each record's lock with a shared lock of its own, held until it closes the file, and
// the sweep reads any lock it cannot get at once as the operation's own (activitySweep's
// activity.Locked, one try, no wait), though it holds the environment's release lock, under
// which no operation there can be alive. A killed release whose record is being read as the
// next lock-taker sweeps is so left open, shown as cut after operations that ran since, and is
// ended only by a later lock-taker, which reads where it was cut from a state the first one
// has changed: a release cut off past its switch, which was live, is then ended as cut off
// before its switch, "nothing live changed".
//
// Here the reader is a shared lock held as OpenRecord holds it, let go once the sweep is done
// or a second passed (a sweep that waited for it gets it then).
func TestSweepEndsARecordAReaderHolds(t *testing.T) {
	t.Parallel()
	env, host := activityHost(t)
	dead := goneProcess(t)
	base := t.TempDir()
	// A release killed past its switch: its mark, its release current.
	activating := filepath.Join(base, remote.ActivatingFile)
	write(t, activating, "r2\trelease\tr1\t\n", 0o600)
	current := filepath.Join(base, "current")
	if err := os.Symlink(filepath.Join("releases", "r2", remote.CodeDir), current); err != nil {
		t.Fatal(err)
	}
	record := filepath.Join(base, activity.RecordName(activity.KindRelease, dead))
	write(t, record, `{"t":"2026-12-01T14:02:11.412Z","kind":"release","phase":"start","release":"r2","pid":`+strconv.Itoa(dead)+"}\n", 0o600)

	reader, err := os.Open(record)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	if err := syscall.Flock(int(reader.Fd()), syscall.LOCK_SH|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	sweep := exec.Command("sh", "-c", "{\n"+remote.SweepState+"} 2>/dev/null | \"$0\" "+remote.ActivityWriteFlag+` sweep "$base"`, binary)
	sweep.Env = append(slices.Clone(env), "base="+base)
	if err := sweep.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- sweep.Wait() }()
	select {
	case err = <-done:
	case <-time.After(time.Second):
		reader.Close()
		err = <-done
	}
	reader.Close()
	if err != nil {
		t.Fatalf("the sweep: %v", err)
	}
	ends := func() []activity.Line {
		var es []activity.Line
		for _, l := range activityLines(t, host) {
			if l.Phase == activity.PhaseEnd {
				es = append(es, l)
			}
		}
		return es
	}
	if es := ends(); len(es) != 1 || es[0].Result != activity.ResultCut || es[0].At != activity.AtSwitch || fileExists(record) {
		t.Errorf("a sweep while a reader tested the record's lock: ends %+v, the record left %v; want one cut at its switch and no record", es, fileExists(record))
	}

	// The next release went live over it, and whatever takes the lock after sweeps again.
	if err := os.Remove(activating); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(current); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join("releases", "r3", remote.CodeDir), current); err != nil {
		t.Fatal(err)
	}
	if out, code := sweepOf(t, env, base); code != 0 || out != "" {
		t.Fatalf("the later sweep (%d): %q", code, out)
	}
	for _, l := range ends() {
		if l.Release == "r2" && l.At != activity.AtSwitch {
			t.Errorf("the release cut off past its switch, ended by a later sweep: at %q (%s)", l.At, activity.CutWords(l))
		}
	}
}

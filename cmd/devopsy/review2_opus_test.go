package main

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/testfile"
)

// Bug (review 2): a destroy killed once it removed the environment (in its uid step) is swept by
// the environment's next release, which made the directory again before its sweep: destroyAt
// reads the new directory and its record's at (destroying, set past the gate) and ends it at
// destroying, "before the environment's directory went ... --destroy again removes the rest",
// a fix that would destroy the new release. Since every release sweeps a destroy's records
// (Decided 85), this is the path such a cut takes, no longer a rare one (Decided 84). The
// destroy's record never learns that the directory went.
func TestReview2OpusReleaseAfterADestroyCutInItsUIDStep(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	s.releaseProd(nil)
	shared, err := syncBinOnce()
	if err != nil {
		t.Fatal(err)
	}
	base := filepath.Join(s.root, "shop", "prod")
	// Once the environment's directory is gone, the first docker call (--free-uids' listing of
	// what is left of the compose name) holds until the test lets it go.
	hold := filepath.Join(t.TempDir(), "hold")
	replaceFake(t, filepath.Join(filepath.Dir(s.root), "bin", "docker"), "#!/bin/sh\n"+testfile.Waits+
		"if [ -n \"${FAKE_HOLD_GONE:-}\" ] && [ ! -d \"$FAKE_BASE\" ] && [ ! -e \"$FAKE_HOLD_GONE.go\" ]; then : >\"$FAKE_HOLD_GONE\"; waitFor \"$FAKE_HOLD_GONE.go\"; fi\n"+
		"exec "+remote.Quote(filepath.Join(shared, "docker"))+" \"$@\"\n")
	let := func() { write(t, hold+".go", "", 0o644) }
	defer let()
	cmd, said := s.start([]string{"FAKE_BASE=" + base, "FAKE_HOLD_GONE=" + hold}, nil, "@prod", "--destroy", "--yes")
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	for start := time.Now(); !fileExists(hold); time.Sleep(50 * time.Millisecond) {
		select {
		case <-done:
			t.Fatalf("the destroy ended before its uid step called docker:\n%s", said.String())
		default:
		}
		if time.Since(start) > startWait {
			t.Fatalf("the destroy never reached its uid step:\n%s", said.String())
		}
	}
	if fileExists(base) {
		t.Fatalf("held before the environment went")
	}
	// Its script killed outright in its uid step, the environment gone.
	pid := destroyRecordPid(t, s, "prod")
	record := filepath.Join(destroysOf(s, "prod"), activity.RecordName(activity.KindDestroy, pid))
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	let()
	select {
	case <-done:
	case <-time.After(startWait):
		_ = cmd.Process.Kill()
		<-done
	}
	// Its --free-uids, which held the record's lock, ended: the record is a cut one's.
	for start := time.Now(); ; time.Sleep(50 * time.Millisecond) {
		f, err := os.Open(record)
		if err != nil {
			t.Fatalf("the cut destroy's record: %v", err)
		}
		free := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) == nil
		f.Close()
		if free {
			break
		}
		if time.Since(start) > startWait {
			t.Fatalf("the cut destroy's record stayed locked")
		}
	}
	before := len(activityLines(t, host))
	s.releaseProd(nil)
	e := destroyEndOf(activityLines(t, host)[before:], pid)
	if e == nil || e.Result != activity.ResultCut {
		t.Fatalf("the destroy cut in its uid step, swept by the next release: %+v", e)
	}
	if e.At != activity.AtRemoved {
		t.Errorf("a destroy cut once the environment was removed, swept by the release that made it again, ends at %q: %q", e.At, e.Msg)
	}
}

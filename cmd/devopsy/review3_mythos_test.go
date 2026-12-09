package main

import (
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/testfile"
)

// Review round 3 (Mythos) of feat/activity-removals: what round 2's fixes promise and no test
// held, and each bug found, its test failing until its fix and its comment naming it.

// review3HeldRm replaces s's rm with one that, asked to remove what a destroy moved aside
// (<base>.rm.<pid>), makes FAKE_RM_HOLD and holds until its .go: before it removes anything
// (FAKE_RM_CUT=during, and then it removes nothing), or once it removed it all (after).
func review3HeldRm(s *syncSetup) {
	s.t.Helper()
	s.fake("rm", "#!/bin/sh\n"+testfile.Waits+`case "$*" in
  "-rf $FAKE_BASE.rm."*)
    if [ "$FAKE_RM_CUT" = during ]; then : >"$FAKE_RM_HOLD"; waitFor "$FAKE_RM_HOLD.go"; exit 1; fi
    /bin/rm "$@"; s=$?
    : >"$FAKE_RM_HOLD"; waitFor "$FAKE_RM_HOLD.go"; exit "$s" ;;
esac
exec /bin/rm "$@"
`)
}

// A destroy's record carries its progress where it happens: removing is set before its move
// aside and removed only once its rm -rf ended. One killed outright while its rm -rf ran, its
// move aside left, is swept by the release that made the environment again at moved-aside; one
// killed once its rm -rf ended, before it set removed, at removing, nothing of it left aside.
func TestReview3DestroyKilledAroundItsRemovalSweptAtItsProgress(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ cut, want string }{
		{"during", activity.AtMovedAside},
		{"after", activity.AtRemoving},
	} {
		t.Run(c.cut, func(t *testing.T) {
			t.Parallel()
			s, host := activitySetup(t)
			s.releaseProd(nil)
			base := filepath.Join(s.root, "shop", "prod")
			review3HeldRm(s)
			hold := filepath.Join(t.TempDir(), "hold")
			let := func() { write(t, hold+".go", "", 0o644) }
			defer let()
			cmd, said := s.start([]string{"FAKE_BASE=" + base, "FAKE_RM_HOLD=" + hold, "FAKE_RM_CUT=" + c.cut}, nil, "@prod", "--destroy", "--yes")
			done := make(chan struct{})
			go func() { _ = cmd.Wait(); close(done) }()
			for start := time.Now(); !fileExists(hold); time.Sleep(50 * time.Millisecond) {
				select {
				case <-done:
					t.Fatalf("the destroy ended before its rm -rf of what it moved aside:\n%s", said.String())
				default:
				}
				if time.Since(start) > startWait {
					t.Fatalf("the destroy never removed what it moved aside:\n%s", said.String())
				}
			}
			pid := destroyRecordPid(t, s, "prod")
			moved := base + ".rm." + strconv.Itoa(pid)
			if fileExists(base) || fileExists(moved) != (c.cut == "during") {
				t.Fatalf("held %s its rm -rf: the environment there %t, its move aside there %t", c.cut, fileExists(base), fileExists(moved))
			}
			// Its script killed outright, where its rm -rf was held.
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
			before := len(activityLines(t, host))
			s.releaseProd(nil)
			e := destroyEndOf(activityLines(t, host)[before:], pid)
			if e == nil || e.Result != activity.ResultCut || e.At != c.want {
				t.Errorf("a destroy killed %s its rm -rf of the environment, swept by the release that made it again: %+v, want cut at %s", c.cut, e, c.want)
			}
		})
	}
}

// A destroy whose uid step finds the environment there again (a release started while its
// rm -rf ran: removeBase moves the directory aside so that one can) ends failed in that step,
// --free-uids refusing a directory still there.
//
// The bug: that end says "the environment is gone, its uid perhaps not freed, and --destroy
// again frees it", with the environment there again and a release in it: a --destroy again
// removes that release, what round 2 took out of every cut's words for this very case. The
// environment's claim on its uid is the new release's own, nothing is left to free, and the
// destroy removed all it was asked to.
func TestReview3DestroyWhoseEnvironmentWasMadeAgainOffersNoDestroy(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	s.releaseProd(nil)
	base := filepath.Join(s.root, "shop", "prod")
	// A release's first lock makes the directory again (its mkdir -p) once the destroy's rm -rf
	// of what it moved aside ended.
	s.fake("rm", `#!/bin/sh
/bin/rm "$@"; s=$?
case "$*" in "-rf $FAKE_BASE.rm."*) mkdir -p "$FAKE_BASE/releases" ;; esac
exit "$s"
`)
	before := len(activityLines(t, host))
	out, _ := s.run([]string{"FAKE_BASE=" + base}, "@prod", "--destroy", "--yes")
	if !fileExists(base) {
		t.Fatalf("the environment was not made again:\n%s", out)
	}
	e := syncEnd(activityLines(t, host)[before:], activity.KindDestroy, "shop/prod")
	if e == nil {
		t.Fatalf("the destroy wrote no end:\n%s", out)
	}
	if strings.Contains(e.Msg, "--destroy") || strings.Contains(e.Msg, "the environment is gone") || strings.Contains(out, "its --destroy frees it when run again") {
		t.Errorf("a destroy whose environment a release made again before its uid step ends %s (step %q) saying %q, its operator told:\n%s\nwant no --destroy offered and no word of the environment gone: it is there again, a release's", e.Result, e.Step, e.Msg, out)
	}
}

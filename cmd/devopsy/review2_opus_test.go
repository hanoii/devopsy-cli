package main

import (
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/remote"
)

// Review round 2 (Opus), bug: the holder reads remote.LeftDownFile by its existence alone
// (HolderScript, after syncBlock), never by whether its own finish wrote it, and nothing clears
// one before the finish. A file a holder killed between its finish and act_left_down left (or a
// step's, killed past its write) makes the next sync, which went through and exits 0, end
// failed in its finish, naming services down that it never stopped.
func TestReview2OpusStaleLeftDownFileFailsASyncThatWentThrough(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("dev (%d):\n%s", code, out)
	}
	write(t, filepath.Join(s.root, "shop", "dev", remote.LeftDownFile), "db\n", 0o644)
	before := len(activityLines(t, host))
	out, code := s.run(nil, "@dev", "--sync", "--yes")
	got := strings.Join(opsSummary(t, activityLines(t, host)[before:], 0), "\n")
	if want := "sync start | push start | push end ok | sync end ok"; code != 0 || got != want {
		t.Errorf("a sync that went through over a left-down file left by another (%d):\n%s\nwant:\n%s\n%s", code, got, want, out)
	}
}

// Review round 2 (Opus), bug: the sweep tells a reset cut in its wipe by remote.SyncWipingFile's
// existence alone (sweptAt), where every other place it reads (a mark, a sync's files, its own
// lines, the last sync) is by id. A reset run again over an earlier reset's cut wipe, the one
// way out that file leaves, and cut before its own wipe (in its lock wait, its record made
// before it, or its prepare) is said "cut off in its wipe" though it wiped nothing.
func TestReview2OpusResetCutBeforeItsWipeOverAnEarlierWipe(t *testing.T) {
	t.Parallel()
	env, host := activityHost(t)
	base := t.TempDir()
	// The earlier reset's wipe, cut, its files settled into a mark of its own id.
	write(t, filepath.Join(base, remote.SyncWipingFile), "", 0o600)
	write(t, filepath.Join(base, remote.SyncIncompleteFile), remote.IncompleteLine("2026-11-30 09:00:00", "vm1:prod", remote.IncompleteSettled, "a sync's holder ended before it decided: the data may be anything from untouched to complete", "1764500000.000001"), 0o644)
	l := sweptRecord(t, env, host, base, activity.KindReset, time.Now().Add(-time.Minute), `,"op":"1764597611.3fa2c1","parent":"vm1:prod"`)
	if l.At == activity.AtWipe {
		t.Errorf("a reset cut before its own wipe, over an earlier one's: at %q, %q", l.At, l.Msg)
	}
}

// Review round 2 (Opus), bug: --sync-services finish abort (and partial) whose labels do not
// read returns at once (runSyncServices), with no restore and nothing named to the holder, where
// settle falls back to the record and f0159d8 marks a finish go: the services the sync stopped
// stay down, and the holder ends as its answer said, here refused "before anything changed",
// with no left-down note and no down, against decision 31 (never cancelled or refused with
// services left down).
func TestReview2OpusAbortWhoseLabelsDoNotReadLeavesServicesDownUnnoted(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "linux" {
		t.Skip("the fake tells the finish's compose call by /proc")
	}
	s, host := activitySetup(t)
	s.releaseProd(nil)
	// A stream the parent has no export for, the child's import there: the push refuses.
	write(t, filepath.Join(s.dot, "capabilities", "data", "import"), "#!/bin/sh\ncat >/dev/null\n", 0o755)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("dev with its import (%d):\n%s", code, out)
	}
	s.labels("FAKE_DB=stream+own")
	// The child's labels do not read in its finish alone (Docker not answering then).
	write(t, s.log+".shop-dev", "FAKE_DB=stream+own\n"+`case " $* " in *" config "*)
  if tr '\0' ' ' </proc/$PPID/cmdline 2>/dev/null | grep -q -- '--sync-services finish'; then
    echo "Cannot connect to the Docker daemon at unix:///var/run/docker.sock. Is the docker daemon running?" >&2; exit 1
  fi ;;
esac
`, 0o644)
	before := len(activityLines(t, host))
	out, _ := s.run(nil, "@dev", "--sync", "--yes")
	ls := activityLines(t, host)[before:]
	down := fakeDown(s, "shop-dev")
	if len(down) == 0 {
		t.Fatalf("nothing of the child left down: the case is not staged\n%s\n%s", strings.Join(opsSummary(t, ls, 0), "\n"), out)
	}
	end := syncEnd(ls, activity.KindSync, "shop/dev")
	if end == nil {
		t.Fatalf("no end of the sync:\n%s", out)
	}
	if end.Result == activity.ResultRefused || end.Result == activity.ResultCancelled || len(end.Down) == 0 || len(notesOf(ls, activity.KindLeftDown, "shop/dev")) == 0 {
		t.Errorf("an abort whose labels did not read, %v left down: the sync ends %s (%q), down %v, %d left-down notes\n%s",
			down, end.Result, end.Msg, end.Down, len(notesOf(ls, activity.KindLeftDown, "shop/dev")), out)
	}
}

// Review round 2 (Opus), bug: an entry the child has as another kind than the parent's is a
// refusal before anything stops (kindMismatch, internals/syncs.md: it "refuses"), yet its error
// is not marked where it is made, so the push ends failed in its stop step and the holder failed
// in its copy. Marking it alone would not do: the push's refusals past pushChecks end through
// fails (op.exit, failErr's 1), never exitRefusing, so the holder, answered abort, would still
// end failed while the push ends refused.
func TestReview2OpusEntryOfAnotherKindEndsRefused(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("dev (%d):\n%s", code, out)
	}
	// The child's entry is a file, the parent's a directory.
	if err := os.RemoveAll(filepath.Join(s.mnt("dev"), "storage")); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(s.mnt("dev"), "storage"), "a file\n", 0o644)
	before := len(activityLines(t, host))
	out, _ := s.run(nil, "@dev", "--sync", "--yes")
	got := strings.Join(opsSummary(t, activityLines(t, host)[before:], 0), "\n")
	if want := "sync start | push start | push end refused exit=" + strconv.Itoa(remote.PushRefusedExit) + " | sync end refused exit=1"; got != want {
		t.Errorf("a sync refused for an entry of another kind:\n%s\nwant:\n%s\n%s", got, want, out)
	}
}

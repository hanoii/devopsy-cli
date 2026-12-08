package main

import (
	"path/filepath"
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

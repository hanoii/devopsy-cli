package main

import (
	"path/filepath"
	"strings"
	"testing"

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

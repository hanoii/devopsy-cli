package main

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/remote"
)

// Review round 3 (Mythos). BUG: a finish abort with the record alone starts, and then forgets,
// what its sync never stopped. Round 2's fix (4593440) gives --sync-services finish abort the
// record's every stop line when the labels do not read (restoreOpts.recordAlone), and
// restoreServices then removes the record whole. That holds only where the sync's prepare ran:
// it settles what an earlier operation left (a killed holder's files become a mark, which turns
// the abort into a partial; a killed take's lines are started) and marks what it stops its own.
// A prepare whose labels do not read returns before its settle and stops nothing, so the abort
// that follows it (syncPrepare) finds a record in which nothing is its sync's:
//
//   - a holder killed while its copy wrote left its stop lines and its files, unsettled: the
//     abort starts those services on a copy that may be half the parent's, the one start the
//     settle refuses (TestSyncSettleKeepsKilledHolderStopsDown), and removes the record, so the
//     mark the next settle writes keeps nothing down;
//   - a take killed outright left its snapshot lines: the abort starts none of them and removes
//     the record, so the services stay down with nothing left for a settle to start them by.
//
// Before 4593440 that finish returned at its labels' error and touched neither (both cases pass
// on f15867d). Each case's labels are a value devopsy refuses (devopsy.data=pause), on the
// child's server alone, which compose itself takes: the sync fails in its prepare.
//
// What it keeps true once fixed: an abort with the record alone starts only what its own sync
// stopped (its own lines, as restoreOwnStops does), and leaves the rest of the record to
// whatever settles next.
func TestFinishAbortWithTheRecordAloneKeepsWhatItsSyncNeverStopped(t *testing.T) {
	t.Parallel()
	staged := func(t *testing.T, record string, files map[string]string, stopped string) (s *syncSetup, dev string) {
		t.Helper()
		s = newSyncSetup(t)
		s.releaseProd(nil)
		if out, code := s.run(nil, "@dev", "--release"); code != 0 {
			t.Fatalf("release (%d):\n%s", code, out)
		}
		dev = filepath.Join(s.root, "shop", "dev")
		write(t, filepath.Join(dev, remote.SyncStateFile), record, 0o644)
		for name, text := range files {
			write(t, filepath.Join(dev, name), text, 0o644)
		}
		write(t, s.log+".stopped.shop-dev", stopped, 0o644)
		write(t, s.log+".shop-dev", "FAKE_APP=pause\n", 0o644)
		s.logs()
		return s, dev
	}
	t.Run("a killed holder's stops, its files unsettled", func(t *testing.T) {
		t.Parallel()
		s, dev := staged(t, "stop db\nstop app\nown 1.2 db\nown 1.2 app\n",
			map[string]string{remote.SyncStartedFile: "devopsy@one:prod 1.2\n" + remote.WriterLine("db", 999999, "running") + "\n"}, "db\napp\n")
		out, code := s.run(nil, "@dev", "--sync", "--yes")
		docker, _ := s.logs()
		if code == 0 {
			t.Fatalf("the sync went through with labels that do not read: the case is not staged\n%s", out)
		}
		down := readString(s.log + ".stopped.shop-dev")
		if strings.Contains(docker, "shop-dev compose -f "+filepath.Join(dev, "current", ".devopsy", "compose.yaml")+" start ") || !strings.Contains(down, "db\n") || !strings.Contains(down, "app\n") {
			t.Errorf("the abort started what the killed holder stopped, on a copy that may be half the parent's (down: %q):\n%s\n%s", down, out, docker)
		}
		if rec := readString(filepath.Join(dev, remote.SyncStateFile)); !strings.Contains(rec, "stop db\n") || !strings.Contains(rec, "stop app\n") {
			t.Errorf("the record no longer names what the killed holder stopped, its files still unsettled (%v): %q\n%s", fileExists(filepath.Join(dev, remote.SyncStartedFile)), rec, out)
		}
	})
	t.Run("a killed take's lines", func(t *testing.T) {
		t.Parallel()
		s, dev := staged(t, "snapshot 20261201000000 db\n", nil, "db\n")
		out, code := s.run(nil, "@dev", "--sync", "--yes")
		if code == 0 {
			t.Fatalf("the sync went through with labels that do not read: the case is not staged\n%s", out)
		}
		down, rec := readString(s.log+".stopped.shop-dev"), readString(filepath.Join(dev, remote.SyncStateFile))
		if strings.Contains(down, "db\n") && !strings.Contains(rec, "snapshot 20261201000000 db\n") {
			t.Errorf("db, which the killed take stopped, is still down and the record no longer names it (%q): no settle starts it\n%s", rec, out)
		}
	})
}

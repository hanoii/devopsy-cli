package main

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/remote"
)

// Review round 4 (Mythos). Bug: a finish abort after a prepare that settled nothing still starts,
// and removes, what its sync never stopped, whenever the abort's own labels read. 5a02bd1 keyed
// the fix on the abort's labels (place.recordAlone), but the cause is the prepare: one whose
// labels do not read returns before its settle and stops nothing, whatever the abort then reads.
// The two differ on every re-sync that inherits: the prepare reads its labels with the sync's
// pending inherited variables, which sync_finish removes before finish abort runs, so a parent's
// value the child's labels refuse fails the prepare alone, and the abort, its labels read from
// the child's inherit.env as it was, takes restoreServices' path with the record whole.
func TestReview4AbortAfterAPrepareThatSettledNothing(t *testing.T) {
	t.Parallel()
	staged := func(t *testing.T, record string, files map[string]string, stopped string) (s *syncSetup, dev string) {
		t.Helper()
		s = newSyncSetup(t)
		write(t, filepath.Join(s.dot, "config.yaml"), "project: shop\ndefaults:\n  mode: image\n  release: deploy\nenvironments:\n  prod: {inherit: [DATA_WORD]}\n  dev: {parent: prod}\n", 0o644)
		s.releaseProd(nil)
		write(t, filepath.Join(s.root, "shop", "prod", "shared", ".env"), "DATA_WORD=mnt\n", 0o600)
		// The child's app takes its devopsy.data from the inherited variable.
		write(t, s.log+".shop-dev", "FAKE_APP=${DATA_WORD:-mnt}\n", 0o644)
		if out, code := s.run(nil, "@dev", "--release"); code != 0 {
			t.Fatalf("release (%d):\n%s", code, out)
		}
		dev = filepath.Join(s.root, "shop", "dev")
		write(t, filepath.Join(dev, remote.SyncStateFile), record, 0o644)
		for name, text := range files {
			write(t, filepath.Join(dev, name), text, 0o644)
		}
		write(t, s.log+".stopped.shop-dev", stopped, 0o644)
		// The parent's value is now one devopsy refuses as a devopsy.data (compose itself takes
		// it): only the sync's pending inherited variables carry it to the child.
		write(t, filepath.Join(s.root, "shop", "prod", "shared", ".env"), "DATA_WORD=pause\n", 0o600)
		s.logs()
		return s, dev
	}
	t.Run("a killed holder's stops, its files unsettled", func(t *testing.T) {
		t.Parallel()
		s, dev := staged(t, "stop db\nstop app\nown 1.2 db\nown 1.2 app\n",
			map[string]string{remote.SyncStartedFile: "devopsy@one:prod 1.2\n" + remote.WriterLine("db", 999999, "running") + "\n"}, "db\napp\n")
		out, code := s.run(nil, "@dev", "--sync", "--yes")
		docker, _ := s.logs()
		if code == 0 || !strings.Contains(out, "preparing the sync failed") || strings.Contains(out, "with the record alone") {
			t.Fatalf("the sync did not fail in its prepare with its abort's labels read (%d): the case is not staged\n%s\n%s", code, out, docker)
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
		if code == 0 || !strings.Contains(out, "preparing the sync failed") || strings.Contains(out, "with the record alone") {
			t.Fatalf("the sync did not fail in its prepare with its abort's labels read (%d): the case is not staged\n%s", code, out)
		}
		down, rec := readString(s.log+".stopped.shop-dev"), readString(filepath.Join(dev, remote.SyncStateFile))
		if strings.Contains(down, "db\n") && !strings.Contains(rec, "snapshot 20261201000000 db\n") {
			t.Errorf("db, which the killed take stopped, is still down and the record no longer names it (%q): no settle starts it\n%s", rec, out)
		}
	})
}

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/remote"
)

// Review round 4 (Mythos). Bug: a finish abort after a prepare that settled and stopped nothing
// still restores as if its sync owned the record, whenever the abort's own labels read: it
// starts every stop line and removes the record whole (restoreServices), or with no record
// starts its side's whole set. 5a02bd1 keyed its fix on the abort's labels (place.recordAlone),
// but the cause is the prepare, which returns before its settle, its record and its stop when its
// labels do not read or its settle fails, whatever the abort then reads. The two differ on every
// re-sync that inherits: the prepare reads its labels with the sync's pending inherited
// variables, which sync_finish removes before finish abort runs, so a parent's value the child's
// labels refuse fails the prepare alone, and the abort reads them from the child's inherit.env
// as it was.
func TestReview4AbortAfterAPrepareThatSettledNothing(t *testing.T) {
	t.Parallel()
	// staged is a child released and synced once, its app's devopsy.data the inherited
	// DATA_WORD, then left with record (none when empty), files and stopped, the parent's value
	// now parentWord.
	staged := func(t *testing.T, record string, files map[string]string, stopped, parentWord string) (s *syncSetup, dev string) {
		t.Helper()
		s = newSyncSetup(t)
		write(t, filepath.Join(s.dot, "config.yaml"), "project: shop\ndefaults:\n  mode: image\n  release: deploy\nenvironments:\n  prod: {inherit: [DATA_WORD]}\n  dev: {parent: prod}\n", 0o644)
		s.releaseProd(nil)
		write(t, filepath.Join(s.root, "shop", "prod", "shared", ".env"), "DATA_WORD=mnt\n", 0o600)
		write(t, s.log+".shop-dev", "FAKE_APP=${DATA_WORD:-mnt}\n", 0o644)
		if out, code := s.run(nil, "@dev", "--release"); code != 0 {
			t.Fatalf("release (%d):\n%s", code, out)
		}
		dev = filepath.Join(s.root, "shop", "dev")
		if record != "" {
			write(t, filepath.Join(dev, remote.SyncStateFile), record, 0o644)
		}
		for name, text := range files {
			write(t, filepath.Join(dev, name), text, 0o644)
		}
		write(t, s.log+".stopped.shop-dev", stopped, 0o644)
		write(t, filepath.Join(s.root, "shop", "prod", "shared", ".env"), "DATA_WORD="+parentWord+"\n", 0o600)
		s.logs()
		return s, dev
	}
	// The sync fails in its prepare, and its finish abort reads its labels (no record alone).
	failed := func(t *testing.T, s *syncSetup, env []string) string {
		t.Helper()
		out, code := s.run(env, "@dev", "--sync", "--yes")
		docker, _ := s.logs()
		if code == 0 || !strings.Contains(out, "preparing the sync failed") || strings.Contains(out, "with the record alone") || strings.Contains(docker, "shop-dev compose -f "+filepath.Join(filepath.Join(s.root, "shop", "dev"), "current", ".devopsy", "compose.yaml")+" stop ") {
			t.Fatalf("the sync did not fail in its prepare, nothing stopped, its abort's labels read (%d): the case is not staged\n%s\n%s", code, out, docker)
		}
		return out
	}
	// pause is a devopsy.data devopsy refuses, which compose itself takes: only the sync's
	// pending inherited variables carry it to the child.
	t.Run("a killed holder's stops, its files unsettled", func(t *testing.T) {
		t.Parallel()
		s, dev := staged(t, "stop db\nstop app\nown 1.2 db\nown 1.2 app\n",
			map[string]string{remote.SyncStartedFile: "devopsy@one:prod 1.2\n" + remote.WriterLine("db", 999999, "running") + "\n"}, "db\napp\n", "pause")
		out := failed(t, s, nil)
		if down := readString(s.log + ".stopped.shop-dev"); !strings.Contains(down, "db\n") || !strings.Contains(down, "app\n") {
			t.Errorf("the abort started what the killed holder stopped, on a copy that may be half the parent's (down: %q):\n%s", down, out)
		}
		if rec := readString(filepath.Join(dev, remote.SyncStateFile)); !strings.Contains(rec, "stop db\n") || !strings.Contains(rec, "stop app\n") {
			t.Errorf("the record no longer names what the killed holder stopped, its files still unsettled (%v): %q\n%s", fileExists(filepath.Join(dev, remote.SyncStartedFile)), rec, out)
		}
	})
	t.Run("a killed take's lines", func(t *testing.T) {
		t.Parallel()
		s, dev := staged(t, "snapshot 20261201000000 db\n", nil, "db\n", "pause")
		out := failed(t, s, nil)
		down, rec := readString(s.log+".stopped.shop-dev"), readString(filepath.Join(dev, remote.SyncStateFile))
		if strings.Contains(down, "db\n") && !strings.Contains(rec, "snapshot 20261201000000 db\n") {
			t.Errorf("db, which the killed take stopped, is still down and the record no longer names it (%q): no settle starts it\n%s", rec, out)
		}
	})
	// No label unread: a prepare whose settle fails (a take's line that does not start fails
	// it, kept for the next settle to try again) returns before it stops anything too.
	t.Run("a killed take's lines whose start fails", func(t *testing.T) {
		t.Parallel()
		s, dev := staged(t, "snapshot 20261201000000 db\n", nil, "db\n", "mnt")
		out := failed(t, s, []string{"FAIL_START=shop-dev"})
		down, rec := readString(s.log+".stopped.shop-dev"), readString(filepath.Join(dev, remote.SyncStateFile))
		if strings.Contains(down, "db\n") && !strings.Contains(rec, "snapshot 20261201000000 db\n") {
			t.Errorf("db, which the killed take stopped, is still down and the record no longer names it (%q): no settle starts it\n%s", rec, out)
		}
	})
	// With no record at all, the commonest case: the abort starts its side's whole set, a
	// service down on purpose before the sync included, though its sync stopped nothing.
	t.Run("a service down before the sync, no record", func(t *testing.T) {
		t.Parallel()
		s, _ := staged(t, "", nil, "db\n", "pause")
		out := failed(t, s, nil)
		if down := readString(s.log + ".stopped.shop-dev"); !strings.Contains(down, "db\n") {
			t.Errorf("the abort started db, down before a sync that stopped nothing (down: %q):\n%s", down, out)
		}
	})
}

// Review round 4 (Mythos). Bug: 995911f's twin on the child. A push refused whose finish parent
// abort hook fails now ends failed in its finish, since refused "said the hook ran clean"; the
// holder of the same sync, whose finish child abort hook fails, still ends refused: sync_r is
// set by the answer before sync_finish abort runs, and the finish's exit is read only for a
// left-down file.
func TestReview4ARefusedSyncWhoseFinishChildHookFails(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	write(t, filepath.Join(s.dot, "capabilities", "data", "finish"), "#!/bin/sh\n[ \"$1 $2\" != \"child abort\" ] || exit 3\n", 0o755)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("dev (%d):\n%s", code, out)
	}
	// The child's entry is a file, the parent's a directory: the push refuses.
	if err := os.RemoveAll(filepath.Join(s.mnt("dev"), "storage")); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(s.mnt("dev"), "storage"), "a file\n", 0o644)
	before := len(activityLines(t, host))
	out, _ := s.run(nil, "@dev", "--sync", "--yes")
	ls := activityLines(t, host)[before:]
	push, sync := syncEnd(ls, activity.KindPush, "shop/prod"), syncEnd(ls, activity.KindSync, "shop/dev")
	if push == nil || push.Result != activity.ResultRefused || sync == nil || !strings.Contains(out, "finish child abort") {
		t.Fatalf("the push did not end refused, or the child's finish hook did not fail: the case is not staged\n%s\n%s", strings.Join(opsSummary(t, ls, 0), "\n"), out)
	}
	if sync.Result != activity.ResultFailed || sync.Step != "finish" {
		t.Errorf("a refused sync whose finish child abort hook failed ends %s %s, as if the hook ran clean:\n%s\n%s", sync.Result, sync.Step, strings.Join(opsSummary(t, ls, 0), "\n"), out)
	}
}

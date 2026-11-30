package main

import (
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/remote"
)

// Review of fix/ux, round 1 (mythos1x). Each test below fails on the branch as reviewed and
// names the bug it proves; the builder moves them into the files of what they cover.

// BUG: a restore whose restored release's prepare step fails ends with no error at all. The
// step runs through --release-steps, which says nothing of devopsy's when a step fails, and
// not_live without what failed is now an info line ("release <id> not made current: nothing
// live changed, ..."): the command exits non-zero on a line that reads as information. A
// release names its failed step in an error (not_live's second argument); a rollback kept its
// own error (RollbackNotLive); a restore, whose steps run as a rollback's but whose not_live
// is a release's, fell between the two.
func TestReviewRestoreFailedPrepareStepSaysAnError(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	write(t, filepath.Join(s.dot, "config.yaml"), "project: shop\ndefaults:\n  mode: image\n  release: {prepare: [prep], run: deploy}\nenvironments:\n  prod: {}\n", 0o644)
	write(t, filepath.Join(s.dot, "commands", "prep"), "#!/bin/sh\n[ -z \"${FAKE_FAIL_PREP:-}\" ] || { echo 'prep: failing on purpose'; exit 5; }\n", 0o755)
	s.releaseProd(nil)
	out, code := s.run(nil, "@prod", "--snapshot")
	m := snapshotID.FindStringSubmatch(out)
	if code != 0 || m == nil {
		t.Fatalf("take (%d):\n%s", code, out)
	}
	out, code = s.run([]string{"FAKE_FAIL_PREP=1"}, "@prod", "--snapshots", "restore", m[1], "--yes")
	if code == 0 || !strings.Contains(out, "prep: failing on purpose") {
		t.Fatalf("the restore's prepare step did not fail (%d):\n%s", code, out)
	}
	if !strings.Contains(out, "devopsy: error: ") {
		t.Errorf("a restore whose prepare step failed (%d) says no error:\n%s", code, out)
	}
}

// BUG: a release of a child while its --reset is in its wipe (the wipe's file there, the
// release lock held by the reset) is refused as "was being reset when it was cut", with the
// reset as its fix: nothing was cut, the reset runs. CurrentExistsScript says "wiping" for the
// file alone, where the mark beside it (IncompleteCheck) is said only once nothing holds the
// lock; before the wipe's file existed, such a release waited for the lock and went on.
func TestReviewReleaseDuringARunningResetIsNotCalledCut(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("release (%d):\n%s", code, out)
	}
	// A reset in its wipe: its file, and the release lock held (its probes fail).
	write(t, filepath.Join(s.root, "shop", "dev", remote.SyncWipingFile), "", 0o644)
	bin := filepath.Join(t.TempDir(), "bin")
	write(t, filepath.Join(bin, "flock"), "#!/bin/sh\ncase \"$*\" in \"-n -s \"*\"/.lock true\") exit 1 ;; esac\nexec "+filepath.Join(filepath.Dir(s.root), "bin", "flock")+" \"$@\"\n", 0o755)
	out, _ := s.run([]string{"PATH=" + bin + ":" + filepath.Join(filepath.Dir(s.root), "bin") + ":/usr/bin:/bin"}, "@dev", "--release-no-sync")
	if strings.Contains(out, "when it was cut") || strings.Contains(out, "--reset") {
		t.Errorf("a release while a reset wipes, its lock held, is told the reset was cut:\n%s", out)
	}
}

// BUG: the refusal of a --from that drops what the child inherits (keptInherited) is in a
// --sync's holder only: --release-sync --from the same sibling goes through and empties the
// child's shared/inherit.env, the loss the --sync refuses.
func TestReviewReleaseSyncFromASiblingKeepsWhatTheChildInherits(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	write(t, filepath.Join(s.dot, "config.yaml"), "project: shop\ndefaults:\n  mode: image\n  release: deploy\nenvironments:\n  prod: {inherit: [SHARED_KEY]}\n  dev: {parent: prod}\n  qa: {parent: prod}\n", 0o644)
	s.releaseProd(nil)
	write(t, filepath.Join(s.root, "shop", "prod", "shared", ".env"), "SHARED_KEY=from-prod\n", 0o644)
	for _, env := range []string{"@dev", "@qa"} {
		if out, code := s.run(nil, env, "--release"); code != 0 {
			t.Fatalf("%s (%d):\n%s", env, code, out)
		}
	}
	inherited := filepath.Join(s.root, "shop", "qa", "shared", remote.InheritFile)
	if !strings.Contains(readString(inherited), "SHARED_KEY='from-prod'") {
		t.Fatalf("qa inherited nothing: %q", readString(inherited))
	}
	out, code := s.run(nil, "@qa", "--release-sync", "--from", "@dev", "--yes")
	if !strings.Contains(readString(inherited), "SHARED_KEY='from-prod'") {
		t.Errorf("a release that syncs from a sibling passing on nothing (%d) dropped what qa inherits, inherit.env %q:\n%s", code, readString(inherited), out)
	}
}

// BUG: --snapshots remove by the start of an id, without a terminal, offers as its fix the
// command typed with --yes added, the start still in it: copied, it is refused (--yes takes a
// whole id now). The fix must be a command that works, the whole id in it.
func TestReviewSnapshotsRemoveFixWorksWhenCopied(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	out, code := s.run(nil, "@prod", "--snapshot")
	m := snapshotID.FindStringSubmatch(out)
	if code != 0 || m == nil {
		t.Fatalf("take (%d):\n%s", code, out)
	}
	out, code = s.run(nil, "@prod", "--snapshots", "remove", m[1][:4])
	fix := regexp.MustCompile(`(?m)^devopsy: \| \$ devopsy (@prod --snapshots remove \S+ --yes)$`).FindStringSubmatch(out)
	if code == 0 || fix == nil {
		t.Fatalf("no fix with --yes without a terminal (%d):\n%s", code, out)
	}
	if out, code := s.run(nil, strings.Fields(fix[1])...); code != 0 {
		t.Errorf("the fix offered, %q, copied (%d):\n%s", fix[1], code, out)
	}
}

// BUG: --status of an environment whose data is marked (a restore that did not complete: what
// it stopped stays down, and nothing runs on it until one does) now also warns "none of 2
// running" and offers the reload as the fix that starts them again, beside the mark's own
// fixes: the reload refuses a marked environment, and starting them is what the mark forbids.
func TestReviewStatusOffersNoReloadOnMarkedData(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@prod", "stop", "app", "db"); code != 0 {
		t.Fatalf("stop (%d):\n%s", code, out)
	}
	base := filepath.Join(s.root, "shop", "prod")
	write(t, filepath.Join(base, remote.SyncIncompleteFile), "2026-10-25 00:00:00\t20261020000000\trestore\tit failed or was cut after its first write: its data may be partial\n", 0o644)
	out, code := s.run(nil, "@prod", "--status")
	if code != statusWarned || !strings.Contains(out, "the restore of snapshot 20261020000000 did not complete") {
		t.Fatalf("--status of a marked environment (%d):\n%s", code, out)
	}
	if strings.Contains(out, "$ devopsy @prod --reload\n") {
		t.Errorf("--status of a marked environment offers the reload, which refuses there:\n%s", out)
	}
	// The fix it would offer does refuse.
	if out, code := s.run(nil, "@prod", "--reload"); code == 0 {
		t.Errorf("a reload of a marked environment went through (%d):\n%s", code, out)
	}
}

// BUG: --server-setup's "this server is set up by devopsy now" is deferred to the apply's
// return, whatever it returns: an apply that fails (what was applied did not hold, exit 1)
// now ends on that line, a success read last after the error, the shape this branch fixed for
// a failed run step. Said last only when the setup went through.
func TestReviewServerSetupFailedNeverEndsOnSetUp(t *testing.T) {
	t.Parallel()
	s, _ := setupServer(t)
	write(t, filepath.Join(filepath.Dir(s.root), "bin", "sysctl"), "#!/bin/sh\nexit 1\n", 0o755)
	out, code := s.run(nil, "@devopsy@one:", "--server-setup", "--yes")
	if code != 1 || !strings.Contains(out, "error: what was applied did not hold") {
		t.Fatalf("the apply did not fail as set up (%d):\n%s", code, out)
	}
	if i, j := strings.Index(out, "this server is set up by devopsy now"), strings.Index(out, "error: what was applied did not hold"); i > j {
		t.Errorf("a failed setup (%d) ends saying the server is set up, after its error:\n%s", code, out)
	}
}

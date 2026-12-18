package main

import (
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/setup"
)

// Review round 1 (Opus) of feat/activity-server: each test here fails on the branch as it stands,
// naming the bug it proves.

// BUG: --gc counts a builder whose prune removed nothing as a removal. The plan (section 15,
// "gc") says a run whose every removal was decided otherwise meanwhile ("a builder with nothing
// old") ends ok with no changed; runGCStep's prune calls gone(gcWentBuilders, 1, ...) whatever
// Docker's Total: says, so the end claims "the build cache of 1 builder" removed (and marks the
// operation changed, so an interrupt after it ends failed rather than cancelled).
func TestReview1GCBuilderWithNothingOldRemovesNothing(t *testing.T) {
	t.Parallel()
	tmp, bin, home, host := t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
	write(t, filepath.Join(home, setup.RecordFile), "devopsy: 0.1.0\n", 0o600)
	write(t, filepath.Join(host, activity.Path), "", 0o640)
	// The daemon's build cache old at the listing; by the prune a build used it again, so
	// BuildKit removes nothing and says so.
	write(t, filepath.Join(bin, "docker"), `#!/bin/sh
case "$*" in
  'context show') echo ctx1 ;;
  'system df -v --format {{json .}}') echo '{"BuildCache":[{"ID":"a","Size":"1.5MB","LastUsedAt":"2026-01-01 00:00:00 +0000 UTC","InUse":"false","Shared":"false"}]}' ;;
  'buildx prune '*) printf 'Total:\t0B\n' ;;
  *) ;;
esac
`, 0o755)
	write(t, filepath.Join(tmp, "shop", "prod", "releases", "1", "code", "x"), "", 0o644)
	cmd := exec.Command(binary, remote.GCStepFlag, "remove")
	cmd.Dir = tmp
	cmd.Env = []string{"DEVOPSY_HOME=" + home, "HOME=" + tmp, "PATH=" + bin + ":/usr/bin:/bin", remote.HostRootEnv + "=" + host}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v:\n%s", err, out)
	}
	ls := activityLines(t, host)
	if len(ls) != 2 || ls[1].Kind != activity.KindGC || ls[1].Result != activity.ResultOK {
		t.Fatalf("its lines %+v:\n%s", ls, out)
	}
	if len(ls[1].Changed) != 0 || ls[1].More != 0 {
		t.Errorf("a prune that removed nothing is said removed: %q (%s)", ls[1].Changed, ls[1].Msg)
	}
}

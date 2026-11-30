package remote

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Review round 2 (mythos2x), bug: the keys a sync's source says its release's inherit: names
// (ParseInherit, the source's server's session output, unchecked) go into the child's
// holder as shell, inside double quotes (keptInherited's case): a source's server that
// answers a line holding a command substitution runs it on the child's server, as the
// child's user. ParentVarsWriteScript quotes the same keys (quoteAll).
func TestReviewInheritNamesAreNoShellOnTheChild(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	base := filepath.Join(root, "app", "qa")
	write(t, filepath.Join(base, "shared", InheritFile), "SHARED_KEY='from-prod'\n")
	bin := t.TempDir()
	write(t, filepath.Join(bin, "devopsy"), "#!/bin/sh\necho \"said: $*\"\n")
	if err := os.Chmod(filepath.Join(bin, "devopsy"), 0o755); err != nil {
		t.Fatal(err)
	}
	ran := filepath.Join(root, "ran")
	keys := ParseInherit("current\ninherit\t$(touch " + ran + ")\n")
	o := &SyncOptions{FromOther: "dev", FromName: "dev", FromHint: "dev", FromInherit: keys, FromAgain: "devopsy @qa --sync --from @dev"}
	cmd := exec.Command("sh", "-c", "set -eu\nbase="+Quote(base)+"\n"+o.keptInherited(&Target{Name: "qa", Path: "app/qa"}))
	cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin"}
	out, _ := cmd.CombinedOutput()
	if _, err := os.Stat(ran); err == nil {
		t.Errorf("a key the source's server answered ran as shell in the child's holder (keys %q):\n%s", keys, out)
	}
}

// Review round 2 (mythos2x): whether the child's own shared/.env sets a key is asked two
// ways. ParentVarsWriteScript's notice of a shadowed key takes "export KEY=", spaces and
// "KEY:" (what the loader takes); InheritedKeys only "KEY=" at a line's start, so a key the
// child sets as "export KEY=..." counts as lost, and a sync from a sibling is refused though
// the child's own value wins and nothing is lost.
func TestReviewInheritedKeysReadsEnvAsTheLoaderDoes(t *testing.T) {
	t.Parallel()
	base := filepath.Join(t.TempDir(), "app", "qa")
	write(t, filepath.Join(base, "shared", InheritFile), "SHARED_KEY='from-prod'\nOTHER='x'\n")
	write(t, filepath.Join(base, "shared", ".env"), "export SHARED_KEY=qa-own\n")
	out, err := exec.Command("sh", "-c", "base="+Quote(base)+"\n"+InheritedKeys).CombinedOutput()
	if got := strings.Fields(string(out)); err != nil || len(got) != 1 || got[0] != "OTHER" {
		t.Errorf("the keys qa inherits and does not set itself: %q (%v), want only OTHER: its shared/.env sets SHARED_KEY", got, err)
	}
}
